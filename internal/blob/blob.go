// Package blob stores content-addressed files keyed by SHA-256, on disk
// (Open) or in an S3 bucket (OpenS3).
package blob

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	ErrNotFound = errors.New("blob not found")
	ErrDiskFull = errors.New("disk full")
)

// Sums are the digests and size of a stored blob.
type Sums struct {
	SHA256, SHA1, MD5, SHA512 string
	Size                      int64
}

// Store is one blob store: a tmp directory under root for uploads in
// progress (Write spools there, Docker sessions live there) and a backend
// that holds the committed blobs.
type Store struct {
	root string
	be   backend
	// replica: s is the local copy of a replicated store (LocalOnly), whose
	// RemoveIfOlder keeps a copy refreshed at or after the cutoff.
	replica bool
	// swept, when set (OnSessionSwept), is told about each upload session
	// SweepTmp removes.
	swept atomic.Pointer[func(name string)]
}

// backend holds committed blobs. put stores the closed, synced temp file tmp
// (digests sums) under sums.SHA256, replacing or refreshing an existing copy
// so that Walk and Stat report a fresh modTime; tmp is removed on every
// return. Everything else is the Store method of the same name.
type backend interface {
	put(tmp string, sums Sums) error
	open(sha string) (File, error)
	stat(sha string) (Info, error)
	remove(sha string) error
	walk(fn func(sha string, size int64, modTime time.Time) error) error
	check() error
}

// metaBackend keeps small named objects next to the blobs (the reconcile journal). key is a slash path such as
// "journal/2026/10/30/09/<name>.json" (no leading slash, no "..", [A-Za-z0-9._/-] only); walk never reports them.
type metaBackend interface {
	putMeta(key string, data []byte) error
	getMeta(key string) ([]byte, error)                      // ErrNotFound when missing
	listMeta(prefix string, fn func(key string) error) error // keys starting with prefix, lexical order
	removeMeta(key string) error                             // a missing key is not an error
}

// ErrInvalidID matches the error for a malformed blob id or meta key.
var ErrInvalidID = errors.New("invalid blob id or meta key")

// invalidError is a malformed id or key, with its own message.
type invalidError string

func (e invalidError) Error() string        { return string(e) }
func (e invalidError) Is(target error) bool { return target == ErrInvalidID }

func invalidf(format string, args ...any) error { return invalidError(fmt.Sprintf(format, args...)) }

// ErrNoMeta refuses a meta object on a store whose backend keeps none.
var ErrNoMeta = errors.New("this blob store keeps no meta objects")

// maxMeta bounds a meta object read back.
const maxMeta = 16 << 20

// validMetaKey reports whether key may name a meta object: a relative slash
// path of [A-Za-z0-9._-] segments, none empty, "." or "..".
func validMetaKey(key string) bool {
	return key != "" && !strings.HasSuffix(key, "/") && validMetaPrefix(key)
}

// validMetaPrefix is validMetaKey for a listing prefix, which may be empty
// or end with a slash.
func validMetaPrefix(p string) bool {
	if len(p) > 1024 || strings.HasPrefix(p, "/") {
		return false
	}
	for _, c := range p {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-' || c == '/') {
			return false
		}
	}
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		if seg == "." || seg == ".." || seg == "" && i < len(segs)-1 {
			return false
		}
	}
	return true
}

func (s *Store) metaBackend() (metaBackend, error) {
	mb, ok := s.be.(metaBackend)
	if !ok {
		return nil, ErrNoMeta
	}
	return mb, nil
}

// PutMeta stores data as the meta object key, replacing one there: a small
// named object beside the blobs that Walk, Usage and GC never see.
func (s *Store) PutMeta(key string, data []byte) error {
	if !validMetaKey(key) {
		return invalidf("invalid meta object key %q", key)
	}
	mb, err := s.metaBackend()
	if err != nil {
		return err
	}
	return mapErr(mb.putMeta(key, data))
}

// GetMeta reads the meta object key; ErrNotFound when there is none.
func (s *Store) GetMeta(key string) ([]byte, error) {
	if !validMetaKey(key) {
		return nil, invalidf("invalid meta object key %q", key)
	}
	mb, err := s.metaBackend()
	if err != nil {
		return nil, err
	}
	return mb.getMeta(key)
}

// ListMeta calls fn with the key of every meta object that starts with
// prefix, in lexical order, until fn returns an error.
func (s *Store) ListMeta(prefix string, fn func(key string) error) error {
	if !validMetaPrefix(prefix) {
		return invalidf("invalid meta object prefix %q", prefix)
	}
	mb, err := s.metaBackend()
	if err != nil {
		return err
	}
	return mb.listMeta(prefix, fn)
}

// RemoveMeta deletes the meta object key; a missing one is not an error.
func (s *Store) RemoveMeta(key string) error {
	if !validMetaKey(key) {
		return invalidf("invalid meta object key %q", key)
	}
	mb, err := s.metaBackend()
	if err != nil {
		return err
	}
	return mb.removeMeta(key)
}

// File is an open blob: http.ServeContent needs Seek, zip readers ReadAt.
type File interface {
	io.ReadSeekCloser
	io.ReaderAt
}

// Info is what Stat reports about a blob.
type Info struct {
	Size    int64
	ModTime time.Time
}

// dir is the filesystem backend: blobs/sha256/xx/yy/<sha> under root, and
// the meta objects at meta/<key>.
type dir struct{ root string }

var bufPool = sync.Pool{New: func() any { b := make([]byte, 32*1024); return &b }}

// tmpPrefix names Write's temp files; SweepTmp removes nothing else, since a
// store may be created in a directory that holds other files.
const tmpPrefix = "up-"

// tmpMaxAge is how long a temp file may go unmodified before SweepTmp treats
// it as the leftover of a process killed mid-write. A live write touches its
// file at least once per upload or fetch idle timeout (minutes), so a CLI
// command started next to a running server never removes a write in progress.
const tmpMaxAge = time.Hour

// sessionPrefix names resumable upload sessions (Docker chunked uploads)
// under tmp: the data file and its ".json" sidecar. They outlive the
// request and a restart, so SweepTmp keeps them for SessionMaxAge after
// their last write instead of tmpMaxAge.
const sessionPrefix = "ses-"

// SessionMaxAge is how long an upload session may go without a write before
// SweepTmp removes it (Distribution expires uploads after 24 h).
const SessionMaxAge = 24 * time.Hour

// Open prepares the blob directories under root and sweeps stale temp files.
func Open(root string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(root, "blobs", "sha256"), 0o755); err != nil {
		return nil, err
	}
	return open(root, dir{root})
}

// open prepares root/tmp for a store on be and sweeps stale temp files.
func open(root string, be backend) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(root, "tmp"), 0o755); err != nil {
		return nil, err
	}
	s := &Store{root: root, be: be}
	s.SweepTmp() // best effort: what it cannot remove now, the next sweep retries
	return s, nil
}

// SweepTmp removes Write's temp files that have not been modified for
// tmpMaxAge, and upload sessions (SessionPath) not written to for
// SessionMaxAge, and returns how many it removed. Write removes its temp
// file on every return, so only a killed process (SIGKILL, OOM, a stop
// timeout) leaves one behind; a session is left behind by a client that
// never finished it.
func (s *Store) SweepTmp() (int, error) { return s.SweepTmpOlderThan(0) }

// SweepTmpOlderThan is SweepTmp keeping, besides, every file modified in
// the last age: the larger of age and each kind's own minimum applies.
func (s *Store) SweepTmpOlderThan(age time.Duration) (int, error) {
	dir := filepath.Join(s.root, "tmp")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	now := time.Now()
	n := 0
	var errs []error
	for _, e := range entries {
		var cutoff time.Time
		switch {
		case strings.HasPrefix(e.Name(), tmpPrefix):
			cutoff = now.Add(-max(tmpMaxAge, age))
		case strings.HasPrefix(e.Name(), sessionPrefix):
			cutoff = now.Add(-max(SessionMaxAge, age))
		default:
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
			n++
			if name, ok := sessionName(e.Name()); ok {
				if fn := s.swept.Load(); fn != nil {
					(*fn)(name)
				}
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return n, errors.Join(errs...)
}

// OnSessionSwept has SweepTmp call fn with the name of each upload session
// whose sidecar (SessionPath(name + ".json")) it removed. A sweep that ran
// before (the one at open) told no one.
func (s *Store) OnSessionSwept(fn func(name string)) { s.swept.Store(&fn) }

// sessionName is the session a tmp file is the sidecar of.
func sessionName(file string) (string, bool) {
	name, ok := strings.CutPrefix(file, sessionPrefix)
	if !ok {
		return "", false
	}
	return strings.CutSuffix(name, ".json")
}

// SessionPath is the file an upload session id (hex, the caller's to
// validate) accumulates its bytes in; its sidecar is the same path with
// ".json". CommitFile moves a finished one into the store.
func (s *Store) SessionPath(id string) string {
	return filepath.Join(s.root, "tmp", sessionPrefix+id)
}

func (d dir) path(sha string) string {
	return filepath.Join(d.root, "blobs", "sha256", sha[:2], sha[2:4], sha)
}

// Write streams r to a temp file while hashing it, then commits the file
// under its SHA-256. Identical content is stored once.
func (s *Store) Write(r io.Reader) (Sums, error) {
	f, err := os.CreateTemp(filepath.Join(s.root, "tmp"), tmpPrefix+"*")
	if err != nil {
		return Sums{}, mapErr(err)
	}
	tmp := f.Name()
	committed := false
	defer func() {
		if !committed {
			f.Close()
			os.Remove(tmp)
		}
	}()

	sums, err := hashTo(f, r)
	if err != nil {
		return Sums{}, mapErr(err)
	}
	if err := f.Sync(); err != nil {
		return Sums{}, mapErr(err)
	}
	if err := f.Close(); err != nil {
		return Sums{}, mapErr(err)
	}
	committed = true // commit removes tmp on every return
	return s.commit(tmp, sums)
}

// commit hands the closed, synced temp file to the backend; tmp is removed
// on every return.
func (s *Store) commit(tmp string, sums Sums) (Sums, error) {
	if err := s.be.put(tmp, sums); err != nil {
		return Sums{}, mapErr(err)
	}
	return sums, nil
}

// CommitFile hashes the file at path (a SessionPath the caller wrote and
// synced) and commits it under its SHA-256 like Write, without copying it
// again; path is gone on return, whatever happens.
func (s *Store) CommitFile(path string) (Sums, error) {
	f, err := os.Open(path)
	if err != nil {
		os.Remove(path)
		return Sums{}, mapErr(err)
	}
	sums, err := hashTo(io.Discard, f)
	f.Close()
	if err != nil {
		os.Remove(path)
		return Sums{}, mapErr(err)
	}
	return s.commit(path, sums)
}

// hashTo copies r to w and returns the digests and size of what it copied.
func hashTo(w io.Writer, r io.Reader) (Sums, error) {
	h256, h1, h5, h512 := sha256.New(), sha1.New(), md5.New(), sha512.New()
	buf := bufPool.Get().(*[]byte)
	defer bufPool.Put(buf)
	n, err := io.CopyBuffer(io.MultiWriter(w, h256, h1, h5, h512), r, *buf)
	if err != nil {
		return Sums{}, err
	}
	return Sums{SHA256: sum(h256), SHA1: sum(h1), MD5: sum(h5), SHA512: sum(h512), Size: n}, nil
}

// put moves the closed, synced file tmp with digests sums to its blob path.
// It holds the blob's lock stripe (shaLock) for the size check and the
// rename only: a tmp on another filesystem is copied into d's own tmp
// outside it, so that a long copy holds up no other blob of the stripe.
func (d dir) put(tmp string, sums Sums) error {
	defer os.Remove(tmp)
	dst := d.path(sums.SHA256)
	mu := shaLock(sums.SHA256)
	mu.Lock()
	err := commitTo(tmp, dst, sums.Size, rename)
	mu.Unlock()
	if !errors.Is(err, syscall.EXDEV) { // a group's temp file, on another filesystem than this member
		return err
	}
	local, err := d.copyIn(tmp)
	if err != nil {
		return err
	}
	defer os.Remove(local) // a no-op after the rename
	mu.Lock()
	defer mu.Unlock()
	return commitTo(local, dst, sums.Size, os.Rename)
}

// commitTo moves tmp to dst with mv, unless dst holds size bytes already:
// then it only refreshes dst's mtime. The caller holds dst's lock stripe.
func commitTo(tmp, dst string, size int64, mv func(from, to string) error) error {
	// A size mismatch means the stored blob is corrupt (e.g. truncated by a
	// crash); do not dedup against it, replace it with the fresh copy.
	if info, err := os.Stat(dst); err == nil && info.Size() == size {
		// Refresh mtime so GC's age guard protects a re-upload that is not yet
		// recorded as an asset.
		now := time.Now()
		return os.Chtimes(dst, now, now)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return mv(tmp, dst)
}

// rename is os.Rename; a test makes it fail across filesystems.
var rename = os.Rename

// afterCopyIn, when set, runs once copyIn copied a file (a test hook).
var afterCopyIn func()

// copyIn copies src, which cannot be renamed into d because it is on
// another filesystem, to a temp file in d's own tmp directory, and returns
// that file's path.
func (d dir) copyIn(src string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	f, err := os.CreateTemp(filepath.Join(d.root, "tmp"), tmpPrefix+"*")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(f, in)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	if afterCopyIn != nil {
		afterCopyIn()
	}
	return f.Name(), nil
}

// Open opens the blob with the given SHA-256 for reading.
func (s *Store) Open(sha string) (File, error) {
	if !validSHA(sha) {
		return nil, invalidf("invalid blob id %q", sha)
	}
	return s.be.open(sha)
}

func (d dir) open(sha string) (File, error) {
	f, err := os.Open(d.path(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return f, err
}

// LocalPath is the file that holds blob sha in a filesystem store (to hard-link
// it); ok is false for an S3 store, and for a replicated store whose copy
// here is missing.
func (s *Store) LocalPath(sha string) (path string, ok bool) {
	if r, isRep := s.be.(*replicated); isRep {
		if !validSHA(sha) {
			return "", false
		}
		if _, err := r.d.stat(sha); err != nil {
			return "", false
		}
		return r.d.path(sha), true
	}
	d, isDir := s.be.(dir)
	if !isDir || !validSHA(sha) {
		return "", false
	}
	return d.path(sha), true
}

// Remove deletes the blob. Removing a missing blob is not an error.
func (s *Store) Remove(sha string) error {
	if !validSHA(sha) {
		return invalidf("invalid blob id %q", sha)
	}
	return s.be.remove(sha)
}

// Replicated reports whether s is a replicated store.
func (s *Store) Replicated() bool {
	_, ok := s.be.(*replicated)
	return ok
}

// LocalOnly is s without its peers: a replicated store's local copy, which
// reads, writes and removes on this node only; any other store is s itself.
func (s *Store) LocalOnly() *Store {
	if r, ok := s.be.(*replicated); ok {
		return r.local
	}
	return s
}

// RemoveIfOlder removes blob sha from every replica whose copy was not
// modified at or after cutoff; on a replicated store's LocalOnly, from this
// node only, on the same condition; on any other store it is Remove. Only
// the local removal's error is returned: a peer that cannot be reached
// keeps its copy for its own full check to remove.
func (s *Store) RemoveIfOlder(sha string, cutoff time.Time) error {
	if !validSHA(sha) {
		return invalidf("invalid blob id %q", sha)
	}
	if r, ok := s.be.(*replicated); ok {
		return r.removeIfOlder(sha, cutoff)
	}
	if d, ok := s.be.(dir); ok && s.replica {
		_, err := local{s, d}.RemoveIfOlder(sha, cutoff)
		return err
	}
	return s.be.remove(sha)
}

// Close stops a replicated store's peer uploads still running and waits for
// them; for any other store it does nothing. Writes fail after Close.
func (s *Store) Close() error {
	if r, ok := s.be.(*replicated); ok {
		r.close()
	}
	return nil
}

func (d dir) remove(sha string) error {
	err := os.Remove(d.path(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Walk calls fn for every stored blob (for a group: every member's copy).
func (s *Store) Walk(fn func(sha string, modTime time.Time) error) error {
	return s.be.walk(func(sha string, _ int64, mod time.Time) error { return fn(sha, mod) })
}

// Usage walks the store and returns how many blobs it holds and their bytes
// (for a group: every member's copies); it stops when ctx is done.
func (s *Store) Usage(ctx context.Context) (blobs, bytes int64, err error) {
	err = s.be.walk(func(_ string, size int64, _ time.Time) error {
		blobs, bytes = blobs+1, bytes+size
		return ctx.Err()
	})
	return blobs, bytes, err
}

func (d dir) walk(fn func(sha string, size int64, modTime time.Time) error) error {
	return filepath.WalkDir(filepath.Join(d.root, "blobs", "sha256"), func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || !validSHA(e.Name()) {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		return fn(e.Name(), info.Size(), info.ModTime())
	})
}

func sum(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }

func validSHA(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func mapErr(err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		return fmt.Errorf("%w: %v", ErrDiskFull, err)
	}
	return err
}

// Stat returns the blob's size and modification time, or ErrNotFound if it
// is missing.
func (s *Store) Stat(sha string) (Info, error) {
	if !validSHA(sha) {
		return Info{}, invalidf("invalid blob id %q", sha)
	}
	return s.be.stat(sha)
}

func (d dir) stat(sha string) (Info, error) {
	info, err := os.Stat(d.path(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return Info{}, ErrNotFound
	}
	if err != nil {
		return Info{}, err
	}
	return Info{Size: info.Size(), ModTime: info.ModTime()}, nil
}

func (d dir) metaPath(key string) string {
	return filepath.Join(d.root, "meta", filepath.FromSlash(key))
}

// putMeta writes data to a temp file and renames it into place, so a reader
// sees the old object or the new one, never a part.
func (d dir) putMeta(key string, data []byte) error {
	f, err := os.CreateTemp(filepath.Join(d.root, "tmp"), tmpPrefix+"*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // a no-op after the rename
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	dst := d.metaPath(key)
	for try := 0; ; try++ {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		// A removeMeta pruning the directory in between makes the rename
		// fail once: make it again.
		if err = os.Rename(f.Name(), dst); err == nil || try > 0 || !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
}

func (d dir) getMeta(key string) ([]byte, error) {
	f, err := os.Open(d.metaPath(key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxMeta))
}

func (d dir) listMeta(prefix string, fn func(string) error) error {
	return listMetaDir(filepath.Join(d.root, "meta"), "", prefix, fn)
}

// listMetaDir calls fn for the files under dir, whose keys start with rel,
// that start with prefix, in lexical key order: a directory's entries sort
// by their key, a subdirectory's with its trailing slash.
func listMetaDir(dir, rel, prefix string, fn func(string) error) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	type entry struct {
		key, name string
		dir       bool
	}
	list := make([]entry, 0, len(entries))
	for _, e := range entries {
		k := rel + e.Name()
		switch {
		case e.IsDir():
			if k += "/"; !strings.HasPrefix(k, prefix) && !strings.HasPrefix(prefix, k) {
				continue
			}
		case !e.Type().IsRegular() || !strings.HasPrefix(k, prefix):
			continue
		}
		list = append(list, entry{k, e.Name(), e.IsDir()})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].key < list[j].key })
	for _, e := range list {
		if e.dir {
			err = listMetaDir(filepath.Join(dir, e.name), e.key, prefix, fn)
		} else {
			err = fn(e.key)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// removeMeta removes the object and then the directories it leaves empty.
func (d dir) removeMeta(key string) error {
	p := d.metaPath(key)
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	top := filepath.Join(d.root, "meta")
	for dir := filepath.Dir(p); len(dir) > len(top) && strings.HasPrefix(dir, top); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil { // not empty
			break
		}
	}
	return nil
}
