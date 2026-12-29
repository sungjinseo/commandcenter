package r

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

// TestUploadFirewallNamespace: a hosted repository takes a package inside its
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
	rp := *e.repos["r-hosted"]
	rp.Firewall = &config.Firewall{Enabled: true, Namespaces: []string{`^acme`}}
	e.repos["r-hosted"] = &rp

	upload := func(name string) (int, string) {
		desc := "Package: " + name + "\nVersion: 1.0.0\nTitle: t\nDescription: d\nLicense: MIT\n"
		w := e.do("PUT", "r-hosted", "src/contrib/"+name+"_1.0.0.tar.gz", tarGz(name, desc, ""))
		return w.Code, w.Body.String()
	}
	if code, body := upload("acmelib"); code != http.StatusCreated {
		t.Fatalf("upload inside the namespace: %d %s", code, body)
	}
	if code, body := upload("otherlib"); code != http.StatusForbidden || !strings.Contains(body, "namespace") {
		t.Fatalf("upload outside the namespace: %d %s", code, body)
	}
	w := e.do("GET", "r-hosted", "src/contrib/PACKAGES", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Package: acmelib") || strings.Contains(w.Body.String(), "otherlib") {
		t.Fatalf("PACKAGES: %d %s", w.Code, w.Body)
	}
}
