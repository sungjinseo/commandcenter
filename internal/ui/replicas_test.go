package ui

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"commandcenter/internal/meta"
	"commandcenter/internal/repo/repotest"
)

// fakeReplication is a Replication with a fixed status.
type fakeReplication struct {
	mu       sync.Mutex
	status   ReplicationStatus
	err      error // of DecommissionReplica
	active   int
	changed  bool
	asked    []string
	reads    int // ReplicationStatus calls
	statusFn func() (ReplicationStatus, error)
}

func (f *fakeReplication) ReplicaID() string { return f.status.Self }

func (f *fakeReplication) ReplicationStatus(context.Context) (ReplicationStatus, error) {
	f.mu.Lock()
	f.reads++
	f.mu.Unlock()
	if f.statusFn != nil {
		return f.statusFn()
	}
	return f.status, nil
}

func (f *fakeReplication) DecommissionReplica(_ context.Context, id string) (int, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, id)
	return f.active, f.changed, f.err
}

func threeActive(now time.Time) ReplicationStatus {
	r := func(id string) meta.Replica {
		return meta.Replica{ID: id, AdvertiseURL: "http://" + id + ":8082", NodeID: "node-" + id, State: meta.ReplicaActive,
			LastSeen: now, CreatedAt: now.Add(-time.Hour), Alive: true, DiskFree: 1 << 30}
	}
	return ReplicationStatus{Self: "r1", Quorum: true, Replicas: []meta.Replica{r("r1"), r("r2"), r("r3")},
		Backlog: map[string]int64{}, BacklogSince: map[string]time.Time{}}
}

// GET /-/api/replicas and POST /-/api/replicas/{id}/decommission: who may
// call them, the list and the refusals.
func TestReplicasAPI(t *testing.T) {
	e := newEnv(t, "http://repo.example")
	sink := &repotest.Sink{}
	e.ui.Events = sink

	// Replication off: no such API.
	wantStatus(t, e.get(t, "/-/api/replicas", ""), http.StatusUnauthorized)
	wantStatus(t, e.get(t, "/-/api/replicas", "ci"), http.StatusForbidden)
	wantStatus(t, e.get(t, "/-/api/replicas", "admin"), http.StatusNotFound)
	wantStatus(t, e.admin(t, "POST", "/-/api/replicas/r2/decommission", ""), http.StatusNotFound)

	now := time.Now()
	f := &fakeReplication{status: threeActive(now)}
	f.status.Replicas[2].DiskFree = -1
	f.status.Backlog["r3"] = 7
	e.ui.Replication = f
	wantStatus(t, e.get(t, "/-/api/replicas", "ci"), http.StatusForbidden)
	r := e.get(t, "/-/api/replicas", "admin")
	wantStatus(t, r, http.StatusOK)
	m := r.json(t)
	if m["self"] != "r1" || m["quorum"] != true {
		t.Fatalf("list: %s", r.body)
	}
	list := m["replicas"].([]any)
	if len(list) != 3 {
		t.Fatalf("list: %s", r.body)
	}
	r3 := list[2].(map[string]any)
	if r3["id"] != "r3" || r3["node"] != "node-r3" || r3["advertiseURL"] != "http://r3:8082" || r3["state"] != "active" ||
		r3["alive"] != true || r3["lastSeen"] != rfc3339(now) || r3["backlog"] != float64(7) || r3["diskFree"] != nil {
		t.Fatalf("r3: %v", r3)
	}
	if r1 := list[0].(map[string]any); r1["backlog"] != float64(0) || r1["diskFree"] != float64(1<<30) {
		t.Fatalf("r1: %v", r1)
	}
	// GET /-/api/nodes lists the same replicas.
	if nodes := e.get(t, "/-/api/nodes", "admin").json(t); !reflect.DeepEqual(nodes["replicas"], m["replicas"]) {
		t.Fatalf("nodes: %v", nodes)
	}

	// Decommission: an admin with the UI header, never this node's replica.
	wantStatus(t, e.req(t, "POST", "/-/api/replicas/r2/decommission", "", "ci", nil, true), http.StatusForbidden)
	wantStatus(t, e.req(t, "POST", "/-/api/replicas/r2/decommission", "", "admin", nil, false), http.StatusForbidden)
	r = e.admin(t, "POST", "/-/api/replicas/r1/decommission", "")
	if wantStatus(t, r, http.StatusConflict); !strings.Contains(r.body, "this node's own replica") {
		t.Fatalf("self: %s", r.body)
	}
	f.err = meta.ErrTooFewReplicas
	r = e.admin(t, "POST", "/-/api/replicas/r2/decommission", "")
	if wantStatus(t, r, http.StatusConflict); !strings.Contains(r.body, "at least 2 active replicas must remain") {
		t.Fatalf("too few: %s", r.body)
	}
	f.err = meta.ErrNotFound
	wantStatus(t, e.admin(t, "POST", "/-/api/replicas/nope/decommission", ""), http.StatusNotFound)
	f.err = errors.New("boom")
	wantStatus(t, e.admin(t, "POST", "/-/api/replicas/r2/decommission", ""), http.StatusInternalServerError)
	if evs := sink.Events(); len(evs) != 0 {
		t.Fatalf("events of refused decommissions: %v", evs)
	}

	f.err, f.active, f.changed = nil, 2, true
	r = e.admin(t, "POST", "/-/api/replicas/r3/decommission", "")
	wantStatus(t, r, http.StatusOK)
	if m := r.json(t); m["id"] != "r3" || m["state"] != "decommissioned" || m["active"] != float64(2) {
		t.Fatalf("decommission: %s", r.body)
	}
	evs := sink.Events()
	if len(evs) != 1 || evs[0].Kind != "cluster.replica.decommission" || evs[0].Actor != "admin" || evs[0].Subject != "r3" {
		t.Fatalf("events: %+v", evs)
	}
	// Again: nothing changes, no second event.
	f.changed = false
	wantStatus(t, e.admin(t, "POST", "/-/api/replicas/r3/decommission", ""), http.StatusOK)
	if evs := sink.Events(); len(evs) != 1 {
		t.Fatalf("events after a repeat: %+v", evs)
	}
	if got := strings.Join(f.asked, ","); got != "r2,nope,r2,r3,r3" {
		t.Fatalf("asked: %s", got)
	}
}

// The "Blob replication" check: each failure on its own, with the replica
// it is about, the joining warning, and no check with replication off.
func TestReplicationHealthCheck(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		mutate func(*ReplicationStatus)
		ok     bool
		want   string
	}{
		{"healthy", func(*ReplicationStatus) {}, true, "3 active, 0 joining replicas (3 active alive, 2 needed for a write); this node's replica r1 is active"},
		{"unreachable", func(s *ReplicationStatus) {
			s.Replicas[1].Alive, s.Replicas[1].LastSeen = false, now.Add(-3*time.Minute)
		}, false, "replica r2 (http://r2:8082): active but not reachable for 3m0s"},
		{"briefly unreachable", func(s *ReplicationStatus) {
			s.Replicas[1].Alive, s.Replicas[1].LastSeen = false, now.Add(-time.Minute)
		}, true, ""},
		{"backlog stalled", func(s *ReplicationStatus) {
			s.Backlog["r3"], s.BacklogSince["r3"] = 12, now.Add(-11*time.Minute)
		}, false, "replica r3: its backlog of 12 copies has not shrunk for 11m0s"},
		{"backlog moving", func(s *ReplicationStatus) {
			s.Backlog["r3"], s.BacklogSince["r3"] = 12, now.Add(-time.Minute)
		}, true, ""},
		{"missing", func(s *ReplicationStatus) {
			s.LastCheck = &ReplicaCheck{Finished: now, Missing: 4}
		}, false, "replica r1 (this node): the last full check found 4 referenced blobs no replica has"},
		{"check failed", func(s *ReplicationStatus) {
			s.LastCheck = &ReplicaCheck{Finished: now, Err: errors.New("disk on fire")}
		}, false, "replica r1 (this node): the last full check failed: disk on fire"},
		{"no quorum", func(s *ReplicationStatus) {
			s.Quorum = false
			s.Replicas[1].Alive, s.Replicas[2].Alive = false, false
		}, false, "no write quorum: 1 of the 3 active replicas are alive, 2 needed"},
		{"lost", func(s *ReplicationStatus) {
			s.Lost, s.Quorum = true, false
		}, false, "replica r1 (this node): another live node holds it (two nodes on one data directory)"},
		{"self backlog", func(s *ReplicationStatus) {
			s.Backlog["r1"], s.BacklogSince["r1"] = selfBacklogMax+1, now
		}, false, "replica r1 (this node): its backlog of 10001 copies is over 10000"},
		{"joining", func(s *ReplicationStatus) {
			s.Replicas[0].State = meta.ReplicaJoining
		}, true, "warning, this replica is joining"},
		{"decommissioned down", func(s *ReplicationStatus) {
			s.Replicas[1].State, s.Replicas[1].Alive, s.Replicas[1].LastSeen = meta.ReplicaDecommissioned, false, now.Add(-time.Hour)
			s.Backlog["r2"], s.BacklogSince["r2"] = 3, now.Add(-time.Hour)
		}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := threeActive(now)
			tc.mutate(&s)
			ok, msg := replicationCheck(s, now)
			if ok != tc.ok || !strings.Contains(msg, tc.want) {
				t.Fatalf("got %v %q; want %v containing %q", ok, msg, tc.ok, tc.want)
			}
		})
	}

	e := newEnv(t, "http://repo.example")
	for _, c := range e.get(t, "/-/api/status/checks", "admin").json(t)["checks"].([]any) {
		if c.(map[string]any)["name"] == "Blob replication" {
			t.Fatal("a Blob replication check with replication off")
		}
	}
	f := &fakeReplication{status: threeActive(now)}
	f.status.Quorum = false
	e.ui.Replication = f
	if c := checkByName(t, e.get(t, "/-/api/status/checks", "admin"), "Blob replication"); c["healthy"] != false ||
		!strings.Contains(c["message"].(string), "no write quorum") {
		t.Fatalf("check: %v", c)
	}
	f.statusFn = func() (ReplicationStatus, error) { return ReplicationStatus{}, errors.New("db gone") }
	if c := checkByName(t, e.get(t, "/-/api/status/checks", "admin"), "Blob replication"); c["healthy"] != false ||
		c["message"] != "cannot read the replicas: db gone" {
		t.Fatalf("check without the database: %v", c)
	}
}

// The replication metrics: their names and labels, none with replication
// off.
func TestReplicationMetrics(t *testing.T) {
	e := newEnv(t, "http://repo.example")
	if r := e.get(t, "/-/metrics/prometheus", "admin"); strings.Contains(r.body, "commandcenter_replication_") {
		t.Fatalf("replication metrics with replication off:\n%s", r.body)
	}
	now := time.Now()
	s := threeActive(now)
	s.Replicas[2].State, s.Replicas[2].Alive = meta.ReplicaJoining, false
	s.Backlog["r3"] = 5
	s.LastCheck = &ReplicaCheck{Finished: now, Fetched: 3, Removed: 2, Missing: 1}
	s.Counters = ReplicationCounters{
		PeerWriteFailures:  map[string]int64{"r2": 4},
		PeerRemoveFailures: map[string]int64{"r3": 6},
		QuorumFailures:     2, RepairedBlobs: 9, RepairedBytes: 900,
		Forwards: map[ForwardKey]int64{{Kind: "docker", Result: "ok"}: 8, {Kind: "s3", Result: "error"}: 1},
	}
	f := &fakeReplication{status: s}
	e.ui.Replication = f
	r := e.get(t, "/-/metrics/prometheus", "admin")
	wantStatus(t, r, http.StatusOK)
	if f.reads != 1 {
		t.Errorf("the scrape read the replication status %d times, want once", f.reads)
	}
	for _, want := range []string{
		"# TYPE commandcenter_replication_replicas gauge",
		`commandcenter_replication_replicas{state="active"} 2`,
		`commandcenter_replication_replicas{state="joining"} 1`,
		`commandcenter_replication_replicas{state="decommissioned"} 0`,
		"commandcenter_replication_replicas_alive 2",
		"commandcenter_replication_quorum 1",
		"# TYPE commandcenter_replication_backlog gauge",
		`commandcenter_replication_backlog{replica="r1"} 0`,
		`commandcenter_replication_backlog{replica="r3"} 5`,
		"# TYPE commandcenter_replication_repaired_blobs_total counter",
		"commandcenter_replication_repaired_blobs_total 9",
		"commandcenter_replication_repaired_bytes_total 900",
		"# TYPE commandcenter_replication_peer_write_failures_total counter",
		`commandcenter_replication_peer_write_failures_total{replica="r2"} 4`,
		`commandcenter_replication_peer_write_failures_total{replica="r3"} 0`,
		`commandcenter_replication_peer_remove_failures_total{replica="r3"} 6`,
		"commandcenter_replication_quorum_failures_total 2",
		"# TYPE commandcenter_replication_missing_blobs gauge",
		"commandcenter_replication_missing_blobs 1",
		"commandcenter_replication_last_check_fetched_blobs 3",
		"commandcenter_replication_last_check_removed_blobs 2",
		`commandcenter_replication_forwarded_requests_total{kind="docker",result="ok"} 8`,
		`commandcenter_replication_forwarded_requests_total{kind="s3",result="error"} 1`,
		`commandcenter_health_check{name="Blob replication"} 0`, // missing blobs
	} {
		if !strings.Contains(r.body, want+"\n") {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(r.body, `commandcenter_replication_peer_write_failures_total{replica="r1"}`) {
		t.Error("a peer write failure series for this node's own replica")
	}
}

// A scrape whose read of the replication status fails still answers with
// every other family; the replication families are left out and the
// "Blob replication" check fails.
func TestReplicationMetricsReadFails(t *testing.T) {
	e := newEnv(t, "http://repo.example")
	e.ui.Replication = &fakeReplication{statusFn: func() (ReplicationStatus, error) {
		return ReplicationStatus{}, errors.New("database unreachable")
	}}
	r := e.get(t, "/-/metrics/prometheus", "admin")
	wantStatus(t, r, http.StatusOK)
	if !strings.Contains(r.body, `commandcenter_health_check{name="Blob replication"} 0`+"\n") ||
		!strings.Contains(r.body, "# TYPE commandcenter_health_check gauge\n") {
		t.Fatalf("no failing replication check:\n%s", r.body)
	}
	if strings.Contains(r.body, "commandcenter_replication_") {
		t.Fatalf("replication families from a failed read:\n%s", r.body)
	}
}
