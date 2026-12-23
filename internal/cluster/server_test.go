package cluster

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/blob"
)

var testSecret = []byte("0123456789abcdef0123456789abcdef")

// fakeStores is LocalStores over a map of directory stores.
type fakeStores map[string]*blob.Store

func (f fakeStores) Local(name string) (blob.LocalBackend, bool) {
	s, ok := f[name]
	if !ok {
		return nil, false
	}
	return s.LocalBackend()
}

// node is one replica: a "default" directory store behind its internal API.
type node struct {
	peer  Peer
	root  string
	store *blob.Store
}

func newNode(t *testing.T, id string) *node {
	t.Helper()
	sig, err := NewSigner(testSecret)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	s, err := blob.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewServer(id, sig, fakeStores{"default": s}, nil))
	t.Cleanup(srv.Close)
	return &node{peer: Peer{ID: id, URL: srv.URL}, root: root, store: s}
}

func newClient(t *testing.T, self string) *Client {
	t.Helper()
	sig, err := NewSigner(testSecret)
	if err != nil {
		t.Fatal(err)
	}
	return NewClient(self, sig, nil)
}

func hexSHA(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// do sends a request signed by replica a for to, or unsigned when sig is nil.
func do(t *testing.T, sig *Signer, to, method, url string, body []byte, hdr map[string]string) *http.Response {
	t.Helper()
	r, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	if sig != nil {
		sig.Sign(r, "a", to)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

func noFiles(t *testing.T, n *node) {
	t.Helper()
	for _, sub := range []string{"tmp", filepath.Join("blobs", "sha256"), "meta"} {
		err := filepath.WalkDir(filepath.Join(n.root, sub), func(p string, e os.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				t.Errorf("file left behind: %s", p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestInternalPutGet(t *testing.T) {
	b := newNode(t, "b")
	c := newClient(t, "a")
	data := []byte("0123456789 replicated blob")
	sha := hexSHA(data)
	ctx := t.Context()

	if err := c.PutBlob(ctx, b.peer, "default", sha, int64(len(data)), bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	rc, n, err := c.GetBlob(ctx, b.peer, "default", sha, "")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, data) || n != int64(len(data)) {
		t.Fatalf("GetBlob = %q (%d)", got, n)
	}
	rc, n, err = c.GetBlob(ctx, b.peer, "default", sha, "bytes=2-5")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(rc)
	rc.Close()
	if string(got) != "2345" || n != 4 {
		t.Fatalf("GetBlob(range) = %q (%d)", got, n)
	}
	info, err := c.StatBlob(ctx, b.peer, "default", sha)
	if err != nil || info.Size != int64(len(data)) {
		t.Fatalf("StatBlob = %+v, %v", info, err)
	}
	local, _ := b.store.Stat(sha)
	if !info.ModTime.Equal(local.ModTime.Truncate(time.Millisecond)) {
		t.Fatalf("StatBlob mtime %v, local %v", info.ModTime, local.ModTime)
	}

	missing := hexSHA([]byte("missing"))
	if _, _, err := c.GetBlob(ctx, b.peer, "default", missing, ""); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("GetBlob(missing) = %v", err)
	}
	if _, err := c.StatBlob(ctx, b.peer, "default", missing); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("StatBlob(missing) = %v", err)
	}
}

func TestInternalPutRejectsWrongDigest(t *testing.T) {
	b := newNode(t, "b")
	c := newClient(t, "a")
	data := []byte("the real content")
	sha := hexSHA(data)

	err := c.PutBlob(t.Context(), b.peer, "default", sha, int64(len(data)), strings.NewReader("forged content!!"))
	if !errors.Is(err, blob.ErrDigestMismatch) {
		t.Fatalf("PutBlob(forged) = %v, want ErrDigestMismatch", err)
	}
	sig, _ := NewSigner(testSecret)
	resp := do(t, sig, "b", http.MethodPut, blobURL(b.peer, "default", sha), []byte("forged content!!"), map[string]string{"X-CC-Size": "16"})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("forged PUT = %d, want 422", resp.StatusCode)
	}
	noFiles(t, b)
}

func TestInternalTouch(t *testing.T) {
	b := newNode(t, "b")
	c := newClient(t, "a")
	sig, _ := NewSigner(testSecret)
	ctx := t.Context()
	sums, err := b.store.Write(strings.NewReader("already there"))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := b.store.LocalPath(sums.SHA256)
	old := time.Now().Add(-2 * time.Hour)
	os.Chtimes(p, old, old)

	fail := func() (io.ReadCloser, error) {
		t.Fatal("TouchOrPut opened the body of a blob the peer has")
		return nil, nil
	}
	if err := c.TouchOrPut(ctx, b.peer, "default", sums.SHA256, sums.Size, fail); err != nil {
		t.Fatal(err)
	}
	if info, _ := b.store.Stat(sums.SHA256); time.Since(info.ModTime) > time.Minute {
		t.Fatalf("touch kept mtime %v", info.ModTime)
	}

	data := []byte("not there yet")
	sha := hexSHA(data)
	if resp := do(t, sig, "b", http.MethodPost, blobURL(b.peer, "default", sha)+"/touch", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("touch(missing) = %d, want 404", resp.StatusCode)
	}
	opened := false
	open := func() (io.ReadCloser, error) { opened = true; return io.NopCloser(bytes.NewReader(data)), nil }
	if err := c.TouchOrPut(ctx, b.peer, "default", sha, int64(len(data)), open); err != nil || !opened {
		t.Fatalf("TouchOrPut(missing) = %v, opened %v", err, opened)
	}
	if _, err := b.store.Stat(sha); err != nil {
		t.Fatalf("TouchOrPut did not put: %v", err)
	}
}

// A peer copy of another size than the blob's is not refreshed but
// replaced: the touch answers 404 and TouchOrPut sends the blob.
func TestInternalTouchWrongSize(t *testing.T) {
	b := newNode(t, "b")
	c := newClient(t, "a")
	sig, _ := NewSigner(testSecret)
	ctx := t.Context()
	data := []byte("the whole blob")
	sha := hexSHA(data)
	if _, err := b.store.Write(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	p, _ := b.store.LocalPath(sha)
	if err := os.WriteFile(p, data[:4], 0o644); err != nil { // truncated
		t.Fatal(err)
	}
	u := blobURL(b.peer, "default", sha) + "/touch?size=" + strconv.Itoa(len(data))
	if resp := do(t, sig, "b", http.MethodPost, u, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("touch(wrong size) = %d, want 404", resp.StatusCode)
	}
	opened := false
	open := func() (io.ReadCloser, error) { opened = true; return io.NopCloser(bytes.NewReader(data)), nil }
	if err := c.TouchOrPut(ctx, b.peer, "default", sha, int64(len(data)), open); err != nil || !opened {
		t.Fatalf("TouchOrPut(wrong size) = %v, opened %v", err, opened)
	}
	if got, _ := os.ReadFile(p); !bytes.Equal(got, data) {
		t.Fatalf("b's copy %q, want %q", got, data)
	}
	u = blobURL(b.peer, "default", sha) + "/touch?size=-1"
	if resp := do(t, sig, "b", http.MethodPost, u, nil, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("touch(bad size) = %d, want 400", resp.StatusCode)
	}
}

func TestInternalRemoveIfOlder(t *testing.T) {
	b := newNode(t, "b")
	c := newClient(t, "a")
	ctx := t.Context()
	oldSums, _ := b.store.Write(strings.NewReader("old copy"))
	freshSums, _ := b.store.Write(strings.NewReader("fresh copy"))
	p, _ := b.store.LocalPath(oldSums.SHA256)
	old := time.Now().Add(-2 * time.Hour)
	os.Chtimes(p, old, old)
	cutoff := time.Now().Add(-time.Hour)

	if removed, err := c.RemoveIfOlder(ctx, b.peer, "default", oldSums.SHA256, cutoff); err != nil || !removed {
		t.Fatalf("RemoveIfOlder(old) = %v, %v", removed, err)
	}
	if _, err := b.store.Stat(oldSums.SHA256); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("old copy kept: %v", err)
	}
	if removed, err := c.RemoveIfOlder(ctx, b.peer, "default", freshSums.SHA256, cutoff); err != nil || removed {
		t.Fatalf("RemoveIfOlder(fresh) = %v, %v; want kept", removed, err)
	}
	if _, err := b.store.Stat(freshSums.SHA256); err != nil {
		t.Fatalf("fresh copy removed: %v", err)
	}
	sig, _ := NewSigner(testSecret)
	url := blobURL(b.peer, "default", freshSums.SHA256) + "?olderThan=" + strconv.FormatInt(cutoff.UnixMilli(), 10)
	if resp := do(t, sig, "b", http.MethodDelete, url, nil, nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("DELETE(fresh) = %d, want 409", resp.StatusCode)
	}
}

func TestInternalUnsigned(t *testing.T) {
	b := newNode(t, "b")
	cNode := newNode(t, "c")
	data := []byte("unsigned")
	sha := hexSHA(data)
	hdr := map[string]string{"X-CC-Size": "8"}
	other, _ := NewSigner([]byte("another secret key entirely....."))
	sig, _ := NewSigner(testSecret)

	for name, resp := range map[string]*http.Response{
		"unsigned":     do(t, nil, "b", http.MethodPut, blobURL(b.peer, "default", sha), data, hdr),
		"wrong key":    do(t, other, "b", http.MethodPut, blobURL(b.peer, "default", sha), data, hdr),
		"other target": do(t, sig, "c", http.MethodPut, blobURL(b.peer, "default", sha), data, hdr),
		"meta":         do(t, nil, "b", http.MethodPut, b.peer.URL+"/internal/v1/stores/default/meta/k?sha256="+sha, data, nil),
	} {
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, resp.StatusCode)
		}
	}
	// Signed for b, replayed to c.
	r, _ := http.NewRequest(http.MethodPut, blobURL(cNode.peer, "default", sha), bytes.NewReader(data))
	r.Header.Set("X-CC-Size", "8")
	sig.Sign(r, "a", "b")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("replayed to c: %d, want 401", resp.StatusCode)
	}
	noFiles(t, b)
	noFiles(t, cNode)
}

func TestInternalUnknownStore(t *testing.T) {
	b := newNode(t, "b")
	c := newClient(t, "a")
	sig, _ := NewSigner(testSecret)
	data := []byte("x")
	sha := hexSHA(data)
	for _, r := range []struct{ method, url string }{
		{http.MethodPut, blobURL(b.peer, "nope", sha)},
		{http.MethodGet, blobURL(b.peer, "nope", sha)},
		{http.MethodPost, blobURL(b.peer, "nope", sha) + "/touch"},
		{http.MethodGet, b.peer.URL + "/internal/v1/stores/nope/meta?prefix="},
		{http.MethodGet, b.peer.URL + "/internal/v1/forward/public/x"},
	} {
		if resp := do(t, sig, "b", r.method, r.url, data, map[string]string{"X-CC-Size": "1"}); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", r.method, r.url, resp.StatusCode)
		}
	}
	if err := c.PutBlob(t.Context(), b.peer, "nope", sha, 1, bytes.NewReader(data)); err == nil {
		t.Error("PutBlob to an unknown store succeeded")
	}
}

func TestInternalMeta(t *testing.T) {
	b := newNode(t, "b")
	c := newClient(t, "a")
	ctx := t.Context()
	for _, k := range []string{"journal/2026/b.json", "journal/2026/a.json", "other/z"} {
		if err := c.PutMeta(ctx, b.peer, "default", k, []byte("data of "+k)); err != nil {
			t.Fatalf("PutMeta(%s): %v", k, err)
		}
	}
	if got, err := c.GetMeta(ctx, b.peer, "default", "journal/2026/a.json"); err != nil || string(got) != "data of journal/2026/a.json" {
		t.Fatalf("GetMeta = %q, %v", got, err)
	}
	if _, err := c.GetMeta(ctx, b.peer, "default", "journal/none.json"); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("GetMeta(missing) = %v", err)
	}
	var keys []string
	if err := c.ListMeta(ctx, b.peer, "default", "journal/", func(k string) error { keys = append(keys, k); return nil }); err != nil {
		t.Fatal(err)
	}
	if want := []string{"journal/2026/a.json", "journal/2026/b.json"}; !slices.Equal(keys, want) {
		t.Fatalf("ListMeta = %v, want %v", keys, want)
	}
	if err := c.RemoveMeta(ctx, b.peer, "default", "journal/2026/a.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.store.GetMeta("journal/2026/a.json"); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("after RemoveMeta: %v", err)
	}

	// The body is not signed: its digest in the signed query is checked.
	sig, _ := NewSigner(testSecret)
	url := b.peer.URL + "/internal/v1/stores/default/meta/forged?sha256=" + hexSHA([]byte("signed"))
	if resp := do(t, sig, "b", http.MethodPut, url, []byte("swapped"), nil); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("PUT meta with a swapped body = %d, want 422", resp.StatusCode)
	}
	if _, err := b.store.GetMeta("forged"); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("swapped meta body stored: %v", err)
	}
}

func TestTransferTimeout(t *testing.T) {
	if got := transferTimeout(0); got != 30*time.Second {
		t.Errorf("transferTimeout(0) = %v", got)
	}
	if got := transferTimeout(100 << 20); got != 40*time.Second {
		t.Errorf("transferTimeout(100 MiB) = %v", got)
	}
}

func TestInternalInvalidID(t *testing.T) {
	b := newNode(t, "b")
	sig, _ := NewSigner(testSecret)
	base := b.peer.URL + "/internal/v1/stores/default"
	for _, r := range []struct{ method, url string }{
		{http.MethodPut, base + "/blobs/nothex"},
		{http.MethodGet, base + "/blobs/nothex"},
		{http.MethodPost, base + "/blobs/nothex/touch"},
		{http.MethodDelete, base + "/blobs/nothex?olderThan=0"},
		{http.MethodPut, base + "/meta/a%20b?sha256=" + hexSHA([]byte("x"))},
		{http.MethodGet, base + "/meta/a%20b"},
		{http.MethodDelete, base + "/meta/a%20b"},
		{http.MethodGet, base + "/meta?prefix=/abs"},
	} {
		if resp := do(t, sig, "b", r.method, r.url, []byte("x"), map[string]string{"X-CC-Size": "1"}); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s %s = %d, want 400", r.method, r.url, resp.StatusCode)
		}
	}
	noFiles(t, b)
}

// setTimeouts shortens the client's timeouts for one test.
func setTimeouts(t *testing.T, base, idle time.Duration) {
	oldBase, oldIdle := baseTimeout, idleTimeout
	baseTimeout, idleTimeout = base, idle
	t.Cleanup(func() { baseTimeout, idleTimeout = oldBase, oldIdle })
}

// fakePeer answers every GET with 200 and the body write writes.
func fakePeer(t *testing.T, write func(w http.ResponseWriter, f http.Flusher)) Peer {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		f := w.(http.Flusher)
		f.Flush()
		write(w, f)
	}))
	t.Cleanup(srv.Close)
	return Peer{ID: "x", URL: srv.URL}
}

func TestGetBlobIdleTimeout(t *testing.T) {
	setTimeouts(t, 200*time.Millisecond, time.Second)
	c := newClient(t, "a")
	sha := hexSHA([]byte("x"))

	// Slow but steady: longer than base + size/rate, never idle.
	slow := fakePeer(t, func(w http.ResponseWriter, f http.Flusher) {
		for range 10 {
			w.Write([]byte("0123456789"))
			f.Flush()
			time.Sleep(100 * time.Millisecond)
		}
	})
	start := time.Now()
	rc, _, err := c.GetBlob(t.Context(), slow, "default", sha, "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || len(got) != 100 {
		t.Fatalf("slow GET = %d bytes, %v", len(got), err)
	}
	if d := time.Since(start); d < transferTimeout(100) {
		t.Fatalf("slow GET took %v, not longer than the old deadline %v", d, transferTimeout(100))
	}

	// A slow reader is not the peer's stall.
	rc, _, err = c.GetBlob(t.Context(), slow, "default", sha, "")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 10)
	io.ReadFull(rc, buf)
	time.Sleep(1500 * time.Millisecond) // longer than idleTimeout
	got, err = io.ReadAll(rc)
	rc.Close()
	if err != nil || len(got) != 90 {
		t.Fatalf("GET read slowly = %d more bytes, %v", len(got), err)
	}

	// Stalled: some bytes, then nothing.
	stalled := make(chan struct{})
	stall := fakePeer(t, func(w http.ResponseWriter, f http.Flusher) {
		w.Write([]byte("start"))
		f.Flush()
		<-stalled
	})
	t.Cleanup(func() { close(stalled) }) // before the server's Close, which waits for the handler
	rc, _, err = c.GetBlob(t.Context(), stall, "default", sha, "")
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	_, err = io.ReadAll(rc)
	rc.Close()
	if d := time.Since(start); !errors.Is(err, errPeerTimeout) || d > idleTimeout+5*time.Second {
		t.Fatalf("stalled GET = %v after %v, want errPeerTimeout within %v", err, d, idleTimeout)
	}
}

func TestGetBlobRejectsMultipartRange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "multipart/byteranges; boundary=x")
		w.WriteHeader(http.StatusPartialContent)
	}))
	t.Cleanup(srv.Close)
	c := newClient(t, "a")
	if _, _, err := c.GetBlob(t.Context(), Peer{ID: "x", URL: srv.URL}, "default", hexSHA([]byte("x")), "bytes=0-1,3-4"); err == nil {
		t.Fatal("GetBlob accepted a multipart range answer")
	}
}

func TestClientBoundsResponses(t *testing.T) {
	old := maxReply
	maxReply = 1024
	t.Cleanup(func() { maxReply = old })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte("x"), maxReply+1))
	}))
	t.Cleanup(srv.Close)
	c := newClient(t, "a")
	if _, err := c.GetMeta(t.Context(), Peer{ID: "x", URL: srv.URL}, "default", "k"); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("GetMeta of an oversized answer = %v", err)
	}
}

// A listing is not bound by the single-reply limit: it streams.
func TestListMetaStreams(t *testing.T) {
	old := maxReply
	maxReply = 1024
	t.Cleanup(func() { maxReply = old })
	b := newNode(t, "b")
	c := newClient(t, "a")
	var want []string
	for i := range 300 {
		k := fmt.Sprintf("journal/%04d.json", i)
		want = append(want, k)
		if err := b.store.PutMeta(k, nil); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	if err := c.ListMeta(t.Context(), b.peer, "default", "journal/", func(k string) error { got = append(got, k); return nil }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ListMeta = %d keys, want %d", len(got), len(want))
	}
	var none []string
	if err := c.ListMeta(t.Context(), b.peer, "default", "nothing/", func(k string) error { none = append(none, k); return nil }); err != nil || len(none) != 0 {
		t.Fatalf("empty ListMeta = %v, %v", none, err)
	}
}

func TestListMetaRejectsBadStreams(t *testing.T) {
	c := newClient(t, "a")
	for name, body := range map[string]string{
		"truncated": `{"keys":["a","b"`,
		"no object": `{"keys":["a"]`,
		"not keys":  `{"other":[]}`,
		"long key":  `{"keys":["` + strings.Repeat("k", maxMetaKey+1) + `"]}`,
		"not text":  `{"keys":[1]}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		err := c.ListMeta(t.Context(), Peer{ID: "x", URL: srv.URL}, "default", "", func(string) error { return nil })
		srv.Close()
		if err == nil {
			t.Errorf("%s: ListMeta accepted %q", name, body)
		}
	}
	// One huge token cannot fill memory.
	old := keyBudget
	keyBudget = 4096
	t.Cleanup(func() { keyBudget = old })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"keys":["`+strings.Repeat("k", 1<<20)+`"]}`)
	}))
	t.Cleanup(srv.Close)
	if err := c.ListMeta(t.Context(), Peer{ID: "x", URL: srv.URL}, "default", "", func(string) error { return nil }); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("ListMeta of a huge key = %v", err)
	}
}

func TestUnauthorizedBodyIsGeneric(t *testing.T) {
	b := newNode(t, "b")
	r, _ := http.NewRequest(http.MethodGet, b.peer.URL+"/internal/v1/stores/default/meta?prefix=", nil)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || strings.TrimSpace(string(body)) != "unauthorized" {
		t.Fatalf("unsigned = %d %q", resp.StatusCode, body)
	}
}

// Unreachable tells a peer that gave no answer from one that answered.
func TestUnreachable(t *testing.T) {
	setTimeouts(t, 200*time.Millisecond, time.Second)
	c := newClient(t, "a")
	sha := hexSHA([]byte("x"))

	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	_, _, err := c.GetBlob(t.Context(), Peer{ID: "down", URL: down.URL}, "default", sha, "")
	if err == nil || !Unreachable(err) {
		t.Fatalf("refused: %v, Unreachable %v", err, Unreachable(err))
	}

	hung := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-hung }))
	t.Cleanup(hang.Close)
	t.Cleanup(func() { close(hung) })
	_, _, err = c.GetBlob(t.Context(), Peer{ID: "hung", URL: hang.URL}, "default", sha, "")
	if err == nil || !Unreachable(err) {
		t.Fatalf("hung: %v, Unreachable %v", err, Unreachable(err))
	}

	n := newNode(t, "b")
	_, _, err = c.GetBlob(t.Context(), n.peer, "default", sha, "")
	if !errors.Is(err, blob.ErrNotFound) || Unreachable(err) {
		t.Fatalf("an answer (404): %v, Unreachable %v", err, Unreachable(err))
	}
	if Unreachable(nil) {
		t.Fatal("nil is unreachable")
	}
}
