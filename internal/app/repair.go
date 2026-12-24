package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"commandcenter/internal/blob"
	"commandcenter/internal/cluster"
	"commandcenter/internal/logsafe"
	"commandcenter/internal/meta"
	"commandcenter/internal/repo"
)

// The repair of this node's replica (cluster.replication): every node fills
// its own disk with the copies it lacks, from the active peers. The backlog
// (replication_backlog) names the copies a write or a read could not leave
// here and is drained every few seconds; the full check compares every blob
// the database references with the local disk, fills what is missing, copies
// the meta objects the peers have and this node lacks, and removes the local
// blobs nothing references (with GCStore's rules). A joining replica becomes
// active after a full check.

var (
	// repairDrainEvery is how often the backlog is drained.
	repairDrainEvery = 2 * time.Second
	// repairJoinDelay is how long after this node saw its replica joining a
	// full check must start for the replica to become active: by then every
	// node's replica list (replicaListMaxAge) sends writes here, and the
	// uploads that chose their targets before the join have ended. A var
	// for tests.
	repairJoinDelay = time.Minute
	// repairRetry is how soon a full check that failed runs again.
	repairRetry = time.Hour
	// repairBackoffMax bounds the wait before a backlog row whose fetch
	// failed is tried again.
	repairBackoffMax = 5 * time.Minute
)

const (
	// repairMinAge is the age a local blob nothing references must reach
	// before the full check removes it: the GC task's.
	repairMinAge = time.Hour
	// repairBatch is how many backlog rows one drain takes.
	repairBatch = 500
	// repairLogMissing bounds the blobs one full check logs as missing.
	repairLogMissing = 20
)

// repairCheck is the outcome of a full check.
type repairCheck struct {
	Started, Finished time.Time
	// Fetched: copies filled from a peer; Removed: unreferenced local blobs
	// removed; Missing: referenced blobs no replica has.
	Fetched, Removed, Missing int
	Err                       error
}

// repairer repairs this node's replica. run is its loop; drainBacklog and
// fullCheck may also be called on their own (tests), not concurrently.
type repairer struct {
	a     *App
	repl  *replication
	rate  *tokenBucket // nil: unlimited
	log   *slog.Logger
	every time.Duration // full check period (cluster.repairEvery)

	mu       sync.Mutex
	last     repairCheck
	checked  bool
	joinSeen time.Time           // when this replica was first seen joining; zero while active
	eligible bool                // a full check without error started repairJoinDelay after joinSeen
	backoff  map[string]rowRetry // backlog rows whose fetch failed, by store/sha
	// lastActive is the number of active replicas activeDropped last saw;
	// -1 before it looked.
	lastActive int
	loop       sync.Once
	stop       context.CancelFunc
	done       chan struct{}
}

type rowRetry struct {
	next time.Time
	wait time.Duration
}

func newRepairer(a *App, repl *replication) *repairer {
	r := &repairer{a: a, repl: repl, log: repl.log, every: time.Duration(a.Config.Cluster.RepairEvery),
		backoff: map[string]rowRetry{}, lastActive: -1, done: make(chan struct{})}
	if mib := a.Config.Cluster.RepairRateMiB; mib > 0 {
		r.rate = newTokenBucket(float64(mib) * (1 << 20))
	}
	return r
}

// start runs the loop until close.
func (r *repairer) start() {
	r.loop.Do(func() {
		ctx, stop := context.WithCancel(context.Background())
		r.stop = stop
		go func() {
			defer close(r.done)
			r.run(ctx)
		}()
	})
}

// close stops the loop and waits for it, cancelling a fetch in progress.
func (r *repairer) close() {
	if r.stop != nil {
		r.stop()
		<-r.done
	}
}

// lastCheck is the last full check's outcome; ok is false before the first
// one ended.
func (r *repairer) lastCheck() (c repairCheck, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last, r.checked
}

// run drains the backlog every repairDrainEvery and runs the full check on
// start, when the replica (re)turns joining, once recovery mode is turned
// off, when fewer replicas are active than before (a decommission: a blob
// whose write quorum counted the removed replica may lack a copy here),
// every cluster.repairEvery, and for a joining replica again once
// repairJoinDelay passed. Only the checks every cluster.repairEvery remove
// unreferenced local blobs; the others fill only. A database restored from
// a backup references none of the blobs uploaded since, and the nodes start
// on it before an operator can turn recovery mode on: the check at start
// must not remove them. A failed check is retried as the same kind.
func (r *repairer) run(ctx context.Context) {
	tick := time.NewTicker(repairDrainEvery)
	defer tick.Stop()
	due := time.Now() // the next full check
	remove := false   // whether it removes: only a scheduled one does
	recovery := false
	for {
		if joining, seen := r.observeJoining(); joining && seen {
			due, remove = time.Now(), false // a replica that turned joining fills at once
		}
		if r.activeDropped() {
			due, remove = time.Now(), false // the copies the removed replica counted for are filled now
		}
		if !time.Now().Before(due) {
			start := time.Now()
			_, _, _, err := r.fullCheck(ctx, remove)
			if ctx.Err() != nil {
				return
			}
			if err != nil && r.every > repairRetry {
				due = start.Add(repairRetry)
			} else {
				due, remove = start.Add(r.every), true
			}
			if !r.joinedAt().IsZero() && !r.isEligible() {
				// Again once the join is old enough (it was seen before
				// start), or not before repairJoinDelay after a failure.
				due, remove = start.Add(repairJoinDelay), false
			}
		}
		if _, err := r.drainBacklog(ctx); err != nil && ctx.Err() == nil {
			r.log.Debug("backlog drain incomplete", "err", logsafe.Err(err))
		}
		if err := r.maybeActivate(ctx); err != nil && ctx.Err() == nil {
			r.log.Warn("could not make this replica active", "err", logsafe.Err(err))
		}
		if rm, err := r.a.DB.LoadRecoveryMode(ctx); err == nil {
			if recovery && !rm.Enabled {
				due, remove = time.Now(), false // what recovery mode kept is filled now, removed when scheduled
			}
			recovery = rm.Enabled
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// selfState is this replica's state in the cached list; ok is false when
// the list lacks it or another node holds it.
func (r *repairer) selfState() (meta.ReplicaState, bool) {
	if r.repl.lost.Load() {
		return "", false
	}
	for _, x := range r.repl.list() {
		if x.ID == r.repl.self {
			return x.State, true
		}
	}
	return "", false
}

// observeJoining records when the replica was first seen joining (seen:
// just now) and forgets it once the replica is not.
func (r *repairer) observeJoining() (joining, seen bool) {
	st, ok := r.selfState()
	joining = ok && st == meta.ReplicaJoining
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case joining && r.joinSeen.IsZero():
		r.joinSeen, r.eligible, seen = time.Now(), false, true
	case !joining:
		r.joinSeen, r.eligible = time.Time{}, false
	}
	return joining, seen
}

// activeDropped reports whether the cached replica list has fewer active
// replicas than when it last looked (not on its first look).
func (r *repairer) activeDropped() bool {
	n := 0
	for _, x := range r.repl.list() {
		if x.State == meta.ReplicaActive {
			n++
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	dropped := r.lastActive >= 0 && n < r.lastActive
	r.lastActive = n
	return dropped
}

func (r *repairer) joinedAt() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.joinSeen
}

func (r *repairer) isEligible() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.eligible
}

// maybeActivate makes a joining replica active once a full check that
// started repairJoinDelay after it was seen joining ended without error and
// the backlog holds nothing for it.
func (r *repairer) maybeActivate(ctx context.Context) error {
	if joining, _ := r.observeJoining(); !joining || !r.isEligible() {
		return nil
	}
	backlog, err := r.a.DB.BacklogLen(ctx)
	if err != nil {
		return err
	}
	if backlog[r.repl.self] > 0 {
		return nil
	}
	// Only from joining and while this node holds it: the cached list may
	// be seconds old, and the replica decommissioned or taken over since.
	ok, err := r.a.DB.ActivateReplica(ctx, r.repl.self, r.repl.node)
	if err != nil {
		return err
	}
	if !ok {
		r.log.Warn("this replica is not joining any more (removed, or held by another node): it is not made active")
		return r.repl.refresh(ctx)
	}
	r.log.Info("this replica holds every referenced blob: it is active and counts toward the write quorum")
	return r.repl.refresh(ctx)
}

// activePeers are the peers repair reads from: the active ones, those whose
// node is live first.
func (r *repairer) activePeers() []blob.PeerRef {
	var alive, rest []blob.PeerRef
	for _, x := range r.repl.list() {
		if x.State != meta.ReplicaActive || x.ID == r.repl.self {
			continue
		}
		p := blob.PeerRef{ID: x.ID, URL: x.AdvertiseURL}
		if x.Alive {
			alive = append(alive, p)
		} else {
			rest = append(rest, p)
		}
	}
	return append(alive, rest...)
}

// repairPass is the peers one drain or full check reads from. A peer that
// could not be reached (no answer: refused, reset, timed out) is skipped
// for the rest of the pass, so that a powered-off or hung peer costs one
// timeout, not one per blob.
type repairPass struct {
	peers []blob.PeerRef
	mu    sync.Mutex
	gone  map[string]bool
}

func (r *repairer) newPass() *repairPass {
	return &repairPass{peers: r.activePeers(), gone: map[string]bool{}}
}

// live are the pass's peers not skipped yet.
func (p *repairPass) live() []blob.PeerRef {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []blob.PeerRef
	for _, x := range p.peers {
		if !p.gone[x.ID] {
			out = append(out, x)
		}
	}
	return out
}

// failed skips peer for the rest of the pass when err says it did not
// answer; ctx done is the caller's, not the peer's, doing.
func (p *repairPass) failed(ctx context.Context, peer blob.PeerRef, err error) {
	if ctx.Err() == nil && cluster.Unreachable(err) {
		p.mu.Lock()
		p.gone[peer.ID] = true
		p.mu.Unlock()
	}
}

// drainBacklog fills the copies the backlog names for this replica and
// returns how many rows it settled: filled, found here already, or no longer
// needed (the store is gone, no peer has the blob, or nothing references it
// for longer than repairMinAge). A row whose fetch failed stays queued and is
// retried after a growing wait.
func (r *repairer) drainBacklog(ctx context.Context) (int, error) {
	items, err := r.a.DB.TakeBacklog(ctx, r.repl.self, repairBatch)
	if err != nil {
		return 0, err
	}
	now := time.Now()
	pass := r.newPass()
	var done []meta.BacklogItem
	var errs []error
	for _, it := range items {
		key := it.Store + "/" + it.SHA256
		r.mu.Lock()
		retry, waiting := r.backoff[key]
		r.mu.Unlock()
		if waiting && now.Before(retry.next) {
			continue
		}
		settled, err := r.drainItem(ctx, pass, it, now)
		if ctx.Err() != nil {
			break
		}
		r.mu.Lock()
		if err != nil {
			retry.wait = min(max(2*retry.wait, repairDrainEvery), repairBackoffMax)
			retry.next = time.Now().Add(retry.wait)
			r.backoff[key] = retry
			errs = append(errs, fmt.Errorf("blob store %s, blob %s: %w", it.Store, it.SHA256, err))
		} else {
			delete(r.backoff, key)
		}
		r.mu.Unlock()
		if settled {
			done = append(done, it)
		}
	}
	if len(items) < repairBatch { // every row seen: forget the waits of rows gone since
		queued := make(map[string]bool, len(items))
		for _, it := range items {
			queued[it.Store+"/"+it.SHA256] = true
		}
		r.mu.Lock()
		for key := range r.backoff {
			if !queued[key] {
				delete(r.backoff, key)
			}
		}
		r.mu.Unlock()
	}
	if err := r.a.DB.DoneBacklog(ctx, done); err != nil {
		return 0, err
	}
	return len(done), errors.Join(errs...)
}

// drainItem settles one backlog row (settled: it can go).
func (r *repairer) drainItem(ctx context.Context, pass *repairPass, it meta.BacklogItem, now time.Time) (settled bool, err error) {
	bs := r.a.Store.StoreByName(it.Store)
	if bs == nil || !bs.Replicated() {
		return true, nil
	}
	lb, ok := bs.LocalBackend()
	if !ok {
		return true, nil
	}
	if info, err := lb.Stat(it.SHA256); err == nil {
		// A row for a copy that is here: the write's answer was lost, or a
		// peer read this copy and found it corrupt. Check it.
		good, n, err := localMatches(lb, it.SHA256)
		if err != nil || good {
			return err == nil, err
		}
		r.log.Warn("this replica's copy of a blob does not match its digest: replacing it from a peer", "blobStore", it.Store, "sha256", it.SHA256)
		// A copy of the size hashed goes (a fetched copy of the same size
		// would dedup against it), unless refreshed or replaced since it
		// was hashed: a peer's write may have put a good copy in its place.
		// Of another size, PutVerified replaces it.
		if n == info.Size {
			if _, err := lb.RemoveIfOlder(it.SHA256, info.ModTime.Add(time.Nanosecond)); err != nil {
				return false, err
			}
		}
	} else if !errors.Is(err, blob.ErrNotFound) {
		return false, err
	}
	if now.Sub(it.Queued) > repairMinAge {
		used, err := r.referenced(ctx, it.Store, it.SHA256)
		if err != nil {
			return false, err
		}
		if !used { // removed meanwhile; an upload is recorded long before this
			return true, nil
		}
	}
	// Fetched, or no peer has it: the full check counts it missing.
	if _, err := r.fetch(ctx, pass, it.Store, lb, it.SHA256, -1); err != nil {
		return false, err
	}
	return true, nil
}

// localMatches reports whether the local copy of blob sha hashes to sha,
// and the bytes it read; a copy gone meanwhile does not match.
func localMatches(lb blob.LocalBackend, sha string) (good bool, n int64, err error) {
	f, err := lb.Open(sha)
	if errors.Is(err, blob.ErrNotFound) {
		return false, -1, nil
	}
	if err != nil {
		return false, 0, err
	}
	defer f.Close()
	h := sha256.New()
	if n, err = io.Copy(h, f); err != nil {
		return false, 0, err
	}
	return hex.EncodeToString(h.Sum(nil)) == sha, n, nil
}

// referenced reports whether an asset in the scope of store (its group's,
// when a member) references blob sha.
func (r *repairer) referenced(ctx context.Context, store, sha string) (bool, error) {
	top := store
	if g := r.a.Store.GroupOf(store); g != "" {
		top = g
	}
	if top == repo.DefaultStore {
		return r.a.DB.BlobInUse(ctx, sha)
	}
	return r.a.DB.BlobInUseInRepos(ctx, sha, r.a.gcScope(top))
}

// fetch copies blob sha of store from the first active peer that has it into
// lb, verified against sha (and size, when not negative). found is false
// when every active peer answered that it has no copy; an error means some
// peer could not be asked or sent a bad copy and none sent a good one.
//
// A local copy of another size is replaced. A local copy of the right size
// is not read back and hashed: the full check finds missing and truncated
// copies, not bit rot.
func (r *repairer) fetch(ctx context.Context, pass *repairPass, store string, lb blob.LocalBackend, sha string, size int64) (found bool, err error) {
	peers := pass.live()
	if len(peers) == 0 {
		return false, errors.New("no reachable active peer to copy from")
	}
	var errs []error
	for _, p := range peers {
		body, n, err := r.repl.Get(ctx, p, store, sha, "")
		if errors.Is(err, blob.ErrNotFound) {
			continue
		}
		pass.failed(ctx, p, err)
		if err == nil && size >= 0 && n != size {
			body.Close()
			err = fmt.Errorf("replica %s has %d bytes of blob %s, not %d", p.ID, n, sha, size)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		err = lb.PutVerified(r.rate.reader(ctx, body), sha, n)
		body.Close()
		if err == nil {
			r.repl.stats.repairedBlobs.Add(1)
			r.repl.stats.repairedBytes.Add(n)
			return true, nil
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		pass.failed(ctx, p, err) // went quiet mid-body
		errs = append(errs, fmt.Errorf("replica %s: %w", p.ID, err))
	}
	if len(errs) > 0 {
		return false, errors.Join(errs...)
	}
	return false, nil
}

// repairTarget is what the full check walks for a top-level store: a
// replicated file store, or a group and its replicated members.
type repairTarget struct {
	name    string
	members []string // the replicated stores holding its blobs
	repos   []string // whose blobs the members should hold
}

// repairTargets are the top-level stores with a replicated store in them.
func (r *repairer) repairTargets() []repairTarget {
	snap := r.a.Registry.Snapshot()
	var out []repairTarget
	for _, name := range r.a.Store.StoreNames() {
		bs := r.a.Store.StoreByName(name)
		if bs == nil || r.a.Store.GroupOf(name) != "" {
			continue // a member is checked with its group
		}
		t := repairTarget{name: name, repos: append(repo.ReposForStore(snap, name), r.a.Store.Moving(name)...)}
		if cfg, ok := bs.Group(); ok {
			for _, m := range cfg.Members {
				if ms := r.a.Store.StoreByName(m.Name); ms != nil && ms.Replicated() {
					t.members = append(t.members, m.Name)
				}
				t.repos = append(t.repos, repo.ReposForStore(snap, m.Name)...)
				t.repos = append(t.repos, r.a.Store.Moving(m.Name)...)
			}
		} else if bs.Replicated() {
			t.members = []string{name}
		}
		if len(t.members) > 0 {
			out = append(out, t)
		}
	}
	return out
}

// fullCheck checks every replicated store against the database: it fills
// the referenced blobs missing here (or of the wrong size) from the active
// peers, copies the meta objects the peers have and this node lacks, and
// with remove, removes the local blobs GCStore would remove, from this node
// only. It keeps the outcome for lastCheck. Then the backlog is drained and a joining
// replica made active, when the check counts for that.
func (r *repairer) fullCheck(ctx context.Context, remove bool) (fetched, removed, missing int, err error) {
	r.observeJoining() // before start: a check counts only if it started after the join was seen
	start := time.Now()
	defer func() {
		r.mu.Lock()
		r.last = repairCheck{Started: start, Finished: time.Now(), Fetched: fetched, Removed: removed, Missing: missing, Err: err}
		r.checked = true
		if err == nil && !r.joinSeen.IsZero() && !start.Before(r.joinSeen.Add(repairJoinDelay)) {
			r.eligible = true
		}
		r.mu.Unlock()
		if err != nil {
			if ctx.Err() == nil {
				r.log.Warn("the full check of this replica did not finish; it runs again later", "fetched", fetched, "removed", removed, "missing", missing, "err", logsafe.Err(err))
			}
			return
		}
		r.log.Info("checked this replica", "fetched", fetched, "removed", removed, "missing", missing, "removals", remove, "duration", time.Since(start).Round(time.Millisecond).String())
		if _, derr := r.drainBacklog(ctx); derr != nil {
			r.log.Debug("backlog drain incomplete", "err", logsafe.Err(derr))
		}
		if aerr := r.maybeActivate(ctx); aerr != nil {
			r.log.Warn("could not make this replica active", "err", logsafe.Err(aerr))
		}
	}()
	// The scope is the stores, groups, moves and repositories every node
	// left, as for the GC task.
	if err := r.a.Registry.Resync(ctx); err != nil {
		return 0, 0, 0, err
	}
	var errs []error
	pass := r.newPass()
	for _, t := range r.repairTargets() {
		f, rm, ms, err := r.checkTarget(ctx, pass, t, remove)
		fetched, removed, missing = fetched+f, removed+rm, missing+ms
		if err != nil {
			errs = append(errs, fmt.Errorf("blob store %s: %w", t.name, err))
		}
		if ctx.Err() != nil {
			break
		}
	}
	return fetched, removed, missing, errors.Join(errs...)
}

// checkTarget is fullCheck for one top-level store.
func (r *repairer) checkTarget(ctx context.Context, pass *repairPass, t repairTarget, remove bool) (fetched, removed, missing int, err error) {
	type member struct {
		name string
		bs   *blob.Store
		lb   blob.LocalBackend
	}
	var members []member
	for _, name := range t.members {
		bs := r.a.Store.StoreByName(name)
		if bs == nil {
			continue
		}
		if lb, ok := bs.LocalBackend(); ok {
			members = append(members, member{name, bs, lb})
		}
	}
	var errs []error
	failed := 0
	// 1. The referenced blobs: on some member here, of the right size.
	err = r.a.DB.StreamBlobsInRepos(ctx, t.repos, func(sha string, size int64) error {
		for _, m := range members {
			if info, err := m.lb.Stat(sha); err == nil && info.Size == size {
				return nil
			}
		}
		found := false
		var ferrs []error
		for _, m := range members {
			ok, err := r.fetch(ctx, pass, m.name, m.lb, sha, size)
			if err != nil {
				ferrs = append(ferrs, err)
			}
			if ok {
				found = true
				break
			}
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case found:
			fetched++
		case len(ferrs) > 0:
			if failed++; failed <= 3 {
				errs = append(errs, fmt.Errorf("blob %s: %w", sha, errors.Join(ferrs...)))
			}
		default:
			if missing++; missing <= repairLogMissing {
				r.log.Error("a referenced blob has no copy on any replica", "blobStore", t.name, "sha256", sha)
			}
		}
		return nil
	})
	if err != nil {
		errs = append(errs, err)
	}
	if failed > 0 {
		errs = append(errs, fmt.Errorf("%d blobs could not be copied from a peer", failed))
	}
	// 2. The meta objects the peers have.
	for _, m := range members {
		if err := r.copyMeta(ctx, pass, m.name, m.lb); err != nil {
			errs = append(errs, fmt.Errorf("meta objects of %s: %w", m.name, err))
		}
	}
	// 3. The local blobs nothing references, by GCStore's rules.
	if remove && ctx.Err() == nil {
		inUse, skip, err := r.a.gcInUse(ctx, t.name, repairMinAge)
		switch {
		case err != nil:
			errs = append(errs, err)
		case !skip: // recovery mode: fill only
			cutoff := time.Now().Add(-repairMinAge)
			for _, m := range members {
				n, _, err := gcWalk(m.bs.LocalOnly(), inUse, cutoff)
				removed += n
				if err != nil {
					errs = append(errs, fmt.Errorf("removing unreferenced blobs of %s: %w", m.name, err))
				}
			}
		}
	}
	return fetched, removed, missing, errors.Join(errs...)
}

// copyMeta copies the meta objects of store that an active peer lists and
// this node lacks (a meta write that missed this node is not queued). Only
// a listing that ended without error counts.
func (r *repairer) copyMeta(ctx context.Context, pass *repairPass, store string, lb blob.LocalBackend) error {
	have := map[string]bool{}
	if err := lb.ListMeta("", func(k string) error { have[k] = true; return nil }); err != nil {
		return err
	}
	var errs []error
	for _, p := range pass.live() {
		var keys []string
		if err := r.repl.ListMeta(ctx, p, store, "", func(k string) error { keys = append(keys, k); return nil }); err != nil {
			pass.failed(ctx, p, err)
			errs = append(errs, fmt.Errorf("replica %s: %w", p.ID, err))
			continue
		}
		for _, k := range keys {
			if have[k] {
				continue
			}
			data, err := r.repl.GetMeta(ctx, p, store, k)
			if errors.Is(err, blob.ErrNotFound) {
				continue // removed since the listing
			}
			pass.failed(ctx, p, err)
			if err == nil {
				err = lb.PutMeta(k, data)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("replica %s, %s: %w", p.ID, k, err))
				if cluster.Unreachable(err) {
					break // the next peers may have the rest
				}
				continue
			}
			have[k] = true
		}
	}
	return errors.Join(errs...)
}

// tokenBucket limits the bytes per second repair reads from the peers.
type tokenBucket struct {
	mu     sync.Mutex
	rate   float64 // bytes per second
	tokens float64 // may go negative: a debt the next reads wait for
	last   time.Time
}

func newTokenBucket(rate float64) *tokenBucket {
	return &tokenBucket{rate: rate, tokens: rate, last: time.Now()}
}

// wait takes n bytes, sleeping for as long as they exceed the bucket.
func (b *tokenBucket) wait(ctx context.Context, n int) error {
	b.mu.Lock()
	now := time.Now()
	b.tokens = min(b.tokens+now.Sub(b.last).Seconds()*b.rate, b.rate) // a burst of one second
	b.last = now
	b.tokens -= float64(n)
	var d time.Duration
	if b.tokens < 0 {
		d = time.Duration(-b.tokens / b.rate * float64(time.Second))
	}
	b.mu.Unlock()
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// reader is rd read at the bucket's rate; rd itself when b is nil.
func (b *tokenBucket) reader(ctx context.Context, rd io.Reader) io.Reader {
	if b == nil {
		return rd
	}
	return &limitedReader{ctx: ctx, r: rd, b: b}
}

type limitedReader struct {
	ctx context.Context
	r   io.Reader
	b   *tokenBucket
}

func (l *limitedReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if n > 0 {
		if werr := l.b.wait(l.ctx, n); werr != nil {
			return n, werr
		}
	}
	return n, err
}
