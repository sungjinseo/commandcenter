package blob

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// ErrDigestMismatch refuses content that does not hash to, or is not the
// size of, the blob it was sent as.
var ErrDigestMismatch = errors.New("blob content does not match its digest")

// LocalBackend is the copy of a store on this node's own disk, as another
// replica reaches it: only verified content goes in, and a copy is removed
// only when nobody refreshed it since the caller's cutoff.
type LocalBackend interface {
	// PutVerified stores r as blob sha through a temp file, refreshing an
	// existing copy like Write; ErrDigestMismatch when r is not size bytes
	// that hash to sha.
	PutVerified(r io.Reader, sha string, size int64) error
	// Touch refreshes the modification time of blob sha; false when missing.
	Touch(sha string) (bool, error)
	Open(sha string) (File, error)
	Stat(sha string) (Info, error)
	// RemoveIfOlder removes blob sha unless it was modified at or after
	// cutoff, and reports whether no copy is left (a missing blob counts).
	RemoveIfOlder(sha string, cutoff time.Time) (bool, error)
	PutMeta(key string, data []byte) error
	GetMeta(key string) ([]byte, error)
	ListMeta(prefix string, fn func(key string) error) error
	RemoveMeta(key string) error
}

// LocalBackend returns the local copy of a directory or replicated store
// (what this node serves its peers from); ok is false for an S3, Azure, GCS
// or group store.
func (s *Store) LocalBackend() (LocalBackend, bool) {
	s = s.LocalOnly()
	d, ok := s.be.(dir)
	if !ok {
		return nil, false
	}
	return local{s, d}, true
}

// shaLocks serialize, per blob, the commit or mtime refresh of a directory
// copy with RemoveIfOlder's age check and removal, within this process.
var shaLocks [256]sync.Mutex

// shaLock is the stripe of shaLocks for the valid blob id sha.
func shaLock(sha string) *sync.Mutex {
	b, _ := strconv.ParseUint(sha[:2], 16, 8)
	return &shaLocks[b]
}

// local is LocalBackend over a directory store: blob ids and meta keys are
// checked by the Store methods it calls.
type local struct {
	s *Store
	d dir
}

func (l local) Open(sha string) (File, error)                       { return l.s.Open(sha) }
func (l local) Stat(sha string) (Info, error)                       { return l.s.Stat(sha) }
func (l local) PutMeta(key string, data []byte) error               { return l.s.PutMeta(key, data) }
func (l local) GetMeta(key string) ([]byte, error)                  { return l.s.GetMeta(key) }
func (l local) ListMeta(prefix string, fn func(string) error) error { return l.s.ListMeta(prefix, fn) }
func (l local) RemoveMeta(key string) error                         { return l.s.RemoveMeta(key) }

func (l local) PutVerified(r io.Reader, sha string, size int64) error {
	if !validSHA(sha) {
		return invalidf("invalid blob id %q", sha)
	}
	if size < 0 {
		return invalidf("invalid blob size %d", size)
	}
	f, err := os.CreateTemp(filepath.Join(l.s.root, "tmp"), tmpPrefix+"*")
	if err != nil {
		return mapErr(err)
	}
	tmp := f.Name()
	committed := false
	defer func() {
		if !committed {
			f.Close()
			os.Remove(tmp)
		}
	}()
	h := sha256.New()
	buf := bufPool.Get().(*[]byte)
	n, err := io.CopyBuffer(io.MultiWriter(f, h), io.LimitReader(r, size+1), *buf)
	bufPool.Put(buf)
	if err != nil {
		return mapErr(err)
	}
	if got := sum(h); n != size || got != sha {
		return fmt.Errorf("%w: got %d bytes with sha256 %s, want %d bytes with %s", ErrDigestMismatch, n, got, size, sha)
	}
	if err := f.Sync(); err != nil {
		return mapErr(err)
	}
	if err := f.Close(); err != nil {
		return mapErr(err)
	}
	committed = true // put removes tmp on every return
	return mapErr(l.d.put(tmp, Sums{SHA256: sha, Size: size}))
}

func (l local) Touch(sha string) (bool, error) {
	if !validSHA(sha) {
		return false, invalidf("invalid blob id %q", sha)
	}
	mu := shaLock(sha)
	mu.Lock()
	defer mu.Unlock()
	now := time.Now()
	err := os.Chtimes(l.d.path(sha), now, now)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (l local) RemoveIfOlder(sha string, cutoff time.Time) (bool, error) {
	if !validSHA(sha) {
		return false, invalidf("invalid blob id %q", sha)
	}
	// Held from the age check to the removal: a put or touch in between
	// would otherwise lose the copy it just refreshed.
	mu := shaLock(sha)
	mu.Lock()
	defer mu.Unlock()
	info, err := l.s.Stat(sha)
	if errors.Is(err, ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.ModTime.Before(cutoff) {
		return false, nil
	}
	if err := l.d.remove(sha); err != nil {
		return false, err
	}
	return true, nil
}
