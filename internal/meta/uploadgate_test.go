package meta

import (
	"errors"
	"slices"
	"testing"
	"time"

	"commandcenter/internal/config"
)

func TestVerdictUpsert(t *testing.T) {
	db := openTest(t)
	t0 := time.UnixMilli(1_700_000_000_000).UTC()
	v := UploadVerdict{Repo: "libs", Path: "a/b/1/b-1.jar", SHA256: "aa", Coordinate: "a:b", Version: "1",
		State: "pending", Reason: "no-evidence", Detail: "remote unavailable", UploadedBy: "dev", Created: t0, Updated: t0}
	if _, err := db.Verdict(ctx, v.Repo, v.Path); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before put: %v", err)
	}
	if err := db.PutVerdict(ctx, v); err != nil {
		t.Fatal(err)
	}
	if got, err := db.Verdict(ctx, v.Repo, v.Path); err != nil || got != v {
		t.Fatalf("got %+v %v, want %+v", got, err, v)
	}

	// A second put replaces the row but keeps when it was first judged.
	next := v
	next.SHA256, next.State, next.Reason, next.Detail = "bb", "passed", "", ""
	next.Created, next.Updated = t0.Add(time.Hour), t0.Add(time.Hour)
	if err := db.PutVerdict(ctx, next); err != nil {
		t.Fatal(err)
	}
	next.Created = t0
	all, err := db.ListVerdicts(ctx, "", "", 10)
	if err != nil || len(all) != 1 || all[0] != next {
		t.Fatalf("after the second put: %+v %v, want %+v", all, err, next)
	}

	if err := db.DeleteVerdict(ctx, v.Repo, v.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Verdict(ctx, v.Repo, v.Path); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}

	// Without times, the put is now.
	if err := db.PutVerdict(ctx, UploadVerdict{Repo: "libs", Path: "p", State: "passed"}); err != nil {
		t.Fatal(err)
	}
	if got, err := db.Verdict(ctx, "libs", "p"); err != nil || got.Created.IsZero() || got.Updated.IsZero() {
		t.Fatalf("times not set: %+v %v", got, err)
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
	if _, err := db.Verdict(ctx, "libs", "p"); !errors.Is(err, ErrNotFound) {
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

// The upgrade leaves older builds running; enabling the upload firewall does
// not.
func TestRaiseCompatForUploadGate(t *testing.T) {
	db := openTest(t)
	compat := func() int {
		t.Helper()
		_, c, err := readSchema(ctx, db.sql)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := compat(); c != schemaCompat {
		t.Fatalf("compat before: %d", c)
	}
	for range 2 {
		if err := db.RaiseCompatForUploadGate(ctx); err != nil {
			t.Fatal(err)
		}
		if c := compat(); c != schemaUploadGate {
			t.Fatalf("compat after: %d, want %d", c, schemaUploadGate)
		}
	}
}
