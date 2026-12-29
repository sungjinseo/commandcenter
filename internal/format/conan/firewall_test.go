package conan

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

// TestUploadFirewallNamespace: a hosted repository takes a recipe inside
// its namespaces and refuses one outside them (403), which then has no
// revision. The coordinate is the name, without user and channel.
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
	rp := *e.repos["conan-hosted"]
	rp.Firewall = &config.Firewall{Enabled: true, Namespaces: []string{`^acme-`}}
	e.repos["conan-hosted"] = &rp

	const rrev = "0123456789abcdef0123456789abcdef"
	put := func(name string) (int, string) {
		ref := Ref{Name: name, Version: "1.0", User: "_", Channel: "_"}
		w := e.do("PUT", "conan-hosted", RecipeFile(ref, rrev, "conanfile.py"), recipeFiles("a")["conanfile.py"])
		return w.Code, w.Body.String()
	}
	if code, body := put("acme-lib"); code != http.StatusCreated {
		t.Fatalf("upload inside the namespace: %d %s", code, body)
	}
	if code, body := put("other-lib"); code != http.StatusForbidden || !strings.Contains(body, "namespace") {
		t.Fatalf("upload outside the namespace: %d %s", code, body)
	}
	if w := e.do("GET", "conan-hosted", "v2/conans/other-lib/1.0/_/_/revisions", nil); w.Code != http.StatusNotFound {
		t.Fatalf("revisions of the refused recipe: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", "conan-hosted", "v2/conans/acme-lib/1.0/_/_/revisions", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), rrev) {
		t.Fatalf("revisions of the accepted recipe: %d %s", w.Code, w.Body)
	}
}
