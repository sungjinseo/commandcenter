package composer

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
// listed. The coordinate is vendor/package.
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
	rp := *e.repos["composer-hosted"]
	rp.Firewall = &config.Firewall{Enabled: true, Namespaces: []string{`^acme/`}}
	e.repos["composer-hosted"] = &rp

	upload := func(name string) (int, string) {
		w := e.upload(t, "composer-hosted", name, "1.0.0", archive(t, "", composerJSON(name, "")))
		return w.Code, w.Body.String()
	}
	if code, body := upload("acme/lib"); code != http.StatusCreated {
		t.Fatalf("upload inside the namespace: %d %s", code, body)
	}
	if code, body := upload("other/lib"); code != http.StatusForbidden || !strings.Contains(body, "namespace") {
		t.Fatalf("upload outside the namespace: %d %s", code, body)
	}
	if w := e.do("GET", "composer-hosted", "p2/other/lib.json", nil); w.Code != http.StatusNotFound {
		t.Fatalf("metadata of the refused package: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", "composer-hosted", "p2/acme/lib.json", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "1.0.0") {
		t.Fatalf("metadata of the accepted package: %d %s", w.Code, w.Body)
	}
}
