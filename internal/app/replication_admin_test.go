package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/auth"
	"commandcenter/internal/meta"
)

// adminCall sends an admin API request to n as root, with the UI header.
func adminCall(t *testing.T, n *replicaNode, method, path string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, n.url+path, nil)
	req.SetBasicAuth("root", "pw")
	req.Header.Set(auth.UIHeader, "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The replica list, and a decommission: the replica leaves this node's
// write targets at once and gets no copies or backlog; one that would leave
// a single active replica, or this node's own, is refused.
func TestReplicasAPI(t *testing.T) {
	nodes := threeReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	st, body := adminCall(t, a, "GET", "/-/api/replicas")
	var list struct {
		Self     string
		Replicas []struct {
			ID, State string
			Alive     bool
			Backlog   int64
		}
	}
	if err := json.Unmarshal([]byte(body), &list); st != http.StatusOK || err != nil || list.Self != a.app.repl.self || len(list.Replicas) != 3 {
		t.Fatalf("list: %d %s", st, body)
	}
	for _, x := range list.Replicas {
		if x.State != "active" || !x.Alive {
			t.Fatalf("list: %s", body)
		}
	}

	c.down.Store(true)
	if st := rawPut(t, a.url, "before/file.txt", "queued for C"); st != http.StatusCreated {
		t.Fatalf("upload: %d", st)
	}
	if n := backlogOf(t, c); n != 1 {
		t.Fatalf("backlog for C: %d", n)
	}
	st, body = adminCall(t, a, "POST", "/-/api/replicas/"+c.app.repl.self+"/decommission")
	if st != http.StatusOK || !strings.Contains(body, `"active":2`) {
		t.Fatalf("decommission C: %d %s", st, body)
	}
	if n := backlogOf(t, c); n != 0 {
		t.Fatalf("backlog for C after its decommission: %d", n)
	}
	active, joining, count := a.app.repl.Targets()
	if len(active) != 1 || active[0].ID != b.app.repl.self || len(joining) != 0 || count != 2 {
		t.Fatalf("A's targets after the decommission: %v %v %d", active, joining, count)
	}
	c.down.Store(false)
	const after = "written after C left"
	if st := rawPut(t, a.url, "after/file.txt", after); st != http.StatusCreated {
		t.Fatalf("upload after: %d", st)
	}
	if hasLocalCopy(t, c, shaOf(after)) || !hasLocalCopy(t, b, shaOf(after)) {
		t.Fatal("the write went to the decommissioned replica, or not to B")
	}

	st, body = adminCall(t, a, "POST", "/-/api/replicas/"+b.app.repl.self+"/decommission")
	if st != http.StatusConflict || !strings.Contains(body, "at least 2 active replicas must remain") {
		t.Fatalf("decommission B: %d %s", st, body)
	}
	if st, body = adminCall(t, a, "POST", "/-/api/replicas/"+a.app.repl.self+"/decommission"); st != http.StatusConflict {
		t.Fatalf("decommission self: %d %s", st, body)
	}
	if st, _ = adminCall(t, a, "POST", "/-/api/replicas/nope/decommission"); st != http.StatusNotFound {
		t.Fatalf("decommission unknown: %d", st)
	}
	if replicaState(t, b) != meta.ReplicaActive {
		t.Fatal("the refused decommission changed B")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		evs, err := a.app.DB.ListEvents(context.Background(), 10, 0, "cluster.replica.decommission")
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) == 1 && evs[0].Actor == "root" && evs[0].Subject == c.app.repl.self {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("events: %+v", evs)
		}
	}
}

// The counters behind the metrics: a peer that refuses writes, a write
// without quorum, a copy the repair fetched; and the Blob replication check
// of a node whose peers are gone.
func TestReplicationMetrics(t *testing.T) {
	nodes := threeReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	c.down.Store(true)
	if st := rawPut(t, a.url, "one-down.txt", "written while C is down"); st != http.StatusCreated {
		t.Fatalf("upload: %d", st)
	}
	b.down.Store(true)
	if st := rawPut(t, a.url, "two-down.txt", "written while B and C are down"); st != http.StatusServiceUnavailable {
		t.Fatalf("upload without quorum: %d", st)
	}
	b.down.Store(false)
	c.down.Store(false)
	if n, err := c.app.repair.drainBacklog(context.Background()); err != nil || n != 1 {
		t.Fatalf("drain: %d %v", n, err)
	}

	cs := c.app.repl.stats.counters()
	if cs.RepairedBlobs != 1 || cs.RepairedBytes != int64(len("written while C is down")) {
		t.Fatalf("C's repair counters: %+v", cs)
	}
	as := a.app.repl.stats.counters()
	if as.QuorumFailures < 1 || as.PeerWriteFailures[c.app.repl.self] < 2 || as.PeerWriteFailures[b.app.repl.self] < 1 {
		t.Fatalf("A's counters: %+v", as)
	}
	st, body := adminCall(t, a, "GET", "/-/metrics/prometheus")
	for _, want := range []string{
		`commandcenter_replication_replicas{state="active"} 3`,
		"commandcenter_replication_quorum 1",
		fmt.Sprintf("commandcenter_replication_quorum_failures_total %d", as.QuorumFailures),
		fmt.Sprintf(`commandcenter_replication_peer_write_failures_total{replica="%s"} %d`, c.app.repl.self, as.PeerWriteFailures[c.app.repl.self]),
		fmt.Sprintf(`commandcenter_replication_backlog{replica="%s"} 0`, a.app.repl.self),
	} {
		if st != http.StatusOK || !strings.Contains(body, want+"\n") {
			t.Errorf("metrics lack %q", want)
		}
	}

	// B and C gone: no quorum (the ui tests cover each cause on its own).
	stopReplica(b)
	stopReplica(c)
	refreshReplicas(t, a)
	st, body = adminCall(t, a, "GET", "/-/api/status/checks")
	var checks struct {
		Checks []struct {
			Name, Message string
			Healthy       bool
		}
	}
	if err := json.Unmarshal([]byte(body), &checks); st != http.StatusOK || err != nil {
		t.Fatalf("checks: %d %s", st, body)
	}
	for _, x := range checks.Checks {
		if x.Name != "Blob replication" {
			continue
		}
		if x.Healthy || !strings.Contains(x.Message, "no write quorum: 1 of the 3 active replicas are alive, 2 needed") {
			t.Fatalf("Blob replication: %+v", x)
		}
		return
	}
	t.Fatalf("no Blob replication check: %s", body)
}

// A node whose replica list still names a decommissioned replica as a
// write target queues no copy for it; the hourly pass, a backstop, prunes
// a row that got in another way (here, a state set directly).
func TestDecommissionedBacklogStaysEmpty(t *testing.T) {
	nodes := threeReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	ctx := context.Background()
	stale := b.app.repl.list()
	c.down.Store(true)
	if st, body := adminCall(t, a, "POST", "/-/api/replicas/"+c.app.repl.self+"/decommission"); st != http.StatusOK {
		t.Fatalf("decommission C: %d %s", st, body)
	}
	b.app.repl.mu.Lock()
	b.app.repl.replicas = stale // B has not re-read the list yet
	b.app.repl.mu.Unlock()
	if active, _, _ := b.app.repl.Targets(); len(active) != 2 {
		t.Fatalf("B's stale targets: %v", active)
	}
	if st := rawPut(t, b.url, "stale/file.txt", "written by B with a stale list"); st != http.StatusCreated {
		t.Fatalf("upload on B: %d", st)
	}
	if n := backlogOf(t, c); n != 0 {
		t.Fatalf("backlog for the decommissioned C after B's write: %d", n)
	}

	// A row queued, then the state set without DecommissionReplica (which
	// would delete it).
	if err := a.app.DB.QueueReplication(ctx, []meta.BacklogItem{{Store: "default", SHA256: shaOf("x"), Replica: b.app.repl.self}}); err != nil {
		t.Fatal(err)
	}
	if err := a.app.DB.SetReplicaState(ctx, b.app.repl.self, meta.ReplicaDecommissioned); err != nil {
		t.Fatal(err)
	}
	if n := backlogOf(t, b); n != 1 {
		t.Fatalf("backlog for B: %d", n)
	}
	if err := a.app.repl.hourly(ctx); err != nil {
		t.Fatal(err)
	}
	if n := backlogOf(t, b); n != 0 {
		t.Fatalf("backlog for the decommissioned B after the hourly pass: %d", n)
	}
}
