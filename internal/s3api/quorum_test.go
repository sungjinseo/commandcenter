package s3api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"commandcenter/internal/blob"
)

// A write without its quorum of replicas is S3's ServiceUnavailable (503), a
// retryable error for the clients, even with a full local disk among the
// causes; the message does not name the replicas.
func TestNoQuorumIsServiceUnavailable(t *testing.T) {
	e := asS3Error(fmt.Errorf("%w: replica x: http://10.0.0.2:8082 refused (local copy: %w)", blob.ErrNoQuorum, blob.ErrDiskFull))
	if e.status != http.StatusServiceUnavailable || e.code != "ServiceUnavailable" || strings.Contains(e.msg, "10.0.0.2") {
		t.Fatalf("%d %s %q", e.status, e.code, e.msg)
	}
}
