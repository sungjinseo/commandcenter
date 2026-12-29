package ui

import (
	"slices"
	"testing"
)

// A hosted repository is created after the proxy its firewall verifies
// against (and, deletes running in reverse, deleted before it).
func TestRepoOrderPutsVerifyAgainstFirst(t *testing.T) {
	out := repoOrder([]confObj{
		{"name": "a-hosted", "format": "maven", "type": "hosted", "firewall": map[string]any{"enabled": true, "verifyAgainst": "z-proxy"}},
		{"name": "z-proxy", "format": "maven", "type": "proxy"},
	})
	var names []string
	for _, o := range out {
		names = append(names, o["name"].(string))
	}
	if want := []string{"z-proxy", "a-hosted"}; !slices.Equal(names, want) {
		t.Fatalf("order %v, want %v", names, want)
	}
}
