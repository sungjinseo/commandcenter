package repo

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"commandcenter/internal/blob"
	"commandcenter/internal/meta"
)

// A replicated store AddStore replaces is closed, unless it is still live
// under another name.
func TestAddStoreClosesReplaced(t *testing.T) {
	dir := t.TempDir()
	open := func(name string) *blob.Store {
		t.Helper()
		bs, err := OpenStoreWith(dir, meta.BlobStore{Name: name, Path: name}, noPeers{})
		if err != nil {
			t.Fatal(err)
		}
		return bs
	}
	s := &Store{}
	first, kept := open("x"), open("y")
	s.AddStore("x", first)
	s.AddStore("x", open("x"))
	if _, err := first.Write(strings.NewReader("w")); !errors.Is(err, blob.ErrClosed) {
		t.Fatalf("write to the replaced store: %v, want ErrClosed", err)
	}
	s.AddStore("y", kept)
	s.AddStore("y2", kept)
	s.AddStore("y", open("y"))
	if _, err := kept.Write(strings.NewReader("w")); errors.Is(err, blob.ErrClosed) {
		t.Fatal("a store still live under another name was closed")
	}
}

// A write refused for lack of a quorum is 503 even when the peers' answers
// it carries were 404.
func TestStatusOfNoQuorumOverNotFound(t *testing.T) {
	err := fmt.Errorf("%w: 1 of the 2 copies needed are stored: %w", blob.ErrNoQuorum, blob.ErrNotFound)
	if s := StatusOf(err); s != http.StatusServiceUnavailable {
		t.Fatalf("StatusOf = %d, want 503", s)
	}
}
