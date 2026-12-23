package app

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"commandcenter/internal/cluster"
	"commandcenter/internal/logsafe"
	"commandcenter/internal/meta"
	"commandcenter/internal/sysinfo"
	"commandcenter/internal/tasks"
	"commandcenter/internal/ui"
)

// The admin side of blob replication: the counters behind the
// commandcenter_replication_* metrics, the backlog trend the "Blob
// replication" check reads, and ui.Replication over this node's replica.

// backlogSampleEvery is how often the replication loop samples every
// replica's backlog length for the trend (replicationStats.observeBacklog).
const backlogSampleEvery = 30 * time.Second

// replicationStats counts what this process's replica did since it started.
type replicationStats struct {
	quorumFailures atomic.Int64
	repairedBlobs  atomic.Int64
	repairedBytes  atomic.Int64

	mu         sync.Mutex
	writeFail  map[string]int64 // by peer replica
	removeFail map[string]int64
	forwards   map[ui.ForwardKey]int64
	backlog    map[string]backlogTrend // replicas with a backlog
}

// backlogTrend is a replica's backlog length at the last sample and when it
// last shrank (or started).
type backlogTrend struct {
	n     int64
	since time.Time
}

func bump(m *map[string]int64, id string) {
	if *m == nil {
		*m = map[string]int64{}
	}
	(*m)[id]++
}

func (s *replicationStats) peerWriteFailed(id string) {
	s.mu.Lock()
	bump(&s.writeFail, id)
	s.mu.Unlock()
}

func (s *replicationStats) peerRemoveFailed(id string) {
	s.mu.Lock()
	bump(&s.removeFail, id)
	s.mu.Unlock()
}

func (s *replicationStats) forwarded(kind, result string) {
	s.mu.Lock()
	if s.forwards == nil {
		s.forwards = map[ui.ForwardKey]int64{}
	}
	s.forwards[ui.ForwardKey{Kind: kind, Result: result}]++
	s.mu.Unlock()
}

// observeBacklog records the backlog lengths read at now: a replica's
// trend restarts when its backlog shrinks or appears, and ends when it is
// gone.
func (s *replicationStats) observeBacklog(now time.Time, lens map[string]int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.backlog == nil {
		s.backlog = map[string]backlogTrend{}
	}
	for id, n := range lens {
		t, ok := s.backlog[id]
		if !ok || n < t.n {
			t.since = now
		}
		t.n = n
		s.backlog[id] = t
	}
	for id := range s.backlog {
		if lens[id] == 0 {
			delete(s.backlog, id)
		}
	}
}

// backlogSince is when each replica's backlog last shrank or started.
func (s *replicationStats) backlogSince() map[string]time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]time.Time, len(s.backlog))
	for id, t := range s.backlog {
		out[id] = t.since
	}
	return out
}

func copyCounts(m map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (s *replicationStats) counters() ui.ReplicationCounters {
	s.mu.Lock()
	defer s.mu.Unlock()
	fw := make(map[ui.ForwardKey]int64, len(s.forwards))
	for k, v := range s.forwards {
		fw[k] = v
	}
	return ui.ReplicationCounters{PeerWriteFailures: copyCounts(s.writeFail), PeerRemoveFailures: copyCounts(s.removeFail),
		QuorumFailures: s.quorumFailures.Load(), RepairedBlobs: s.repairedBlobs.Load(), RepairedBytes: s.repairedBytes.Load(),
		Forwards: fw}
}

// countForwards counts the requests rt forwards as kind: ok when the owner
// answered, error when it did not.
type countForwards struct {
	rt    http.RoundTripper
	kind  string
	stats *replicationStats
}

func (c countForwards) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.rt.RoundTrip(r)
	result := "ok"
	if err != nil {
		result = "error"
	}
	c.stats.forwarded(c.kind, result)
	return resp, err
}

// forwardKind is the kind of the upload sessions api forwards: the public
// API forwards Docker's chunked uploads, the S3 API its multipart uploads.
func forwardKind(api string) string {
	if api == "s3" {
		return cluster.KindS3
	}
	return cluster.KindDocker
}

// diskFree is the free bytes of the data directory, -1 when unknown.
func (r *replication) diskFree() int64 {
	if _, free, ok := sysinfo.DiskUsage(r.dataDir); ok {
		return int64(free)
	}
	return -1
}

// sampleBacklog reads every replica's backlog length for the trend.
func (r *replication) sampleBacklog(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lens, err := r.db.BacklogLen(ctx)
	if err != nil {
		return err
	}
	r.stats.observeBacklog(time.Now(), lens)
	return nil
}

// replicationAdmin is ui.Replication over the app's replica and repairer.
type replicationAdmin struct{ a *App }

func (x replicationAdmin) ReplicaID() string { return x.a.repl.self }

func (x replicationAdmin) ReplicationStatus(ctx context.Context) (ui.ReplicationStatus, error) {
	r := x.a.repl
	list, err := r.db.ListReplicas(ctx)
	if err != nil {
		return ui.ReplicationStatus{}, err
	}
	lens, err := r.db.BacklogLen(ctx)
	if err != nil {
		return ui.ReplicationStatus{}, err
	}
	r.stats.observeBacklog(time.Now(), lens)
	s := ui.ReplicationStatus{Self: r.self, Lost: r.lost.Load(), Quorum: r.HasQuorum(), Replicas: list,
		Backlog: lens, BacklogSince: r.stats.backlogSince(), Counters: r.stats.counters()}
	if x.a.repair != nil {
		if c, ok := x.a.repair.lastCheck(); ok {
			s.LastCheck = &ui.ReplicaCheck{Started: c.Started, Finished: c.Finished, Fetched: c.Fetched,
				Removed: c.Removed, Missing: c.Missing, Err: c.Err}
		}
	}
	return s, nil
}

// DecommissionReplica removes the replica and re-reads the list, so this
// node stops writing to it at once; the others do within replicaListMaxAge.
func (x replicationAdmin) DecommissionReplica(ctx context.Context, id string) (int, bool, error) {
	r := x.a.repl
	active, changed, err := r.db.DecommissionReplica(ctx, id)
	if err != nil {
		return 0, false, err
	}
	if changed {
		r.log.Warn("decommissioned a replica: it no longer counts toward the write quorum and gets no writes", "decommissioned", id, "active", active)
	}
	if err := r.refresh(ctx); err != nil {
		r.log.Warn("could not re-read the replica list; the next refresh drops the decommissioned replica", "err", logsafe.Err(err))
	}
	return active, changed, nil
}

// ReplicaReady is tasks.BlobReplica's: read now from the database, not the
// cached list.
func (x replicationAdmin) ReplicaReady(ctx context.Context) error {
	r := x.a.repl
	if r.lost.Load() {
		return fmt.Errorf("%w: another node holds replica %s", tasks.ErrReplicaNotReady, r.self)
	}
	list, err := r.db.ListReplicas(ctx)
	if err != nil {
		return err
	}
	state := meta.ReplicaState("unregistered")
	for _, x := range list {
		if x.ID == r.self {
			state = x.State
		}
	}
	if state != meta.ReplicaActive {
		return fmt.Errorf("%w: replica %s is %s, not active; run this on a node whose replica is active", tasks.ErrReplicaNotReady, r.self, state)
	}
	lens, err := r.db.BacklogLen(ctx)
	if err != nil {
		return err
	}
	if n := lens[r.self]; n > 0 {
		return fmt.Errorf("%w: replica %s is owed %d copies (its replication backlog), so its copy of the member may lack blobs; wait until the repair drains the backlog, or run this on another node",
			tasks.ErrReplicaNotReady, r.self, n)
	}
	return nil
}

// GroupBlobs is tasks.BlobReplica's: the blobs of the group's scope as
// GCStore counts it (gcScope).
func (x replicationAdmin) GroupBlobs(ctx context.Context, group string, fn func(sha string, size int64) error) error {
	return x.a.DB.StreamBlobsInRepos(ctx, x.a.gcScope(group), fn)
}
