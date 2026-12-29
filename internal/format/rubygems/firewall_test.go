package rubygems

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

// TestUploadFirewallNamespace: a hosted repository takes a gem inside its
// namespaces and refuses one outside them (403), which is then not listed.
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
	rp := *e.repos["gems-hosted"]
	rp.Firewall = &config.Firewall{Enabled: true, Namespaces: []string{`^acme-`}}
	e.repos["gems-hosted"] = &rp

	if w := e.push(t, "gems-hosted", gem(t, "acme-lib", "1.0.0", "", false)); w.Code != http.StatusOK {
		t.Fatalf("push inside the namespace: %d %s", w.Code, w.Body)
	}
	w := e.push(t, "gems-hosted", gem(t, "other-lib", "1.0.0", "", false))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "namespace") {
		t.Fatalf("push outside the namespace: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", "gems-hosted", "info/other-lib", nil); w.Code != http.StatusNotFound {
		t.Fatalf("info of the refused gem: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", "gems-hosted", "info/acme-lib", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "1.0.0") {
		t.Fatalf("info of the accepted gem: %d %s", w.Code, w.Body)
	}
}
