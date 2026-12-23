package blob_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"commandcenter/internal/blob"
)

// fakePeers is Peers over in-memory copies, with failures and delays
// injected per peer.
type fakePeers struct {
	mu          sync.Mutex
	active      []blob.PeerRef
	joining     []blob.PeerRef
	activeCount int
	selfJoining bool
	blobs       map[string]map[string]*fakeBlob // peer ID -> sha -> copy
	meta        map[string]map[string][]byte    // peer ID -> key -> data
	putErr      map[string]error                // peer ID -> what Put fails with
	listErr     map[string]error                // peer ID -> what ListMeta fails with after its keys
	delay       map[string]time.Duration        // peer ID -> how long Put takes
	puts        map[string]int                  // peer ID -> Put calls
	gets        int
	queued      []queuedRow
}

type fakeBlob struct {
	data []byte
	mod  time.Time
}

type queuedRow struct {
	store, sha string
	missing    []string
}

var self = blob.PeerRef{ID: "self", URL: "http://self"}

// newFakePeers is a cluster of self plus the named active peers and the
// joining peers.
func newFakePeers(active []string, joining ...string) *fakePeers {
	f := &fakePeers{
		activeCount: len(active) + 1,
		blobs:       map[string]map[string]*fakeBlob{},
		meta:        map[string]map[string][]byte{},
		putErr:      map[string]error{},
		listErr:     map[string]error{},
		delay:       map[string]time.Duration{},
		puts:        map[string]int{},
	}
	for _, id := range active {
		f.active = append(f.active, blob.PeerRef{ID: id, URL: "http://" + id})
		f.blobs[id], f.meta[id] = map[string]*fakeBlob{}, map[string][]byte{}
	}
	for _, id := range joining {
		f.joining = append(f.joining, blob.PeerRef{ID: id, URL: "http://" + id})
		f.blobs[id], f.meta[id] = map[string]*fakeBlob{}, map[string][]byte{}
	}
	return f
}

func (f *fakePeers) Self() blob.PeerRef { return self }

func (f *fakePeers) SelfActive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.selfJoining
}

func (f *fakePeers) Targets() ([]blob.PeerRef, []blob.PeerRef, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.active), slices.Clone(f.joining), f.activeCount
}

func (f *fakePeers) Put(ctx context.Context, p blob.PeerRef, store, sha string, size int64, open func() (io.ReadCloser, error)) error {
	f.mu.Lock()
	f.puts[p.ID]++
	d, perr := f.delay[p.ID], f.putErr[p.ID]
	f.mu.Unlock()
	if d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if perr != nil {
		return perr
	}
	f.mu.Lock()
	if b, ok := f.blobs[p.ID][sha]; ok {
		b.mod = time.Now()
		f.mu.Unlock()
		return nil
	}
	f.mu.Unlock()
	rc, err := open()
	if err != nil {
		return err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return err
	}
	if int64(len(data)) != size || sha256Hex(string(data)) != sha {
		return blob.ErrDigestMismatch
	}
	f.mu.Lock()
	f.blobs[p.ID][sha] = &fakeBlob{data: data, mod: time.Now()}
	f.mu.Unlock()
	return nil
}

func (f *fakePeers) Get(ctx context.Context, p blob.PeerRef, store, sha, rng string) (io.ReadCloser, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	b, ok := f.blobs[p.ID][sha]
	if !ok {
		return nil, 0, blob.ErrNotFound
	}
	data := b.data
	if rng != "" {
		start, end, _ := strings.Cut(strings.TrimPrefix(rng, "bytes="), "-")
		a, _ := strconv.Atoi(start)
		z := len(data) - 1
		if end != "" {
			z, _ = strconv.Atoi(end)
		}
		data = data[a : z+1]
	}
	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
}

func (f *fakePeers) Stat(ctx context.Context, p blob.PeerRef, store, sha string) (blob.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.blobs[p.ID][sha]
	if !ok {
		return blob.Info{}, blob.ErrNotFound
	}
	return blob.Info{Size: int64(len(b.data)), ModTime: b.mod}, nil
}

func (f *fakePeers) RemoveIfOlder(ctx context.Context, p blob.PeerRef, store, sha string, cutoff time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.blobs[p.ID][sha]
	if !ok {
		return true, nil
	}
	if !b.mod.Before(cutoff) {
		return false, nil
	}
	delete(f.blobs[p.ID], sha)
	return true, nil
}

func (f *fakePeers) PutMeta(ctx context.Context, p blob.PeerRef, store, key string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.putErr[p.ID]; err != nil {
		return err
	}
	f.meta[p.ID][key] = slices.Clone(data)
	return nil
}

func (f *fakePeers) GetMeta(ctx context.Context, p blob.PeerRef, store, key string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.meta[p.ID][key]
	if !ok {
		return nil, blob.ErrNotFound
	}
	return d, nil
}

func (f *fakePeers) ListMeta(ctx context.Context, p blob.PeerRef, store, prefix string, fn func(string) error) error {
	f.mu.Lock()
	var keys []string
	for k := range f.meta[p.ID] {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	lerr := f.listErr[p.ID]
	f.mu.Unlock()
	slices.Sort(keys)
	for _, k := range keys {
		if err := fn(k); err != nil {
			return err
		}
	}
	return lerr
}

func (f *fakePeers) RemoveMeta(ctx context.Context, p blob.PeerRef, store, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.meta[p.ID], key)
	return nil
}

func (f *fakePeers) Queue(store, sha string, missing []blob.PeerRef) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for _, p := range missing {
		ids = append(ids, p.ID)
	}
	f.queued = append(f.queued, queuedRow{store, sha, ids})
}

// queuedFor lists, in order, the replicas queued for sha.
func (f *fakePeers) queuedFor(sha string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for _, q := range f.queued {
		if q.sha == sha {
			ids = append(ids, q.missing...)
		}
	}
	return ids
}

func (f *fakePeers) has(peer, sha string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.blobs[peer][sha]
	return ok
}

func (f *fakePeers) seed(peer, sha string, data []byte, mod time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blobs[peer][sha] = &fakeBlob{data: data, mod: mod}
}

func (f *fakePeers) set(m map[string]error, peer string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m[peer] = err
}

func replicatedOf(t *testing.T, f *fakePeers) (*blob.Store, string) {
	t.Helper()
	root := t.TempDir()
	s, err := blob.OpenReplicated(root, "default", f)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, root
}

func localHas(t *testing.T, s *blob.Store, sha string) bool {
	t.Helper()
	_, err := s.LocalOnly().Stat(sha)
	if err != nil && !errors.Is(err, blob.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

func TestQuorum(t *testing.T) {
	for active, want := range map[int]int{1: 2, 2: 2, 3: 2, 4: 3, 5: 3} {
		if got := blob.Quorum(active); got != want {
			t.Errorf("Quorum(%d) = %d, want %d", active, got, want)
		}
	}
}

func TestReplicatedPutQuorum(t *testing.T) {
	f := newFakePeers([]string{"b", "c"})
	f.set(f.putErr, "c", errors.New("connection refused"))
	s, _ := replicatedOf(t, f)
	sums, err := s.Write(strings.NewReader("one peer down"))
	if err != nil {
		t.Fatalf("self and b make the quorum of 3: %v", err)
	}
	if !localHas(t, s, sums.SHA256) || !f.has("b", sums.SHA256) {
		t.Error("the copies that made the quorum are missing")
	}
	if got := f.queuedFor(sums.SHA256); !slices.Equal(got, []string{"c"}) {
		t.Errorf("queued %v, want [c]", got)
	}

	f.set(f.putErr, "b", errors.New("connection refused"))
	_, err = s.Write(strings.NewReader("two peers down"))
	if !errors.Is(err, blob.ErrNoQuorum) {
		t.Fatalf("Write with two of three replicas down = %v, want ErrNoQuorum", err)
	}
	if got := f.queuedFor(sha256Hex("two peers down")); got != nil {
		t.Errorf("a failed write queued %v", got)
	}
}

func TestReplicatedPutSingleActive(t *testing.T) {
	f := newFakePeers(nil, "j")
	s, _ := replicatedOf(t, f)
	_, err := s.Write(strings.NewReader("alone"))
	if !errors.Is(err, blob.ErrNoQuorum) {
		t.Fatalf("Write with self the only active replica = %v, want ErrNoQuorum", err)
	}
}

// A joining self stores the write but does not count toward the quorum.
func TestReplicatedPutSelfJoining(t *testing.T) {
	f := newFakePeers([]string{"a", "b"})
	f.selfJoining, f.activeCount = true, 2
	f.set(f.putErr, "b", errors.New("down"))
	s, _ := replicatedOf(t, f)
	if _, err := s.Write(strings.NewReader("joining self")); !errors.Is(err, blob.ErrNoQuorum) {
		t.Fatalf("Write with one active copy = %v, want ErrNoQuorum", err)
	}
	f.set(f.putErr, "b", nil)
	sums, err := s.Write(strings.NewReader("joining self, both up"))
	if err != nil {
		t.Fatal(err)
	}
	if !localHas(t, s, sums.SHA256) || !f.has("a", sums.SHA256) || !f.has("b", sums.SHA256) {
		t.Error("want copies here, on a and on b")
	}
}

func TestReplicatedPutSlowPeerQueued(t *testing.T) {
	f := newFakePeers([]string{"b", "c"})
	f.delay["c"] = 10 * time.Second
	s, _ := replicatedOf(t, f)
	start := time.Now()
	sums, err := s.Write(strings.NewReader("slow peer"))
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Write waited %v for a slow peer past the quorum", d)
	}
	if got := f.queuedFor(sums.SHA256); !slices.Equal(got, []string{"c"}) {
		t.Errorf("queued %v, want [c]", got)
	}
	if err := s.Close(); err != nil { // cancels c's upload and waits for it
		t.Fatal(err)
	}
	if got := f.queuedFor(sums.SHA256); !slices.Equal(got, []string{"c"}) {
		t.Errorf("after the slow upload failed, queued %v, want c once", got)
	}
}

func TestReplicatedPutPeerDiskFull(t *testing.T) {
	f := newFakePeers([]string{"b", "c"})
	f.set(f.putErr, "b", blob.ErrDiskFull)
	s, _ := replicatedOf(t, f)
	sums, err := s.Write(strings.NewReader("b is full"))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.queuedFor(sums.SHA256); !slices.Equal(got, []string{"b"}) {
		t.Errorf("queued %v, want [b]", got)
	}
}

// A local disk that refuses the blob still lets the write succeed on enough
// peers, which read the content from a link to the temp file; self is
// queued for repair.
func TestReplicatedPutLocalFails(t *testing.T) {
	orig := *blob.Rename
	*blob.Rename = func(from, to string) error {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.ENOSPC}
	}
	t.Cleanup(func() { *blob.Rename = orig })
	f := newFakePeers([]string{"b", "c"})
	s, root := replicatedOf(t, f)
	sums, err := s.Write(strings.NewReader("local disk full"))
	if err != nil {
		t.Fatal(err)
	}
	if localHas(t, s, sums.SHA256) || !f.has("b", sums.SHA256) || !f.has("c", sums.SHA256) {
		t.Error("want the copies on b and c only")
	}
	if got := f.queuedFor(sums.SHA256); !slices.Equal(got, []string{"self"}) {
		t.Errorf("queued %v, want [self]", got)
	}
	s.Close() // the uploads are done; Close waits for the link's removal
	if es := tmpEntries(t, root); len(es) != 0 {
		t.Errorf("tmp holds %d files after the write", len(es))
	}

	f.set(f.putErr, "c", errors.New("down"))
	s2, _ := replicatedOf(t, f)
	_, err = s2.Write(strings.NewReader("and c down"))
	if !errors.Is(err, blob.ErrNoQuorum) || !errors.Is(err, blob.ErrDiskFull) {
		t.Errorf("Write = %v, want ErrNoQuorum and ErrDiskFull", err)
	}
}

func TestReplicatedConcurrentSameBlob(t *testing.T) {
	f := newFakePeers([]string{"b", "c"})
	s, root := replicatedOf(t, f)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			_, err := s.Write(strings.NewReader("same content"))
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	sha := sha256Hex("same content")
	n := 0
	s.LocalOnly().Walk(func(string, time.Time) error { n++; return nil })
	if n != 1 || !localHas(t, s, sha) {
		t.Errorf("local store holds %d blobs, want the one", n)
	}
	for _, p := range []string{"b", "c"} {
		f.mu.Lock()
		got := len(f.blobs[p])
		f.mu.Unlock()
		if got != 1 {
			t.Errorf("peer %s holds %d copies, want 1", p, got)
		}
	}
	if es := tmpEntries(t, root); len(es) != 0 {
		t.Errorf("tmp holds %d files after the writes", len(es))
	}
}

func TestReplicatedDedupTouchesPeers(t *testing.T) {
	f := newFakePeers([]string{"b", "c"})
	s, _ := replicatedOf(t, f)
	sums, err := s.LocalOnly().Write(strings.NewReader("twice"))
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	f.seed("b", sums.SHA256, []byte("twice"), old)
	if _, err := s.Write(strings.NewReader("twice")); err != nil {
		t.Fatal(err)
	}
	s.Close() // let the uploads past the quorum finish
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.puts["b"] != 1 || f.puts["c"] != 1 {
		t.Errorf("Put calls b=%d c=%d, want 1 each", f.puts["b"], f.puts["c"])
	}
	if !f.blobs["b"][sums.SHA256].mod.After(old) {
		t.Error("the second write did not refresh b's copy")
	}
	if _, ok := f.blobs["c"][sums.SHA256]; !ok {
		t.Error("c, which had no copy, did not get one")
	}
}

func TestReplicatedOpenFallback(t *testing.T) {
	f := newFakePeers([]string{"b", "c"})
	s, _ := replicatedOf(t, f)
	content := []byte("only on c")
	sha := sha256Hex(string(content))
	f.seed("c", sha, content, time.Now())

	info, err := s.Stat(sha)
	if err != nil || info.Size != int64(len(content)) {
		t.Fatalf("Stat = %+v, %v", info, err)
	}
	if localHas(t, s, sha) {
		t.Fatal("Stat stored the blob locally")
	}

	// A range read is passed to the peer and does not repair.
	rf, err := s.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rf.Seek(5, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rf)
	if err != nil || string(got) != "on c" {
		t.Fatalf("read from 5 = %q, %v", got, err)
	}
	buf := make([]byte, 4)
	if n, err := rf.ReadAt(buf, 0); n != 4 || err != nil || string(buf) != "only" {
		t.Fatalf("ReadAt = %d %q %v", n, buf, err)
	}
	rf.Close()
	if localHas(t, s, sha) {
		t.Error("a range read stored the blob locally")
	}
	if q := f.queuedFor(sha); !slices.Equal(q, []string{"self"}) {
		t.Errorf("queued %v, want [self]", q)
	}

	// A full read repairs the local copy.
	of, err := s.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(of)
	of.Close()
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("full read = %q, %v", got, err)
	}
	if !localHas(t, s, sha) {
		t.Error("a full read did not store the blob locally")
	}
	if q := f.queuedFor(sha); len(q) != 1 {
		t.Errorf("a repairing read queued again: %v", q)
	}

	if _, err := s.Open(sha256Hex("nowhere")); !errors.Is(err, blob.ErrNotFound) {
		t.Errorf("Open of a blob no replica has = %v, want ErrNotFound", err)
	}
	if _, err := s.Stat(sha256Hex("nowhere")); !errors.Is(err, blob.ErrNotFound) {
		t.Errorf("Stat of a blob no replica has = %v, want ErrNotFound", err)
	}
}

// A joining replica may be incomplete: reads never fall back to it.
func TestReplicatedOpenSkipsJoining(t *testing.T) {
	f := newFakePeers([]string{"b"}, "j")
	s, _ := replicatedOf(t, f)
	sha := sha256Hex("on j")
	f.seed("j", sha, []byte("on j"), time.Now())
	if _, err := s.Open(sha); !errors.Is(err, blob.ErrNotFound) {
		t.Errorf("Open = %v, want ErrNotFound", err)
	}
}

func TestReplicatedOpenSkipsCorruptPeer(t *testing.T) {
	f := newFakePeers([]string{"b", "c"})
	s, _ := replicatedOf(t, f)
	content := bytes.Repeat([]byte("good content "), 10000)
	sha := sha256Hex(string(content))
	corrupt := append(bytes.Repeat([]byte("evil content "), 10000), '!')
	f.seed("b", sha, corrupt, time.Now())
	f.seed("c", sha, content, time.Now())

	// The corrupt copy is larger than a read: bytes reach the caller before
	// the digest can be checked, so the read fails at its end.
	rf, err := s.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(rf)
	rf.Close()
	if !errors.Is(err, blob.ErrDigestMismatch) {
		t.Fatalf("reading b's corrupt copy = %v, want ErrDigestMismatch", err)
	}
	if localHas(t, s, sha) {
		t.Fatal("the corrupt copy was stored locally")
	}

	// b served content that does not match: Stat and Open now pick c.
	info, err := s.Stat(sha)
	if err != nil || info.Size != int64(len(content)) {
		t.Fatalf("Stat = %+v, %v; want c's size %d", info, err, len(content))
	}
	rf, err = s.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rf)
	rf.Close()
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("second read: %d bytes, %v", len(got), err)
	}
}

// A corrupt copy that fits in the first read is checked before anything
// reaches the caller, and the read moves on to the next peer.
func TestReplicatedOpenSmallCorruptFallsBack(t *testing.T) {
	f := newFakePeers([]string{"b", "c"})
	s, _ := replicatedOf(t, f)
	sha := sha256Hex("small")
	f.seed("b", sha, []byte("SMALL"), time.Now())
	f.seed("c", sha, []byte("small"), time.Now())
	rf, err := s.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rf)
	rf.Close()
	if err != nil || string(got) != "small" {
		t.Fatalf("read = %q, %v", got, err)
	}
	if !localHas(t, s, sha) {
		t.Error("the good copy was not stored locally")
	}
}

// A fallback copy of another size than the one first served cannot replace
// it: the caller may have sent that size as Content-Length.
func TestReplicatedOpenFallbackKeepsSize(t *testing.T) {
	f := newFakePeers([]string{"b", "c"})
	s, _ := replicatedOf(t, f)
	sha := sha256Hex("small")
	f.seed("b", sha, []byte("smal"), time.Now())
	f.seed("c", sha, []byte("small"), time.Now())
	if info, err := s.Stat(sha); err != nil || info.Size != 4 {
		t.Fatalf("Stat = %+v, %v; want b's size", info, err)
	}
	rf, err := s.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	if end, _ := rf.Seek(0, io.SeekEnd); end != 4 {
		t.Fatalf("size served = %d, want b's 4", end)
	}
	rf.Seek(0, io.SeekStart)
	got, err := io.ReadAll(rf)
	rf.Close()
	if !errors.Is(err, blob.ErrDigestMismatch) || len(got) != 0 {
		t.Fatalf("read = %q, %v; want ErrDigestMismatch and nothing", got, err)
	}
	if localHas(t, s, sha) {
		t.Fatal("a copy was stored locally")
	}
	rf, err = s.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(rf)
	rf.Close()
	if err != nil || string(got) != "small" {
		t.Fatalf("second read = %q, %v", got, err)
	}
}

// ReadAt may run alongside Read, which may switch peers.
func TestReplicatedPeerFileConcurrentReadAt(t *testing.T) {
	f := newFakePeers([]string{"b", "c"})
	s, _ := replicatedOf(t, f)
	sha := sha256Hex("small")
	f.seed("b", sha, []byte("SMALL"), time.Now())
	f.seed("c", sha, []byte("small"), time.Now())
	rf, err := s.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	var wg sync.WaitGroup
	wg.Go(func() { io.ReadAll(rf) })
	wg.Go(func() { rf.ReadAt(make([]byte, 2), 1) })
	wg.Wait()
}

func TestReplicatedRemoveIfOlder(t *testing.T) {
	f := newFakePeers([]string{"b", "c"})
	s, _ := replicatedOf(t, f)
	sums, err := s.LocalOnly().Write(strings.NewReader("to remove"))
	if err != nil {
		t.Fatal(err)
	}
	sha := sums.SHA256
	cutoff := time.Now().Add(time.Minute)
	f.seed("b", sha, []byte("to remove"), time.Now())
	f.seed("c", sha, []byte("to remove"), cutoff.Add(time.Minute)) // refreshed after the cutoff
	if err := s.RemoveIfOlder(sha, cutoff); err != nil {
		t.Fatal(err)
	}
	if localHas(t, s, sha) || f.has("b", sha) {
		t.Error("the copies older than the cutoff are still there")
	}
	if !f.has("c", sha) {
		t.Error("c's copy, refreshed after the cutoff, was removed")
	}
}

func TestReplicatedMetaList(t *testing.T) {
	f := newFakePeers([]string{"b", "c"}, "j")
	s, _ := replicatedOf(t, f)
	lo := s.LocalOnly()
	for _, k := range []string{"journal/a", "journal/c", "other/x"} {
		if err := lo.PutMeta(k, []byte(k)); err != nil {
			t.Fatal(err)
		}
	}
	f.meta["b"]["journal/b"] = nil
	f.meta["b"]["journal/c"] = nil
	f.meta["j"]["journal/d"] = nil
	f.meta["c"]["journal/0"] = nil // c's listing fails after this key
	f.listErr["c"] = errors.New("connection reset")
	var got []string
	if err := s.ListMeta("journal/", func(k string) error { got = append(got, k); return nil }); err != nil {
		t.Fatal(err)
	}
	if want := []string{"journal/a", "journal/b", "journal/c", "journal/d"}; !slices.Equal(got, want) {
		t.Errorf("ListMeta = %v, want %v", got, want)
	}

	// A meta object only a peer has is read from it.
	f.meta["b"]["journal/b"] = []byte("from b")
	if d, err := s.GetMeta("journal/b"); err != nil || string(d) != "from b" {
		t.Errorf("GetMeta = %q, %v", d, err)
	}
	// Writes go to every replica with the blob quorum.
	if err := s.PutMeta("journal/e", []byte("e")); err != nil {
		t.Fatal(err)
	}
	s.Close()
	f.mu.Lock()
	_, onB := f.meta["b"]["journal/e"]
	_, onJ := f.meta["j"]["journal/e"]
	f.mu.Unlock()
	if !onB || !onJ {
		t.Errorf("PutMeta reached b=%v j=%v", onB, onJ)
	}
	s2, _ := replicatedOf(t, f)
	f.set(f.putErr, "b", errors.New("down"))
	f.set(f.putErr, "c", errors.New("down"))
	if err := s2.PutMeta("journal/f", nil); !errors.Is(err, blob.ErrNoQuorum) {
		t.Errorf("PutMeta with two of three replicas down = %v, want ErrNoQuorum", err)
	}
	if err := s2.RemoveMeta("journal/b"); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.GetMeta("journal/b"); !errors.Is(err, blob.ErrNotFound) {
		t.Errorf("GetMeta after RemoveMeta = %v, want ErrNotFound", err)
	}
}

func TestLocalOnly(t *testing.T) {
	f := newFakePeers([]string{"b", "c"})
	s, _ := replicatedOf(t, f)
	sha := sha256Hex("on b")
	f.seed("b", sha, []byte("on b"), time.Now())
	if !s.Replicated() || s.LocalOnly().Replicated() {
		t.Error("Replicated: want the store but not its local view")
	}
	if _, err := s.LocalOnly().Open(sha); !errors.Is(err, blob.ErrNotFound) {
		t.Errorf("LocalOnly().Open = %v, want ErrNotFound", err)
	}
	if f.gets != 0 {
		t.Errorf("LocalOnly().Open asked a peer %d times", f.gets)
	}
	if _, ok := s.LocalBackend(); !ok {
		t.Error("a replicated store serves its peers from its local backend")
	}
	if p, ok := s.LocalPath(sha); ok {
		t.Errorf("LocalPath of a blob not on this replica = %q", p)
	}

	plain := fileStore(t)
	if plain.Replicated() || plain.LocalOnly() != plain {
		t.Error("a plain store is its own local view")
	}
	sums, err := plain.Write(strings.NewReader("plain"))
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.RemoveIfOlder(sums.SHA256, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := plain.Stat(sums.SHA256); !errors.Is(err, blob.ErrNotFound) {
		t.Errorf("RemoveIfOlder on a plain store is Remove: Stat = %v", err)
	}
}

// RemoveIfOlder on a replicated store's local copy removes that copy only,
// and keeps it when refreshed at or after the cutoff.
func TestReplicatedLocalOnlyRemoveIfOlder(t *testing.T) {
	f := newFakePeers([]string{"a", "b"})
	s, root := replicatedOf(t, f)
	sums, err := s.LocalOnly().Write(strings.NewReader("only here"))
	if err != nil {
		t.Fatal(err)
	}
	f.seed("a", sums.SHA256, []byte("only here"), time.Now().Add(-2*time.Hour))
	cutoff := time.Now().Add(-time.Hour)
	if err := s.LocalOnly().RemoveIfOlder(sums.SHA256, cutoff); err != nil {
		t.Fatal(err)
	}
	if !localHas(t, s, sums.SHA256) {
		t.Fatal("RemoveIfOlder removed a copy refreshed after the cutoff")
	}
	old := time.Now().Add(-2 * time.Hour)
	p := filepath.Join(root, "blobs", "sha256", sums.SHA256[:2], sums.SHA256[2:4], sums.SHA256)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if err := s.LocalOnly().RemoveIfOlder(sums.SHA256, cutoff); err != nil {
		t.Fatal(err)
	}
	if localHas(t, s, sums.SHA256) {
		t.Fatal("RemoveIfOlder kept an old copy")
	}
	if !f.has("a", sums.SHA256) {
		t.Fatal("RemoveIfOlder on the local copy reached a peer")
	}
}

// PutVerified replaces a local copy of another size (a truncated one).
func TestLocalPutVerifiedReplacesWrongSize(t *testing.T) {
	f := newFakePeers([]string{"a", "b"})
	s, root := replicatedOf(t, f)
	const body = "the whole content"
	sha := sha256Hex(body)
	p := filepath.Join(root, "blobs", "sha256", sha[:2], sha[2:4], sha)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("the whole"), 0o644); err != nil {
		t.Fatal(err)
	}
	lb, _ := s.LocalBackend()
	if err := lb.PutVerified(strings.NewReader(body), sha, int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(p); err != nil || string(got) != body {
		t.Fatalf("local copy %q, %v; want %q", got, err, body)
	}
}
