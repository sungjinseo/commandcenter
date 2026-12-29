package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"commandcenter/internal/config"
	"commandcenter/internal/meta"
)

const (
	uploadsURL        = "/-/api/firewall/uploads"
	uploadsReleaseURL = "/-/api/firewall/uploads/release"
)

// verdicts decodes a GET of the verdict list.
func verdicts(t *testing.T, r resp) []uploadVerdictJSON {
	t.Helper()
	wantStatus(t, r, http.StatusOK)
	var out []uploadVerdictJSON
	if err := json.Unmarshal([]byte(r.body), &out); err != nil {
		t.Fatalf("%v: %s", err, r.body)
	}
	return out
}

func TestListUploadVerdictsFiltersByBrowse(t *testing.T) {
	e, _ := newChecksumEnv(t)
	ctx := context.Background()
	// A real upload of maven-verify (pending), and a rejected npm file of
	// npm-hosted, which anyone signed in may browse.
	wantStatus(t, e.req(t, "PUT", "/repository/maven-verify/"+verifiedJar, "the jar", "admin", nil, false), http.StatusCreated)
	if err := e.db.PutVerdict(ctx, meta.UploadVerdict{Repo: "npm-hosted", Path: "acme/-/acme-1.0.0.tgz", SHA256: strings.Repeat("a", 64),
		Coordinate: "acme", Version: "1.0.0", State: "rejected", Reason: "namespace", Detail: "acme is an internal name", UploadedBy: "ci"}); err != nil {
		t.Fatal(err)
	}

	all := verdicts(t, e.get(t, uploadsURL, "admin"))
	if len(all) != 2 || all[0].Repository != "npm-hosted" || all[1].Repository != "maven-verify" {
		t.Fatalf("admin: %+v", all)
	}
	v := all[1]
	if v.Format != "maven" || v.Path != verifiedJar || len(v.SHA256) != 64 || v.Coordinate != "com.example:lib" || v.Version != "1.0" ||
		v.State != "pending" || v.UploadedBy != "admin" || v.Created == "" || v.Updated == "" {
		t.Fatalf("maven-verify verdict: %+v", v)
	}
	if got := verdicts(t, e.get(t, uploadsURL+"?state=rejected", "admin")); len(got) != 1 || got[0].Reason != "namespace" {
		t.Fatalf("state=rejected: %+v", got)
	}
	if got := verdicts(t, e.get(t, uploadsURL+"?repository=maven-verify", "admin")); len(got) != 1 || got[0].Path != verifiedJar {
		t.Fatalf("repository=maven-verify: %+v", got)
	}
	wantStatus(t, e.get(t, uploadsURL+"?state=bogus", "admin"), http.StatusBadRequest)

	// Without authenticatedRead, reader and anonymous callers browse
	// npm-hosted (anonymous read) only.
	wantStatus(t, e.admin(t, "PUT", "/-/api/settings", `{"authenticatedRead":false}`), http.StatusOK)
	for _, user := range []string{"reader", ""} {
		if got := verdicts(t, e.get(t, uploadsURL, user)); len(got) != 1 || got[0].Repository != "npm-hosted" {
			t.Fatalf("%q: %+v", user, got)
		}
		wantStatus(t, e.get(t, uploadsURL+"?repository=maven-verify", user), http.StatusNotFound)
	}
}

func TestReleaseUploadVerdict(t *testing.T) {
	e, sink := newChecksumEnv(t)
	e.ui.Events = sink
	ctx := context.Background()
	url := "/repository/maven-verify/" + verifiedJar
	wantStatus(t, e.req(t, "PUT", url, "the jar", "admin", nil, false), http.StatusCreated)
	wantStatus(t, e.get(t, url, "admin"), http.StatusForbidden)
	v := verdicts(t, e.get(t, uploadsURL, "admin"))[0]
	body := `{"repository":"maven-verify","path":"` + verifiedJar + `","sha256":"` + v.SHA256 + `"}`

	wantStatus(t, e.req(t, "POST", uploadsReleaseURL, body, "reader", nil, true), http.StatusForbidden)
	wantStatus(t, e.req(t, "POST", uploadsReleaseURL, body, "admin", nil, false), http.StatusForbidden) // no UI header
	wantStatus(t, e.admin(t, "POST", uploadsReleaseURL, `{"repository":"maven-verify","path":"`+verifiedJar+`"}`), http.StatusBadRequest)
	wantStatus(t, e.admin(t, "POST", uploadsReleaseURL, strings.Replace(body, v.SHA256, strings.Repeat("0", 64), 1)), http.StatusNotFound)
	wantStatus(t, e.admin(t, "POST", uploadsReleaseURL, strings.Replace(body, `"maven-verify"`, `"nope"`, 1)), http.StatusNotFound)

	r := e.admin(t, "POST", uploadsReleaseURL, body)
	wantStatus(t, r, http.StatusOK)
	var released uploadVerdictJSON
	if err := json.Unmarshal([]byte(r.body), &released); err != nil || released.State != "released" || released.SHA256 != v.SHA256 ||
		released.Created != v.Created || released.Updated == "" {
		t.Fatalf("release: %v %s", err, r.body)
	}
	if r := e.get(t, url, "admin"); r.status != http.StatusOK || r.body != "the jar" {
		t.Fatalf("download after release: %d %s", r.status, r.body)
	}
	row, err := e.db.Verdict(ctx, "maven-verify", verifiedJar, v.SHA256)
	if err != nil || row.State != "released" || rfc3339(row.Created) != v.Created {
		t.Fatalf("stored: %+v %v (created was %s)", row, err, v.Created)
	}
	var ev []string
	for _, x := range sink.Events() {
		ev = append(ev, x.Kind+" "+x.Repo+" "+x.Subject+" "+x.Detail)
	}
	if want := "firewall.release maven-verify com.example:lib@1.0 upload " + verifiedJar + " sha256:" + v.SHA256; len(ev) != 1 || ev[0] != want {
		t.Fatalf("events: %q, want %q", ev, want)
	}
}

func TestReleaseVulnerabilityRefused(t *testing.T) {
	e, _ := newChecksumEnv(t)
	sum := strings.Repeat("b", 64)
	if err := e.db.PutVerdict(context.Background(), meta.UploadVerdict{Repo: "maven-verify", Path: verifiedJar, SHA256: sum,
		Coordinate: "com.example:lib", Version: "1.0", State: "rejected", Reason: "vulnerability", Detail: "GHSA-x"}); err != nil {
		t.Fatal(err)
	}
	r := e.admin(t, "POST", uploadsReleaseURL, `{"repository":"maven-verify","path":"`+verifiedJar+`","sha256":"`+sum+`"}`)
	wantStatus(t, r, http.StatusBadRequest)
	if !strings.Contains(r.body, "use /-/api/firewall/quarantine/release for vulnerabilities") {
		t.Fatalf("%s", r.body)
	}
	if v, err := e.db.Verdict(context.Background(), "maven-verify", verifiedJar, sum); err != nil || v.State != "rejected" {
		t.Fatalf("stored: %+v %v", v, err)
	}
}

// Every path that stores a hosted repository with its firewall enabled
// raises compat: the UI's create and update here (configuration as code and
// the Nexus API go through them), the first-start import in meta's tests.
func TestHostedFirewallRaisesCompat(t *testing.T) {
	compat := func(e *env) int {
		t.Helper()
		c, err := e.db.Compat(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	e := newEnv(t, "http://repo.example")
	before := compat(e)
	if before >= 11 {
		t.Fatalf("compat before: %d", before)
	}
	// A disabled firewall, and a proxy's, leave it.
	wantStatus(t, e.admin(t, "POST", "/-/api/repositories", `{"name":"npm-off","format":"npm","type":"hosted","firewall":{"enabled":false}}`), http.StatusCreated)
	wantStatus(t, e.admin(t, "POST", "/-/api/repositories", `{"name":"npm-prx","format":"npm","type":"proxy","remote":"https://registry.example/","firewall":{"enabled":true}}`), http.StatusCreated)
	if c := compat(e); c != before {
		t.Fatalf("compat after a disabled hosted and a proxy firewall: %d", c)
	}
	wantStatus(t, e.admin(t, "POST", "/-/api/repositories", `{"name":"npm-fw","format":"npm","type":"hosted","firewall":{"enabled":true,"namespaces":["^acme-"]}}`), http.StatusCreated)
	if c := compat(e); c != 11 {
		t.Fatalf("compat after create: %d", c)
	}

	e = newEnv(t, "http://repo.example") // update
	r := e.admin(t, "GET", "/-/api/repositories/maven-releases/config", "")
	wantStatus(t, r, http.StatusOK)
	var cfg map[string]any
	json.Unmarshal([]byte(r.body), &cfg)
	if cfg["firewall"] == nil {
		t.Fatalf("hosted maven has no firewall in its config: %s", r.body)
	}
	wantStatus(t, e.admin(t, "PUT", "/-/api/repositories/maven-releases", `{"firewall":{"enabled":true,"mode":"audit"}}`), http.StatusOK)
	if c := compat(e); c != 11 {
		t.Fatalf("compat after update: %d", c)
	}
}

// The repository config shows a hosted firewall with its defaults, and the
// hosted-only fields.
func TestHostedFirewallConfig(t *testing.T) {
	e := newEnvWith(t, "http://repo.example", func(c *config.Config) {
		c.Repositories = append(c.Repositories,
			config.Repository{Name: "npm-proxy", Format: "npm", Type: "proxy", Remote: "https://registry.example/"},
			config.Repository{Name: "npm-gate", Format: "npm", Type: "hosted",
				Firewall: &config.Firewall{Enabled: true, Verify: true, VerifyAgainst: "npm-proxy", Mode: "audit"}})
	})
	r := e.admin(t, "GET", "/-/api/repositories/npm-gate/config", "")
	wantStatus(t, r, http.StatusOK)
	var got struct{ Firewall *firewallJSON }
	if err := json.Unmarshal([]byte(r.body), &got); err != nil || got.Firewall == nil {
		t.Fatalf("%v %s", err, r.body)
	}
	if f := got.Firewall; !f.Enabled || !f.Verify || f.VerifyAgainst != "npm-proxy" || f.Mode != "audit" || !f.BlockMalicious ||
		f.BlockSeverityAtLeast != "none" || f.AllowList == nil || f.Namespaces == nil {
		t.Fatalf("firewall: %+v", f)
	}
	r = e.admin(t, "GET", "/-/api/repositories/npm-proxy/config", "")
	if !strings.Contains(r.body, `"mode":"enforce"`) {
		t.Fatalf("proxy firewall: %s", r.body)
	}
	r = e.admin(t, "GET", "/-/api/repositories/maven-public/config", "")
	if strings.Contains(r.body, `"firewall"`) {
		t.Fatalf("group firewall: %s", r.body)
	}
}
