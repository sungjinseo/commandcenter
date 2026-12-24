package ui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"commandcenter/internal/blob"
)

// A UI write the replicas could not store is a retryable 503 with a fixed
// message, not a 500, and does not name the replicas.
func TestFailNoQuorum(t *testing.T) {
	rec := httptest.NewRecorder()
	err := fmt.Errorf("upload: %w: replica x: http://10.0.0.2:8082 refused", blob.ErrNoQuorum)
	(&UI{}).fail(rec, httptest.NewRequest("POST", "/-/api/x", nil), err)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "10.0.0.2") ||
		!strings.Contains(rec.Body.String(), blob.ErrNoQuorum.Error()) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	(&UI{}).fail(rec, httptest.NewRequest("POST", "/-/api/x", nil), fmt.Errorf("other"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("other error: %d", rec.Code)
	}
}
