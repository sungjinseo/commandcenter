package webhook

import (
	"context"
	"fmt"
	"testing"

	"commandcenter/internal/config"
	"commandcenter/internal/repo"
)

// firewall.blocked carries the reason, the advisory ids of a vulnerability
// only, and the repository's type, for a proxy's quarantine and for the
// hosted upload firewall's refusals alike.
func TestFirewallBlockedData(t *testing.T) {
	d := &Dispatcher{Repos: repo.NewRegistry(nil, []config.Repository{
		{Name: "npm-proxy", Format: "npm", Type: "proxy", Remote: "https://r.example/"},
		{Name: "libs", Format: "maven", Type: "hosted"},
	})}
	for _, c := range []struct {
		repo, detail, reason, ids, typ string
	}{
		{"npm-proxy", "GHSA-crit,MAL-2024-0001", "vulnerability", "[GHSA-crit MAL-2024-0001]", "proxy"},
		{"libs", "GHSA-x", "vulnerability", "[GHSA-x]", "hosted"}, // a hosted download's quarantine
		{"libs", "hosted vulnerability: GHSA-a (high 7.5), MAL-1 (malicious package); see https://osv.dev/vulnerability/GHSA-a",
			"vulnerability", "[GHSA-a MAL-1]", "hosted"},
		{"libs", "hosted namespace: com.other:x is outside the namespaces of the repository (^com\\.example\\.)", "namespace", "[]", "hosted"},
		{"libs", "hosted checksum-mismatch: the file differs from the official one (the remote of proxy \"central\")", "checksum-mismatch", "[]", "hosted"},
		{"gone", "hosted not-upstream: x", "not-upstream", "[]", ""},
	} {
		out := d.data(context.Background(), event{kind: "firewall.blocked", repo: c.repo, subject: "x@1", detail: c.detail, format: "maven"})
		if out["reason"] != c.reason || fmt.Sprint(out["ids"]) != c.ids || out["repositoryType"] != c.typ || out["detail"] != c.detail {
			t.Errorf("%s %q: %v", c.repo, c.detail, out)
		}
	}
	for _, k := range []string{"firewall.verified", "firewall.checksums.import"} {
		if !KnownKind(k) {
			t.Errorf("%s cannot be subscribed to by name", k)
		}
	}
	out := d.data(context.Background(), event{kind: "firewall.verified", repo: "libs", subject: "org.demo:lib@1.0", detail: "matches the cache"})
	if out["repositoryType"] != "hosted" || out["name"] != "org.demo:lib" || out["version"] != "1.0" {
		t.Errorf("verified: %v", out)
	}
}
