package meta

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/meta/metatest"
)

func compatOf(t *testing.T, db *DB) int {
	t.Helper()
	_, compat, err := readSchema(ctx, db.sql)
	if err != nil {
		t.Fatal(err)
	}
	return compat
}

// liveNode gives node id a row in nodes with a fresh heartbeat, as Join does.
func liveNode(t *testing.T, db *DB, id string) {
	t.Helper()
	if _, err := db.sql.db.Exec(`INSERT INTO nodes(id, hostname, version, schema, started_at, heartbeat_at) VALUES($1, 'h', 'v', $2, 1, `+dbNow+`)`,
		id, schemaVersion); err != nil {
		t.Fatal(err)
	}
}

func TestRegisterReplica(t *testing.T) {
	db := openTest(t)
	if c := compatOf(t, db); c != schemaCompat {
		t.Fatalf("compat before any replica: %d", c)
	}

	// A live node of a schema 9 build blocks the first replica.
	if _, err := db.sql.db.Exec(`INSERT INTO nodes(id, hostname, version, schema, started_at, heartbeat_at) VALUES('old-1', 'h', 'old', 9, 1, ` + dbNow + `)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RegisterReplica(ctx, "r1", "http://a:1", "n1"); err == nil || !strings.Contains(err.Error(), "old-1") {
		t.Fatalf("registration beside a schema 9 node: %v", err)
	}
	if list, err := db.ListReplicas(ctx); err != nil || len(list) != 0 || compatOf(t, db) != schemaCompat {
		t.Fatalf("the refused registration left something: %v, %v, compat %d", list, err, compatOf(t, db))
	}
	if _, err := db.sql.db.Exec(`DELETE FROM nodes`); err != nil {
		t.Fatal(err)
	}

	liveNode(t, db, "n1")
	r, err := db.RegisterReplica(ctx, "r1", "http://a:1", "n1")
	if err != nil {
		t.Fatal(err)
	}
	if r.ID != "r1" || r.AdvertiseURL != "http://a:1" || r.NodeID != "n1" || r.State != ReplicaJoining || !r.Alive ||
		r.LastSeen.IsZero() || r.CreatedAt.IsZero() {
		t.Fatalf("first registration: %+v", r)
	}
	if c := compatOf(t, db); c != 10 {
		t.Fatalf("compat after the first replica: %d", c)
	}

	// The same id from another node: refused while the first one's node row
	// is live, however old the replica row's own heartbeat.
	liveNode(t, db, "n2")
	if _, err := db.sql.db.Exec(`UPDATE replicas SET last_seen = 1`); err != nil {
		t.Fatal(err)
	}
	if list, err := db.ListReplicas(ctx); err != nil || len(list) != 1 || !list[0].Alive {
		t.Fatalf("replica of a live node: %+v, %v", list, err)
	}
	if _, err := db.RegisterReplica(ctx, "r1", "http://b:1", "n2"); !errors.Is(err, ErrReplicaInUse) {
		t.Fatalf("second node, first alive: %v", err)
	}
	// The first node crashed: its row is left, and expires.
	if _, err := db.sql.db.Exec(`UPDATE nodes SET heartbeat_at = `+dbNow+` - $1 WHERE id = 'n1'`, NodeTTL.Milliseconds()+1000); err != nil {
		t.Fatal(err)
	}
	if list, err := db.ListReplicas(ctx); err != nil || list[0].Alive || list[0].NodeID != "n1" {
		t.Fatalf("replica of a stale node: %+v, %v", list, err)
	}
	r2, err := db.RegisterReplica(ctx, "r1", "http://b:1", "n2")
	if err != nil {
		t.Fatal(err)
	}
	if r2.NodeID != "n2" || r2.AdvertiseURL != "http://b:1" || !r2.Alive || !r2.CreatedAt.Equal(r.CreatedAt) {
		t.Fatalf("takeover: %+v", r2)
	}

	// The heartbeat renews only the owner's row.
	if _, err := db.sql.db.Exec(`UPDATE replicas SET last_seen = 1`); err != nil {
		t.Fatal(err)
	}
	if err := db.TouchReplica(ctx, "r1", "n1", -1); !errors.Is(err, ErrReplicaInUse) {
		t.Fatalf("touch by the replaced node: %v", err)
	}
	if list, err := db.ListReplicas(ctx); err != nil || !list[0].LastSeen.Equal(time.UnixMilli(1)) {
		t.Fatalf("the replaced node renewed the row: %+v, %v", list, err)
	}
	if err := db.TouchReplica(ctx, "r1", "n2", -1); err != nil {
		t.Fatal(err)
	}
	if list, err := db.ListReplicas(ctx); err != nil || !list[0].LastSeen.After(time.UnixMilli(1)) {
		t.Fatalf("after touch: %+v, %v", list, err)
	}
	if err := db.TouchReplica(ctx, "nope", "n2", -1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("touch of an unknown replica: %v", err)
	}
}

func TestRegisterReplicaKeepsState(t *testing.T) {
	db := openTest(t)
	if _, err := db.RegisterReplica(ctx, "r1", "http://a:1", "n1"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetReplicaState(ctx, "r1", ReplicaActive); err != nil {
		t.Fatal(err)
	}
	r, err := db.RegisterReplica(ctx, "r1", "http://a:1", "n1")
	if err != nil || r.State != ReplicaActive {
		t.Fatalf("re-registration of an active replica: %+v, %v", r, err)
	}
	if err := db.SetReplicaState(ctx, "r1", ReplicaDecommissioned); err != nil {
		t.Fatal(err)
	}
	_, err = db.RegisterReplica(ctx, "r1", "http://a:1", "n1")
	if want := "replica r1 was removed: start it with an empty data directory"; err == nil || err.Error() != want {
		t.Fatalf("registration of a removed replica: %v", err)
	}
	if err := db.SetReplicaState(ctx, "nope", ReplicaActive); !errors.Is(err, ErrNotFound) {
		t.Fatalf("state of an unknown replica: %v", err)
	}
}

// A clean shutdown removes the node's row, so the next start of the same
// data directory registers at once.
func TestReplicaCleanRestart(t *testing.T) {
	db := openTest(t)
	m, err := db.Join(ctx, "n1", "host", "test", discard())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RegisterReplica(ctx, "r1", "http://a:1", "n1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RegisterReplica(ctx, "r1", "http://a:1", "n2"); !errors.Is(err, ErrReplicaInUse) {
		t.Fatalf("while n1 is joined: %v", err)
	}
	m.Leave(ctx)
	if r, err := db.RegisterReplica(ctx, "r1", "http://a:1", "n2"); err != nil || r.NodeID != "n2" {
		t.Fatalf("after a clean shutdown: %+v, %v", r, err)
	}
}

func TestReleaseReplica(t *testing.T) {
	db := openTest(t)
	liveNode(t, db, "n1")
	if _, err := db.RegisterReplica(ctx, "r1", "http://a:1", "n1"); err != nil {
		t.Fatal(err)
	}
	if err := db.ReleaseReplica(ctx, "r1", "stale"); err != nil {
		t.Fatal(err)
	}
	if list, err := db.ListReplicas(ctx); err != nil || list[0].NodeID != "n1" || !list[0].Alive {
		t.Fatalf("release by another node changed the row: %+v, %v", list, err)
	}
	if err := db.ReleaseReplica(ctx, "r1", "n1"); err != nil {
		t.Fatal(err)
	}
	if list, err := db.ListReplicas(ctx); err != nil || list[0].NodeID != "" || list[0].Alive {
		t.Fatalf("after release: %+v, %v", list, err)
	}
	if _, err := db.RegisterReplica(ctx, "r1", "http://a:1", "n2"); err != nil {
		t.Fatalf("registration of a released replica: %v", err)
	}
}

// An upgrade keeps a compat that was raised above schemaCompat.
func TestUpgradeKeepsRaisedCompat(t *testing.T) {
	target := metatest.URL(t, t.TempDir())
	db, err := Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.RegisterReplica(ctx, "r1", "http://a:1", "n1"); err != nil {
		t.Fatal(err)
	}
	// An older database of the same compat: Open upgrades it again.
	if err := stampSchemaVersion(ctx, db.sql, schemaVersion-1, schemaReplicas); err != nil {
		t.Fatal(err)
	}
	up, err := Open(target)
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	if v, c, err := readSchema(ctx, up.sql); err != nil || v != schemaVersion || c != schemaReplicas {
		t.Fatalf("after the upgrade: schema %d compat %d (%v); want %d compat %d", v, c, err, schemaVersion, schemaReplicas)
	}
}

func TestBacklog(t *testing.T) {
	db := openTest(t)
	old := BacklogItem{Store: "default", SHA256: "cc", Replica: "r1"}
	for _, items := range [][]BacklogItem{
		{old},
		{{Store: "default", SHA256: "bb", Replica: "r1"}, {Store: "default", SHA256: "aa", Replica: "r2"}},
		{{Store: "default", SHA256: "aa", Replica: "r1"}, old}, // old again: still one row
		nil,
	} {
		if err := db.QueueReplication(ctx, items); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond) // distinct queued_at
	}
	lens := func(want map[string]int64) {
		t.Helper()
		if got, err := db.BacklogLen(ctx); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("BacklogLen = %v, %v; want %v", got, err, want)
		}
	}
	lens(map[string]int64{"r1": 3, "r2": 1})

	got, err := db.TakeBacklog(ctx, "r1", 2)
	if err != nil {
		t.Fatal(err)
	}
	var shas []string
	for _, it := range got {
		if it.Store != "default" || it.Replica != "r1" || it.Queued.IsZero() {
			t.Fatalf("item %+v", it)
		}
		shas = append(shas, it.SHA256)
	}
	if !reflect.DeepEqual(shas, []string{"cc", "bb"}) {
		t.Fatalf("taken %v; want the two oldest, cc then bb", shas)
	}
	if err := db.DoneBacklog(ctx, got); err != nil {
		t.Fatal(err)
	}
	lens(map[string]int64{"r1": 1, "r2": 1})
}

func TestUploadSessions(t *testing.T) {
	db := openTest(t)
	t0 := time.UnixMilli(1_700_000_000_000).UTC()
	for _, s := range []UploadSession{
		{ID: "u1", Kind: "docker", Repo: "d", Replica: "r1", Started: t0},
		{ID: "u1", Kind: "s3", Repo: "b", Replica: "r2", Started: t0.Add(time.Hour)},
		{ID: "u2", Kind: "s3", Repo: "b", Replica: "r1", Info: "+k"}, // Started: the database's now
		{ID: "u3", Kind: "s3", Repo: "other", Replica: "r1", Started: t0},
	} {
		if err := db.StartUploadSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if r, err := db.UploadSessionOwner(ctx, "s3", "u1"); err != nil || r != "r2" {
		t.Fatalf("owner: %q, %v", r, err)
	}
	if _, err := db.UploadSessionOwner(ctx, "docker", "u2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("owner of no session: %v", err)
	}
	// The owner's replica row as it is now: no row yet is ErrNotFound.
	if _, err := db.UploadSessionReplica(ctx, "s3", "u1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replica of a session whose replica is not listed: %v", err)
	}
	if _, err := db.RegisterReplica(ctx, "r2", "http://r2", "node-2"); err != nil {
		t.Fatal(err)
	}
	if r, err := db.UploadSessionReplica(ctx, "s3", "u1"); err != nil || r.ID != "r2" || r.AdvertiseURL != "http://r2" || r.Alive {
		t.Fatalf("replica of u1, its node not live: %+v, %v", r, err)
	}
	liveNode(t, db, "node-2")
	if r, err := db.UploadSessionReplica(ctx, "s3", "u1"); err != nil || r.ID != "r2" || !r.Alive || r.State != ReplicaJoining {
		t.Fatalf("replica of u1, its node live: %+v, %v", r, err)
	}
	if _, err := db.UploadSessionReplica(ctx, "docker", "u2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replica of no session: %v", err)
	}
	ids := func(kind, repo string) string {
		t.Helper()
		list, err := db.ListUploadSessions(ctx, kind, repo)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range list {
			if s.Kind != kind || s.Repo != repo || s.Started.IsZero() {
				t.Fatalf("session %+v", s)
			}
			out = append(out, s.ID+"@"+s.Replica+s.Info)
		}
		return strings.Join(out, " ")
	}
	if got := ids("s3", "b"); got != "u1@r2 u2@r1+k" {
		t.Fatalf("s3/b: %q", got)
	}
	if err := db.EndUploadSession(ctx, "s3", "u1"); err != nil {
		t.Fatal(err)
	}
	if got := ids("s3", "b"); got != "u2@r1+k" {
		t.Fatalf("after end: %q", got)
	}
	if got := ids("docker", "d"); got != "u1@r1" {
		t.Fatalf("docker/d: %q", got)
	}
	// docker/u1 and s3/u3 started at t0, s3/u2 now.
	if n, err := db.ExpireUploadSessions(ctx, t0.Add(time.Minute)); err != nil || n != 2 {
		t.Fatalf("expired %d, %v", n, err)
	}
	if got := ids("s3", "b") + ids("docker", "d") + ids("s3", "other"); got != "u2@r1+k" {
		t.Fatalf("after expiry: %q", got)
	}
}

func TestStreamBlobsInRepos(t *testing.T) {
	db := openTest(t)
	page := blobPage
	blobPage = 2
	t.Cleanup(func() { blobPage = page })
	for i, a := range []struct {
		repo, sha string
		size      int64
	}{{"a", "dd", 4}, {"a", "bb", 2}, {"b", "bb", 2}, {"b", "aa", 1}, {"a", "cc", 3}, {"b", "ee", 5}, {"x", "ff", 6}} {
		if err := db.PutAsset(ctx, Asset{Repo: a.repo, Path: fmt.Sprint(i), BlobSHA256: a.sha, Size: a.size}); err != nil {
			t.Fatal(err)
		}
	}
	stream := func(repos []string) (string, error) {
		var out []string
		err := db.StreamBlobsInRepos(ctx, repos, func(sha string, size int64) error {
			out = append(out, fmt.Sprintf("%s:%d", sha, size))
			return nil
		})
		return strings.Join(out, " "), err
	}
	if got, err := stream([]string{"a", "b"}); err != nil || got != "aa:1 bb:2 cc:3 dd:4 ee:5" {
		t.Fatalf("a, b: %q, %v", got, err)
	}
	if got, err := stream(nil); err != nil || got != "" {
		t.Fatalf("no repos: %q, %v", got, err)
	}
	stop := errors.New("stop")
	calls := 0
	err := db.StreamBlobsInRepos(ctx, []string{"a"}, func(string, int64) error { calls++; return stop })
	if !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("an error from fn: %v after %d calls", err, calls)
	}
}

// ActivateReplica flips only a joining replica held by the given node.
func TestActivateReplica(t *testing.T) {
	db := openTest(t)
	for _, id := range []string{"r1", "r2"} {
		if _, err := db.RegisterReplica(ctx, id, "http://"+id, "n1"); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := db.ActivateReplica(ctx, "r1", "other"); err != nil || ok {
		t.Fatalf("activate held by another node: %v, %v; want false", ok, err)
	}
	if ok, err := db.ActivateReplica(ctx, "r1", "n1"); err != nil || !ok {
		t.Fatalf("activate: %v, %v; want true", ok, err)
	}
	if ok, err := db.ActivateReplica(ctx, "r1", "n1"); err != nil || ok {
		t.Fatalf("activate an active replica: %v, %v; want false", ok, err)
	}
	if err := db.SetReplicaState(ctx, "r2", ReplicaDecommissioned); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.ActivateReplica(ctx, "r2", "n1"); err != nil || ok {
		t.Fatalf("activate a decommissioned replica: %v, %v; want false", ok, err)
	}
	list, err := db.ListReplicas(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]ReplicaState{}
	for _, r := range list {
		got[r.ID] = r.State
	}
	if got["r1"] != ReplicaActive || got["r2"] != ReplicaDecommissioned {
		t.Fatalf("states %v", got)
	}
}

// The heartbeat records the replica's free disk space; -1 until it does.
func TestReplicaDiskFree(t *testing.T) {
	db := openTest(t)
	r, err := db.RegisterReplica(ctx, "r1", "http://a:1", "n1")
	if err != nil || r.DiskFree != -1 {
		t.Fatalf("new replica: %+v, %v", r, err)
	}
	if err := db.TouchReplica(ctx, "r1", "n1", 12345); err != nil {
		t.Fatal(err)
	}
	if list, err := db.ListReplicas(ctx); err != nil || list[0].DiskFree != 12345 {
		t.Fatalf("after touch: %+v, %v", list, err)
	}
}

// Decommissioning leaves at least two active replicas, drops the backlog
// queued for the replica and is idempotent.
func TestDecommissionReplica(t *testing.T) {
	db := openTest(t)
	for _, id := range []string{"r1", "r2", "r3", "r4"} {
		if _, err := db.RegisterReplica(ctx, id, "http://"+id, "n-"+id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"r1", "r2", "r3"} {
		if err := db.SetReplicaState(ctx, id, ReplicaActive); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.QueueReplication(ctx, []BacklogItem{{Store: "default", SHA256: "aa", Replica: "r3"},
		{Store: "default", SHA256: "bb", Replica: "r3"}, {Store: "default", SHA256: "aa", Replica: "r1"}}); err != nil {
		t.Fatal(err)
	}
	active, changed, err := db.DecommissionReplica(ctx, "r3")
	if err != nil || active != 2 || !changed {
		t.Fatalf("decommission r3: %d %v %v", active, changed, err)
	}
	if got, err := db.BacklogLen(ctx); err != nil || !reflect.DeepEqual(got, map[string]int64{"r1": 1}) {
		t.Fatalf("backlog after decommission: %v, %v", got, err)
	}
	if active, changed, err := db.DecommissionReplica(ctx, "r3"); err != nil || active != 2 || changed {
		t.Fatalf("again: %d %v %v", active, changed, err)
	}
	// A joining replica goes whatever the count; an active one would leave one.
	if active, changed, err := db.DecommissionReplica(ctx, "r4"); err != nil || active != 2 || !changed {
		t.Fatalf("decommission joining r4: %d %v %v", active, changed, err)
	}
	if _, _, err := db.DecommissionReplica(ctx, "r2"); !errors.Is(err, ErrTooFewReplicas) {
		t.Fatalf("decommission leaving one active: %v", err)
	}
	if list, err := db.ListReplicas(ctx); err != nil || list[1].State != ReplicaActive {
		t.Fatalf("the refused decommission changed r2: %+v, %v", list, err)
	}
	if _, _, err := db.DecommissionReplica(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown replica: %v", err)
	}
}

// A decommissioned replica is owed nothing: a write that still had it as a
// target queues no copy for it, and a row that got in anyway goes with
// PruneDecommissionedBacklog.
func TestBacklogOfDecommissioned(t *testing.T) {
	db := openTest(t)
	for _, id := range []string{"r1", "r2", "r3"} {
		if _, err := db.RegisterReplica(ctx, id, "http://"+id, "n-"+id); err != nil {
			t.Fatal(err)
		}
		if err := db.SetReplicaState(ctx, id, ReplicaActive); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := db.DecommissionReplica(ctx, "r3"); err != nil {
		t.Fatal(err)
	}
	if err := db.QueueReplication(ctx, []BacklogItem{{Store: "default", SHA256: "aa", Replica: "r3"},
		{Store: "default", SHA256: "aa", Replica: "r2"}, {Store: "default", SHA256: "bb", Replica: "unknown"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := db.BacklogLen(ctx); err != nil || !reflect.DeepEqual(got, map[string]int64{"r2": 1, "unknown": 1}) {
		t.Fatalf("backlog: %v, %v", got, err)
	}
	// As a row queued just before the decommission committed.
	if _, err := db.sql.db.Exec(`INSERT INTO replication_backlog(store, sha256, replica, queued_at) VALUES('default', 'cc', 'r3', 1)`); err != nil {
		t.Fatal(err)
	}
	if n, err := db.PruneDecommissionedBacklog(ctx); err != nil || n != 1 {
		t.Fatalf("prune: %d, %v", n, err)
	}
	if got, err := db.BacklogLen(ctx); err != nil || !reflect.DeepEqual(got, map[string]int64{"r2": 1, "unknown": 1}) {
		t.Fatalf("backlog after the prune: %v, %v", got, err)
	}
}
