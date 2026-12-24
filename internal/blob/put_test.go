package blob

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A commit that copies its temp file in from another filesystem does not
// hold the blob's lock stripe while it copies: a commit of another blob of
// the same stripe goes on meanwhile.
func TestPutCopyInOutsideLock(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	d := dir{root}
	if err := os.MkdirAll(filepath.Join(root, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Two blobs of one stripe (the first byte of their sha256).
	var bodies []string
	var shas []string
	for i := 0; len(bodies) < 2; i++ {
		b := fmt.Sprintf("body %d", i)
		h := sha256.Sum256([]byte(b))
		sha := hex.EncodeToString(h[:])
		if len(shas) == 0 || sha[:2] == shas[0][:2] {
			bodies, shas = append(bodies, b), append(shas, sha)
		}
	}
	origRename, origHook := rename, afterCopyIn
	t.Cleanup(func() { rename, afterCopyIn = origRename, origHook })
	rename = func(from, to string) error {
		if filepath.Dir(from) == other {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.EXDEV}
		}
		return os.Rename(from, to)
	}
	copying, release := make(chan struct{}), make(chan struct{})
	first := true
	afterCopyIn = func() {
		if first {
			first = false
			close(copying)
			<-release
		}
	}
	put := func(i int) error {
		tmp := filepath.Join(other, fmt.Sprintf("up-%d", i))
		if err := os.WriteFile(tmp, []byte(bodies[i]), 0o644); err != nil {
			return err
		}
		return d.put(tmp, Sums{SHA256: shas[i], Size: int64(len(bodies[i]))})
	}
	done0 := make(chan error, 1)
	go func() { done0 <- put(0) }()
	<-copying
	done1 := make(chan error, 1)
	go func() { done1 <- put(1) }()
	select {
	case err := <-done1:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		<-done0
		<-done1
		t.Fatal("a commit of another blob of the stripe waited for a copy in")
	}
	close(release)
	if err := <-done0; err != nil {
		t.Fatal(err)
	}
	for i, sha := range shas {
		if got, err := os.ReadFile(d.path(sha)); err != nil || string(got) != bodies[i] {
			t.Fatalf("blob %d: %q, %v", i, got, err)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(root, "tmp")); len(left) != 0 {
		t.Fatalf("tmp holds %v", left)
	}
}
