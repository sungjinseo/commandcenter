package ui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"commandcenter/internal/blob"
	"commandcenter/internal/meta"
)

// Blob replication between nodes (cluster.replication): the replica list,
// decommissioning a replica, the "Blob replication" status check and the
// commandcenter_replication_* metrics. With replication off (Replication
// nil) the API answers 404 and there is neither check nor metric.

// Replication is this node's side of blob replication (the app's replica).
type Replication interface {
	// ReplicaID is this node's replica.
	ReplicaID() string
	// ReplicationStatus reads the replica list and the backlog now.
	ReplicationStatus(ctx context.Context) (ReplicationStatus, error)
	// DecommissionReplica removes replica id for good
	// (meta.DB.DecommissionReplica) and has this node write to the
	// replicas left at once.
	DecommissionReplica(ctx context.Context, id string) (active int, changed bool, err error)
}

// ReplicationStatus is the state of the replicas as this node sees it.
type ReplicationStatus struct {
	Self     string // this node's replica
	Lost     bool   // another live node holds Self: this node does not count it
	Quorum   bool   // enough active replicas are alive for a write
	Replicas []meta.Replica
	Backlog  map[string]int64 // copies queued for each replica that has any
	// BacklogSince is, for each replica with a backlog, when this node
	// last saw it shrink (or start).
	BacklogSince map[string]time.Time
	LastCheck    *ReplicaCheck // this node's last full check; nil before one ended
	Counters     ReplicationCounters
}

// ReplicaCheck is the outcome of a full check of this node's replica.
type ReplicaCheck struct {
	Started, Finished         time.Time
	Fetched, Removed, Missing int
	Err                       error
}

// ReplicationCounters are this process's replication counters.
type ReplicationCounters struct {
	// Failed writes and removals on each peer replica (not counting those
	// cancelled because the write had failed already).
	PeerWriteFailures, PeerRemoveFailures map[string]int64
	QuorumFailures                        int64 // writes refused: too few replicas stored them
	RepairedBlobs, RepairedBytes          int64 // copies the repair fetched from peers
	Forwards                              map[ForwardKey]int64
}

// ForwardKey counts the upload session requests forwarded to the replica
// holding the session: Kind docker or s3, Result ok (the owner answered) or
// error.
type ForwardKey struct{ Kind, Result string }

const (
	// replicaUnreachableAfter is how long an active replica's node may be
	// gone before the check fails: a restart takes less.
	replicaUnreachableAfter = 2 * time.Minute
	// backlogStallAfter is how long a replica's backlog may go without
	// shrinking before the check fails.
	backlogStallAfter = 10 * time.Minute
	// selfBacklogMax is the most copies this node's replica may be owed
	// before the check fails: the repair is not keeping up.
	selfBacklogMax = 10000
)

func (u *UI) replicaRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /-/api/replicas", u.listReplicas)
	mux.HandleFunc("POST /-/api/replicas/{id}/decommission", u.decommissionReplica)
}

const replicationOff = "blob replication is off (cluster.replication)"

// GET /-/api/replicas (an admin or the metrics privilege): every replica,
// decommissioned ones too, oldest first, with its backlog.
func (u *UI) listReplicas(w http.ResponseWriter, r *http.Request) {
	p, ok := requireUser(w, r)
	if !ok {
		return
	}
	if !u.Auth.CanReadMetrics(p) {
		writeError(w, http.StatusForbidden, "admin only")
		return
	}
	if u.Replication == nil {
		writeError(w, http.StatusNotFound, replicationOff)
		return
	}
	s, err := u.Replication.ReplicationStatus(r.Context())
	if err != nil {
		u.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"self": s.Self, "quorum": s.Quorum, "replicas": replicaRows(s)})
}

// replicaRows are the replicas as GET /-/api/replicas and GET /-/api/nodes
// list them.
func replicaRows(s ReplicationStatus) []map[string]any {
	out := make([]map[string]any, 0, len(s.Replicas))
	for _, x := range s.Replicas {
		var free any // null: unknown
		if x.DiskFree >= 0 {
			free = x.DiskFree
		}
		out = append(out, map[string]any{"id": x.ID, "node": x.NodeID, "advertiseURL": x.AdvertiseURL, "state": string(x.State),
			"alive": x.Alive, "lastSeen": rfc3339(x.LastSeen), "createdAt": rfc3339(x.CreatedAt),
			"backlog": s.Backlog[x.ID], "diskFree": free})
	}
	return out
}

// POST /-/api/replicas/{id}/decommission (admin): removes a replica for
// good, as when its disk is lost. A replacement is a node started on a new
// disk: it joins with a replica id of its own.
func (u *UI) decommissionReplica(w http.ResponseWriter, r *http.Request) {
	if !requireAdminInteractive(w, r) || !requireUIHeader(w, r) {
		return
	}
	if u.Replication == nil {
		writeError(w, http.StatusNotFound, replicationOff)
		return
	}
	id := r.PathValue("id")
	if id == u.Replication.ReplicaID() {
		writeError(w, http.StatusConflict, "cannot decommission this node's own replica: stop this node, then decommission it from another one")
		return
	}
	active, changed, err := u.Replication.DecommissionReplica(r.Context(), id)
	switch {
	case errors.Is(err, meta.ErrNotFound):
		writeError(w, http.StatusNotFound, "replica not found")
		return
	case errors.Is(err, meta.ErrTooFewReplicas):
		writeError(w, http.StatusConflict, meta.ErrTooFewReplicas.Error())
		return
	case err != nil:
		u.fail(w, r, err)
		return
	}
	if changed {
		u.emit(r, "cluster.replica.decommission", "", id, fmt.Sprintf("%d active replicas remain", active))
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "state": string(meta.ReplicaDecommissioned), "active": active})
}

// replicationRead is one read of the replication status.
type replicationRead struct {
	s   ReplicationStatus
	err error
}

func (u *UI) readReplication(rctx context.Context) *replicationRead {
	ctx, cancel := context.WithTimeout(rctx, 2*time.Second)
	defer cancel()
	s, err := u.Replication.ReplicationStatus(ctx)
	return &replicationRead{s, err}
}

// checkReplication is the "Blob replication" status check, of repl when
// it is not nil (else read now).
func (u *UI) checkReplication(rctx context.Context, repl *replicationRead) func() (bool, string) {
	return func() (bool, string) {
		if repl == nil {
			repl = u.readReplication(rctx)
		}
		if repl.err != nil {
			return false, "cannot read the replicas: " + repl.err.Error()
		}
		return replicationCheck(repl.s, time.Now())
	}
}

// replicationCheck fails when an active replica's node has been gone for
// replicaUnreachableAfter, a replica's backlog has not shrunk for
// backlogStallAfter, this node's replica is owed more than selfBacklogMax
// copies or is held by another node, the last full check failed or found
// blobs no replica has, or a write has no quorum. It warns while this
// node's replica is joining.
func replicationCheck(s ReplicationStatus, now time.Time) (bool, string) {
	var bad []string
	active, joining, alive := 0, 0, 0
	selfState := meta.ReplicaState("unknown")
	for _, x := range s.Replicas {
		if x.ID == s.Self {
			selfState = x.State
		}
		switch x.State {
		case meta.ReplicaJoining:
			joining++
		case meta.ReplicaActive:
			active++
			if x.Alive {
				alive++
			}
			if gone := now.Sub(x.LastSeen); !x.Alive && x.ID != s.Self && gone > replicaUnreachableAfter {
				bad = append(bad, fmt.Sprintf("replica %s (%s): active but not reachable for %s", x.ID, x.AdvertiseURL, gone.Round(time.Second)))
			}
		}
	}
	for _, x := range s.Replicas {
		n, since := s.Backlog[x.ID], s.BacklogSince[x.ID]
		if x.State == meta.ReplicaDecommissioned || n == 0 || since.IsZero() {
			continue
		}
		if d := now.Sub(since); d >= backlogStallAfter {
			bad = append(bad, fmt.Sprintf("replica %s: its backlog of %d copies has not shrunk for %s", x.ID, n, d.Round(time.Second)))
		}
	}
	self := fmt.Sprintf("replica %s (this node)", s.Self)
	if n := s.Backlog[s.Self]; n > selfBacklogMax {
		bad = append(bad, fmt.Sprintf("%s: its backlog of %d copies is over %d", self, n, selfBacklogMax))
	}
	if s.Lost {
		bad = append(bad, self+": another live node holds it (two nodes on one data directory)")
	}
	if c := s.LastCheck; c != nil && c.Err != nil {
		bad = append(bad, fmt.Sprintf("%s: the last full check failed: %v", self, c.Err))
	} else if c != nil && c.Missing > 0 {
		bad = append(bad, fmt.Sprintf("%s: the last full check found %d referenced blobs no replica has", self, c.Missing))
	}
	need := blob.Quorum(active)
	if !s.Quorum {
		bad = append(bad, fmt.Sprintf("no write quorum: %d of the %d active replicas are alive, %d needed", alive, active, need))
	}
	if len(bad) > 0 {
		return false, strings.Join(bad, "; ")
	}
	msg := fmt.Sprintf("%d active, %d joining replicas (%d active alive, %d needed for a write); this node's replica %s is %s",
		active, joining, alive, need, s.Self, selfState)
	if selfState == meta.ReplicaJoining {
		msg += ": warning, this replica is joining: the full check fills it and it does not count toward the write quorum yet"
	}
	return true, msg
}

// replicationMetrics writes the commandcenter_replication_* families of s.
func replicationMetrics(s ReplicationStatus, p *promWriter) {
	byState := map[meta.ReplicaState]int{}
	alive := 0
	var ids []string // the replicas not decommissioned, oldest first
	for _, x := range s.Replicas {
		byState[x.State]++
		if x.State == meta.ReplicaDecommissioned {
			continue
		}
		ids = append(ids, x.ID)
		if x.Alive {
			alive++
		}
	}
	p.family("commandcenter_replication_replicas", "gauge", "Replicas of the file blob stores by state.")
	for _, st := range []meta.ReplicaState{meta.ReplicaJoining, meta.ReplicaActive, meta.ReplicaDecommissioned} {
		p.sample("commandcenter_replication_replicas", byState[st], "state", string(st))
	}
	p.family("commandcenter_replication_replicas_alive", "gauge", "Replicas not decommissioned whose node is live.")
	p.sample("commandcenter_replication_replicas_alive", alive)
	p.family("commandcenter_replication_quorum", "gauge", "1 when enough active replicas are alive for a write, else 0.")
	p.sample("commandcenter_replication_quorum", boolGauge(s.Quorum))

	// The backlog of each replica, and of a decommissioned one still owed copies.
	backlogIDs := append([]string(nil), ids...)
	for id := range s.Backlog {
		if !slices.Contains(backlogIDs, id) {
			backlogIDs = append(backlogIDs, id)
		}
	}
	sort.Strings(backlogIDs[len(ids):])
	p.family("commandcenter_replication_backlog", "gauge", "Blob copies queued for the replica (replication_backlog).")
	for _, id := range backlogIDs {
		p.sample("commandcenter_replication_backlog", s.Backlog[id], "replica", id)
	}

	c := s.Counters
	p.family("commandcenter_replication_repaired_blobs_total", "counter", "Blob copies this node's repair fetched from other replicas.")
	p.sample("commandcenter_replication_repaired_blobs_total", c.RepairedBlobs)
	p.family("commandcenter_replication_repaired_bytes_total", "counter", "Bytes of those copies.")
	p.sample("commandcenter_replication_repaired_bytes_total", c.RepairedBytes)
	peers := func(name, help string, m map[string]int64) {
		p.family(name, "counter", help)
		for _, id := range ids {
			if id != s.Self {
				p.sample(name, m[id], "replica", id)
			}
		}
	}
	peers("commandcenter_replication_peer_write_failures_total", "Blob and meta writes from this node the replica failed.", c.PeerWriteFailures)
	peers("commandcenter_replication_peer_remove_failures_total", "Blob and meta removals from this node the replica failed.", c.PeerRemoveFailures)
	p.family("commandcenter_replication_quorum_failures_total", "counter", "Writes on this node refused because too few active replicas stored them.")
	p.sample("commandcenter_replication_quorum_failures_total", c.QuorumFailures)

	var last ReplicaCheck
	if s.LastCheck != nil {
		last = *s.LastCheck
	}
	p.family("commandcenter_replication_missing_blobs", "gauge", "Referenced blobs no replica had at this node's last full check.")
	p.sample("commandcenter_replication_missing_blobs", last.Missing)
	p.family("commandcenter_replication_last_check_fetched_blobs", "gauge", "Copies this node's last full check fetched from other replicas.")
	p.sample("commandcenter_replication_last_check_fetched_blobs", last.Fetched)
	p.family("commandcenter_replication_last_check_removed_blobs", "gauge", "Unreferenced local blobs this node's last full check removed.")
	p.sample("commandcenter_replication_last_check_removed_blobs", last.Removed)

	keys := make([]ForwardKey, 0, len(c.Forwards))
	for k := range c.Forwards {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Kind != keys[j].Kind {
			return keys[i].Kind < keys[j].Kind
		}
		return keys[i].Result < keys[j].Result
	})
	p.family("commandcenter_replication_forwarded_requests_total", "counter", "Upload session requests forwarded to the replica that holds the session.")
	for _, k := range keys {
		p.sample("commandcenter_replication_forwarded_requests_total", c.Forwards[k], "kind", k.Kind, "result", k.Result)
	}
}

func boolGauge(b bool) int {
	if b {
		return 1
	}
	return 0
}
