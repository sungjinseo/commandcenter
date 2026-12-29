package cargo

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"

	"commandcenter/internal/blob"
	"commandcenter/internal/config"
	"commandcenter/internal/repo"
	"commandcenter/internal/vuln"
)

// TestUploadFirewallNamespace: a hosted repository takes a crate inside its
// namespaces and refuses one outside them (403), which is then not indexed.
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
	rp := *e.repos["cargo-hosted"]
	rp.Firewall = &config.Firewall{Enabled: true, Namespaces: []string{`^acme-`}}
	e.repos["cargo-hosted"] = &rp

	publish := func(name string) (int, string) {
		body := publishCrate(t, `{"name":"`+name+`","vers":"1.0.0","deps":[],"features":{}}`, []byte("x"))
		w := e.do("PUT", "cargo-hosted", "api/v1/crates/new", bytes.NewReader(body))
		return w.Code, w.Body.String()
	}
	if code, body := publish("acme-lib"); code != http.StatusOK {
		t.Fatalf("publish inside the namespace: %d %s", code, body)
	}
	if code, body := publish("other-lib"); code != http.StatusForbidden || !strings.Contains(body, "namespace") {
		t.Fatalf("publish outside the namespace: %d %s", code, body)
	}
	if w := e.do("GET", "cargo-hosted", "ot/he/other-lib", nil); w.Code != http.StatusNotFound {
		t.Fatalf("index of the refused crate: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", "cargo-hosted", "ac/me/acme-lib", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "acme-lib") {
		t.Fatalf("index of the accepted crate: %d %s", w.Code, w.Body)
	}
}
