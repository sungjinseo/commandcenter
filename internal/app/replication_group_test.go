package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/meta"
	"commandcenter/internal/tasks"
)

// Blob store groups in replication mode.

// replicaAPI calls n's API as root with the UI header and wants status.
func replicaAPI(t *testing.T, n *replicaNode, method, path, body string, status int) string {
	t.Helper()
	st, out := do(t, method, n.url+path, "root", body, true)
	if st != status {
		t.Fatalf("%s %s: %d, want %d: %s", method, path, st, status, out)
	}
	return out
}

// waitStores waits until every node has the named blob stores open.
func waitStores(t *testing.T, nodes []*replicaNode, names ...string) {
	t.Helper()
	for _, n := range nodes {
		for _, name := range names {
			for deadline := time.Now().Add(10 * time.Second); n.app.Store.StoreByName(name) == nil; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("node %s never opened blob store %q", n.app.repl.self, name)
				}
			}
		}
	}
}

// following runs every node's cache loop until the test ends: they apply
// the blob store changes of the others and answer their syncs.
func following(t *testing.T, nodes []*replicaNode) {
	t.Helper()
	for _, n := range nodes {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); n.app.follow(ctx) }()
		t.Cleanup(func() { cancel(); <-done })
	}
}

// replicatedGroup creates, through a, the file stores m1 and m2, the group g
// of them (writeToFirst: every blob goes to m1) and the raw repository
// raw-g on it, and waits until every node has them.
func replicatedGroup(t *testing.T, nodes []*replicaNode) {
	t.Helper()
	following(t, nodes)
	a := nodes[0]
	replicaAPI(t, a, "POST", "/-/api/blobstores", `{"name":"m1"}`, 201)
	replicaAPI(t, a, "POST", "/-/api/blobstores", `{"name":"m2"}`, 201)
	replicaAPI(t, a, "POST", "/-/api/blobstores", `{"name":"g","type":"group","members":["m1","m2"],"fillPolicy":"writeToFirst"}`, 201)
	replicaAPI(t, a, "POST", "/-/api/repositories", `{"name":"raw-g","format":"raw","type":"hosted","blobStore":"g"}`, 201)
	waitStores(t, nodes, "m1", "m2", "g")
	for _, n := range nodes {
		for _, m := range []string{"m1", "m2"} {
			if !n.app.Store.StoreByName(m).Replicated() {
				t.Fatalf("node %s: %s is not replicated", n.app.repl.self, m)
			}
		}
	}
}

// runGroupRemove runs blobstore.group-remove-member on n.
func runGroupRemove(t *testing.T, n *replicaNode, group, member string) tasks.Outcome {
	t.Helper()
	ctx := context.Background()
	params, _ := json.Marshal(map[string]string{"group": group, "member": member})
	tk, err := n.app.Tasks.Create(ctx, tasks.Def{Name: "rm " + member, Type: tasks.TypeGroupRemove, Schedule: tasks.Manual, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	out, err := n.app.Tasks.RunNow(tk.ID, "root")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// peerOnlyBlob uploads body to raw-g through a and removes a's own copy in
// m1, which the peers' copies of m1 keep.
func peerOnlyBlob(t *testing.T, nodes []*replicaNode, body string) string {
	t.Helper()
	a := nodes[0]
	if st, out := do(t, "PUT", a.url+"/repository/raw-g/x/f.txt", "root", body, false); st != http.StatusCreated {
		t.Fatalf("upload: %d %s", st, out)
	}
	sha := shaOf(body)
	for _, n := range nodes {
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err := n.app.Store.StoreByName("m1").LocalOnly().Stat(sha); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("node %s never got the blob in m1", n.app.repl.self)
			}
		}
	}
	if err := a.app.Store.StoreByName("m1").LocalOnly().Remove(sha); err != nil {
		t.Fatal(err)
	}
	return sha
}

// A blob of member m1 that this node's own copy of m1 lacks, but the peers'
// copies have, is copied to m2 before m1 leaves the group.
func TestReplicationGroupRemoveCopiesPeerOnlyBlob(t *testing.T) {
	nodes := threeReplicas(t)
	a := nodes[0]
	replicatedGroup(t, nodes)
	const body = "only on the peers' copies of m1"
	sha := peerOnlyBlob(t, nodes, body)
	if out := runGroupRemove(t, a, "g", "m1"); out.Result != tasks.ResultOK {
		t.Fatalf("remove m1: %s %v", out.Message, out.Err)
	}
	if cfg, _ := a.app.Store.StoreByName("g").Group(); len(cfg.Members) != 1 || cfg.Members[0].Name != "m2" {
		t.Fatalf("members after the removal: %+v", cfg.Members)
	}
	if _, err := a.app.Store.StoreByName("m2").Stat(sha); err != nil {
		t.Fatalf("m2 lacks the blob: %v", err)
	}
	for _, n := range nodes {
		if st, out := do(t, "GET", n.url+"/repository/raw-g/x/f.txt", "root", "", false); st != http.StatusOK || out != body {
			t.Fatalf("node %s after the removal: %d %q", n.app.repl.self, st, out)
		}
	}
}

// m1 is not dropped from the group without the task while a blob the
// database references is on the peers' copies of m1 only.
func TestReplicationGroupDropMemberSeesPeerCopies(t *testing.T) {
	nodes := threeReplicas(t)
	replicatedGroup(t, nodes)
	peerOnlyBlob(t, nodes, "kept by the peers")
	if out := replicaAPI(t, nodes[0], "PUT", "/-/api/blobstores/g", `{"members":["m2"]}`, 400); !strings.Contains(out, "holds blobs") {
		t.Fatalf("drop m1 without the task: %s", out)
	}
}

// A member's removal, and dropping an empty member, are refused on a node
// whose replica is owed copies: its own copy of the member may lack what
// the decision needs.
func TestReplicationGroupRemoveNeedsReadyReplica(t *testing.T) {
	nodes := threeReplicas(t)
	a := nodes[0]
	replicatedGroup(t, nodes)
	replicaAPI(t, a, "POST", "/-/api/blobstores", `{"name":"m3"}`, 201)
	waitStores(t, nodes, "m3")
	replicaAPI(t, a, "PUT", "/-/api/blobstores/g", `{"members":["m1","m2","m3"]}`, 200)
	ctx := context.Background()
	owed := []meta.BacklogItem{{Store: "m1", SHA256: shaOf("owed"), Replica: a.app.repl.self}}
	if err := a.app.DB.QueueReplication(ctx, owed); err != nil {
		t.Fatal(err)
	}
	if out := replicaAPI(t, a, "PUT", "/-/api/blobstores/g", `{"members":["m1","m2"]}`, 409); !strings.Contains(out, "backlog") {
		t.Fatalf("drop m3 with a backlog: %s", out)
	}
	if out := runGroupRemove(t, a, "g", "m3"); out.Result != tasks.ResultFailed || !strings.Contains(out.Message, "backlog") {
		t.Fatalf("remove m3 with a backlog: %s %s", out.Result, out.Message)
	}
	if err := a.app.DB.DoneBacklog(ctx, owed); err != nil {
		t.Fatal(err)
	}
	replicaAPI(t, a, "PUT", "/-/api/blobstores/g", `{"members":["m1","m2"]}`, 200)
	if cfg, _ := a.app.Store.StoreByName("g").Group(); len(cfg.Members) != 2 {
		t.Fatalf("members: %+v", cfg.Members)
	}
}

// A replicated store converted to a group goes on replicating under its
// member's name: an upload after the convert reaches every replica.
func TestReplicationConvertToGroup(t *testing.T) {
	nodes := threeReplicas(t)
	following(t, nodes)
	a := nodes[0]
	replicaAPI(t, a, "POST", "/-/api/blobstores", `{"name":"old"}`, 201)
	replicaAPI(t, a, "POST", "/-/api/repositories", `{"name":"raw-o","format":"raw","type":"hosted","blobStore":"old"}`, 201)
	waitStores(t, nodes, "old")
	if st, out := do(t, "PUT", a.url+"/repository/raw-o/before.txt", "root", "before the convert", false); st != http.StatusCreated {
		t.Fatalf("upload before: %d %s", st, out)
	}
	replicaAPI(t, a, "POST", "/-/api/blobstores/old/convert-to-group", `{"newMemberName":"old-1"}`, 200)
	waitStores(t, nodes, "old-1")
	for _, n := range nodes {
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, ok := n.app.Store.StoreByName("old").Group(); ok {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("node %s never made old a group", n.app.repl.self)
			}
		}
	}
	const body = "after the convert"
	if st, out := do(t, "PUT", a.url+"/repository/raw-o/after.txt", "root", body, false); st != http.StatusCreated {
		t.Fatalf("upload after: %d %s", st, out)
	}
	for _, n := range nodes {
		if _, err := n.app.Store.StoreByName("old-1").LocalOnly().Stat(shaOf(body)); err != nil {
			t.Fatalf("node %s has no copy in old-1: %v", n.app.repl.self, err)
		}
		for p, want := range map[string]string{"before.txt": "before the convert", "after.txt": body} {
			if st, out := do(t, "GET", n.url+"/repository/raw-o/"+p, "root", "", false); st != http.StatusOK || out != want {
				t.Fatalf("node %s GET %s: %d %q", n.app.repl.self, p, st, out)
			}
		}
	}
}

// Every node sweeps the stale temp files and upload sessions of its own
// disk in the replication loop's hourly pass, not only the leader's tasks.
func TestReplicationHourlySweepsTmp(t *testing.T) {
	nodes := threeReplicas(t)
	ctx := context.Background()
	old := time.Now().Add(-48 * time.Hour)
	var files []string
	for _, n := range nodes {
		tmp := filepath.Join(n.cfg.DataDir, "tmp")
		for _, name := range []string{"up-stale", "ses-stale", "ses-stale.json"} {
			p := filepath.Join(tmp, name)
			if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
			files = append(files, p)
		}
		fresh := filepath.Join(tmp, "up-fresh")
		if err := os.WriteFile(fresh, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := os.Stat(fresh); err != nil {
				t.Errorf("a fresh temp file went: %v", err)
			}
		})
	}
	for _, n := range nodes {
		if err := n.app.repl.hourly(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range files {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", p, err)
		}
	}
}

// An upload the peers refuse with 404 (they do not know the store yet) is
// refused for lack of a quorum: 503, never 404.
func TestReplicationNoQuorumIsNot404(t *testing.T) {
	nodes := threeReplicas(t) // not following: B and C never open the new store
	a := nodes[0]
	replicaAPI(t, a, "POST", "/-/api/blobstores", `{"name":"only-a"}`, 201)
	replicaAPI(t, a, "POST", "/-/api/repositories", `{"name":"raw-a","format":"raw","type":"hosted","blobStore":"only-a"}`, 201)
	st, out := do(t, "PUT", a.url+"/repository/raw-a/f.txt", "root", "no quorum", false)
	if st != http.StatusServiceUnavailable || strings.Contains(out, "unknown store") {
		t.Fatalf("upload: %d %s, want 503 without the peers' answers", st, out)
	}
}
