package golang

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

// TestUploadFirewallNamespace: a hosted repository takes a module inside its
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
	rp := *e.repos["go-hosted"]
	rp.Firewall = &config.Firewall{Enabled: true, Namespaces: []string{`^example\.com/acme/`}}
	e.repos["go-hosted"] = &rp

	upload := func(module string) (int, string) {
		zipb := moduleZip(t, module, "v1.0.0", "module "+module+"\n")
		w := e.do("PUT", "go-hosted", module+"/@v/v1.0.0.zip", bytes.NewReader(zipb))
		return w.Code, w.Body.String()
	}
	if code, body := upload("example.com/acme/lib"); code != http.StatusCreated {
		t.Fatalf("upload inside the namespace: %d %s", code, body)
	}
	if code, body := upload("example.com/other/lib"); code != http.StatusForbidden || !strings.Contains(body, "namespace") {
		t.Fatalf("upload outside the namespace: %d %s", code, body)
	}
	if w := e.do("GET", "go-hosted", "example.com/other/lib/@v/list", nil); strings.Contains(w.Body.String(), "v1.0.0") {
		t.Fatalf("list of the refused module: %d %s", w.Code, w.Body)
	}
	for _, ext := range []string{"zip", "mod", "info"} {
		if w := e.do("GET", "go-hosted", "example.com/other/lib/@v/v1.0.0."+ext, nil); w.Code != http.StatusNotFound {
			t.Fatalf("refused .%s: %d %s", ext, w.Code, w.Body)
		}
	}
	if w := e.do("GET", "go-hosted", "example.com/acme/lib/@v/list", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "v1.0.0") {
		t.Fatalf("list of the accepted module: %d %s", w.Code, w.Body)
	}
}
