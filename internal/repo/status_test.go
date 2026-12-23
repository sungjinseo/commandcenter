package repo

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"commandcenter/internal/blob"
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
