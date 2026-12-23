package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/meta"
	"commandcenter/internal/repo"
)

func shaOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// uploadEverywhere uploads the bodies to raw-hosted through n and waits until
// every node has each blob; it returns their sha256s.
func uploadEverywhere(t *testing.T, n *replicaNode, nodes []*replicaNode, bodies ...string) []string {
	t.Helper()
	var shas []string
	for i, body := range bodies {
		if st := rawPut(t, n.url, fmt.Sprintf("up/%d.txt", i), body); st != http.StatusCreated {
			t.Fatalf("upload %d: %d", i, st)
		}
		shas = append(shas, shaOf(body))
	}
	for _, m := range nodes {
		for _, sha := range shas {
			waitLocalCopy(t, m, sha)
		}
	}
	return shas
}

func waitLocalCopy(t *testing.T, n *replicaNode, sha string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !hasLocalCopy(t, n, sha); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("node %s never got blob %s", n.app.repl.self, sha)
		}
	}
}

// wipeBlobs empties n's default store on disk.
func wipeBlobs(t *testing.T, n *replicaNode) {
	t.Helper()
	dir := filepath.Join(n.cfg.DataDir, "blobs", "sha256")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// localOrphan writes body to n's own disk only and ages it past an hour.
func localOrphan(t *testing.T, n *replicaNode, body string) string {
	t.Helper()
	sums, err := n.app.Store.StoreByName(repo.DefaultStore).LocalOnly().Write(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	ageBlob(t, n.cfg.DataDir, sums.SHA256)
	return sums.SHA256
}

func backlogOf(t *testing.T, n *replicaNode) int64 {
	t.Helper()
	b, err := n.app.DB.BacklogLen(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return b[n.app.repl.self]
}

func replicaState(t *testing.T, n *replicaNode) meta.ReplicaState {
	t.Helper()
	list, err := n.app.DB.ListReplicas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range list {
		if r.ID == n.app.repl.self {
			return r.State
		}
	}
	t.Fatalf("replica %s is not registered", n.app.repl.self)
	return ""
}

// Uploads while C is down are queued for C; C's drain fills them.
func TestRepairBacklog(t *testing.T) {
	nodes := threeReplicas(t)
	a, c := nodes[0], nodes[2]
	c.down.Store(true)
	var shas []string
	for i := range 3 {
		body := fmt.Sprintf("written while C is down %d", i)
		if st := rawPut(t, a.url, fmt.Sprintf("down/%d.txt", i), body); st != http.StatusCreated {
			t.Fatalf("upload %d: %d", i, st)
		}
		shas = append(shas, shaOf(body))
	}
	if n := backlogOf(t, c); n != 3 {
		t.Fatalf("backlog for C: %d, want 3", n)
	}
	c.down.Store(false)
	n, err := c.app.repair.drainBacklog(context.Background())
	if err != nil || n != 3 {
		t.Fatalf("drain: %d, %v; want 3", n, err)
	}
	for _, sha := range shas {
		if !hasLocalCopy(t, c, sha) {
			t.Fatalf("C lacks %s after the drain", sha)
		}
	}
	if n := backlogOf(t, c); n != 0 {
		t.Fatalf("backlog for C after the drain: %d", n)
	}
}

// A row whose fetch fails stays queued; one for a blob no replica has goes.
func TestRepairBacklogFailures(t *testing.T) {
	nodes := threeReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	ctx := context.Background()
	shas := uploadEverywhere(t, a, nodes, "fetched later")
	wipeBlobs(t, c)
	gone := shaOf("no replica has this")
	if err := c.app.DB.QueueReplication(ctx, []meta.BacklogItem{
		{Store: repo.DefaultStore, SHA256: shas[0], Replica: c.app.repl.self},
		{Store: repo.DefaultStore, SHA256: gone, Replica: c.app.repl.self},
	}); err != nil {
		t.Fatal(err)
	}
	a.down.Store(true)
	b.down.Store(true)
	if n, err := c.app.repair.drainBacklog(ctx); err == nil || n != 0 {
		t.Fatalf("drain with the peers down: %d, %v; want 0 and an error", n, err)
	}
	if n := backlogOf(t, c); n != 2 {
		t.Fatalf("backlog after a failed drain: %d, want 2", n)
	}
	a.down.Store(false)
	b.down.Store(false)
	// Backed off: the next drain right away leaves the rows alone.
	if n, err := c.app.repair.drainBacklog(ctx); err != nil || n != 0 {
		t.Fatalf("drain during the backoff: %d, %v; want 0", n, err)
	}
	c.app.repair.backoff = map[string]rowRetry{}
	if n, err := c.app.repair.drainBacklog(ctx); err != nil || n != 2 {
		t.Fatalf("drain after the backoff: %d, %v; want 2", n, err)
	}
	if !hasLocalCopy(t, c, shas[0]) || hasLocalCopy(t, c, gone) {
		t.Fatal("the drain did not fill the blob the peers have")
	}
}

// A queued copy that is here but corrupt (same size) is replaced.
func TestRepairBacklogReplacesCorrupt(t *testing.T) {
	nodes := threeReplicas(t)
	a, c := nodes[0], nodes[2]
	const body = "the good content"
	sha := uploadEverywhere(t, a, nodes, body)[0]
	p := blobFilePath(c.cfg.DataDir, sha)
	if err := os.WriteFile(p, []byte(strings.ToUpper(body)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.app.DB.QueueReplication(context.Background(), []meta.BacklogItem{{Store: repo.DefaultStore, SHA256: sha, Replica: c.app.repl.self}}); err != nil {
		t.Fatal(err)
	}
	if n, err := c.app.repair.drainBacklog(context.Background()); err != nil || n != 1 {
		t.Fatalf("drain: %d, %v", n, err)
	}
	if got, _ := os.ReadFile(p); string(got) != body {
		t.Fatalf("C's copy %q, want %q", got, body)
	}
}

// A node whose disk lost every blob gets them all back.
func TestRepairFullCheckFillsWipedDisk(t *testing.T) {
	nodes := threeReplicas(t)
	a, c := nodes[0], nodes[2]
	shas := uploadEverywhere(t, a, nodes, "one", "two", "three")
	wipeBlobs(t, c)
	fetched, removed, missing, err := c.app.repair.fullCheck(context.Background(), true)
	if err != nil || fetched != len(shas) || removed != 0 || missing != 0 {
		t.Fatalf("full check: fetched %d, removed %d, missing %d, %v; want %d, 0, 0", fetched, removed, missing, err, len(shas))
	}
	for _, sha := range shas {
		if !hasLocalCopy(t, c, sha) {
			t.Fatalf("C lacks %s", sha)
		}
	}
	last, ok := c.app.repair.lastCheck()
	if !ok || last.Fetched != len(shas) || last.Err != nil || last.Finished.Before(last.Started) {
		t.Fatalf("lastCheck %+v, %v", last, ok)
	}
}

// A local copy of the wrong size (truncated) is replaced.
func TestRepairFullCheckReplacesTruncated(t *testing.T) {
	nodes := threeReplicas(t)
	a, c := nodes[0], nodes[2]
	const body = "complete content"
	sha := uploadEverywhere(t, a, nodes, body)[0]
	p := blobFilePath(c.cfg.DataDir, sha)
	if err := os.WriteFile(p, []byte(body[:5]), 0o644); err != nil {
		t.Fatal(err)
	}
	if fetched, _, _, err := c.app.repair.fullCheck(context.Background(), true); err != nil || fetched != 1 {
		t.Fatalf("full check: fetched %d, %v; want 1", fetched, err)
	}
	if got, _ := os.ReadFile(p); string(got) != body {
		t.Fatalf("C's copy %q, want %q", got, body)
	}
}

// The full check copies meta objects the peers have and this node lacks.
func TestRepairFullCheckCopiesMeta(t *testing.T) {
	nodes := threeReplicas(t)
	a, c := nodes[0], nodes[2]
	if err := a.app.Store.StoreByName(repo.DefaultStore).LocalOnly().PutMeta("repair-test/x", []byte("record")); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := c.app.repair.fullCheck(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	got, err := c.app.Store.StoreByName(repo.DefaultStore).LocalOnly().GetMeta("repair-test/x")
	if err != nil || string(got) != "record" {
		t.Fatalf("C's meta object %q, %v", got, err)
	}
}

// A fourth node on a new disk joins, fills itself and becomes active; the
// write quorum is then 3 of 4.
func TestRepairJoiningBecomesActive(t *testing.T) {
	old := repairJoinDelay
	repairJoinDelay = 0
	t.Cleanup(func() { repairJoinDelay = old })
	nodes := threeReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	shas := uploadEverywhere(t, a, nodes, "before D", "also before D")
	d, err := startReplica(t, a.cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if st := replicaState(t, d); st != meta.ReplicaJoining {
		t.Fatalf("D is %s, want joining", st)
	}
	fetched, _, _, err := d.app.repair.fullCheck(context.Background(), true)
	if err != nil || fetched != len(shas) {
		t.Fatalf("D's full check: fetched %d, %v; want %d", fetched, err, len(shas))
	}
	if st := replicaState(t, d); st != meta.ReplicaActive {
		t.Fatalf("D is %s after its full check, want active", st)
	}
	all := []*replicaNode{a, b, c, d}
	refreshReplicas(t, all...)
	c.down.Store(true) // 3 of 4 active replicas left: writable
	if st := rawPut(t, a.url, "q/three.txt", "three of four"); st != http.StatusCreated {
		t.Fatalf("upload with 3 of 4: %d", st)
	}
	b.down.Store(true) // 2 of 4: below the quorum of 3
	if st := rawPut(t, a.url, "q/two.txt", "two of four"); st != http.StatusServiceUnavailable {
		t.Fatalf("upload with 2 of 4: %d, want 503", st)
	}
}

// A joining replica waits for a full check that started repairJoinDelay
// after it was seen joining; the loop runs that check by itself.
func TestRepairJoiningWaitsForDelay(t *testing.T) {
	oldDelay, oldDrain := repairJoinDelay, repairDrainEvery
	repairJoinDelay, repairDrainEvery = 300*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { repairJoinDelay, repairDrainEvery = oldDelay, oldDrain })
	nodes := threeReplicas(t)
	d, err := startReplica(t, nodes[0].cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := d.app.repair.fullCheck(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if st := replicaState(t, d); st != meta.ReplicaJoining {
		t.Fatalf("D is %s right after joining, want joining", st)
	}
	d.app.repair.start()
	t.Cleanup(d.app.repair.close)
	for deadline := time.Now().Add(10 * time.Second); replicaState(t, d) != meta.ReplicaActive; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("D never became active")
		}
	}
}

// The full check removes an old local blob nothing references, from this
// node only, and keeps the referenced ones.
func TestRepairRemovesUnreferencedLocal(t *testing.T) {
	nodes := threeReplicas(t)
	a, c := nodes[0], nodes[2]
	kept := uploadEverywhere(t, a, nodes, "referenced")[0]
	ageBlob(t, c.cfg.DataDir, kept)
	orphan := localOrphan(t, c, "nothing references this")
	localOrphan(t, a, "nothing references this") // A's copy is A's full check's to remove
	_, removed, _, err := c.app.repair.fullCheck(context.Background(), true)
	if err != nil || removed != 1 {
		t.Fatalf("full check: removed %d, %v; want 1", removed, err)
	}
	if hasLocalCopy(t, c, orphan) {
		t.Fatal("C kept the unreferenced blob")
	}
	if !hasLocalCopy(t, c, kept) {
		t.Fatal("C removed a referenced blob")
	}
	if !hasLocalCopy(t, a, orphan) {
		t.Fatal("C's full check removed A's copy")
	}
}

// The full check at start fills but removes nothing: a database restored
// from a backup references none of the blobs uploaded since, and recovery
// mode is not on yet. The scheduled check after cluster.repairEvery removes.
func TestRepairStartFillsOnly(t *testing.T) {
	oldDrain := repairDrainEvery
	repairDrainEvery = 20 * time.Millisecond
	t.Cleanup(func() { repairDrainEvery = oldDrain })
	nodes := threeReplicas(t)
	a, c := nodes[0], nodes[2]
	kept := uploadEverywhere(t, a, nodes, "referenced")[0]
	if err := os.Remove(filepath.Join(c.cfg.DataDir, "blobs", "sha256", kept[:2], kept[2:4], kept)); err != nil {
		t.Fatal(err)
	}
	orphan := localOrphan(t, c, "nothing references this")
	c.app.repair.every = 500 * time.Millisecond
	c.app.repair.start()
	t.Cleanup(c.app.repair.close)
	check := func(after time.Time) repairCheck {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if last, ok := c.app.repair.lastCheck(); ok && last.Started.After(after) {
				return last
			}
			if time.Now().After(deadline) {
				t.Fatal("no full check ran")
			}
		}
	}
	first := check(time.Time{})
	if first.Err != nil || first.Fetched != 1 || first.Removed != 0 {
		t.Fatalf("check at start: %+v, want 1 fetched and nothing removed", first)
	}
	if !hasLocalCopy(t, c, orphan) || !hasLocalCopy(t, c, kept) {
		t.Fatalf("after the check at start: orphan %v, referenced %v; want both", hasLocalCopy(t, c, orphan), hasLocalCopy(t, c, kept))
	}
	if next := check(first.Started); next.Err != nil || next.Removed != 1 {
		t.Fatalf("scheduled check: %+v, want 1 removed", next)
	}
	if hasLocalCopy(t, c, orphan) || !hasLocalCopy(t, c, kept) {
		t.Fatal("the scheduled check kept the unreferenced blob or removed the referenced one")
	}
}

// A referenced blob no replica has is counted missing; nothing is removed.
func TestRepairMissingEverywhere(t *testing.T) {
	nodes := threeReplicas(t)
	a := nodes[0]
	sha := uploadEverywhere(t, a, nodes, "lost on every disk")[0]
	for _, n := range nodes {
		if err := os.Remove(blobFilePath(n.cfg.DataDir, sha)); err != nil {
			t.Fatal(err)
		}
	}
	kept := localOrphan(t, a, "kept: not old enough")
	if err := os.Chtimes(blobFilePath(a.cfg.DataDir, kept), time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	fetched, removed, missing, err := a.app.repair.fullCheck(context.Background(), true)
	if err != nil || fetched != 0 || removed != 0 || missing != 1 {
		t.Fatalf("full check: fetched %d, removed %d, missing %d, %v; want 0, 0, 1", fetched, removed, missing, err)
	}
	if last, _ := a.app.repair.lastCheck(); last.Missing != 1 {
		t.Fatalf("lastCheck missing %d, want 1", last.Missing)
	}
	if !hasLocalCopy(t, a, kept) {
		t.Fatal("the full check removed a fresh blob")
	}
}

// In recovery mode the full check fills but removes nothing.
func TestRepairRecoveryModeNoDelete(t *testing.T) {
	nodes := threeReplicas(t)
	a, c := nodes[0], nodes[2]
	ctx := context.Background()
	shas := uploadEverywhere(t, a, nodes, "filled in recovery mode")
	wipeBlobs(t, c)
	orphan := localOrphan(t, c, "kept in recovery mode")
	if err := a.app.DB.SetRecoveryMode(ctx, meta.RecoveryMode{Enabled: true, Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	fetched, removed, _, err := c.app.repair.fullCheck(ctx, true)
	if err != nil || fetched != len(shas) || removed != 0 {
		t.Fatalf("full check: fetched %d, removed %d, %v; want %d, 0", fetched, removed, err, len(shas))
	}
	if !hasLocalCopy(t, c, orphan) {
		t.Fatal("the full check removed a blob in recovery mode")
	}
}

// The bucket holds reads to its rate after the first second's burst.
func TestRepairRateLimit(t *testing.T) {
	b := newTokenBucket(64 << 10) // 64 KiB/s
	start := time.Now()
	n, err := io.Copy(io.Discard, b.reader(context.Background(), strings.NewReader(strings.Repeat("x", 96<<10))))
	if err != nil || n != 96<<10 {
		t.Fatal(n, err)
	}
	// 64 KiB pass at once, the other 32 KiB take half a second.
	if d := time.Since(start); d < 400*time.Millisecond || d > 3*time.Second {
		t.Fatalf("96 KiB at 64 KiB/s took %v", d)
	}
	var nilBucket *tokenBucket
	if r := strings.NewReader("x"); nilBucket.reader(context.Background(), r) != r {
		t.Fatal("a nil bucket limits")
	}
}

// A replica decommissioned, or held by another node, after the cached list
// was read is not flipped to active.
func TestRepairActivateOnlyFromJoining(t *testing.T) {
	old := repairJoinDelay
	repairJoinDelay = time.Hour // the full check does not activate by itself
	t.Cleanup(func() { repairJoinDelay = old })
	nodes := threeReplicas(t)
	d, err := startReplica(t, nodes[0].cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, _, _, err := d.app.repair.fullCheck(ctx, true); err != nil {
		t.Fatal(err)
	}
	r := d.app.repair
	eligible := func() {
		r.mu.Lock()
		r.eligible = true
		r.mu.Unlock()
	}

	// Held by another live node by now (taken over in the database, a copy
	// of D's node row its node): no flip.
	db, err := sql.Open("pgx", d.cfg.Database.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const other = "another-node"
	exec(`INSERT INTO nodes(id, hostname, version, schema, started_at, heartbeat_at)
SELECT $1, hostname, version, schema, started_at, heartbeat_at FROM nodes WHERE id = $2`, other, d.app.repl.node)
	t.Cleanup(func() { db.ExecContext(context.Background(), `DELETE FROM nodes WHERE id = $1`, other) })
	exec(`UPDATE replicas SET node_id = $1 WHERE id = $2`, other, d.app.repl.self)
	eligible()
	if err := r.maybeActivate(ctx); err != nil {
		t.Fatal(err)
	}
	if st := replicaState(t, d); st != meta.ReplicaJoining {
		t.Fatalf("D is %s after activation while another node holds it, want joining", st)
	}
	exec(`UPDATE replicas SET node_id = $1 WHERE id = $2`, d.app.repl.node, d.app.repl.self)

	// Decommissioned while the cached list still says joining.
	if err := d.app.DB.SetReplicaState(ctx, d.app.repl.self, meta.ReplicaDecommissioned); err != nil {
		t.Fatal(err)
	}
	eligible()
	if err := r.maybeActivate(ctx); err != nil {
		t.Fatal(err)
	}
	if st := replicaState(t, d); st != meta.ReplicaDecommissioned {
		t.Fatalf("D is %s, want decommissioned", st)
	}
}

// Repair reads from the peers whose node is live first.
func TestRepairPeersAliveFirst(t *testing.T) {
	nodes := threeReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	repl := c.app.repl
	repl.mu.Lock()
	list := append([]meta.Replica(nil), repl.replicas...)
	for i := range list {
		list[i].Alive = list[i].ID != a.app.repl.self
	}
	repl.replicas = list
	repl.mu.Unlock()
	got := c.app.repair.activePeers()
	if len(got) != 2 || got[0].ID != b.app.repl.self || got[1].ID != a.app.repl.self {
		t.Fatalf("peers %v, want B (live) then A", got)
	}
}

// A read missing here falls back to the active peers whose node is live
// first: Targets lists them before the others.
func TestReplicationReadPeersAliveFirst(t *testing.T) {
	nodes := threeReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	repl := c.app.repl
	repl.mu.Lock()
	list := append([]meta.Replica(nil), repl.replicas...)
	for i := range list {
		list[i].Alive = list[i].ID != a.app.repl.self
	}
	// a first in the list, as the oldest replica is.
	for i := range list {
		if list[i].ID == a.app.repl.self {
			list[0], list[i] = list[i], list[0]
		}
	}
	repl.replicas = list
	repl.mu.Unlock()
	active, _, n := repl.Targets()
	if n != 3 || len(active) != 2 || active[0].ID != b.app.repl.self || active[1].ID != a.app.repl.self {
		t.Fatalf("active targets %v (%d active), want B (live) then A", active, n)
	}
}

// A decommission that leaves fewer active replicas has the others fill at
// once: blobs whose quorum counted the removed replica may lack a copy.
func TestRepairActiveDropTriggersFill(t *testing.T) {
	nodes := threeReplicas(t)
	a, c := nodes[0], nodes[2]
	r := c.app.repair
	if r.activeDropped() {
		t.Fatal("the first look reports a drop")
	}
	if r.activeDropped() {
		t.Fatal("a drop without a change")
	}
	if _, _, err := c.app.DB.DecommissionReplica(context.Background(), a.app.repl.self); err != nil {
		t.Fatal(err)
	}
	refreshReplicas(t, c)
	if !r.activeDropped() {
		t.Fatal("the decommission is not seen as a drop")
	}
	if r.activeDropped() {
		t.Fatal("one drop reported twice")
	}
}

// A peer that drops connections costs one try per pass, not one per blob:
// the copies come from the other peer.
func TestRepairSkipsUnreachablePeer(t *testing.T) {
	nodes := threeReplicas(t)
	a, b, c := nodes[0], nodes[1], nodes[2]
	ctx := context.Background()
	shas := uploadEverywhere(t, b, nodes, "p1", "p2", "p3", "p4", "p5")
	first := c.app.repair.activePeers()[0].ID
	bad := a
	if first == b.app.repl.self {
		bad = b
	}
	bad.hang.Store(true)

	wipeBlobs(t, c)
	bad.gets.Store(0)
	start := time.Now()
	fetched, _, _, err := c.app.repair.fullCheck(ctx, true)
	if err != nil || fetched != len(shas) {
		t.Fatalf("full check: fetched %d, %v; want %d", fetched, err, len(shas))
	}
	// One request; the transport retries it once on a reused connection.
	if n := bad.gets.Load(); n > 2 {
		t.Fatalf("the dropping peer was asked for %d blobs in one full check, want one request", n)
	}

	wipeBlobs(t, c)
	var rows []meta.BacklogItem
	for _, sha := range shas {
		rows = append(rows, meta.BacklogItem{Store: repo.DefaultStore, SHA256: sha, Replica: c.app.repl.self})
	}
	if err := c.app.DB.QueueReplication(ctx, rows); err != nil {
		t.Fatal(err)
	}
	bad.gets.Store(0)
	if n, err := c.app.repair.drainBacklog(ctx); err != nil || n != len(shas) {
		t.Fatalf("drain: %d, %v; want %d", n, err, len(shas))
	}
	if n := bad.gets.Load(); n > 2 {
		t.Fatalf("the dropping peer was asked for %d blobs in one drain, want one request", n)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("repair with a dropping peer took %v", d)
	}
}

// A queued copy a crash truncated here does not hash to its sha256: the
// drain removes it (its size is the one it hashed) and fetches the blob
// again from a peer.
func TestRepairBacklogReplacesTruncated(t *testing.T) {
	nodes := threeReplicas(t)
	a, c := nodes[0], nodes[2]
	const body = "the full content"
	sha := uploadEverywhere(t, a, nodes, body)[0]
	p := blobFilePath(c.cfg.DataDir, sha)
	if err := os.WriteFile(p, []byte(body[:4]), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.app.DB.QueueReplication(context.Background(), []meta.BacklogItem{{Store: repo.DefaultStore, SHA256: sha, Replica: c.app.repl.self}}); err != nil {
		t.Fatal(err)
	}
	if n, err := c.app.repair.drainBacklog(context.Background()); err != nil || n != 1 {
		t.Fatalf("drain: %d, %v", n, err)
	}
	if got, _ := os.ReadFile(p); string(got) != body {
		t.Fatalf("C's copy %q, want %q", got, body)
	}
}
