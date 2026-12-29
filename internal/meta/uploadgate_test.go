package meta

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/config"
)

func TestVerdictUpsert(t *testing.T) {
	db := openTest(t)
	t0 := time.UnixMilli(1_700_000_000_000).UTC()
	v := UploadVerdict{Repo: "libs", Path: "a/b/1/b-1.jar", SHA256: "aa", Coordinate: "a:b", Version: "1",
		State: "pending", Reason: "no-evidence", Detail: "remote unavailable", UploadedBy: "dev", Created: t0, Updated: t0}
	if _, err := db.Verdict(ctx, v.Repo, v.Path, v.SHA256); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before put: %v", err)
	}
	if err := db.PutVerdict(ctx, v); err != nil {
		t.Fatal(err)
	}
	if got, err := db.Verdict(ctx, v.Repo, v.Path, v.SHA256); err != nil || got != v {
		t.Fatalf("got %+v %v, want %+v", got, err, v)
	}

	// A second put of the same content (an upload judging it again)
	// replaces the row, its times included.
	next := v
	next.State, next.Reason, next.Detail = "passed", "", ""
	next.Created, next.Updated = t0.Add(time.Hour), t0.Add(time.Hour)
	if err := db.PutVerdict(ctx, next); err != nil {
		t.Fatal(err)
	}
	all, err := db.ListVerdicts(ctx, "", "", 10)
	if err != nil || len(all) != 1 || all[0] != next {
		t.Fatalf("after the second put: %+v %v, want %+v", all, err, next)
	}

	// Other content of the path has a row of its own.
	other := v
	other.SHA256, other.State, other.Reason = "bb", "rejected", "checksum-mismatch"
	if err := db.PutVerdict(ctx, other); err != nil {
		t.Fatal(err)
	}
	if got, err := db.Verdict(ctx, v.Repo, v.Path, "aa"); err != nil || got != next {
		t.Fatalf("aa after bb: %+v %v", got, err)
	}
	if got, err := db.Verdict(ctx, v.Repo, v.Path, "bb"); err != nil || got != other {
		t.Fatalf("bb: %+v %v", got, err)
	}

	// DeleteVerdict removes every content of the path.
	if err := db.DeleteVerdict(ctx, v.Repo, v.Path); err != nil {
		t.Fatal(err)
	}
	for _, sum := range []string{"aa", "bb"} {
		if _, err := db.Verdict(ctx, v.Repo, v.Path, sum); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s after delete: %v", sum, err)
		}
	}

	// Without times, the put is now.
	if err := db.PutVerdict(ctx, UploadVerdict{Repo: "libs", Path: "p", State: "passed"}); err != nil {
		t.Fatal(err)
	}
	if got, err := db.Verdict(ctx, "libs", "p", ""); err != nil || got.Created.IsZero() || got.Updated.IsZero() {
		t.Fatalf("times not set: %+v %v", got, err)
	}
}

// UpdatePendingVerdict and DeletePendingVerdict change a row only while it
// is pending (and, for the delete, unchanged since it was read).
func TestPendingVerdictCAS(t *testing.T) {
	db := openTest(t)
	t0 := time.UnixMilli(1_700_000_000_000).UTC()
	v := UploadVerdict{Repo: "libs", Path: "x.jar", SHA256: "aa", State: "pending", Reason: "no-evidence", Created: t0, Updated: t0}
	if err := db.PutVerdict(ctx, v); err != nil {
		t.Fatal(err)
	}
	// Touch moves only updated_at.
	if err := db.TouchPendingVerdict(ctx, "libs", "x.jar", "aa"); err != nil {
		t.Fatal(err)
	}
	touched, _ := db.Verdict(ctx, "libs", "x.jar", "aa")
	want := v
	want.Updated = touched.Updated
	if !touched.Updated.After(t0) || touched != want {
		t.Fatalf("after touch: %+v", touched)
	}
	// Update sets only the outcome: the upload's columns stay.
	passed := v
	passed.State, passed.Reason, passed.Detail, passed.Updated = "passed", "", "matches", t0.Add(time.Minute)
	if ok, err := db.UpdatePendingVerdict(ctx, UploadVerdict{Repo: "libs", Path: "x.jar", SHA256: "aa", State: "passed",
		Detail: "matches", UploadedBy: "stale", Coordinate: "stale", Updated: passed.Updated}); err != nil || !ok {
		t.Fatalf("update pending: %v %v", ok, err)
	}
	if got, _ := db.Verdict(ctx, "libs", "x.jar", "aa"); got != passed {
		t.Fatalf("after update: %+v, want %+v", got, passed)
	}
	again := passed
	again.State = "rejected"
	if ok, err := db.UpdatePendingVerdict(ctx, again); err != nil || ok {
		t.Fatalf("update of a passed row: %v %v", ok, err)
	}
	if ok, err := db.UpdatePendingVerdict(ctx, UploadVerdict{Repo: "libs", Path: "x.jar", SHA256: "zz", State: "passed"}); err != nil || ok {
		t.Fatalf("update of another content: %v %v", ok, err)
	}

	w := UploadVerdict{Repo: "libs", Path: "y.jar", SHA256: "bb", State: "pending", Created: t0, Updated: t0}
	if err := db.PutVerdict(ctx, w); err != nil {
		t.Fatal(err)
	}
	stale := w
	stale.Updated = t0.Add(-time.Second)
	if ok, err := db.DeletePendingVerdict(ctx, stale); err != nil || ok {
		t.Fatalf("delete of a rewritten row: %v %v", ok, err)
	}
	if ok, err := db.DeletePendingVerdict(ctx, passed); err != nil || ok {
		t.Fatalf("delete of a passed row: %v %v", ok, err)
	}
	if ok, err := db.DeletePendingVerdict(ctx, w); err != nil || !ok {
		t.Fatalf("delete: %v %v", ok, err)
	}
	if _, err := db.Verdict(ctx, "libs", "y.jar", "bb"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

func TestListVerdicts(t *testing.T) {
	db := openTest(t)
	t0 := time.UnixMilli(1_700_000_000_000).UTC()
	for i, v := range []UploadVerdict{
		{Repo: "a", Path: "old", State: "pending"},
		{Repo: "a", Path: "mid", State: "rejected"},
		{Repo: "b", Path: "new", State: "pending"},
	} {
		v.Created = t0.Add(time.Duration(i) * time.Second)
		if err := db.PutVerdict(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		repo, state string
		limit       int
		want        []string
	}{
		{"", "", 10, []string{"new", "mid", "old"}},
		{"a", "", 10, []string{"mid", "old"}},
		{"", "pending", 10, []string{"new", "old"}},
		{"a", "pending", 10, []string{"old"}},
		{"", "", 2, []string{"new", "mid"}},
	} {
		got, err := db.ListVerdicts(ctx, c.repo, c.state, c.limit)
		if err != nil {
			t.Fatal(err)
		}
		var paths []string
		for _, v := range got {
			paths = append(paths, v.Path)
		}
		if !slices.Equal(paths, c.want) {
			t.Errorf("ListVerdicts(%q, %q, %d) = %v, want %v", c.repo, c.state, c.limit, paths, c.want)
		}
	}
}

func TestVerdictsDroppedWithRepository(t *testing.T) {
	db := openTest(t)
	def := config.Repository{Name: "libs", Format: "maven", Type: "hosted", BlobStore: "default"}
	if err := db.CreateRepository(ctx, def); err != nil {
		t.Fatal(err)
	}
	if err := db.PutVerdict(ctx, UploadVerdict{Repo: "libs", Path: "p", State: "passed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeleteRepository(ctx, "libs"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Verdict(ctx, "libs", "p", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after the repository was deleted: %v", err)
	}
}

func TestPendingVerdictsByFormat(t *testing.T) {
	db := openTest(t)
	t0 := time.UnixMilli(1_700_000_000_000).UTC()
	for _, def := range []config.Repository{
		{Name: "m", Format: "maven", Type: "hosted", BlobStore: "default"},
		{Name: "n", Format: "npm", Type: "hosted", BlobStore: "default"},
	} {
		if err := db.CreateRepository(ctx, def); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range []UploadVerdict{
		{Repo: "m", Path: "jar", State: "pending", Updated: t0.Add(time.Second)},
		{Repo: "n", Path: "tgz", State: "pending", Updated: t0},
		{Repo: "n", Path: "done", State: "passed", Updated: t0},
	} {
		if err := db.PutVerdict(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := db.PendingVerdicts(ctx, "npm", 10); err != nil || len(got) != 1 || got[0].Path != "tgz" {
		t.Fatalf("npm: %+v %v", got, err)
	}
	// All formats, least recently judged first, so a limit starves none.
	if got, err := db.PendingVerdicts(ctx, "", 10); err != nil || len(got) != 2 || got[0].Path != "tgz" || got[1].Path != "jar" {
		t.Fatalf("all: %+v %v", got, err)
	}
	if got, err := db.PendingVerdicts(ctx, "", 1); err != nil || len(got) != 1 || got[0].Path != "tgz" {
		t.Fatalf("limit: %+v %v", got, err)
	}
}

func TestUpstreamChecksumConflicts(t *testing.T) {
	db := openTest(t)
	t0 := time.UnixMilli(1_700_000_000_000).UTC()
	c := UpstreamChecksum{Format: "maven", Path: "a/b/1/b-1.jar", SHA1: "11", SHA256: "22", SHA512: "33",
		Coordinate: "a:b", Version: "1", Bundle: "first", Imported: t0}
	put := func(wantAdded, wantSame int, wantConflicts []string, rows ...UpstreamChecksum) {
		t.Helper()
		added, same, conflicts, err := db.PutUpstreamChecksums(ctx, rows)
		if err != nil || added != wantAdded || same != wantSame || !slices.Equal(conflicts, wantConflicts) {
			t.Fatalf("put %+v: added %d same %d conflicts %q %v, want %d %d %q",
				rows, added, same, conflicts, err, wantAdded, wantSame, wantConflicts)
		}
	}
	if _, err := db.UpstreamChecksum(ctx, c.Format, c.Path); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before put: %v", err)
	}
	put(1, 0, nil, c)
	put(0, 1, nil, c)

	other := c
	other.SHA256, other.Bundle = "99", "second"
	put(0, 0, []string{c.Path}, other)

	// Fewer checksums that agree are the same file; none in common cannot
	// be told to be.
	put(0, 1, nil, UpstreamChecksum{Format: c.Format, Path: c.Path, SHA1: "11"})
	put(1, 0, nil, UpstreamChecksum{Format: "pypi", Path: "x", SHA1: "11"})
	put(0, 0, []string{"x"}, UpstreamChecksum{Format: "pypi", Path: "x", SHA256: "22"})

	if got, err := db.UpstreamChecksum(ctx, c.Format, c.Path); err != nil || got != c {
		t.Fatalf("stored %+v %v, want the first %+v", got, err, c)
	}

	// The key is (format, path), and rows of one call see each other.
	npm, clash := c, c
	npm.Format = "npm"
	clash.Format, clash.SHA1 = "npm", "44"
	put(1, 0, []string{c.Path}, npm, clash)
}

// Every write of a hosted repository with its firewall enabled raises
// compat, in its transaction: while a schema 10 build runs, it is refused.
func TestRepositoryWritesRaiseCompat(t *testing.T) {
	gated := config.Repository{Name: "gated", Format: "npm", Type: "hosted", Firewall: &config.Firewall{Enabled: true}}
	plain := config.Repository{Name: "gated", Format: "npm", Type: "hosted", Firewall: &config.Firewall{}}
	proxy := config.Repository{Name: "prx", Format: "npm", Type: "proxy", Remote: "https://r.example/", Firewall: &config.Firewall{Enabled: true}}
	for _, c := range []struct {
		name  string
		setup []config.Repository
		write func(*DB) error
	}{
		{"import", nil, func(db *DB) error {
			_, err := db.ImportRepositories(ctx, []config.Repository{proxy, gated})
			return err
		}},
		{"create", nil, func(db *DB) error { return db.CreateRepository(ctx, gated) }},
		{"update", []config.Repository{plain, proxy}, func(db *DB) error { return db.UpdateRepository(ctx, gated) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := openTest(t)
			for _, d := range c.setup {
				if err := db.CreateRepository(ctx, d); err != nil {
					t.Fatal(err)
				}
			}
			if got := compatOf(t, db); got != schemaCompat {
				t.Fatalf("compat after a disabled hosted firewall and a proxy's: %d", got)
			}
			if _, err := db.sql.db.Exec(`INSERT INTO nodes(id, hostname, version, schema, started_at, heartbeat_at) VALUES('old-1', 'h', 'old', 10, 1, ` + dbNow + `)`); err != nil {
				t.Fatal(err)
			}
			if err := c.write(db); err == nil || !strings.Contains(err.Error(), "node old-1 runs a build of schema 10") {
				t.Fatalf("beside a schema 10 node: %v", err)
			}
			if defs, _ := db.ListRepositories(ctx); slices.ContainsFunc(defs, func(d config.Repository) bool { return d.Type == "hosted" && d.Firewall.Enabled }) {
				t.Fatalf("stored beside a schema 10 node: %+v", defs)
			}
			if _, err := db.sql.db.Exec(`DELETE FROM nodes`); err != nil {
				t.Fatal(err)
			}
			if err := c.write(db); err != nil {
				t.Fatal(err)
			}
			if got := compatOf(t, db); got != schemaUploadGate {
				t.Fatalf("compat: %d", got)
			}
		})
	}
}

// Deleting a file deletes the verdict of its content, at commit: unless
// the transaction stored that content at the path again (an upload that
// replaces a file deletes it first). The verdicts of other content at the
// path stay.
func TestVerdictGoesWithItsFile(t *testing.T) {
	db := openTest(t)
	put := func(path, sum, state string) {
		t.Helper()
		if err := db.PutVerdict(ctx, UploadVerdict{Repo: "libs", Path: path, SHA256: sum, State: state}); err != nil {
			t.Fatal(err)
		}
	}
	has := func(path, sum string) bool {
		t.Helper()
		_, err := db.Verdict(ctx, "libs", path, sum)
		if err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		return err == nil
	}
	for _, p := range []string{"a.jar", "b.jar", "c.jar"} {
		if err := db.PutAsset(ctx, Asset{Repo: "libs", Path: p, BlobSHA256: "aa", Size: 1}); err != nil {
			t.Fatal(err)
		}
		put(p, "aa", "pending")
	}
	put("a.jar", "bb", "pending") // another upload of a.jar, being stored

	if err := db.DeleteAsset(ctx, "libs", "a.jar"); err != nil {
		t.Fatal(err)
	}
	if has("a.jar", "aa") || !has("a.jar", "bb") {
		t.Fatalf("after deleting a.jar: aa %v (want gone), bb %v (want kept)", has("a.jar", "aa"), has("a.jar", "bb"))
	}

	// Deleted and stored again in one transaction: the verdict stays.
	if err := db.Tx(ctx, func(tx *Tx) error {
		if _, err := tx.DeleteAsset(ctx, "libs", "b.jar"); err != nil {
			return err
		}
		return tx.PutAsset(ctx, Asset{Repo: "libs", Path: "b.jar", BlobSHA256: "aa", Size: 1})
	}); err != nil {
		t.Fatal(err)
	}
	if !has("b.jar", "aa") {
		t.Fatal("the verdict of b.jar went though its content is stored again")
	}

	// A cleanup's delete too.
	if err := db.Tx(ctx, func(tx *Tx) error {
		_, _, err := tx.DeleteUnusedAssets(ctx, "libs", []string{"c.jar"}, time.Now().Add(time.Hour), func(string) (string, bool) { return "", false })
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if has("c.jar", "aa") {
		t.Fatal("the verdict of c.jar stayed after its cleanup")
	}
}

// DeleteRejectedVerdicts removes old refusals of content never stored; a
// rejected file that is stored keeps its row, as do younger refusals and
// other states.
func TestDeleteRejectedVerdicts(t *testing.T) {
	db := openTest(t)
	old, young := time.Now().Add(-31*24*time.Hour), time.Now()
	if err := db.PutAsset(ctx, Asset{Repo: "libs", Path: "stored.jar", BlobSHA256: "aa", Size: 1}); err != nil {
		t.Fatal(err)
	}
	rows := []UploadVerdict{
		{Repo: "libs", Path: "refused.jar", SHA256: "aa", State: "rejected", Created: old, Updated: old},
		{Repo: "libs", Path: "stored.jar", SHA256: "aa", State: "rejected", Created: old, Updated: old},
		{Repo: "libs", Path: "stored.jar", SHA256: "bb", State: "rejected", Created: old, Updated: old}, // a refused overwrite
		{Repo: "libs", Path: "young.jar", SHA256: "aa", State: "rejected", Created: young, Updated: young},
		{Repo: "libs", Path: "passed.jar", SHA256: "aa", State: "passed", Created: old, Updated: old},
	}
	for _, v := range rows {
		if err := db.PutVerdict(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	n, err := db.DeleteRejectedVerdicts(ctx, time.Now().Add(-30*24*time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("deleted %d %v, want 2", n, err)
	}
	for i, v := range rows {
		_, err := db.Verdict(ctx, v.Repo, v.Path, v.SHA256)
		if gone := errors.Is(err, ErrNotFound); gone != (i == 0 || i == 2) {
			t.Errorf("%s %s: gone %v", v.Path, v.SHA256, gone)
		}
	}
}
