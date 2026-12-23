package blob

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Replicated stores: every node keeps a full copy of the store on its own
// disk (a dir backend) and writes each blob and meta object to the other
// replicas too. A write succeeds once Quorum(active) active replicas, self
// included, hold it; a read missing here falls back to the active peers and
// repairs the local copy; a removal is conditional on every copy.

// PeerRef is another replica: its ID and the base URL of its internal API.
type PeerRef struct{ ID, URL string }

// Peers is how a replicated store reaches the other replicas of the cluster.
type Peers interface {
	// Self is this replica, for queueing its own copy for repair.
	Self() PeerRef
	// SelfActive reports whether this replica is active: a joining one
	// stores writes but does not count toward their quorum.
	SelfActive() bool
	// Targets are the replicas a write goes to: the active and joining ones
	// but self, those whose node is live first (reads fall back to the
	// active ones in this order). activeCount is the number of active
	// replicas, self included.
	Targets() (active, joining []PeerRef, activeCount int)
	// Put refreshes p's copy of blob sha, or sends it from open when p has none.
	Put(ctx context.Context, p PeerRef, store, sha string, size int64, open func() (io.ReadCloser, error)) error
	// Get reads blob sha (the byte range rng when not empty) from p and
	// returns the body and its length; ErrNotFound when p has no copy.
	Get(ctx context.Context, p PeerRef, store, sha, rng string) (io.ReadCloser, int64, error)
	Stat(ctx context.Context, p PeerRef, store, sha string) (Info, error)
	// RemoveIfOlder removes p's copy unless modified at or after cutoff.
	RemoveIfOlder(ctx context.Context, p PeerRef, store, sha string, cutoff time.Time) (bool, error)
	PutMeta(ctx context.Context, p PeerRef, store, key string, data []byte) error
	GetMeta(ctx context.Context, p PeerRef, store, key string) ([]byte, error)
	// ListMeta may call fn with some keys before it fails.
	ListMeta(ctx context.Context, p PeerRef, store, prefix string, fn func(key string) error) error
	RemoveMeta(ctx context.Context, p PeerRef, store, key string) error
	// Queue records that the missing replicas lack blob sha of store
	// (replication_backlog), for the repair to fill.
	Queue(store, sha string, missing []PeerRef)
}

// QuorumObserver is told of each write a replicated store refused with
// ErrNoQuorum, when its Peers implements it (for a metric).
type QuorumObserver interface {
	NoQuorum(store string)
}

// ErrNoQuorum fails a write that fewer than Quorum active replicas stored.
var ErrNoQuorum = errors.New("not enough replicas to store the blob")

// ErrClosed refuses a write to a closed replicated store.
var ErrClosed = errors.New("blob store is closed")

// Quorum is how many active replicas must store a write: a majority of
// active, and never fewer than two.
func Quorum(active int) int { return max(active/2+1, 2) }

// maxBad bounds the remembered corrupt peer copies.
const maxBad = 4096

// replicated is the backend of a replicated store.
type replicated struct {
	d     dir
	local *Store // over d alone
	name  string // the store's name on every replica
	peers Peers

	ctx    context.Context // cancelled by close: bounds every peer call
	cancel context.CancelFunc
	mu     sync.Mutex // guards closed against bg.Add
	closed bool
	bg     sync.WaitGroup // peer uploads still running after their write returned

	badMu sync.Mutex
	bad   map[string]bool // sha + "/" + peer ID: that peer served content not matching sha
}

// OpenReplicated opens the store named storeName at root as one replica of
// it: blobs and meta objects are kept in root like Open's, and replicated to
// the other replicas through peers. Close stops the uploads still running.
func OpenReplicated(root, storeName string, peers Peers) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(root, "blobs", "sha256"), 0o755); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &replicated{d: dir{root}, local: &Store{root: root, be: dir{root}, replica: true}, name: storeName, peers: peers, ctx: ctx, cancel: cancel, bad: map[string]bool{}}
	s, err := open(root, r)
	if err != nil {
		cancel()
		return nil, err
	}
	return s, nil
}

func (r *replicated) close() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.cancel()
	r.bg.Wait()
}

func (r *replicated) check() error { return nil }

func (r *replicated) walk(fn func(sha string, size int64, modTime time.Time) error) error {
	return r.d.walk(fn)
}

func (r *replicated) remove(sha string) error { return r.removeIfOlder(sha, time.Now()) }

func (r *replicated) removeIfOlder(sha string, cutoff time.Time) error {
	if _, err := (local{r.local, r.d}).RemoveIfOlder(sha, cutoff); err != nil {
		return err
	}
	var wg sync.WaitGroup
	for _, p := range r.targets() {
		wg.Go(func() { r.peers.RemoveIfOlder(r.ctx, p, r.name, sha, cutoff) })
	}
	wg.Wait()
	return nil
}

// fanOut runs send for every write target in the background and returns once
// the active replicas that stored the write, self when selfOK and active, make the
// quorum (missing: the targets not known to have it, and self when not
// selfOK), or once they no longer can (ErrNoQuorum, the uploads cancelled).
// Uploads still running on return go on until they end or close; then done
// runs.
func (r *replicated) fanOut(selfOK bool, send func(ctx context.Context, p PeerRef) error, done func()) (missing []PeerRef, err error) {
	active, joining, activeCount := r.peers.Targets()
	need := Quorum(activeCount)
	targets := slices.Concat(active, joining)
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		done()
		return nil, ErrClosed
	}
	r.bg.Add(len(targets) + 1)
	r.mu.Unlock()

	ctx, cancel := context.WithCancel(r.ctx)
	type result struct {
		i   int
		err error
	}
	results := make(chan result, len(targets))
	var uploads sync.WaitGroup
	for i, p := range targets {
		uploads.Go(func() {
			defer r.bg.Done()
			results <- result{i, send(ctx, p)}
		})
	}
	go func() {
		defer r.bg.Done()
		uploads.Wait()
		cancel()
		done()
	}()

	stored := make([]bool, len(targets))
	finished := 0
	count, pending := 0, len(active)
	if selfOK && r.peers.SelfActive() {
		count = 1
	}
	var errs []error
	take := func(res result) {
		finished++
		if res.err != nil {
			errs = append(errs, fmt.Errorf("replica %s: %w", targets[res.i].ID, res.err))
			if res.i < len(active) {
				pending--
			}
			return
		}
		stored[res.i] = true
		if res.i < len(active) {
			count, pending = count+1, pending-1
		}
	}
	for count < need && count+pending >= need {
		take(<-results)
	}
	if count < need {
		cancel()
		if o, ok := r.peers.(QuorumObserver); ok {
			o.NoQuorum(r.name)
		}
		// The peers' errors as text only: a peer's 404 (ErrNotFound) must
		// not make the refused write look like a missing blob.
		return nil, fmt.Errorf("%w: %d of the %d copies needed are stored: %v", ErrNoQuorum, count, need, errors.Join(errs...))
	}
	// The results already in are not missing.
	for drained := false; !drained && finished < len(targets); {
		select {
		case res := <-results:
			take(res)
		default:
			drained = true
		}
	}
	for i, p := range targets {
		if !stored[i] {
			missing = append(missing, p)
		}
	}
	if !selfOK {
		missing = append(missing, r.peers.Self())
	}
	return missing, nil
}

// put stores the blob here and on the other replicas. The peers read it from
// a second link to tmp (d.put removes tmp), or from the local copy when that
// link cannot be made.
func (r *replicated) put(tmp string, sums Sums) error {
	sha := sums.SHA256
	src := filepath.Join(filepath.Dir(tmp), tmpPrefix+"peers-"+randomHex())
	if os.Link(tmp, src) != nil {
		src = ""
	}
	localErr := mapErr(r.d.put(tmp, sums))
	open := func() (io.ReadCloser, error) {
		if src != "" {
			return os.Open(src)
		}
		return r.d.open(sha)
	}
	done := func() {
		if src != "" {
			os.Remove(src)
		}
	}
	missing, err := r.fanOut(localErr == nil, func(ctx context.Context, p PeerRef) error {
		return r.peers.Put(ctx, p, r.name, sha, sums.Size, open)
	}, done)
	if err != nil {
		if localErr != nil {
			return fmt.Errorf("%w (local copy: %w)", err, localErr)
		}
		return err
	}
	if len(missing) > 0 {
		r.peers.Queue(r.name, sha, missing)
	}
	return nil
}

func randomHex() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (r *replicated) isBad(sha string, p PeerRef) bool {
	r.badMu.Lock()
	defer r.badMu.Unlock()
	return r.bad[sha+"/"+p.ID]
}

// markBad remembers that p served content not matching sha: reads skip it,
// and its copy is queued for repair.
func (r *replicated) markBad(sha string, p PeerRef) {
	r.badMu.Lock()
	if len(r.bad) >= maxBad {
		clear(r.bad)
	}
	r.bad[sha+"/"+p.ID] = true
	r.badMu.Unlock()
	r.peers.Queue(r.name, sha, []PeerRef{p})
}

// targets are the replicas a write or removal goes to: active then joining.
func (r *replicated) targets() []PeerRef {
	active, joining, _ := r.peers.Targets()
	return slices.Concat(active, joining)
}

// readPeers are the peers a read falls back to: the active ones (a joining
// replica may be incomplete) in Targets order, which lists those whose node
// is live first.
func (r *replicated) readPeers() []PeerRef {
	active, _, _ := r.peers.Targets()
	return slices.Clone(active)
}

// blobPeers are readPeers without those that served blob sha corrupt.
func (r *replicated) blobPeers(sha string) []PeerRef {
	return slices.DeleteFunc(r.readPeers(), func(p PeerRef) bool { return r.isBad(sha, p) })
}

// notFound is the error of a read no peer could answer: the last failure of
// a peer that was not simply missing the object, else ErrNotFound.
func notFound(errs []error) error {
	for _, err := range slices.Backward(errs) {
		if !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return ErrNotFound
}

func (r *replicated) stat(sha string) (Info, error) {
	info, err := r.d.stat(sha)
	if !errors.Is(err, ErrNotFound) {
		return info, err
	}
	var errs []error
	for _, p := range r.blobPeers(sha) {
		info, err := r.peers.Stat(r.ctx, p, r.name, sha)
		if err == nil {
			return info, nil
		}
		errs = append(errs, err)
	}
	return Info{}, notFound(errs)
}

func (r *replicated) open(sha string) (File, error) {
	f, err := r.d.open(sha)
	if !errors.Is(err, ErrNotFound) {
		return f, err
	}
	pf := &peerFile{r: r, sha: sha, cands: r.blobPeers(sha)}
	if err := pf.next(); err != nil {
		return nil, err
	}
	return pf, nil
}

// peerFile is a blob read from a peer: Read streams it, Seek and ReadAt ask
// the peer for a byte range. A stream from the start is hashed as it goes and
// copied to a temp file, which becomes the local copy once the whole blob
// matched its sha256 (read repair); a mismatch fails the read. A blob not
// repaired by Close is queued for the repair to fill. Its methods may be
// called concurrently (ReadAt alongside Read).
type peerFile struct {
	r   *replicated
	sha string

	mu    sync.Mutex // guards everything below
	cands []PeerRef  // the peers to fall back to
	peer  PeerRef    // the peer read from
	size  int64      // fixed once the first peer gave it: Seek has exposed it
	sized bool

	pos     int64
	body    io.ReadCloser // the current stream, nil when none
	bodyPos int64         // the offset of body's next byte
	full    bool          // body started at offset 0: hashed and spooled
	h       hash.Hash
	spool   *os.File // read repair copy of what body yielded, nil when none

	delivered bool // bytes have reached the caller
	verified  bool // a stream from the start was checked against sha
	repaired  bool
	closed    bool
}

// next switches to the next candidate peer that has the blob, streaming it
// from the start.
func (f *peerFile) next() error {
	f.dropBody()
	var errs []error
	for len(f.cands) > 0 {
		p := f.cands[0]
		f.cands = f.cands[1:]
		body, n, err := f.r.peers.Get(f.r.ctx, p, f.r.name, f.sha, "")
		if err == nil && n < 0 {
			body.Close()
			err = fmt.Errorf("replica %s sent no length", p.ID)
		}
		if err == nil && f.sized && n != f.size {
			// The caller may already rely on the size first served (a
			// Content-Length sent): a copy of another size cannot replace it.
			body.Close()
			err = fmt.Errorf("replica %s has %d bytes of blob %s, not the %d already served", p.ID, n, f.sha, f.size)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		f.peer, f.size, f.sized, f.pos = p, n, true, 0
		f.startBody(body, 0)
		return nil
	}
	return notFound(errs)
}

func (f *peerFile) startBody(body io.ReadCloser, at int64) {
	f.body, f.bodyPos, f.full = body, at, at == 0
	if !f.full {
		return
	}
	f.h = sha256.New()
	if f.repaired {
		return
	}
	if sp, err := os.CreateTemp(filepath.Join(f.r.d.root, "tmp"), tmpPrefix+"*"); err == nil {
		f.spool = sp
	}
}

func (f *peerFile) dropBody() {
	if f.body != nil {
		f.body.Close()
		f.body = nil
	}
	f.dropSpool()
}

func (f *peerFile) dropSpool() {
	if f.spool != nil {
		f.spool.Close()
		os.Remove(f.spool.Name())
		f.spool = nil
	}
}

func (f *peerFile) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, os.ErrClosed
	}
	for {
		n, err := f.read(p)
		// Nothing reached the caller yet: a corrupt or failing peer is
		// replaced by the next one.
		if err != nil && err != io.EOF && f.full && !f.delivered {
			if errors.Is(err, ErrDigestMismatch) {
				f.r.markBad(f.sha, f.peer)
			}
			if len(f.cands) > 0 && f.next() == nil {
				continue
			}
		} else if errors.Is(err, ErrDigestMismatch) {
			f.r.markBad(f.sha, f.peer)
		}
		if n > 0 {
			f.delivered = true
		}
		return n, err
	}
}

func (f *peerFile) read(p []byte) (int, error) {
	if f.pos >= f.size {
		if f.size == 0 && f.full && !f.verified { // an empty blob, never read
			if err := f.finish(); err != nil {
				return 0, err
			}
		}
		return 0, io.EOF
	}
	if f.body == nil || f.bodyPos != f.pos {
		f.dropBody()
		rng := "" // from the start: the whole blob, to check and repair
		if f.pos > 0 {
			rng = fmt.Sprintf("bytes=%d-", f.pos)
		}
		body, n, err := f.r.peers.Get(f.r.ctx, f.peer, f.r.name, f.sha, rng)
		if err != nil {
			return 0, err
		}
		if n != f.size-f.pos {
			body.Close()
			return 0, fmt.Errorf("replica %s sent %d bytes from offset %d of a %d byte blob", f.peer.ID, n, f.pos, f.size)
		}
		f.startBody(body, f.pos)
	}
	p = p[:min(int64(len(p)), f.size-f.pos)]
	var n int
	var err error
	if f.full && !f.delivered {
		// Fill p whole: a blob that fits is checked before any of it is
		// handed out.
		n, err = io.ReadFull(f.body, p)
	} else {
		n, err = f.body.Read(p)
	}
	if f.full {
		f.h.Write(p[:n])
		if f.spool != nil {
			if _, werr := f.spool.Write(p[:n]); werr != nil {
				f.dropSpool()
			}
		}
	}
	f.pos += int64(n)
	f.bodyPos += int64(n)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		err = nil
		if f.pos < f.size {
			err = fmt.Errorf("replica %s ended blob %s at byte %d of %d: %w", f.peer.ID, f.sha, f.pos, f.size, io.ErrUnexpectedEOF)
		}
	}
	if err == nil && f.full && f.pos == f.size {
		err = f.finish()
	}
	if err != nil {
		// Hand out none of a failed read: a later Read starts again where
		// the caller is, from a new stream.
		f.pos -= int64(n)
		f.dropBody()
		return 0, err
	}
	return n, nil
}

// finish checks a stream read whole from the start against sha and makes
// its spooled copy the local one.
func (f *peerFile) finish() error {
	f.verified = true
	if got := sum(f.h); got != f.sha {
		f.dropSpool()
		return fmt.Errorf("%w: replica %s sent %d bytes with sha256 %s for blob %s", ErrDigestMismatch, f.peer.ID, f.size, got, f.sha)
	}
	if f.spool == nil || f.repaired {
		return nil
	}
	sp := f.spool
	f.spool = nil
	err := sp.Sync()
	if cerr := sp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(sp.Name())
		return nil // the copy here is queued on Close
	}
	f.repaired = f.r.d.put(sp.Name(), Sums{SHA256: f.sha, Size: f.size}) == nil
	return nil
}

func (f *peerFile) Seek(offset int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += f.pos
	case io.SeekEnd:
		offset += f.size
	default:
		return 0, errors.New("seek: invalid whence")
	}
	if offset < 0 {
		return 0, errors.New("seek: negative position")
	}
	f.pos = offset
	return offset, nil
}

// ReadAt reads a byte range from the peer, which no read repair covers.
func (f *peerFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("readat: negative offset")
	}
	f.mu.Lock()
	peer, size, closed := f.peer, f.size, f.closed
	f.mu.Unlock()
	if closed {
		return 0, os.ErrClosed
	}
	if off >= size {
		return 0, io.EOF
	}
	end := min(off+int64(len(p)), size)
	rng := fmt.Sprintf("bytes=%d-%d", off, end-1)
	body, n, err := f.r.peers.Get(f.r.ctx, peer, f.r.name, f.sha, rng)
	if err != nil {
		return 0, err
	}
	defer body.Close()
	if n != end-off {
		return 0, fmt.Errorf("replica %s sent %d bytes for range %s", peer.ID, n, rng)
	}
	m, err := io.ReadFull(body, p[:end-off])
	if err == nil && end-off < int64(len(p)) {
		err = io.EOF
	}
	return m, err
}

func (f *peerFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	f.dropBody()
	if !f.repaired {
		f.r.peers.Queue(f.r.name, f.sha, []PeerRef{f.r.peers.Self()})
	}
	return nil
}

func (r *replicated) putMeta(key string, data []byte) error {
	localErr := r.d.putMeta(key, data)
	_, err := r.fanOut(localErr == nil, func(ctx context.Context, p PeerRef) error {
		return r.peers.PutMeta(ctx, p, r.name, key, data)
	}, func() {})
	if err != nil && localErr != nil {
		return fmt.Errorf("%w (local copy: %w)", err, mapErr(localErr))
	}
	return err
}

func (r *replicated) getMeta(key string) ([]byte, error) {
	data, err := r.d.getMeta(key)
	if !errors.Is(err, ErrNotFound) {
		return data, err
	}
	var errs []error
	for _, p := range r.readPeers() {
		data, err := r.peers.GetMeta(r.ctx, p, r.name, key)
		if err == nil {
			return data, nil
		}
		errs = append(errs, err)
	}
	return nil, notFound(errs)
}

// listMeta lists the union of the local keys and those of every write target
// whose listing ends without error: a peer that fails adds nothing.
func (r *replicated) listMeta(prefix string, fn func(string) error) error {
	var keys []string
	if err := r.d.listMeta(prefix, func(k string) error { keys = append(keys, k); return nil }); err != nil {
		return err
	}
	targets := r.targets()
	lists := make([][]string, len(targets))
	var wg sync.WaitGroup
	for i, p := range targets {
		wg.Go(func() {
			var got []string
			if r.peers.ListMeta(r.ctx, p, r.name, prefix, func(k string) error { got = append(got, k); return nil }) == nil {
				lists[i] = got
			}
		})
	}
	wg.Wait()
	for _, l := range lists {
		keys = append(keys, l...)
	}
	slices.Sort(keys)
	for _, k := range slices.Compact(keys) {
		if err := fn(k); err != nil {
			return err
		}
	}
	return nil
}

// removeMeta removes the object here and from every write target; a peer
// that cannot be reached keeps its copy.
func (r *replicated) removeMeta(key string) error {
	if err := r.d.removeMeta(key); err != nil {
		return err
	}
	var wg sync.WaitGroup
	for _, p := range r.targets() {
		wg.Go(func() { r.peers.RemoveMeta(r.ctx, p, r.name, key) })
	}
	wg.Wait()
	return nil
}
