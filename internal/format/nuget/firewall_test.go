package nuget

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"commandcenter/internal/blob"
	"commandcenter/internal/config"
	"commandcenter/internal/repo"
	"commandcenter/internal/vuln"
)

// TestUploadFirewallNamespace: a hosted repository takes a package inside
// its namespaces and refuses one outside them (403), which is then not
// listed. The coordinate is the lower-cased package ID.
func TestUploadFirewallNamespace(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	// The real verdict engine, its OSV data offline so the test asks no one.
	svc := &vuln.Service{DB: e.h.Store.DB, TempDir: t.TempDir()}
	t.Cleanup(svc.Close) // before the database closes
	set := vuln.DefaultSettings()
	set.Mode = "offline"
	if err := svc.DB.SetSettingJSON(ctx, vuln.SettingKey, set); err != nil {
		t.Fatal(err)
	}
	e.h.Store.Admit = func(ctx context.Context, rp *repo.Repository, path string, sums blob.Sums) (string, error) {
		v, err := svc.Admit(ctx, rp, path, sums)
		return v.State, err
	}
	rp := *e.repos["nuget-hosted"]
	rp.Firewall = &config.Firewall{Enabled: true, Namespaces: []string{`^acme\.`}}
	e.repos["nuget-hosted"] = &rp

	if w := e.push(t, "nuget-hosted", nupkg(t, "Acme.Lib", "1.0.0", "")); w.Code != http.StatusCreated {
		t.Fatalf("push inside the namespace: %d %s", w.Code, w.Body)
	}
	w := e.push(t, "nuget-hosted", nupkg(t, "Other.Lib", "1.0.0", ""))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "namespace") {
		t.Fatalf("push outside the namespace: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", "nuget-hosted", "v3-flatcontainer/other.lib/index.json", nil); w.Code != http.StatusNotFound {
		t.Fatalf("versions of the refused package: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", "nuget-hosted", "v3-flatcontainer/acme.lib/index.json", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "1.0.0") {
		t.Fatalf("versions of the accepted package: %d %s", w.Code, w.Body)
	}
}
