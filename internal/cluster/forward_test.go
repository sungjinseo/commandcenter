package cluster

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSessionOf(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	for _, c := range []struct {
		method, target string
		docker, s3     bool
	}{
		{"PATCH", "/v2/docker-h/img/blobs/uploads/" + id, true, false},
		{"PUT", "/v2/docker-h/a/b/blobs/uploads/" + id + "?digest=sha256:00", true, false},
		{"POST", "/v2/docker-h/img/blobs/uploads/", false, false},
		{"PATCH", "/v2/docker-h/img/blobs/uploads/not-hex", false, false},
		{"GET", "/repository/raw/blobs/uploads/" + id, false, false},
		{"PUT", "/bucket/key?partNumber=1&uploadId=" + id, false, true},
		{"POST", "/bucket/key?uploads", false, false},
		{"DELETE", "/bucket/key?uploadId=nothex", false, false},
	} {
		r := httptest.NewRequest(c.method, c.target, nil)
		if kind, got, ok := DockerSessionOf(r); ok != c.docker || ok && (kind != KindDocker || got != id) {
			t.Errorf("DockerSessionOf(%s %s) = %q %q %v", c.method, c.target, kind, got, ok)
		}
		if kind, got, ok := S3SessionOf(r); ok != c.s3 || ok && (kind != KindS3 || got != id) {
			t.Errorf("S3SessionOf(%s %s) = %q %q %v", c.method, c.target, kind, got, ok)
		}
	}
}

// forwardPair is a sending node A and an owner B: B's internal API serves
// /internal/v1/forward/ into B's handler (behind its own Forwarder), and
// A's handler is a Forwarder that finds every session on owner.
type forwardPair struct {
	a        http.Handler // A's public side
	bInt     *httptest.Server
	aLocal   atomic.Int64 // requests A's own handler answered
	bLocal   atomic.Int64 // requests B's own handler answered
	bSeen    atomic.Value // the last request B's handler saw (*http.Request)
	ownerErr error
}

func newForwardPair(t *testing.T, owner string) *forwardPair {
	t.Helper()
	sig, err := NewSigner(testSecret)
	if err != nil {
		t.Fatal(err)
	}
	f := &forwardPair{}
	var bURL string
	lookup := func(ctx context.Context, kind, id string) (Peer, bool, error) {
		if f.ownerErr != nil {
			return Peer{}, false, f.ownerErr
		}
		return Peer{ID: owner, URL: bURL}, owner != "", nil
	}
	bHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.bLocal.Add(1)
		f.bSeen.Store(r)
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Location", "/v2/x/y/blobs/uploads/next")
		w.Header().Set("X-Echo-Host", r.Host)
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, "b got "+string(body))
	})
	// B finds the session elsewhere too (on "c"): a forwarded request must
	// still be answered by B itself.
	bPublic := Forwarder("public", "b", DockerSessionOf, func(context.Context, string, string) (Peer, bool, error) {
		return Peer{ID: "c", URL: "http://127.0.0.1:1"}, true, nil
	}, sig, http.DefaultClient, bHandler)
	f.bInt = httptest.NewServer(NewServer("b", sig, fakeStores{}, ForwardTarget(map[string]http.Handler{"public": bPublic})))
	t.Cleanup(f.bInt.Close)
	bURL = f.bInt.URL
	aHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.aLocal.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})
	f.a = Forwarder("public", "a", DockerSessionOf, lookup, sig, http.DefaultClient, aHandler)
	return f
}

const testSession = "/v2/docker-h/img/blobs/uploads/0123456789abcdef0123456789abcdef"

// A request of B's session reaching A is answered by B, untouched: method,
// path, query, Host, headers and body; B's response comes back as it is.
func TestForwardToOwner(t *testing.T) {
	f := newForwardPair(t, "b")
	r := httptest.NewRequest("PATCH", testSession+"?x=a%2Fb", strings.NewReader("chunk"))
	r.Host = "registry.example.com"
	r.RemoteAddr = "203.0.113.7:4444"
	r.Header.Set("Authorization", "Basic cm9vdDpwdw==")
	r.Header.Set("Content-Range", "0-4")
	r.Header.Set("X-Forwarded-For", "198.51.100.1")
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	if w.Code != http.StatusAccepted || w.Body.String() != "b got chunk" || w.Header().Get("Location") != "/v2/x/y/blobs/uploads/next" {
		t.Fatalf("forwarded: %d %q %v", w.Code, w.Body, w.Header())
	}
	if f.aLocal.Load() != 0 || f.bLocal.Load() != 1 {
		t.Fatalf("answered by A %d times, B %d", f.aLocal.Load(), f.bLocal.Load())
	}
	got := f.bSeen.Load().(*http.Request)
	switch {
	case got.Method != "PATCH" || got.URL.Path != testSession || got.URL.RawQuery != "x=a%2Fb":
		t.Errorf("B saw %s %s ? %s", got.Method, got.URL.Path, got.URL.RawQuery)
	case got.Host != "registry.example.com" || w.Header().Get("X-Echo-Host") != "registry.example.com":
		t.Errorf("B saw Host %q", got.Host)
	case got.Header.Get("Authorization") != "Basic cm9vdDpwdw==" || got.Header.Get("Content-Range") != "0-4" || got.Header.Get("X-Forwarded-For") != "198.51.100.1":
		t.Errorf("B saw headers %v", got.Header)
	case got.RemoteAddr != "203.0.113.7:4444":
		t.Errorf("B saw the client at %q", got.RemoteAddr)
	case got.Header.Get(HeaderForwarded) != "" || got.Header.Get(HeaderClientAddr) != "" || got.Header.Get(headerSig) != "":
		t.Errorf("B's handler saw the forwarding headers: %v", got.Header)
	}
}

// Not a session request, no owner, or this node's own session: the request
// stays here.
func TestForwardLocal(t *testing.T) {
	for _, c := range []struct{ owner, target string }{
		{"b", "/v2/docker-h/img/blobs/uploads/"}, // a start
		{"", testSession},                        // no owner on record
		{"a", testSession},                       // this node's own
	} {
		f := newForwardPair(t, c.owner)
		w := httptest.NewRecorder()
		f.a.ServeHTTP(w, httptest.NewRequest("PATCH", c.target, nil))
		if f.aLocal.Load() != 1 || f.bLocal.Load() != 0 {
			t.Errorf("owner %q, %s: answered by A %d times, B %d", c.owner, c.target, f.aLocal.Load(), f.bLocal.Load())
		}
	}
}

// A forwarded request is never forwarded again, even where the owner on
// record is another node; and the marker from anywhere but the internal
// port is refused.
func TestForwardNoLoop(t *testing.T) {
	f := newForwardPair(t, "b")
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, httptest.NewRequest("PATCH", testSession, nil))
	if w.Code != http.StatusAccepted || f.bLocal.Load() != 1 {
		t.Fatalf("B (whose Forwarder names C) did not answer: %d %q", w.Code, w.Body)
	}

	r := httptest.NewRequest("PATCH", testSession, nil)
	r.Header.Set(HeaderForwarded, "1")
	w = httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest || f.aLocal.Load() != 0 || f.bLocal.Load() != 1 {
		t.Fatalf("a public request with %s: %d, A %d, B %d", HeaderForwarded, w.Code, f.aLocal.Load(), f.bLocal.Load())
	}
}

// The forward route is the internal API's: unsigned, it answers 401.
func TestForwardRejectsUnsigned(t *testing.T) {
	f := newForwardPair(t, "b")
	req, _ := http.NewRequest("PATCH", f.bInt.URL+"/internal/v1/forward/public"+testSession, strings.NewReader("x"))
	req.Header.Set(HeaderForwarded, "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || f.bLocal.Load() != 0 {
		t.Fatalf("unsigned forward: %d, B answered %d", resp.StatusCode, f.bLocal.Load())
	}
}

// An owner that cannot be reached (or a lookup that fails) answers 503:
// the client retries.
func TestForwardOwnerUnreachable(t *testing.T) {
	f := newForwardPair(t, "b")
	f.bInt.Close()
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, httptest.NewRequest("PATCH", testSession, strings.NewReader("x")))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "UNAVAILABLE") || f.aLocal.Load() != 0 {
		t.Fatalf("owner down: %d %q", w.Code, w.Body)
	}

	f = newForwardPair(t, "b")
	f.ownerErr = io.ErrUnexpectedEOF
	w = httptest.NewRecorder()
	f.a.ServeHTTP(w, httptest.NewRequest("PATCH", testSession, nil))
	if w.Code != http.StatusServiceUnavailable || f.aLocal.Load() != 0 {
		t.Fatalf("lookup failed: %d %q", w.Code, w.Body)
	}
}

// An S3 path keeps its encoding through the forward, an empty segment
// included (no redirect by a mux), and so does a query.
func TestForwardKeepsEncoding(t *testing.T) {
	sig, err := NewSigner(testSecret)
	if err != nil {
		t.Fatal(err)
	}
	var seen *http.Request
	b := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = r })
	none := func(context.Context, string, string) (Peer, bool, error) { return Peer{}, false, nil }
	bInt := httptest.NewServer(NewServer("b", sig, fakeStores{}, ForwardTarget(map[string]http.Handler{
		"s3": Forwarder("s3", "b", S3SessionOf, none, sig, http.DefaultClient, b)})))
	defer bInt.Close()
	a := Forwarder("s3", "a", S3SessionOf, func(context.Context, string, string) (Peer, bool, error) {
		return Peer{ID: "b", URL: bInt.URL}, true, nil
	}, sig, http.DefaultClient, http.NotFoundHandler())
	const target = "/bucket/a%20b%252Fc+d//e.bin?partNumber=1&uploadId=0123456789abcdef0123456789abcdef&x=a+b%2B&y=a;b"
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest("PUT", target, strings.NewReader("p")))
	if w.Code != http.StatusOK || seen == nil {
		t.Fatalf("forward: %d %q", w.Code, w.Body)
	}
	if got := seen.URL.RequestURI(); got != target || seen.URL.Path != "/bucket/a b%2Fc+d//e.bin" {
		t.Fatalf("B saw %q (path %q), want %q", got, seen.URL.Path, target)
	}
}
