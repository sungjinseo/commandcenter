package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/blob"
	"commandcenter/internal/cluster"
	"commandcenter/internal/meta"
	"commandcenter/internal/repo"
	"commandcenter/internal/ui"
)

// Upload sessions in replication mode: each stays on the node that started
// it, and its requests reaching another node are forwarded there.

// forwardReplicas is threeReplicas with a hosted docker repository and the
// S3 API, and an S3 key of root's (s3Key).
func forwardReplicas(t *testing.T) []*replicaNode {
	t.Helper()
	base := replicationConfigWith(t, "  - { name: docker-h, format: docker, type: hosted }\n")
	base.S3.Listen = "127.0.0.1:0" // the handler only: the tests serve it
	nodes := threeReplicasOf(t, base)
	if err := nodes[0].app.DB.CreateS3Key(context.Background(), s3Key); err != nil {
		t.Fatal(err)
	}
	return nodes
}

var s3Key = meta.S3Key{ID: "CCTESTKEY00000000001", Owner: "root", Secret: "secret-of-root", Created: time.Now()}

func (n *replicaNode) node() *node { return &node{n.app, n.url} }

// s3do sends a SigV4-signed request to n's S3 API; payload is the signed
// payload form, "" for the body's SHA-256.
func (n *replicaNode) s3do(t *testing.T, method, target string, body []byte, payload string, hdr ...string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, n.s3url+target, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	if payload == "" {
		payload = sha256Hex(body)
	}
	blob.SignV4(req, s3Key.ID, s3Key.Secret, "", "us-east-1", payload, time.Now())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

var uploadIDRE = regexp.MustCompile(`<UploadId>([0-9a-f]{32})</UploadId>`)

// s3Create starts a multipart upload of key on n and returns its id.
func (n *replicaNode) s3Create(t *testing.T, key string) string {
	t.Helper()
	st, body, _ := n.s3do(t, "POST", "/raw-hosted/"+key+"?uploads", nil, "")
	m := uploadIDRE.FindStringSubmatch(body)
	if st != 200 || m == nil {
		t.Fatalf("CreateMultipartUpload: %d %s", st, body)
	}
	return m[1]
}

// owner is the replica the database names for the session, "" for none.
func sessionOwner(t *testing.T, n *replicaNode, kind, id string) string {
	t.Helper()
	r, err := n.app.DB.UploadSessionOwner(context.Background(), kind, id)
	if errors.Is(err, meta.ErrNotFound) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A chunked blob upload started on A, its chunks sent to B and its end to
// C, completes on A: the blob is replicated and a manifest naming it is
// pushed on C.
func TestForwardDockerChunked(t *testing.T) {
	nodes := forwardReplicas(t)
	a, b, c := nodes[0].node(), nodes[1].node(), nodes[2].node()
	parts := [][]byte{bytes.Repeat([]byte("a"), 1000), bytes.Repeat([]byte("b"), 2000), []byte("tail")}
	all := bytes.Join(parts, nil)
	st, body, h := a.do(t, "root", "POST", "/v2/docker-h/img/blobs/uploads/", nil)
	if st != 202 {
		t.Fatalf("POST: %d %s", st, body)
	}
	loc, id := h.Get("Location"), h.Get("Docker-Upload-UUID")
	if owner := sessionOwner(t, nodes[0], cluster.KindDocker, id); owner != nodes[0].app.repl.self {
		t.Fatalf("session owner %q, want A's replica %q", owner, nodes[0].app.repl.self)
	}
	_, _, h = b.do(t, "root", "PATCH", loc, parts[0], "Content-Range", "0-999")
	if h.Get("Range") != "0-999" || h.Get("Location") != loc || h.Get("Docker-Upload-UUID") != id {
		t.Fatalf("PATCH on B: %v", h)
	}
	b.want(t, "PATCH", h.Get("Location"), parts[1], ok(202), "Content-Range", "1000-2999")
	if b.want(t, "GET", loc, nil, ok(204)); t.Failed() {
		t.FailNow()
	}
	c.want(t, "PUT", loc+"?digest=sha256:"+sha256Hex(all), parts[2], ok(201))
	if owner := sessionOwner(t, nodes[0], cluster.KindDocker, id); owner != "" {
		t.Errorf("finished session still owned by %q", owner)
	}
	okDocker := ui.ForwardKey{Kind: cluster.KindDocker, Result: "ok"}
	if fb, fc, fa := nodes[1].app.repl.stats.counters().Forwards, nodes[2].app.repl.stats.counters().Forwards,
		nodes[0].app.repl.stats.counters().Forwards; fb[okDocker] != 3 || fc[okDocker] != 1 || len(fa) != 0 {
		t.Errorf("forward counts: B %v, C %v, A %v", fb, fc, fa)
	}
	sha := sha256Hex(all)
	copies := 0
	for _, n := range nodes {
		if got := n.node().want(t, "GET", "/v2/docker-h/img/blobs/sha256:"+sha, nil, ok(200)); got != string(all) {
			t.Fatalf("blob read: %d bytes, want %d", len(got), len(all))
		}
		if hasLocalCopy(t, n, sha) {
			copies++
		}
	}
	if copies < 2 {
		t.Fatalf("the blob is on %d replicas", copies)
	}
	cfgB := []byte(`{"architecture":"amd64","os":"linux"}`)
	m := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json",`+
		`"config":{"mediaType":"application/vnd.docker.container.image.v1+json","digest":%q,"size":%d},`+
		`"layers":[{"mediaType":"application/vnd.docker.image.rootfs.diff.tar.gzip","digest":"sha256:%s","size":%d}]}`,
		pushBlob(t, c, "docker-h/img", cfgB), len(cfgB), sha, len(all))
	c.want(t, "PUT", "/v2/docker-h/img/manifests/v1", m, ok(201), "Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
	a.want(t, "GET", "/v2/docker-h/img/manifests/v1", nil, ok(200))
}

// awsChunked encodes data as an aws-chunked body with a CRC32 trailer
// (STREAMING-UNSIGNED-PAYLOAD-TRAILER, what the AWS SDKs send by default).
func awsChunked(data []byte) (body []byte, hdr []string) {
	sum := crc32.ChecksumIEEE(data)
	crc := base64.StdEncoding.EncodeToString([]byte{byte(sum >> 24), byte(sum >> 16), byte(sum >> 8), byte(sum)})
	body = fmt.Appendf(nil, "%x\r\n%s\r\n0\r\nx-amz-checksum-crc32:%s\r\n\r\n", len(data), data, crc)
	return body, []string{"Content-Encoding", "aws-chunked", "X-Amz-Decoded-Content-Length", fmt.Sprint(len(data)),
		"X-Amz-Trailer", "x-amz-checksum-crc32"}
}

// A multipart upload created on A, its parts uploaded to B and C (one
// aws-chunked) and completed on B, is stored whole: every request's SigV4
// signature held on A, which checked them.
func TestForwardS3Multipart(t *testing.T) {
	nodes := forwardReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	id := a.s3Create(t, "dir/big.bin")
	if owner := sessionOwner(t, a, cluster.KindS3, id); owner != a.app.repl.self {
		t.Fatalf("session owner %q, want A's replica %q", owner, a.app.repl.self)
	}
	p1 := bytes.Repeat([]byte("1"), 5<<20)
	p2 := []byte("the second and last part")
	st, body, h := b.s3do(t, "PUT", "/raw-hosted/dir/big.bin?partNumber=1&uploadId="+id, p1, "")
	if st != 200 {
		t.Fatalf("part 1 on B: %d %s", st, body)
	}
	etag1 := h.Get("ETag")
	chunked, hdr := awsChunked(p2)
	st, body, h = c.s3do(t, "PUT", "/raw-hosted/dir/big.bin?partNumber=2&uploadId="+id, chunked, "STREAMING-UNSIGNED-PAYLOAD-TRAILER", hdr...)
	if st != 200 || h.Get("X-Amz-Checksum-Crc32") == "" {
		t.Fatalf("part 2 on C: %d %s %v", st, body, h)
	}
	etag2 := h.Get("ETag")
	st, body, _ = c.s3do(t, "GET", "/raw-hosted/dir/big.bin?uploadId="+id, nil, "")
	if st != 200 || !strings.Contains(body, strings.Trim(etag1, `"`)) || !strings.Contains(body, strings.Trim(etag2, `"`)) {
		t.Fatalf("ListParts on C: %d %s", st, body)
	}
	done := fmt.Sprintf(`<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part>`+
		`<Part><PartNumber>2</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>`, etag1, etag2)
	st, body, _ = b.s3do(t, "POST", "/raw-hosted/dir/big.bin?uploadId="+id, []byte(done), "")
	if st != 200 || !strings.Contains(body, "CompleteMultipartUploadResult") {
		t.Fatalf("Complete on B: %d %s", st, body)
	}
	if owner := sessionOwner(t, a, cluster.KindS3, id); owner != "" {
		t.Errorf("completed upload still owned by %q", owner)
	}
	want := string(p1) + string(p2)
	for _, n := range nodes {
		if st, got := rawGet(t, n.url, "dir/big.bin"); st != 200 || sha256Hex([]byte(got)) != sha256Hex([]byte(want)) {
			t.Fatalf("object read: %d, %d bytes, want %d", st, len(got), len(want))
		}
	}
	// A wrong signature, forwarded, is refused by the owner.
	req, _ := http.NewRequest("DELETE", b.s3url+"/raw-hosted/dir/big.bin?uploadId="+a.s3Create(t, "x.bin"), nil)
	blob.SignV4(req, s3Key.ID, "not-the-secret", "", "us-east-1", sha256Hex(nil), time.Now())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 403 || !strings.Contains(string(got), "SignatureDoesNotMatch") {
		t.Fatalf("badly signed Abort through B: %d %s", resp.StatusCode, got)
	}
}

// A session whose replica is decommissioned (or whose node is gone) is
// lost: the other nodes answer BLOB_UPLOAD_UNKNOWN or NoSuchUpload, and the
// client starts over. An owner that is alive but does not answer is a 503
// the client retries.
func TestForwardOwnerGone(t *testing.T) {
	nodes := forwardReplicas(t)
	a, b := nodes[0], nodes[1]
	_, _, h := a.node().do(t, "root", "POST", "/v2/docker-h/img/blobs/uploads/", nil)
	loc := h.Get("Location")
	id := a.s3Create(t, "lost.bin")

	a.hang.Store(true)
	if st, body, _ := b.node().do(t, "root", "PATCH", loc, []byte("x"), "Content-Range", "0-0"); st != 503 {
		t.Errorf("PATCH while A hangs: %d %s", st, body)
	}
	if st, body, _ := b.s3do(t, "PUT", "/raw-hosted/lost.bin?partNumber=1&uploadId="+id, []byte("x"), ""); st != 503 || !strings.Contains(body, "ServiceUnavailable") {
		t.Errorf("UploadPart while A hangs: %d %s", st, body)
	}
	a.hang.Store(false)

	if err := a.app.DB.SetReplicaState(context.Background(), a.app.repl.self, meta.ReplicaDecommissioned); err != nil {
		t.Fatal(err)
	}
	refreshReplicas(t, b)
	if st, body, _ := b.node().do(t, "root", "PATCH", loc, []byte("x"), "Content-Range", "0-0"); st != 404 || !strings.Contains(body, "BLOB_UPLOAD_UNKNOWN") {
		t.Errorf("PATCH of a decommissioned replica's session: %d %s", st, body)
	}
	if st, body, _ := b.s3do(t, "PUT", "/raw-hosted/lost.bin?partNumber=1&uploadId="+id, []byte("x"), ""); st != 404 || !strings.Contains(body, "NoSuchUpload") {
		t.Errorf("UploadPart of a decommissioned replica's upload: %d %s", st, body)
	}
}

// lapseHeartbeat ages n's node row past meta.NodeTTL, as a node cut off the
// database for longer finds it once it is back: the other nodes see it as
// gone until it renews the row.
func lapseHeartbeat(t *testing.T, n *replicaNode) {
	t.Helper()
	db, err := sql.Open("pgx", n.cfg.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE nodes SET heartbeat_at = heartbeat_at - $1 WHERE id = $2`,
		(2 * meta.NodeTTL).Milliseconds(), n.app.repl.node); err != nil {
		t.Fatal(err)
	}
}

// replicaAlive is whether n's replica is alive by a list read now.
func replicaAlive(t *testing.T, n *replicaNode) bool {
	t.Helper()
	list, err := n.app.DB.ListReplicas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, live, _ := ownerIn(list, n.app.repl.self)
	return live
}

// A node back from losing the database for longer than meta.NodeTTL (cut
// off the network) is gone for the other nodes until its heartbeat renews
// its row. Neither a session it starts then, nor one it starts once it
// reports ready, may look like a gone replica's to the other nodes: they
// forward its requests instead of answering NoSuchUpload or
// BLOB_UPLOAD_UNKNOWN.
func TestForwardOwnerBackFromLapse(t *testing.T) {
	nodes := forwardReplicas(t)
	a, b := nodes[0], nodes[1]

	// Started at once, before any readiness check: the start renews the row.
	lapseHeartbeat(t, a)
	refreshReplicas(t, b)
	if replicaAlive(t, a) {
		t.Fatal("A alive after its heartbeat lapsed")
	}
	id := a.s3Create(t, "back.bin")
	if st, body, _ := b.s3do(t, "PUT", "/raw-hosted/back.bin?partNumber=1&uploadId="+id, []byte("x"), ""); st != 200 {
		t.Errorf("UploadPart on B of an upload A started after its heartbeat lapsed: %d %s", st, body)
	}
	lapseHeartbeat(t, a)
	refreshReplicas(t, b)
	_, _, h := a.node().do(t, "root", "POST", "/v2/docker-h/img/blobs/uploads/", nil)
	if st, body, _ := b.node().do(t, "root", "PATCH", h.Get("Location"), []byte("x"), "Content-Range", "0-0"); st != 202 {
		t.Errorf("PATCH on B of a session A started after its heartbeat lapsed: %d %s", st, body)
	}

	// Ready means alive for the other nodes.
	lapseHeartbeat(t, a)
	for _, p := range []string{"/-/api/status/ready", "/service/rest/v1/status/writable"} {
		if st := getStatus(t, a.url+p); st != http.StatusOK || !replicaAlive(t, a) {
			t.Errorf("%s after A's heartbeat lapsed: %d, A alive for the others %v; want 200, renewed at once", p, st, replicaAlive(t, a))
		}
		lapseHeartbeat(t, a)
	}
}

// The forwarding marker is the internal port's: a client sending it to the
// public or S3 port is refused.
func TestForwardMarkerRejected(t *testing.T) {
	nodes := forwardReplicas(t)
	a := nodes[0]
	_, _, h := a.node().do(t, "root", "POST", "/v2/docker-h/img/blobs/uploads/", nil)
	if st, body, _ := nodes[1].node().do(t, "root", "PATCH", h.Get("Location"), []byte("x"), cluster.HeaderForwarded, "1"); st != 400 {
		t.Errorf("public PATCH with the marker: %d %s", st, body)
	}
	if st, body, _ := nodes[1].node().do(t, "root", "GET", "/repository/raw-hosted/none", nil, cluster.HeaderForwarded, "1"); st != 400 {
		t.Errorf("public GET with the marker: %d %s", st, body)
	}
	if st, body, _ := a.s3do(t, "GET", "/raw-hosted", nil, "", cluster.HeaderForwarded, "1"); st != 400 {
		t.Errorf("S3 request with the marker: %d %s", st, body)
	}
}

// Each session's row lives from its start to its end: finished, cancelled,
// aborted, completed, or swept from tmp/ once expired.
func TestSessionRowsLifecycle(t *testing.T) {
	nodes := forwardReplicas(t)
	a, b := nodes[0], nodes[1]
	start := func() string {
		_, _, h := a.node().do(t, "root", "POST", "/v2/docker-h/img/blobs/uploads/", nil)
		id := h.Get("Docker-Upload-UUID")
		if sessionOwner(t, a, cluster.KindDocker, id) != a.app.repl.self {
			t.Fatalf("no row for session %q", id)
		}
		return id
	}
	gone := func(what, kind, id string) {
		t.Helper()
		if owner := sessionOwner(t, a, kind, id); owner != "" {
			t.Errorf("%s: session %s still owned by %q", what, id, owner)
		}
	}
	// A monolithic upload starts no session.
	pushBlob(t, a.node(), "docker-h/img", []byte("in one go"))
	if list, err := a.app.DB.ListUploadSessions(context.Background(), cluster.KindDocker, "docker-h"); err != nil || len(list) != 0 {
		t.Fatalf("sessions after a monolithic upload: %v %v", list, err)
	}

	id := start()
	b.node().want(t, "DELETE", "/v2/docker-h/img/blobs/uploads/"+id, nil, ok(204))
	gone("cancelled through B", cluster.KindDocker, id)

	id = start()
	a.node().want(t, "PUT", "/v2/docker-h/img/blobs/uploads/"+id+"?digest=sha256:"+sha256Hex([]byte("z")), "z", ok(201))
	gone("finished", cluster.KindDocker, id)

	s3id := a.s3Create(t, "abort.bin")
	if st, body, _ := b.s3do(t, "DELETE", "/raw-hosted/abort.bin?uploadId="+s3id, nil, ""); st != 204 {
		t.Fatalf("Abort on B: %d %s", st, body)
	}
	gone("aborted through B", cluster.KindS3, s3id)

	// Expired: the tmp sweep removes the files a day after their last
	// write, and the row with them.
	id = start()
	s3id = a.s3Create(t, "expired.bin")
	bs := a.app.Store.StoreByName(repo.DefaultStore)
	old := time.Now().Add(-blob.SessionMaxAge - time.Hour)
	tmp := filepath.Dir(bs.SessionPath("x"))
	entries, _ := os.ReadDir(tmp)
	for _, e := range entries {
		os.Chtimes(filepath.Join(tmp, e.Name()), old, old)
	}
	if n, err := bs.SweepTmp(); err != nil || n < 3 {
		t.Fatalf("sweep: %d, %v", n, err)
	}
	gone("swept", cluster.KindDocker, id)
	gone("swept", cluster.KindS3, s3id)
}

// ListMultipartUploads answers from the database: every node lists the
// uploads in progress on all of them.
func TestListMultipartUploadsAcrossNodes(t *testing.T) {
	nodes := forwardReplicas(t)
	idA := nodes[0].s3Create(t, "logs/a.bin")
	idB := nodes[1].s3Create(t, "logs/b.bin")
	nodes[1].s3Create(t, "other/c.bin")
	st, body, _ := nodes[2].s3do(t, "GET", "/raw-hosted?uploads&prefix=logs/", nil, "")
	if st != 200 || !strings.Contains(body, idA) || !strings.Contains(body, idB) || strings.Count(body, "<Upload>") != 2 ||
		!strings.Contains(body, "<Key>logs/a.bin</Key>") || !strings.Contains(body, "<ID>root</ID>") {
		t.Fatalf("ListMultipartUploads on C: %d %s", st, body)
	}
	if strings.Index(body, idA) > strings.Index(body, idB) {
		t.Errorf("uploads not by key: %s", body)
	}
}

// Each node's replication loop forgets the session rows older than the tmp
// sweep's age (blob.SessionMaxAge), whatever their replica: the rows a
// sweep did not report or a replica gone for good left behind.
func TestSessionRowsExpire(t *testing.T) {
	nodes := forwardReplicas(t)
	db := nodes[0].app.DB
	ctx := context.Background()
	old := time.Now().Add(-blob.SessionMaxAge - time.Hour)
	for _, s := range []meta.UploadSession{
		{Kind: cluster.KindDocker, ID: "old-docker", Repo: "docker-h", Replica: "gone", Started: old},
		{Kind: cluster.KindS3, ID: "old-s3", Repo: "raw-hosted", Replica: nodes[1].app.repl.self, Started: old},
	} {
		if err := db.StartUploadSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	fresh := nodes[0].s3Create(t, "fresh.bin")
	if !eventually(15*time.Second, func() bool {
		return sessionOwner(t, nodes[0], cluster.KindDocker, "old-docker") == "" && sessionOwner(t, nodes[0], cluster.KindS3, "old-s3") == ""
	}) {
		t.Fatal("expired session rows are still there")
	}
	if sessionOwner(t, nodes[0], cluster.KindS3, fresh) == "" {
		t.Fatal("a fresh upload's row was expired")
	}
	if err := nodes[2].app.repl.expireSessions(ctx); err != nil { // again, on another node: idempotent
		t.Fatal(err)
	}
}

// ListMultipartUploads leaves out the uploads of a decommissioned replica,
// or of one no longer in the replica list: their files went with it.
func TestListMultipartUploadsSkipsGoneReplicas(t *testing.T) {
	nodes := forwardReplicas(t)
	idA := nodes[0].s3Create(t, "a.bin")
	idB := nodes[1].s3Create(t, "b.bin")
	sidecar := `{"repo":"raw-hosted","key":"ghost.bin","owner":"root","started":"2026-12-23T00:00:00Z"}`
	if err := nodes[0].app.DB.StartUploadSession(context.Background(), meta.UploadSession{
		Kind: cluster.KindS3, ID: strings.Repeat("e", 32), Repo: "raw-hosted", Replica: "no-such-replica", Info: sidecar}); err != nil {
		t.Fatal(err)
	}
	if err := nodes[0].app.DB.SetReplicaState(context.Background(), nodes[0].app.repl.self, meta.ReplicaDecommissioned); err != nil {
		t.Fatal(err)
	}
	refreshReplicas(t, nodes[2])
	st, body, _ := nodes[2].s3do(t, "GET", "/raw-hosted?uploads", nil, "")
	if st != 200 || !strings.Contains(body, idB) || strings.Contains(body, idA) || strings.Contains(body, "ghost.bin") {
		t.Fatalf("ListMultipartUploads on C: %d %s", st, body)
	}
}

// A key that needs escaping (spaces, a %2F that is not a slash, a +) goes
// through the forward as the client encoded it: the owner's SigV4 check
// passes on every step.
func TestForwardS3OddKey(t *testing.T) {
	nodes := forwardReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	const key = "dir/a b%2Fc+d e.bin" // raw paths have no empty segment: cluster tests // in a path
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	path := "/raw-hosted/" + strings.Join(segs, "/")
	st, body, _ := a.s3do(t, "POST", path+"?uploads", nil, "")
	m := uploadIDRE.FindStringSubmatch(body)
	if st != 200 || m == nil {
		t.Fatalf("Create on A: %d %s", st, body)
	}
	id := m[1]
	part := []byte("the only part")
	st, body, h := b.s3do(t, "PUT", path+"?partNumber=1&uploadId="+id, part, "")
	if st != 200 {
		t.Fatalf("part on B: %d %s", st, body)
	}
	done := fmt.Sprintf(`<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>%s</ETag></Part></CompleteMultipartUpload>`, h.Get("ETag"))
	if st, body, _ = c.s3do(t, "POST", path+"?uploadId="+id, []byte(done), ""); st != 200 || !strings.Contains(body, "CompleteMultipartUploadResult") {
		t.Fatalf("Complete on C: %d %s", st, body)
	}
	if st, body, _ = b.s3do(t, "GET", path, nil, ""); st != 200 || body != string(part) {
		t.Fatalf("GET on B: %d %q", st, body)
	}
	st, body, _ = a.s3do(t, "GET", "/raw-hosted?list-type=2&prefix=dir/", nil, "")
	if st != 200 || !strings.Contains(body, "<Key>dir/a b%2Fc+d e.bin</Key>") {
		t.Fatalf("the object's key: %d %s", st, body)
	}
}

// A session whose replica's node is gone (not alive, the replica still
// active) is lost too: BLOB_UPLOAD_UNKNOWN, NoSuchUpload, and not listed.
func TestForwardOwnerNotAlive(t *testing.T) {
	nodes := forwardReplicas(t)
	a, b := nodes[0], nodes[1]
	_, _, h := a.node().do(t, "root", "POST", "/v2/docker-h/img/blobs/uploads/", nil)
	loc := h.Get("Location")
	id := a.s3Create(t, "lost.bin")
	stopReplica(a)
	refreshReplicas(t, b)
	for _, x := range b.app.repl.list() {
		if x.ID == a.app.repl.self && (x.Alive || x.State != meta.ReplicaActive) {
			t.Fatalf("A's replica: %+v, want active and not alive", x)
		}
	}
	if st, body, _ := b.node().do(t, "root", "PATCH", loc, []byte("x"), "Content-Range", "0-0"); st != 404 || !strings.Contains(body, "BLOB_UPLOAD_UNKNOWN") {
		t.Errorf("PATCH of a dead node's session: %d %s", st, body)
	}
	if st, body, _ := b.s3do(t, "PUT", "/raw-hosted/lost.bin?partNumber=1&uploadId="+id, []byte("x"), ""); st != 404 || !strings.Contains(body, "NoSuchUpload") {
		t.Errorf("UploadPart of a dead node's upload: %d %s", st, body)
	}
	if st, body, _ := b.s3do(t, "GET", "/raw-hosted?uploads", nil, ""); st != 200 || strings.Contains(body, id) {
		t.Errorf("ListMultipartUploads lists a dead node's upload: %d %s", st, body)
	}
}

// A session of a node that came back (its node row joined again) is
// forwarded although another node's cached replica list, at most
// replicaListMaxAge old, still says the node is gone: the cache is re-read
// before a session is given up.
func TestForwardOwnerBackStaleCache(t *testing.T) {
	nodes := forwardReplicas(t)
	a, b := nodes[0], nodes[1]
	_, _, h := a.node().do(t, "root", "POST", "/v2/docker-h/img/blobs/uploads/", nil)
	loc := h.Get("Location")
	id := a.s3Create(t, "back.bin")

	a.app.member.Leave(context.Background()) // A's node row goes, as in a restart
	refreshReplicas(t, b)
	m, err := a.app.DB.Join(context.Background(), a.app.repl.node, "a", Version, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Leave(context.Background()) })
	for _, x := range b.app.repl.list() {
		if x.ID == a.app.repl.self && x.Alive {
			t.Fatalf("B's cache already has A alive: %+v", x)
		}
	}
	if st, body, _ := b.node().do(t, "root", "PATCH", loc, []byte("x"), "Content-Range", "0-0"); st != 202 {
		t.Errorf("PATCH on B of A's session: %d %s", st, body)
	}
	if st, body, _ := b.s3do(t, "PUT", "/raw-hosted/back.bin?partNumber=1&uploadId="+id, []byte("x"), ""); st != 200 {
		t.Errorf("UploadPart on B of A's upload: %d %s", st, body)
	}
	if st, body, _ := b.s3do(t, "GET", "/raw-hosted?uploads", nil, ""); st != 200 || !strings.Contains(body, id) {
		t.Errorf("ListMultipartUploads on B leaves out A's upload: %d %s", st, body)
	}
}

// A flood of requests for sessions of a gone replica re-reads the replica
// list at most once per forcedRefreshEvery.
func TestForcedRefreshRateLimited(t *testing.T) {
	nodes := forwardReplicas(t)
	r := nodes[1].app.repl
	before := r.forcedRefreshes.Load()
	for range 50 {
		r.freshList(context.Background())
	}
	if n := r.forcedRefreshes.Load() - before; n != 1 {
		t.Fatalf("%d forced refreshes for 50 calls within %s, want 1", n, forcedRefreshEvery)
	}
}

// The list of a decommissioned replica's sessions is final, as for
// sessionOwner: listing them forces no re-read of the replica list.
func TestListMultipartUploadsDecommissionedNoRefresh(t *testing.T) {
	nodes := forwardReplicas(t)
	a, c := nodes[0], nodes[2]
	id := a.s3Create(t, "a.bin")
	if err := a.app.DB.SetReplicaState(context.Background(), a.app.repl.self, meta.ReplicaDecommissioned); err != nil {
		t.Fatal(err)
	}
	refreshReplicas(t, c)
	before := c.app.repl.forcedRefreshes.Load()
	if st, body, _ := c.s3do(t, "GET", "/raw-hosted?uploads", nil, ""); st != 200 || strings.Contains(body, id) {
		t.Fatalf("ListMultipartUploads on C: %d %s", st, body)
	}
	if n := c.app.repl.forcedRefreshes.Load() - before; n != 0 {
		t.Fatalf("%d forced refreshes for a decommissioned replica's session", n)
	}
}

// freshList returns what it read, and a caller waiting for another's read
// gives up with its context.
func TestFreshListReadAndCancel(t *testing.T) {
	nodes := forwardReplicas(t)
	r := nodes[1].app.repl
	r.forcedAt = time.Time{}
	if got := r.freshList(context.Background()); len(got) != 3 {
		t.Fatalf("freshList: %d replicas, want 3", len(got))
	}
	r.force <- struct{}{} // another caller's read in progress
	defer func() { <-r.force }()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if got := r.freshList(ctx); len(got) != 3 {
		t.Fatalf("freshList with a cancelled wait: %d replicas, want the cached 3", len(got))
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("freshList waited %s past its context", d)
	}
}
