package blob_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"commandcenter/internal/blob"
	"commandcenter/internal/blob/s3test"
)

// The GET Object example of "Signature Calculations for the Authorization
// Header: Transferring Payload in a Single Chunk" (AWS S3 API reference).
func TestSignV4KnownAnswer(t *testing.T) {
	r, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	r.Header.Set("Range", "bytes=0-9")
	at := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	blob.SignV4(r, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "", "us-east-1",
		"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", at)
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := r.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization =\n%s\nwant\n%s", got, want)
	}
	if r.Header.Get("x-amz-date") != "20130524T000000Z" {
		t.Fatalf("x-amz-date = %q", r.Header.Get("x-amz-date"))
	}
}

func openS3(t *testing.T, srv *s3test.Server, mutate func(*blob.S3Config)) *blob.Store {
	t.Helper()
	cfg := srv.Config()
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := blob.OpenS3(t.TempDir(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func count(log []string, substr string) int {
	n := 0
	for _, l := range log {
		if strings.Contains(l, substr) {
			n++
		}
	}
	return n
}

// An object over the part size goes up in parts, with the SSE header on the
// multipart initiation, and reads back whole; one under it is one PUT.
func TestS3Multipart(t *testing.T) {
	old := *blob.S3PartSize
	*blob.S3PartSize = 5
	t.Cleanup(func() { *blob.S3PartSize = old })
	srv := s3test.New(t)
	s := openS3(t, srv, func(c *blob.S3Config) { c.Prefix = "/cc/blobs/"; c.SSE = "AES256" })
	sums, err := s.Write(strings.NewReader("twelve bytes"))
	if err != nil {
		t.Fatal(err)
	}
	key := "cc/blobs/" + sums.SHA256
	if got, ok := srv.Object(key); !ok || string(got) != "twelve bytes" {
		t.Fatalf("stored %q, %v", got, ok)
	}
	if srv.SSE(key) != "AES256" {
		t.Fatalf("sse = %q", srv.SSE(key))
	}
	log := srv.Log()
	if count(log, "partNumber=") != 3 || count(log, "?uploads=") != 1 || count(log, "POST /test/"+key+"?uploadId=") != 1 {
		t.Fatalf("multipart requests:\n%s", strings.Join(log, "\n"))
	}
	if _, err := s.Write(strings.NewReader("tiny")); err != nil {
		t.Fatal(err)
	}
	if log := srv.Log()[len(log):]; len(log) != 1 || !strings.HasPrefix(log[0], "PUT /test/cc/blobs/") {
		t.Fatalf("small write: %v", log)
	}
	f, err := s.Open(sums.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if b, _ := io.ReadAll(f); string(b) != "twelve bytes" {
		t.Fatalf("read back %q", b)
	}
}

// A failed part aborts the upload and stores nothing.
func TestS3MultipartAborts(t *testing.T) {
	old := *blob.S3PartSize
	*blob.S3PartSize = 5
	t.Cleanup(func() { *blob.S3PartSize = old })
	srv := s3test.New(t)
	s := openS3(t, srv, nil)
	if _, err := s.Write(io.MultiReader(strings.NewReader("twelve bytes"), failingReader{})); err == nil {
		t.Fatal("expected error")
	}
	if len(srv.Keys()) != 0 || count(srv.Log(), "?uploads=") != 0 {
		t.Fatalf("a failed read uploaded: %v %v", srv.Keys(), srv.Log())
	}
	srv.Full = true
	if _, err := s.Write(strings.NewReader("twelve bytes")); !errors.Is(err, blob.ErrDiskFull) {
		t.Fatalf("err = %v, want ErrDiskFull", err)
	}
	if _, err := s.Write(strings.NewReader("tiny")); !errors.Is(err, blob.ErrDiskFull) {
		t.Fatalf("err = %v, want ErrDiskFull", err)
	}
}

// Seek, ReadAt and http.ServeContent's Range handling become Range GETs.
func TestS3RangeReads(t *testing.T) {
	srv := s3test.New(t)
	s := openS3(t, srv, nil)
	sums, err := s.Write(strings.NewReader("hello world"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := s.Open(sums.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if n, err := f.Seek(0, io.SeekEnd); n != 11 || err != nil {
		t.Fatalf("Seek end = %d, %v", n, err)
	}
	if n, err := f.Seek(6, io.SeekStart); n != 6 || err != nil {
		t.Fatalf("Seek = %d, %v", n, err)
	}
	if b, err := io.ReadAll(f); string(b) != "world" || err != nil {
		t.Fatalf("read from 6 = %q, %v", b, err)
	}
	p := make([]byte, 3)
	if n, err := f.ReadAt(p, 2); n != 3 || err != nil || string(p) != "llo" {
		t.Fatalf("ReadAt = %q, %d, %v", p, n, err)
	}
	p = make([]byte, 8)
	if n, err := f.ReadAt(p, 8); n != 3 || err != io.EOF || string(p[:n]) != "rld" {
		t.Fatalf("ReadAt past end = %q, %d, %v", p[:n], n, err)
	}
	if _, err := f.ReadAt(p, 11); err != io.EOF {
		t.Fatalf("ReadAt at end: %v", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(f); string(b) != "hello world" {
		t.Fatalf("read from 0 = %q", b)
	}
	if got := count(srv.Log(), "Range: bytes="); got < 3 {
		t.Fatalf("Range GETs = %d:\n%s", got, strings.Join(srv.Log(), "\n"))
	}

	// What repo.ServeAsset does: Open once, ServeContent with a Range.
	f2, err := s.Open(sums.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Range", "bytes=6-")
	http.ServeContent(rec, req, "", time.Time{}, f2)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "world" || rec.Header().Get("Content-Range") != "bytes 6-10/11" {
		t.Fatalf("ServeContent: %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Range"))
	}
}

// Walk pages through the listing, only under the prefix, and skips keys
// that are not blobs.
func TestS3WalkPaginates(t *testing.T) {
	srv := s3test.New(t)
	srv.MaxKeys = 2
	s := openS3(t, srv, func(c *blob.S3Config) { c.Prefix = "p" })
	var want []string
	for _, c := range []string{"a", "b", "c", "d", "e"} {
		sums, err := s.Write(strings.NewReader(c))
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, sums.SHA256)
	}
	old := time.Now().Add(-3 * time.Hour)
	srv.Put("p/notes.txt", []byte("x"), old)
	srv.Put("p/sub/"+helloSHA256, []byte("x"), old)
	srv.Put(helloSHA256, []byte("x"), old)
	srv.Put("q/"+helloSHA256, []byte("x"), old)
	var got []string
	err := s.Walk(func(sha string, mod time.Time) error {
		if time.Since(mod) > time.Minute {
			t.Errorf("%s: mod %v", sha, mod)
		}
		got = append(got, sha)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || count(srv.Log(), "continuation-token=") != 3 {
		t.Fatalf("walked %v over\n%s", got, strings.Join(srv.Log(), "\n"))
	}
	for _, w := range want {
		if count(got, w) != 1 {
			t.Fatalf("%s walked %d times", w, count(got, w))
		}
	}
	stop := errors.New("stop")
	if err := s.Walk(func(string, time.Time) error { return stop }); err != stop {
		t.Fatalf("Walk did not stop: %v", err)
	}
}

// Writing a blob again refreshes its LastModified, which GC's age guard
// relies on, as the directory store's touch does.
func TestS3WriteRefreshesModTime(t *testing.T) {
	srv := s3test.New(t)
	s := openS3(t, srv, nil)
	srv.Put(helloSHA256, []byte("hello"), time.Now().Add(-2*time.Hour))
	if _, err := s.Write(strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	info, err := s.Stat(helloSHA256)
	if err != nil || time.Since(info.ModTime) > time.Minute || info.Size != 5 {
		t.Fatalf("Stat = %+v, %v", info, err)
	}
}

// Credentials come from the store or, when it has none, the AWS_* variables
// (a session token is sent and signed).
func TestS3Credentials(t *testing.T) {
	srv := s3test.New(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	cfg := srv.Config()
	cfg.AccessKey, cfg.SecretKey = "", ""
	if _, err := blob.OpenS3(t.TempDir(), cfg); err == nil || !strings.Contains(err.Error(), "no S3 credentials") {
		t.Fatalf("err = %v", err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", srv.AccessKey)
	t.Setenv("AWS_SECRET_ACCESS_KEY", srv.SecretKey)
	t.Setenv("AWS_SESSION_TOKEN", "tok")
	s, err := blob.OpenS3(t.TempDir(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wrong")
	s, err = blob.OpenS3(t.TempDir(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Check(); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("wrong secret: err = %v", err)
	}
	if _, err := s.Open(helloSHA256); err == nil || errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("wrong secret: Open err = %v", err)
	}
}

func TestS3CheckAndErrors(t *testing.T) {
	srv := s3test.New(t)
	if err := openS3(t, srv, nil).Check(); err != nil {
		t.Fatal(err)
	}
	s := openS3(t, srv, func(c *blob.S3Config) { c.Bucket = "other" })
	if err := s.Check(); err == nil || !strings.Contains(err.Error(), `bucket "other" not found`) {
		t.Fatalf("missing bucket: %v", err)
	}
	if _, err := s.Stat(helloSHA256); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("Stat in a missing bucket: %v", err)
	}
	srv.Close()
	if err := openS3(t, srv, nil).Check(); err == nil {
		t.Fatal("Check passed with the server gone")
	}
}

func TestS3URLs(t *testing.T) {
	srv := s3test.New(t)
	for _, c := range []struct {
		cfg  blob.S3Config
		want string
	}{
		{blob.S3Config{Bucket: "bkt", AccessKey: "a", SecretKey: "s"}, "https://bkt.s3.us-east-1.amazonaws.com"},
		{blob.S3Config{Bucket: "bkt", Region: "eu-west-1", AccessKey: "a", SecretKey: "s"}, "https://bkt.s3.eu-west-1.amazonaws.com"},
		{blob.S3Config{Bucket: "bkt", Endpoint: "http://minio:9000/", PathStyle: true, AccessKey: "a", SecretKey: "s"}, "http://minio:9000/bkt"},
		{blob.S3Config{Bucket: "bkt", Endpoint: "https://rgw.example/s3", AccessKey: "a", SecretKey: "s"}, "https://bkt.rgw.example/s3"},
		{srv.Config(), srv.URL + "/test"},
	} {
		s, err := blob.OpenS3(t.TempDir(), c.cfg)
		if err != nil {
			t.Fatalf("%+v: %v", c.cfg, err)
		}
		if got := blob.S3BaseURL(s); got != c.want {
			t.Errorf("%+v: base %q, want %q", c.cfg, got, c.want)
		}
	}
}

func TestS3ConfigValidate(t *testing.T) {
	ok := blob.S3Config{Bucket: "my-bucket", Prefix: "/a/b/", Endpoint: "http://minio:9000", SSE: "aws:kms", AccessKey: "a", SecretKey: "s"}
	if err := ok.Validate(); err != nil || ok.Prefix != "a/b" {
		t.Fatalf("valid config: %v, prefix %q", err, ok.Prefix)
	}
	for _, c := range []struct {
		mutate func(*blob.S3Config)
		want   string
	}{
		{func(c *blob.S3Config) { c.Bucket = "" }, "bucket"},
		{func(c *blob.S3Config) { c.Bucket = "Upper" }, "bucket"},
		{func(c *blob.S3Config) { c.Prefix = "a b" }, "prefix"},
		{func(c *blob.S3Config) { c.Endpoint = "minio:9000" }, "endpoint"},
		{func(c *blob.S3Config) { c.Endpoint = "ftp://x" }, "endpoint"},
		{func(c *blob.S3Config) { c.Endpoint = "http://u:p@x" }, "endpoint"},
		{func(c *blob.S3Config) { c.SSE = "yes" }, "sse"},
		{func(c *blob.S3Config) { c.SecretKey = "" }, "accessKey and secretKey"},
		// The region is part of AWS host names: these would name another host or none.
		{func(c *blob.S3Config) { c.Region = "evil.example/" }, "region"},
		{func(c *blob.S3Config) { c.Region = "evil.example#" }, "region"},
		{func(c *blob.S3Config) { c.Region = "x@evil.example:443?" }, "region"},
		{func(c *blob.S3Config) { c.Region = "%zz" }, "region"},
		{func(c *blob.S3Config) { c.Region = "us-east-1\n" }, "region"},
	} {
		cfg := ok
		c.mutate(&cfg)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: err = %v, want %q", cfg, err, c.want)
		}
	}
	// Other S3 servers name their regions freely.
	for _, region := range []string{"", "eu-west-1", "us-gov-west-1", "garage", "RegionOne", "dc_1.rack-2"} {
		cfg := ok
		cfg.Region = region
		if err := cfg.Validate(); err != nil {
			t.Errorf("region %q: %v", region, err)
		}
	}
}

// A zero-byte blob is a PUT with Content-Length: 0, not a chunked body.
func TestS3EmptyBlob(t *testing.T) {
	srv := s3test.New(t)
	s := openS3(t, srv, nil)
	sums, err := s.Write(bytes.NewReader(nil))
	if err != nil {
		t.Fatal(err)
	}
	f, err := s.Open(sums.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if b, err := io.ReadAll(f); len(b) != 0 || err != nil {
		t.Fatalf("read %q, %v", b, err)
	}
}

// Review S3-1: the client never follows a redirect. An endpoint answering
// 302 (a wrong-region 301, or a hostile gateway) is reported as that status
// with S3's own body, not followed to the other host, whose reply would
// otherwise be relayed as the error text or served as the blob.
func TestS3RedirectNotFollowed(t *testing.T) {
	var internalHits atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		w.Header().Set("Content-Length", "9")
		io.WriteString(w, "IMDS-DATA")
	}))
	defer internal.Close()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/latest/meta-data/", http.StatusFound)
	}))
	defer endpoint.Close()
	s, err := blob.OpenS3(t.TempDir(), blob.S3Config{Bucket: "test", Endpoint: endpoint.URL, PathStyle: true, AccessKey: "a", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Check(); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("Check = %v, want the 302 reported", err)
	}
	if _, err := s.Open(helloSHA256); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("Open = %v, want the 302 reported", err)
	}
	if n := internalHits.Load(); n != 0 {
		t.Fatalf("the redirect was followed: %d hits on the other host", n)
	}
}

// Review S3-2: a 200 or a HEAD without Content-Length (chunked, or gzipped
// by a gateway) is an error, never an empty blob; and the client does not
// invite compression.
func TestS3UnsizedObjectRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") != "" {
			t.Errorf("%s asked for Accept-Encoding %q", r.Method, r.Header.Get("Accept-Encoding"))
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush() // no Content-Length
		io.WriteString(w, "hello world")
	}))
	defer srv.Close()
	s, err := blob.OpenS3(t.TempDir(), blob.S3Config{Bucket: "test", Endpoint: srv.URL, PathStyle: true, AccessKey: "a", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if f, err := s.Open(helloSHA256); err == nil || !strings.Contains(err.Error(), "Content-Length") {
		if err == nil {
			b, _ := io.ReadAll(f)
			f.Close()
			t.Fatalf("Open read %q with no error", b)
		}
		t.Fatalf("Open = %v, want the missing Content-Length reported", err)
	}
	if info, err := s.Stat(helloSHA256); err == nil || !strings.Contains(err.Error(), "Content-Length") {
		t.Fatalf("Stat = %+v, %v, want the missing Content-Length reported", info, err)
	}
}

// Review S3-3: Location names one bucket and prefix the same way however
// its endpoint is spelled, so the isolation check cannot be fooled.
func TestS3ConfigLocation(t *testing.T) {
	base := blob.S3Config{Bucket: "bkt", Prefix: "cc", AccessKey: "a", SecretKey: "s"}
	same := []func(c *blob.S3Config){
		func(c *blob.S3Config) { c.Endpoint = "https://s3.us-east-1.amazonaws.com" },
		func(c *blob.S3Config) { c.Endpoint = "HTTPS://S3.US-EAST-1.AMAZONAWS.COM/"; c.Region = "us-east-1" },
		func(c *blob.S3Config) { c.Endpoint = "https://s3.us-east-1.amazonaws.com:443"; c.PathStyle = true },
		func(c *blob.S3Config) { c.Prefix = "/cc/" },
	}
	for i, mutate := range same {
		c := base
		mutate(&c)
		if c.Location() != base.Location() {
			t.Errorf("%d: %q != %q", i, c.Location(), base.Location())
		}
	}
	for i, mutate := range []func(c *blob.S3Config){
		func(c *blob.S3Config) { c.Endpoint = "http://minio:9000" },
		func(c *blob.S3Config) { c.Prefix = "cc/2" },
		func(c *blob.S3Config) { c.Bucket = "bkt2" },
		func(c *blob.S3Config) { c.Region = "eu-west-1" },
	} {
		c := base
		mutate(&c)
		if c.Location() == base.Location() {
			t.Errorf("%d: %q equals the base location", i, c.Location())
		}
	}
	if l := (blob.S3Config{Bucket: "b", Endpoint: "http://minio:80/"}).Location(); l != "http://minio/b/" {
		t.Fatalf("Location = %q", l)
	}
}

// core-26: new keys, in place: the store, a group that holds it and its
// failover buckets use them at once; the bucket and prefix cannot change.
func TestS3SetConnection(t *testing.T) {
	srv, replica := s3test.New(t), s3test.New(t)
	root := t.TempDir()
	cfg := srv.Config()
	cfg.Prefix = "cc"
	s, err := blob.OpenS3(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	g, err := blob.OpenGroup(t.TempDir(), blob.GroupConfig{Members: []blob.GroupMember{{Name: "s3"}}, FillPolicy: blob.FillRoundRobin},
		func(string) *blob.Store { return s })
	if err != nil {
		t.Fatal(err)
	}
	sums, err := g.Write(strings.NewReader("before"))
	if err != nil {
		t.Fatal(err)
	}
	srv.SetKeys("ROTATED", "rotated-secret")
	replica.SetKeys("ROTATED", "rotated-secret")
	if err := s.Check(); err == nil {
		t.Fatal("old keys: the bucket answers")
	}
	next := cfg
	next.AccessKey, next.SecretKey = "ROTATED", "wrong"
	if err := blob.CheckS3(next); err == nil {
		t.Fatal("a wrong secret passes the check")
	}
	next.SecretKey = "rotated-secret"
	if err := blob.CheckS3(next); err != nil {
		t.Fatal(err)
	}
	if cfg.SameConnection(next) || !next.SameConnection(next) {
		t.Fatal("SameConnection")
	}
	next.Failover = []blob.S3Failover{{Bucket: replica.Bucket, Endpoint: replica.URL}}
	next.MaxConnections = 9
	if err := s.SetS3(next); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.S3(); !ok || got.AccessKey != "ROTATED" || !got.SameConnection(next) {
		t.Fatalf("S3() = %+v, %v", got, ok)
	}
	for _, p := range s.Health() {
		if !p.OK {
			t.Fatalf("health: %+v", p)
		}
	}
	if perHost, idle := blob.S3MaxConns(s); perHost != 9 || idle != 9 {
		t.Fatalf("pool: %d %d", perHost, idle)
	}
	if _, err := g.Write(strings.NewReader("after")); err != nil {
		t.Fatalf("the group's member: %v", err)
	}
	f, err := g.Open(sums.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "before" {
		t.Fatalf("read back %q", b)
	}
	for name, mutate := range map[string]func(*blob.S3Config){
		"bucket": func(c *blob.S3Config) { c.Bucket = "other-bucket" },
		"prefix": func(c *blob.S3Config) { c.Prefix = "other" },
	} {
		c := next
		mutate(&c)
		if err := s.SetS3(c); err == nil {
			t.Errorf("%s changed", name)
		}
	}
	bad := next
	bad.MaxConnections = -1
	if err := s.SetS3(bad); err == nil {
		t.Error("a negative bound")
	}
	d, err := blob.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := d.S3(); ok {
		t.Error("a directory store has no S3 settings")
	}
	if err := d.SetS3(next); err == nil {
		t.Error("SetS3 on a directory store")
	}
	empty, us := blob.S3Config{Region: ""}, blob.S3Config{Region: "us-east-1"}
	if !empty.SameConnection(us) {
		t.Error("an empty region is us-east-1")
	}
}
