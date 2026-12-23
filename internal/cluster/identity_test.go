package cluster

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestLoadReplicaID(t *testing.T) {
	dir := t.TempDir()
	first, err := LoadReplicaID(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(first) {
		t.Fatalf("id = %q, want 32 hex digits", first)
	}
	second, err := LoadReplicaID(dir)
	if err != nil || second != first {
		t.Fatalf("second load = %q, %v; want %q", second, err, first)
	}
	info, err := os.Stat(filepath.Join(dir, "replica-id"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", info.Mode().Perm())
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("dir holds %v (%v), want only replica-id", entries, err)
	}

	other, err := LoadReplicaID(t.TempDir())
	if err != nil || other == first {
		t.Errorf("another directory got %q, %v; want a new id", other, err)
	}

	for _, bad := range []string{"", "abc", strings.Repeat("g", 32), strings.Repeat("a", 34)} {
		dir := t.TempDir()
		path := filepath.Join(dir, "replica-id")
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if id, err := LoadReplicaID(dir); err == nil || !strings.Contains(err.Error(), "replica-id is corrupt") {
			t.Errorf("content %q: got %q, %v; want a corrupt error", bad, id, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != bad {
			t.Errorf("content %q was overwritten with %q (%v)", bad, data, err)
		}
	}
}
