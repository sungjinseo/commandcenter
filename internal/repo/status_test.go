package repo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/blob"
	"commandcenter/internal/meta"
)

// A write that missed its quorum of replicas is 503, even when a full local
// disk is part of why, and its message does not name the replicas.
func TestStatusOfNoQuorum(t *testing.T) {
	err := fmt.Errorf("%w: replica x: http://10.0.0.2:8082 refused (local copy: %w)", blob.ErrNoQuorum, blob.ErrDiskFull)
	if got := StatusOf(err); got != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", got)
	}
	if got := StatusOf(fmt.Errorf("write: %w", blob.ErrDiskFull)); got != http.StatusInsufficientStorage {
		t.Fatalf("disk full alone: %d, want 507", got)
	}
	status, msg := ErrorMessage(httptest.NewRequest("PUT", "/", nil), err)
	if status != http.StatusServiceUnavailable || strings.Contains(msg, "10.0.0.2") || !strings.Contains(msg, blob.ErrNoQuorum.Error()) {
		t.Fatalf("message %d %q", status, msg)
	}
	if !errors.Is(err, blob.ErrDiskFull) {
		t.Fatal("the test error lost its cause")
	}
}

// noPeers is a replica list with no other replica: a write never has its
// quorum, which tells an open replicated store from a closed one.
type noPeers struct{}

func (noPeers) Self() blob.PeerRef                               { return blob.PeerRef{ID: "self"} }
func (noPeers) SelfActive() bool                                 { return true }
func (noPeers) Targets() (active, joining []blob.PeerRef, n int) { return nil, nil, 1 }
func (noPeers) Put(context.Context, blob.PeerRef, string, string, int64, func() (io.ReadCloser, error)) error {
	return errors.New("no peer")
}
func (noPeers) Get(context.Context, blob.PeerRef, string, string, string) (io.ReadCloser, int64, error) {
	return nil, 0, blob.ErrNotFound
}
func (noPeers) Stat(context.Context, blob.PeerRef, string, string) (blob.Info, error) {
	return blob.Info{}, blob.ErrNotFound
}
func (noPeers) RemoveIfOlder(context.Context, blob.PeerRef, string, string, time.Time) (bool, error) {
	return true, nil
}
func (noPeers) PutMeta(context.Context, blob.PeerRef, string, string, []byte) error { return nil }
func (noPeers) GetMeta(context.Context, blob.PeerRef, string, string) ([]byte, error) {
	return nil, blob.ErrNotFound
}
func (noPeers) ListMeta(context.Context, blob.PeerRef, string, string, func(string) error) error {
	return nil
}
func (noPeers) RemoveMeta(context.Context, blob.PeerRef, string, string) error { return nil }
func (noPeers) Queue(string, string, []blob.PeerRef)                           {}

// RemoveStore closes the store it removes: a replicated one refuses writes
// (its peer uploads are stopped and waited for).
func TestRemoveStoreCloses(t *testing.T) {
	bs, err := OpenStoreWith(t.TempDir(), meta.BlobStore{Name: "named", Path: t.TempDir()}, noPeers{})
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{Blobs: map[string]*blob.Store{"named": bs}}
	if _, err := bs.Write(strings.NewReader("x")); !errors.Is(err, blob.ErrNoQuorum) {
		t.Fatalf("write before removal: %v, want %v", err, blob.ErrNoQuorum)
	}
	s.RemoveStore("named")
	if s.StoreByName("named") != nil {
		t.Fatal("the store is still there")
	}
	if _, err := bs.Write(strings.NewReader("y")); !errors.Is(err, blob.ErrClosed) {
		t.Fatalf("write after removal: %v, want %v", err, blob.ErrClosed)
	}
}
