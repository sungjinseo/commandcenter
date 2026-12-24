package blob_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"commandcenter/internal/blob"
	"commandcenter/internal/blob/s3test"
)

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func localOf(t *testing.T) (*blob.Store, blob.LocalBackend, string) {
	t.Helper()
	root := t.TempDir()
	s, err := blob.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	lb, ok := s.LocalBackend()
	if !ok {
		t.Fatal("a directory store has a local backend")
	}
	return s, lb, root
}

func tmpEntries(t *testing.T, root string) []os.DirEntry {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(root, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func TestLocalPutVerified(t *testing.T) {
	s, lb, root := localOf(t)
	const data = "replicated content"
	sha := sha256Hex(data)

	for name, put := range map[string]func() error{
		"wrong content": func() error { return lb.PutVerified(strings.NewReader("other content!!!!!"), sha, int64(len(data))) },
		"short":         func() error { return lb.PutVerified(strings.NewReader(data[:5]), sha, int64(len(data))) },
		"long":          func() error { return lb.PutVerified(strings.NewReader(data+"x"), sha, int64(len(data))) },
		"wrong size":    func() error { return lb.PutVerified(strings.NewReader(data), sha, int64(len(data))+1) },
	} {
		if err := put(); !errors.Is(err, blob.ErrDigestMismatch) {
			t.Errorf("%s: %v, want ErrDigestMismatch", name, err)
		}
	}
	if _, err := s.Stat(sha); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("a rejected put left the blob: %v", err)
	}
	if es := tmpEntries(t, root); len(es) != 0 {
		t.Fatalf("a rejected put left %d temp files", len(es))
	}

	if err := lb.PutVerified(strings.NewReader(data), sha, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	f, err := lb.Open(sha)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	if string(got) != data {
		t.Fatalf("Open = %q", got)
	}
	if info, err := lb.Stat(sha); err != nil || info.Size != int64(len(data)) {
		t.Fatalf("Stat = %+v, %v", info, err)
	}
	if err := lb.PutVerified(strings.NewReader(data), "nothex", 1); err == nil {
		t.Fatal("PutVerified accepted an invalid id")
	}
}

func TestLocalTouchAndRemoveIfOlder(t *testing.T) {
	s, lb, _ := localOf(t)
	sums, err := s.Write(strings.NewReader("aged"))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := s.LocalPath(sums.SHA256)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}

	if ok, err := lb.Touch(sums.SHA256); err != nil || !ok {
		t.Fatalf("Touch = %v, %v", ok, err)
	}
	if info, _ := s.Stat(sums.SHA256); time.Since(info.ModTime) > time.Minute {
		t.Fatalf("Touch kept mtime %v", info.ModTime)
	}
	if ok, err := lb.Touch(sha256Hex("missing")); err != nil || ok {
		t.Fatalf("Touch(missing) = %v, %v", ok, err)
	}

	cutoff := time.Now().Add(-time.Hour)
	if removed, err := lb.RemoveIfOlder(sums.SHA256, cutoff); err != nil || removed {
		t.Fatalf("RemoveIfOlder(fresh) = %v, %v; want kept", removed, err)
	}
	if _, err := s.Stat(sums.SHA256); err != nil {
		t.Fatalf("fresh copy removed: %v", err)
	}
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if removed, err := lb.RemoveIfOlder(sums.SHA256, cutoff); err != nil || !removed {
		t.Fatalf("RemoveIfOlder(old) = %v, %v; want removed", removed, err)
	}
	if _, err := s.Stat(sums.SHA256); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("old copy kept: %v", err)
	}
	if removed, err := lb.RemoveIfOlder(sums.SHA256, cutoff); err != nil || !removed {
		t.Fatalf("RemoveIfOlder(missing) = %v, %v; want removed", removed, err)
	}
}

func TestLocalMeta(t *testing.T) {
	_, lb, _ := localOf(t)
	if err := lb.PutMeta("journal/a.json", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if b, err := lb.GetMeta("journal/a.json"); err != nil || string(b) != "x" {
		t.Fatalf("GetMeta = %q, %v", b, err)
	}
	var keys []string
	if err := lb.ListMeta("journal/", func(k string) error { keys = append(keys, k); return nil }); err != nil || len(keys) != 1 {
		t.Fatalf("ListMeta = %v, %v", keys, err)
	}
	if err := lb.RemoveMeta("journal/a.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := lb.GetMeta("journal/a.json"); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("GetMeta after remove: %v", err)
	}
	if err := lb.PutMeta("../x", nil); err == nil {
		t.Fatal("PutMeta accepted an invalid key")
	}
}

func TestLocalBackendOnlyForDirectories(t *testing.T) {
	s3 := openS3(t, s3test.New(t), nil)
	if _, ok := s3.LocalBackend(); ok {
		t.Error("an S3 store has no local backend")
	}
	a := fileStore(t)
	g := groupOf(t, blob.GroupConfig{Members: members("a")}, map[string]*blob.Store{"a": a})
	if _, ok := g.LocalBackend(); ok {
		t.Error("a group store has no local backend")
	}
}

// A touch that reports the blob present is never undone by a concurrent
// RemoveIfOlder whose cutoff precedes it.
func TestLocalRemoveIfOlderRacesTouch(t *testing.T) {
	s, lb, _ := localOf(t)
	const data = "raced"
	sha := sha256Hex(data)
	old := time.Now().Add(-2 * time.Hour)
	for i := range 200 {
		if err := lb.PutVerified(strings.NewReader(data), sha, int64(len(data))); err != nil {
			t.Fatal(err)
		}
		p, _ := s.LocalPath(sha)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		cutoff := time.Now().Add(-time.Hour)
		var touched bool
		var touchErr, removeErr error
		var wg sync.WaitGroup
		wg.Go(func() { touched, touchErr = lb.Touch(sha) })
		wg.Go(func() { _, removeErr = lb.RemoveIfOlder(sha, cutoff) })
		wg.Wait()
		if touchErr != nil || removeErr != nil {
			t.Fatal(touchErr, removeErr)
		}
		info, err := s.Stat(sha)
		switch {
		case touched && err != nil:
			t.Fatalf("round %d: touch reported the blob present, then it was removed: %v", i, err)
		case touched && info.ModTime.Before(cutoff):
			t.Fatalf("round %d: touched blob kept the old mtime", i)
		case !touched && err == nil:
			t.Fatalf("round %d: the old copy survived a remove", i)
		}
	}
}

func TestLocalInvalidID(t *testing.T) {
	s, lb, _ := localOf(t)
	for name, err := range map[string]error{
		"PutVerified":   lb.PutVerified(strings.NewReader(""), "nothex", 0),
		"Touch":         func() error { _, err := lb.Touch("nothex"); return err }(),
		"RemoveIfOlder": func() error { _, err := lb.RemoveIfOlder("nothex", time.Now()); return err }(),
		"Open":          func() error { _, err := s.Open("nothex"); return err }(),
		"PutMeta":       lb.PutMeta("a//b", nil),
		"ListMeta":      lb.ListMeta("/abs", func(string) error { return nil }),
	} {
		if !errors.Is(err, blob.ErrInvalidID) {
			t.Errorf("%s: %v, want ErrInvalidID", name, err)
		}
	}
}
