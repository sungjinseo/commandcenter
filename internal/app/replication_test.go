package app

import (
	"bytes"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"commandcenter/internal/blob"
	"commandcenter/internal/component"
	"commandcenter/internal/config"
	"commandcenter/internal/meta"
	"commandcenter/internal/proxy"
	"commandcenter/internal/repo"
	"commandcenter/internal/tasks"
)

// Pull replication: a source and a target instance, each on its own
// database, with their own HTTP servers.

// startApp is startNode without the cache loop, returning the server so a
// test can shut the instance's HTTP side down early. It drops the hop
// header, which names this process (proxy.InstanceID) for both instances:
// across processes the source would not find itself in it.
func startApp(t *testing.T, cfg *config.Config) (*node, *httptest.Server) {
	t.Helper()
	var h http.Handler
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(proxy.HopHeader)
		h.ServeHTTP(w, r)
	}))
	cfg.BaseURL = "http://" + ts.Listener.Addr().String() // the URLs cargo's dl and terraform's downloads name
	a, err := New(cfg, quiet())
	if err != nil {
		t.Fatal(err)
	}
	h = a.Handler
	ts.Start()
	t.Cleanup(func() {
		ts.Close()
		a.Tasks.Stop()
		a.Close()
	})
	return &node{a, ts.URL}, ts
}

// listedAsset is an entry of the Nexus REST API's asset list.
type listedAsset struct {
	Path        string `json:"path"`
	DownloadURL string `json:"downloadUrl"`
}

// sourceAssets lists the assets of repository name on n through the Nexus
// REST API, following the continuation tokens.
func sourceAssets(t *testing.T, n *node, name string) []listedAsset {
	t.Helper()
	var out []listedAsset
	for token := ""; ; {
		q := url.Values{"repository": {name}}
		if token != "" {
			q.Set("continuationToken", token)
		}
		var page struct {
			Items             []listedAsset `json:"items"`
			ContinuationToken string        `json:"continuationToken"`
		}
		if err := json.Unmarshal([]byte(n.want(t, "GET", "/service/rest/v1/assets?"+q.Encode(), nil, ok(200))), &page); err != nil {
			t.Fatal(err)
		}
		for _, a := range page.Items {
			a.Path = strings.TrimPrefix(a.Path, "/") // the REST API's leading "/"
			out = append(out, a)
		}
		if token = page.ContinuationToken; token == "" {
			return out
		}
	}
}

// replicate runs a repository.pull-replication task on n for repository
// ("" for every replicating proxy) and returns the outcome and its log.
func replicate(t *testing.T, n *node, repository string, full bool) (tasks.Outcome, string) {
	t.Helper()
	ctx := context.Background()
	params, _ := json.Marshal(map[string]any{"repository": repository, "full": full})
	tk, err := n.Tasks.Create(ctx, tasks.Def{Name: "replicate " + repository, Type: tasks.TypePullReplication, Schedule: tasks.Manual, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	out, err := n.Tasks.RunNow(tk.ID, "root")
	if err != nil {
		t.Fatal(err)
	}
	got, err := n.Tasks.Get(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	return out, got.LastLog
}

// Every format with pull replication: what is uploaded to the source's
// hosted repository is fetched by the target's replicating proxy in one
// run, and served by the target once the source is gone.
func TestPullReplicationFormats(t *testing.T) {
	var formats []hostedFormat
	covered := map[string]bool{}
	for _, f := range hostedFormats() {
		if format := strings.TrimPrefix(f.def, "format: "); config.ReplicationFormats[format] {
			formats = append(formats, f)
			covered[format] = true
		}
	}
	for format := range config.ReplicationFormats {
		if !covered[format] {
			t.Errorf("%s has pull replication but no hosted upload in hostedFormats", format)
		}
	}
	var hosted strings.Builder
	for _, f := range formats {
		fmt.Fprintf(&hosted, "  - { name: %s, %s, type: hosted, writePolicy: allow }\n", f.repo, f.def)
	}
	src, srcTS := startApp(t, clusterConfig(t, hosted.String()))
	var proxies strings.Builder
	for _, f := range formats {
		fmt.Fprintf(&proxies, "  - { name: %s-p, %s, type: proxy, remote: %q, replication: { preemptivePullEnabled: true, verifyChecksums: true } }\n",
			f.repo, f.def, src.url+"/repository/"+f.repo+"/")
	}
	tgt, _ := startApp(t, clusterConfig(t, proxies.String()))
	for _, f := range formats {
		f.put(t, src, 1)
	}
	want := map[string]map[string]string{} // repository -> the proxy's client path of a component file -> body
	for _, f := range formats {
		format := strings.TrimPrefix(f.def, "format: ")
		want[f.repo] = map[string]string{}
		for _, a := range sourceAssets(t, src, f.repo) {
			if _, _, _, isFile := component.DeriveAsset(format, a.Path); isFile {
				hosted, proxied := clientPaths(format, a)
				want[f.repo][proxied] = src.want(t, "GET", "/repository/"+f.repo+"/"+hosted, nil, ok(200))
			}
		}
		if len(want[f.repo]) == 0 {
			t.Errorf("%s: the source lists no component file", f.repo)
		}
	}
	out, log := replicate(t, tgt, "", false)
	if out.Result != tasks.ResultOK {
		t.Fatalf("replication: %s %s\n%s", out.Result, out.Message, log)
	}
	srcTS.Close()
	for _, f := range formats {
		for p, body := range want[f.repo] {
			if got := tgt.want(t, "GET", "/repository/"+f.repo+"-p/"+p, nil, ok(200)); got != body {
				t.Errorf("%s-p/%s: served %d bytes, the source had %d", f.repo, p, len(got), len(body))
			}
		}
	}
	// What a composer client reads first names the replicated archive.
	for p := range want["composer-h"] {
		if doc := tgt.want(t, "GET", "/repository/composer-h-p/p2/acme/demo.json", nil, ok(200)); !strings.Contains(doc, `/repository/composer-h-p/`+p) {
			t.Errorf("composer metadata does not name %s: %s", p, doc)
		}
	}
	if t.Failed() {
		t.Logf("run log:\n%s", log)
	}
}

// clientPaths are where a client GETs hosted asset a of format from the
// hosted repository and from a proxy of it, where the format's URLs are not
// its storage paths.
func clientPaths(format string, a listedAsset) (hosted, proxied string) {
	switch p := a.Path; format {
	case "nuget":
		return "v3-flatcontainer/" + p, "v3-flatcontainer/" + p
	case "swift":
		dir := strings.TrimSuffix(p, "/source-archive.zip")
		return dir + ".zip", dir + ".zip"
	case "composer": // the proxy's dist path ends in the sha1 of the source's dist URL
		sum := sha1.Sum([]byte(a.DownloadURL))
		return p, strings.TrimSuffix(p, ".zip") + "/" + hex.EncodeToString(sum[:]) + ".zip"
	}
	return a.Path, a.Path
}

// One maven proxy in depth: incremental runs, a miss recorded before the
// upload, the include regex, bad credentials, the test endpoint, the APIs'
// fields and the formats refused.
func TestPullReplication(t *testing.T) {
	src, srcTS := startApp(t, clusterConfig(t, ""))
	remote := src.url + "/repository/maven-releases/"
	tgt, _ := startApp(t, clusterConfig(t, fmt.Sprintf(`
  - { name: mirror, format: maven, type: proxy, remote: %q, replication: { preemptivePullEnabled: true } }
  - { name: mirror-jar, format: maven, type: proxy, remote: %q, replication: { preemptivePullEnabled: true, assetPathRegex: '\.jar$' } }
  - { name: mirror-bad, format: maven, type: proxy, remote: %q, remoteAuth: { username: replicator, password: wrong }, replication: { preemptivePullEnabled: true } }
`, remote, remote, remote)))
	tgt.Tasks.Replication.Slack = time.Nanosecond
	ctx := context.Background()
	put := func(p, body string) { src.want(t, "PUT", "/repository/maven-releases/"+p, body, ok(201)) }
	put("org/ex/lib/1.0/lib-1.0.jar", "jar 1.0")
	pom := "<project><modelVersion>4.0.0</modelVersion><groupId>org.ex</groupId><artifactId>lib</artifactId><version>1.0</version></project>"
	put("org/ex/lib/1.0/lib-1.0.pom", pom)
	// A miss of a version not uploaded yet is negative-cached by the proxy.
	tgt.want(t, "GET", "/repository/mirror/org/ex/lib/2.0/lib-2.0.jar", nil, ok(404))

	out, log := replicate(t, tgt, "mirror", false)
	if out.Result != tasks.ResultOK || !strings.Contains(out.Message, "fetched 2 assets") {
		t.Fatalf("first run: %s %s\n%s", out.Result, out.Message, log)
	}
	var st struct {
		LastModified time.Time `json:"lastModified"`
	}
	if found, err := tgt.DB.GetSettingJSON(ctx, "replication/mirror", &st); !found || err != nil || st.LastModified.IsZero() {
		t.Fatalf("progress: %v %v %+v", found, err, st)
	}
	time.Sleep(1100 * time.Millisecond) // the source's lastModified has a precision of seconds
	put("org/ex/lib/2.0/lib-2.0.jar", "jar 2.0")
	out, log = replicate(t, tgt, "mirror", false)
	if out.Result != tasks.ResultOK || !strings.Contains(out.Message, "fetched 1 assets") {
		t.Fatalf("incremental run: %s %s\n%s", out.Result, out.Message, log)
	}
	// Older than the newest asset the last run listed: not even looked up
	// (the newest itself may be looked up again: lastModified has
	// milliseconds, and the maven-metadata.xml written after the jar may
	// share the jar's or be newer).
	out, log = replicate(t, tgt, "mirror", false)
	if out.Result != tasks.ResultOK || !strings.Contains(out.Message, "fetched 0 assets") ||
		!strings.Contains(log, "1 held already, 2 unchanged since the last run") && !strings.Contains(log, "0 held already, 3 unchanged since the last run") {
		t.Fatalf("run without news: %s %s\n%s", out.Result, out.Message, log)
	}
	out, log = replicate(t, tgt, "mirror", true)
	if out.Result != tasks.ResultOK || !strings.Contains(out.Message, "fetched 0 assets") || !strings.Contains(log, "3 held already") {
		t.Fatalf("full run: %s %s\n%s", out.Result, out.Message, log)
	}

	out, log = replicate(t, tgt, "mirror-jar", false)
	if out.Result != tasks.ResultOK || !strings.Contains(out.Message, "fetched 2 assets") {
		t.Fatalf("regex run: %s %s\n%s", out.Result, out.Message, log)
	}
	if _, err := tgt.DB.GetAsset(ctx, "mirror-jar", "org/ex/lib/1.0/lib-1.0.pom"); !errors.Is(err, meta.ErrNotFound) {
		t.Errorf("the pom was replicated past the regex: %v", err)
	}

	out, log = replicate(t, tgt, "mirror-bad", false)
	if out.Result != tasks.ResultFailed || !strings.Contains(log, "refused the remote credentials (HTTP 401)") {
		t.Fatalf("bad credentials: %s %s\n%s", out.Result, out.Message, log)
	}
	var check struct {
		OK         bool   `json:"ok"`
		Repository string `json:"repository"`
		Message    string `json:"message"`
	}
	json.Unmarshal([]byte(tgt.want(t, "POST", "/-/api/repositories/mirror-bad/replication/test", nil, ok(200))), &check)
	if check.OK || !strings.Contains(check.Message, "401") {
		t.Errorf("test with bad credentials: %+v", check)
	}
	json.Unmarshal([]byte(tgt.want(t, "POST", "/-/api/repositories/mirror/replication/test", nil, ok(200))), &check)
	if !check.OK || check.Repository != "maven-releases" {
		t.Errorf("test: %+v", check)
	}

	// The APIs show the settings, never the credentials; an update without
	// replication keeps it.
	cfg := tgt.want(t, "GET", "/-/api/repositories/mirror-bad/config", nil, ok(200))
	if !strings.Contains(cfg, `"replication":{"preemptivePullEnabled":true}`) || !strings.Contains(cfg, `"passwordSet":true`) ||
		strings.Contains(cfg, "wrong") || !strings.Contains(cfg, `"replicationSource":{"url":"`+src.url+`","repository":"maven-releases"}`) {
		t.Errorf("config: %s", cfg)
	}
	tgt.want(t, "PUT", "/-/api/repositories/mirror-jar", `{"remote":"`+remote+`"}`, ok(200))
	nx := tgt.want(t, "GET", "/service/rest/v1/repositories/maven/proxy/mirror-jar", nil, ok(200))
	if !strings.Contains(nx, `"replication":{"assetPathRegex":"\\.jar$","preemptivePullEnabled":true,"verifyChecksums":false}`) {
		t.Errorf("nexus settings: %s", nx)
	}

	// Refused: a format without it, a remote that names no hosted
	// repository, on both APIs.
	for _, body := range []string{
		`{"name":"d","format":"docker","type":"proxy","remote":"https://registry-1.docker.io/","replication":{"preemptivePullEnabled":true}}`,
		`{"name":"m","format":"maven","type":"proxy","remote":"https://repo1.maven.org/maven2/","replication":{"preemptivePullEnabled":true}}`,
		`{"name":"h","format":"maven","type":"hosted","replication":{"preemptivePullEnabled":true}}`,
	} {
		if st, b, _ := tgt.do(t, "root", "POST", "/-/api/repositories", body); st != 400 || !strings.Contains(b, "replication") {
			t.Errorf("%s: %d %s", body, st, b)
		}
	}
	if st, b, _ := tgt.do(t, "root", "POST", "/service/rest/v1/repositories/docker/proxy",
		`{"name":"d","online":true,"storage":{"blobStoreName":"default"},"proxy":{"remoteUrl":"https://registry-1.docker.io/"},"replication":{"preemptivePullEnabled":true}}`,
		"Content-Type", "application/json"); st != 400 || !strings.Contains(b, "not supported for docker") {
		t.Errorf("nexus docker proxy: %d %s", st, b)
	}

	// With the source gone, the target serves what it replicated.
	srcTS.Close()
	for p, body := range map[string]string{"org/ex/lib/1.0/lib-1.0.jar": "jar 1.0", "org/ex/lib/1.0/lib-1.0.pom": pom, "org/ex/lib/2.0/lib-2.0.jar": "jar 2.0"} {
		if got := tgt.want(t, "GET", "/repository/mirror/"+p, nil, ok(200)); got != body {
			t.Errorf("%s: %q", p, got)
		}
	}
}

// Blob replication between nodes: three nodes on one database, each with a
// data directory of its own, as three VMs with a block volume each.

// replicaNode is one node of threeReplicas: its app, public URL and the
// httptest server of its internal API (close it to take the node down).
type replicaNode struct {
	app      *App
	cfg      *config.Config
	url      string
	s3url    string // the S3 API's, when the config has one
	internal *httptest.Server
	down     atomic.Bool  // the internal API answers 503 to everything
	hang     atomic.Bool  // the internal API drops every connection unanswered
	gets     atomic.Int64 // blob reads (GET) on the internal API
}

// replicationConfig is a config with a raw hosted repository and an admin
// root (password pw) on a database of its own, with the secret key set.
func replicationConfig(t *testing.T) *config.Config {
	t.Helper()
	return replicationConfigWith(t, "")
}

// replicationConfigWith is replicationConfig with the extra repositories.
func replicationConfigWith(t *testing.T, extra string) *config.Config {
	t.Helper()
	t.Setenv(secretKeyEnv, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	cfg := testConfig(t, "  - { name: raw-hosted, format: raw, type: hosted }\n"+extra)
	h, _ := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.MinCost)
	cfg.Users = append(cfg.Users, config.User{Name: "root", PasswordHash: string(h), Roles: []string{"admin"}})
	return cfg
}

// startReplica starts a node of base's database in replication mode on
// dataDir, its public and internal handlers on httptest servers. The
// internal URL is its advertiseURL.
func startReplica(t *testing.T, base *config.Config, dataDir string) (*replicaNode, error) {
	t.Helper()
	var h http.Handler = http.NotFoundHandler()
	n := &replicaNode{}
	its := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
			n.gets.Add(1)
		}
		if n.hang.Load() {
			if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				conn.Close()
			}
			return
		}
		if n.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	}))
	cfg := *base
	cfg.DataDir = dataDir
	cfg.Cluster = config.Cluster{Replication: true, Listen: "127.0.0.1:0", AdvertiseURL: "http://" + its.Listener.Addr().String(),
		RepairEvery: config.Duration(24 * time.Hour), RepairRateMiB: 100}
	a, err := New(&cfg, quiet(), AsServer())
	if err != nil {
		its.Close()
		return nil, err
	}
	h = a.Internal
	its.Start()
	ts := httptest.NewServer(a.Handler)
	var s3ts *httptest.Server
	if a.S3 != nil {
		s3ts = httptest.NewServer(a.S3)
		n.s3url = s3ts.URL
	}
	t.Cleanup(func() {
		ts.Close()
		if s3ts != nil {
			s3ts.Close()
		}
		its.Close()
		a.Close()
	})
	n.app, n.cfg, n.url, n.internal = a, &cfg, ts.URL, its
	return n, nil
}

// threeReplicas starts three nodes on one database, each on a data directory
// of its own, and makes their replicas active (Task 8 does that by itself).
func threeReplicas(t *testing.T) []*replicaNode {
	t.Helper()
	return threeReplicasOf(t, replicationConfig(t))
}

// threeReplicasOf is threeReplicas on base's database and repositories.
func threeReplicasOf(t *testing.T, base *config.Config) []*replicaNode {
	t.Helper()
	var nodes []*replicaNode
	for range 3 {
		n, err := startReplica(t, base, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		nodes = append(nodes, n)
	}
	ctx := context.Background()
	for _, n := range nodes {
		if err := n.app.DB.SetReplicaState(ctx, n.app.repl.self, meta.ReplicaActive); err != nil {
			t.Fatal(err)
		}
	}
	refreshReplicas(t, nodes...)
	return nodes
}

// refreshReplicas has the nodes re-read the replica list now.
func refreshReplicas(t *testing.T, nodes ...*replicaNode) {
	t.Helper()
	for _, n := range nodes {
		if err := n.app.repl.refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// stopReplica takes n down as far as the others can tell: its internal API
// is gone and its node row with it.
func stopReplica(n *replicaNode) {
	n.internal.Close()
	n.app.member.Leave(context.Background())
}

func rawPut(t *testing.T, base, path, body string) int {
	t.Helper()
	req, _ := http.NewRequest("PUT", base+"/repository/raw-hosted/"+path, strings.NewReader(body))
	req.SetBasicAuth("root", "pw")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func rawGet(t *testing.T, base, path string) (int, string) {
	t.Helper()
	resp, err := http.Get(base + "/repository/raw-hosted/" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func getStatus(t *testing.T, u string) int {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// hasLocalCopy reports whether n's own disk holds blob sha of the default store.
func hasLocalCopy(t *testing.T, n *replicaNode, sha string) bool {
	t.Helper()
	_, err := n.app.Store.StoreByName(repo.DefaultStore).LocalOnly().Stat(sha)
	if err != nil && !errors.Is(err, blob.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

// An upload to one node is on every node's disk and downloads from another.
func TestReplicationUploadEverywhere(t *testing.T) {
	nodes := threeReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	for _, n := range nodes {
		if !n.app.Store.StoreByName(repo.DefaultStore).Replicated() {
			t.Fatal("the default store is not replicated")
		}
	}
	const body = "replicated content"
	if st := rawPut(t, a.url, "x/file.txt", body); st != http.StatusCreated {
		t.Fatalf("upload: %d", st)
	}
	sha := sha256Hex([]byte(body))
	for _, n := range []*replicaNode{a, b, c} {
		if !hasLocalCopy(t, n, sha) {
			t.Fatalf("node %s has no copy of the blob", n.app.repl.self)
		}
	}
	if st, got := rawGet(t, b.url, "x/file.txt"); st != http.StatusOK || got != body {
		t.Fatalf("download from B: %d %q", st, got)
	}
}

// With one node down uploads and downloads go on, and the copy it misses
// is queued for it.
func TestReplicationOneDown(t *testing.T) {
	nodes := threeReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	c.internal.Close()
	const body = "written while C is down"
	if st := rawPut(t, a.url, "down/file.txt", body); st != http.StatusCreated {
		t.Fatalf("upload: %d", st)
	}
	if st, got := rawGet(t, b.url, "down/file.txt"); st != http.StatusOK || got != body {
		t.Fatalf("download from B: %d %q", st, got)
	}
	backlog, err := a.app.DB.BacklogLen(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int64{c.app.repl.self: 1}; fmt.Sprint(backlog) != fmt.Sprint(want) {
		t.Fatalf("backlog %v, want %v", backlog, want)
	}
}

// With two of three nodes down the last one refuses uploads (no quorum)
// and is not writable, but serves downloads and stays ready.
func TestReplicationTwoDown(t *testing.T) {
	nodes := threeReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	const before = "written before"
	if st := rawPut(t, a.url, "before.txt", before); st != http.StatusCreated {
		t.Fatalf("upload: %d", st)
	}
	if st := getStatus(t, a.url+"/service/rest/v1/status/writable"); st != http.StatusOK {
		t.Fatalf("writable with three nodes: %d", st)
	}
	stopReplica(b)
	stopReplica(c)
	refreshReplicas(t, a)
	if st := rawPut(t, a.url, "after.txt", "written after"); st != http.StatusServiceUnavailable {
		t.Fatalf("upload without quorum: %d, want 503", st)
	}
	if st, got := rawGet(t, a.url, "before.txt"); st != http.StatusOK || got != before {
		t.Fatalf("download: %d %q", st, got)
	}
	if st := getStatus(t, a.url+"/service/rest/v1/status/writable"); st != http.StatusServiceUnavailable {
		t.Fatalf("writable without quorum: %d, want 503", st)
	}
	if st := getStatus(t, a.url+"/-/api/status/ready"); st != http.StatusOK {
		t.Fatalf("ready without quorum: %d, want 200", st)
	}
}

// A node whose data directory holds the replica id of another live node
// (two nodes on one disk) does not start.
func TestReplicationDuplicateReplicaID(t *testing.T) {
	nodes := threeReplicas(t)
	a, b := nodes[0], nodes[1]
	if err := os.WriteFile(filepath.Join(b.cfg.DataDir, "replica-id"), []byte(a.app.repl.self), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := startReplica(t, b.cfg, b.cfg.DataDir)
	if !errors.Is(err, meta.ErrReplicaInUse) {
		t.Fatalf("start on another node's replica: %v, want %v", err, meta.ErrReplicaInUse)
	}
}

// Replication needs the secret key: the nodes sign their requests with it.
func TestReplicationRequiresSecretKey(t *testing.T) {
	base := replicationConfig(t)
	t.Setenv(secretKeyEnv, "")
	_, err := startReplica(t, base, base.DataDir)
	if err == nil || !strings.Contains(err.Error(), "secret key") {
		t.Fatalf("start without a secret key: %v", err)
	}
}

// With replication off nothing changes: plain stores, no internal API, and
// readiness as before.
func TestReplicationOffUnchanged(t *testing.T) {
	a, err := New(testConfig(t, ""), quiet())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ts := httptest.NewServer(a.Handler)
	defer ts.Close()
	if a.Internal != nil || a.repl != nil || a.Store.Sessions != nil {
		t.Fatal("an internal API or upload session registry without replication")
	}
	for _, name := range a.Store.StoreNames() {
		if a.Store.StoreByName(name).Replicated() {
			t.Fatalf("store %q is replicated", name)
		}
	}
	for _, p := range []string{"/service/rest/v1/status/writable", "/-/api/status/ready"} {
		if st := getStatus(t, ts.URL+p); st != http.StatusOK {
			t.Fatalf("%s: %d", p, st)
		}
	}
}

// Serve runs the internal port beside the public one, and on shutdown gives
// the replica up before the node leaves, so a restart takes it at once.
func TestReplicationServeReleasesReplica(t *testing.T) {
	cfg := replicationConfig(t)
	cfg.Listen = "127.0.0.1:0"
	cfg.Cluster = config.Cluster{Replication: true, Listen: "127.0.0.1:0", AdvertiseURL: "http://127.0.0.1:1",
		RepairEvery: config.Duration(24 * time.Hour), RepairRateMiB: 100}
	a, err := New(cfg, quiet(), AsServer())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	stop := serveBackground(t, a)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	list, err := a.DB.ListReplicas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != a.repl.self || list[0].NodeID != "" || list[0].Alive {
		t.Fatalf("replicas after Serve returned: %+v", list)
	}
	if _, err := a.Store.StoreByName(repo.DefaultStore).Write(strings.NewReader("late")); !errors.Is(err, blob.ErrClosed) {
		t.Fatalf("write to a store after Serve returned: %v, want %v", err, blob.ErrClosed)
	}
}

// A node whose replica another live node took over stops counting itself
// and is not writable while that node lives; once it is gone, the node
// takes its replica back.
func TestReplicationTakeoverStopsSelf(t *testing.T) {
	nodes := threeReplicas(t)
	a := nodes[0]
	ctx := context.Background()
	db, err := sql.Open("pgx", a.cfg.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const intruder = "intruder-0000"
	// The intruder is a live node: a copy of a's row.
	exec(`INSERT INTO nodes(id, hostname, version, schema, started_at, heartbeat_at)
SELECT $1, hostname, version, schema, started_at, heartbeat_at FROM nodes WHERE id = $2`, intruder, a.app.repl.node)
	t.Cleanup(func() { db.ExecContext(context.Background(), `DELETE FROM nodes WHERE id = $1`, intruder) })
	writable := a.url + "/service/rest/v1/status/writable"
	if !a.app.repl.SelfActive() || !a.app.repl.HasQuorum() || getStatus(t, writable) != http.StatusOK {
		t.Fatal("not active and writable before the takeover")
	}
	exec(`UPDATE replicas SET node_id = $1 WHERE id = $2`, intruder, a.app.repl.self)
	for range 2 { // the holder lives: no taking it back
		if err := a.app.repl.touch(ctx); !errors.Is(err, meta.ErrReplicaInUse) {
			t.Fatalf("touch after the takeover: %v, want %v", err, meta.ErrReplicaInUse)
		}
	}
	refreshReplicas(t, a)
	if a.app.repl.SelfActive() || a.app.repl.HasQuorum() {
		t.Fatal("a node that lost its replica still counts itself or reports a quorum")
	}
	if st := getStatus(t, writable); st != http.StatusServiceUnavailable {
		t.Fatalf("writable after the takeover: %d, want 503", st)
	}
	exec(`DELETE FROM nodes WHERE id = $1`, intruder) // the holder is gone
	if err := a.app.repl.touch(ctx); err != nil {
		t.Fatalf("touch once the holder is gone: %v", err)
	}
	refreshReplicas(t, a)
	if !a.app.repl.SelfActive() || !a.app.repl.HasQuorum() || getStatus(t, writable) != http.StatusOK {
		t.Fatal("not active and writable once the replica is back")
	}
	if st := replicaState(t, a); st != meta.ReplicaActive {
		t.Fatalf("the replica is %s after it was taken back, want active", st)
	}
}

// replicatedOrphan writes a blob no asset references to the default store
// through n (so every replica has it) and ages each copy past an hour.
func replicatedOrphan(t *testing.T, n *replicaNode, nodes []*replicaNode, body string) string {
	t.Helper()
	sums, err := n.app.Store.StoreByName(repo.DefaultStore).Write(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range nodes {
		// The write returns at the quorum: wait for the last copy.
		for deadline := time.Now().Add(10 * time.Second); !hasLocalCopy(t, m, sums.SHA256); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("node %s never got the blob", m.app.repl.self)
			}
		}
		ageBlob(t, m.cfg.DataDir, sums.SHA256)
	}
	return sums.SHA256
}

// Compaction on one node removes an old blob no asset references from
// every replica.
func TestReplicationGCRemovesEverywhere(t *testing.T) {
	nodes := threeReplicas(t)
	a := nodes[0]
	sha := replicatedOrphan(t, a, nodes, "orphan on every node")
	n, freed, err := a.app.GCStore(context.Background(), repo.DefaultStore, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || freed != int64(len("orphan on every node")) {
		t.Fatalf("GC removed %d blobs, %d bytes; want 1, %d", n, freed, len("orphan on every node"))
	}
	for _, m := range nodes {
		if hasLocalCopy(t, m, sha) {
			t.Fatalf("node %s still has the blob", m.app.repl.self)
		}
	}
}

// A copy refreshed since the cutoff (a dedup upload to that node) stays
// on that node; the old copies go.
func TestReplicationGCKeepsRefreshedCopy(t *testing.T) {
	nodes := threeReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	sha := replicatedOrphan(t, a, nodes, "refreshed on B")
	now := time.Now()
	if err := os.Chtimes(blobFilePath(b.cfg.DataDir, sha), now, now); err != nil {
		t.Fatal(err)
	}
	if n, _, err := a.app.GCStore(context.Background(), repo.DefaultStore, time.Hour); err != nil || n != 1 {
		t.Fatalf("GC: %d, %v; want 1 removed", n, err)
	}
	if hasLocalCopy(t, a, sha) || hasLocalCopy(t, c, sha) {
		t.Fatal("an old copy survived GC")
	}
	if !hasLocalCopy(t, b, sha) {
		t.Fatal("GC removed B's refreshed copy")
	}
}

// In recovery mode compaction deletes nothing on any replica.
func TestReplicationGCRecoveryMode(t *testing.T) {
	nodes := threeReplicas(t)
	a := nodes[0]
	ctx := context.Background()
	sha := replicatedOrphan(t, a, nodes, "kept in recovery mode")
	if err := a.app.DB.SetRecoveryMode(ctx, meta.RecoveryMode{Enabled: true, Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.app.GCStore(ctx, repo.DefaultStore, time.Hour); !errors.Is(err, errRecoveryGC) {
		t.Fatalf("GC in recovery mode: %v, want %v", err, errRecoveryGC)
	}
	for _, m := range nodes {
		if !hasLocalCopy(t, m, sha) {
			t.Fatalf("node %s lost the blob in recovery mode", m.app.repl.self)
		}
	}
}
