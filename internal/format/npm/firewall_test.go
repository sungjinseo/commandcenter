package npm

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/auth"
	"commandcenter/internal/blob"
	"commandcenter/internal/config"
	"commandcenter/internal/meta"
	"commandcenter/internal/meta/metatest"
	"commandcenter/internal/proxy"
	"commandcenter/internal/repo"
	"commandcenter/internal/resolve"
	"commandcenter/internal/upstream"
	"commandcenter/internal/vuln"
)

const registryURL = "https://registry.example/"

// newFirewallEnv is an env whose repository npm-ext has an upload firewall
// that verifies against the proxy npm-up, whose remote answers from pages
// (absent: 404), or with status for every request when *status is set.
func newFirewallEnv(t *testing.T, pages map[string]string, status *int) *env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	b, _ := blob.Open(dir)
	db, err := meta.Open(metatest.URL(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	defs := []config.Repository{
		{Name: "npm-up", Format: "npm", Type: "proxy", Remote: registryURL},
		{Name: "npm-ext", Format: "npm", Type: "hosted", WritePolicy: "allow_once",
			Firewall: &config.Firewall{Enabled: true, Verify: true, VerifyAgainst: "npm-up"}},
	}
	reg := repo.NewRegistry(db, nil)
	for _, d := range defs {
		if _, err := reg.CreateDef(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	svc := &vuln.Service{DB: db, Repos: reg, TempDir: dir}
	t.Cleanup(svc.Close) // before the database closes
	svc.Upstream = func(context.Context, *repo.Repository) upstream.Getter {
		return func(_ context.Context, url string) (*http.Response, error) {
			code, body := *status, ""
			if code == 0 {
				var ok bool
				if body, ok = pages[url]; ok {
					code = http.StatusOK
				} else {
					code = http.StatusNotFound
				}
			}
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
		}
	}
	store := &repo.Store{Blobs: map[string]*blob.Store{repo.DefaultStore: b}, DB: db, Now: time.Now, Lookup: reg.Get}
	store.Admit = func(ctx context.Context, rp *repo.Repository, path string, sums blob.Sums) (string, error) {
		v, err := svc.Admit(ctx, rp, path, sums)
		return v.State, err
	}
	cfg := &config.Config{Repositories: defs}
	res := &resolve.Resolver{Store: store, Fetcher: proxy.New(store, http.DefaultClient, 1)}
	repos := map[string]*repo.Repository{}
	for _, d := range defs {
		repos[d.Name] = reg.Get(d.Name)
	}
	return &env{h: New(store, res, auth.New(cfg, db), func() string { return base }), repos: repos}
}

// officialVersion is the registry's document of name@version whose tarball is tgz.
func officialVersion(name, version string, tgz []byte) string {
	s := sha512.Sum512(tgz)
	b, _ := json.Marshal(map[string]any{"name": name, "version": version, "dist": map[string]string{
		"integrity": "sha512-" + base64.StdEncoding.EncodeToString(s[:]),
		"tarball":   registryURL + name + "/-/" + name + "-" + version + ".tgz",
	}})
	return string(b)
}

// TestPublishChecksumMismatch: a version whose tarball differs from the
// registry's is refused (403) and the package document stays without it;
// the version that matches is published.
func TestPublishChecksumMismatch(t *testing.T) {
	var status int
	pages := map[string]string{
		registryURL + "lodash/4.17.20": officialVersion("lodash", "4.17.20", testTarball("lodash", "4.17.20", []byte("official"))),
		registryURL + "lodash/4.17.21": officialVersion("lodash", "4.17.21", testTarball("lodash", "4.17.21", []byte("official"))),
	}
	e := newFirewallEnv(t, pages, &status)
	if w := e.do("PUT", "npm-ext", "lodash", publishBody("lodash", "4.17.20", []byte("official"), false), ci); w.Code != 201 || w.Header().Get(repo.FirewallHeader) != "" {
		t.Fatalf("publish of the official tarball: %d %s %v", w.Code, w.Body, w.Header())
	}
	w := e.do("PUT", "npm-ext", "lodash", publishBody("lodash", "4.17.21", []byte("tampered"), false), ci)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "checksum-mismatch") {
		t.Fatalf("publish of a tampered tarball: %d %s", w.Code, w.Body)
	}
	m := jsonBody(t, e.do("GET", "npm-ext", "lodash", "", anon))
	if get(m, "versions", "4.17.21") != nil || get(m, "versions", "4.17.20") == nil || get(m, "dist-tags", "latest") != "4.17.20" {
		t.Fatalf("package document = %v", m)
	}
	if w := e.do("GET", "npm-ext", "lodash/-/lodash-4.17.21.tgz", "", anon); w.Code != 404 {
		t.Fatalf("refused tarball: %d", w.Code)
	}
}

// TestPublishPendingHeader: a registry that cannot answer leaves the
// version published pending, with npm's 201 and the firewall header.
func TestPublishPendingHeader(t *testing.T) {
	status := http.StatusServiceUnavailable
	e := newFirewallEnv(t, nil, &status)
	w := e.do("PUT", "npm-ext", "lodash", publishBody("lodash", "4.17.21", []byte("x"), false), ci)
	if w.Code != 201 || w.Header().Get(repo.FirewallHeader) != "pending" {
		t.Fatalf("publish: %d %s %v", w.Code, w.Body, w.Header())
	}
}

// A caller who may add but not edit, publishing a stored version again
// (writePolicy allow), is refused before the firewall judges the tarball:
// no verdict is recorded for it.
func TestRepublishRefusedBeforeFirewall(t *testing.T) {
	status := http.StatusServiceUnavailable // every upload is held pending
	e := newFirewallEnv(t, map[string]string{}, &status)
	e.repos["npm-ext"].WritePolicy = "allow"
	if w := e.do("PUT", "npm-ext", "lodash", publishBody("lodash", "4.17.21", []byte("first"), false), ci); w.Code != 201 {
		t.Fatalf("first publish: %d %s", w.Code, w.Body)
	}
	db := e.h.Store.DB
	if err := db.CreateRole(t.Context(), meta.Role{ID: "add-ext", Privileges: []meta.Privilege{{Target: "repo:npm-ext",
		Actions: []string{meta.ActionRead, meta.ActionAdd}}}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateUser(t.Context(), metaUser("adder", "add-ext")); err != nil {
		t.Fatal(err)
	}
	a, err := auth.Open(t.Context(), db, db)
	if err != nil {
		t.Fatal(err)
	}
	e.h.Auth = a
	adder, _ := a.Lookup("adder")
	if w := e.do("PUT", "npm-ext", "lodash", publishBody("lodash", "4.17.21", []byte("second"), false), adder); w.Code != 403 {
		t.Fatalf("publish again without edit: %d %s", w.Code, w.Body)
	}
	if vs, err := db.ListVerdicts(context.Background(), "npm-ext", "", 10); err != nil || len(vs) != 1 {
		t.Fatalf("verdicts %+v %v, want the first publish's only", vs, err)
	}
}
