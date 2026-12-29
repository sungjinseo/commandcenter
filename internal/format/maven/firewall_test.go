package maven_test

// The upload firewall at the Maven PUT: the real verdict engine
// (vuln.Service.Admit) behind repo.Store.Admit, the remote of the
// verifyAgainst proxy faked. An external test package, as vuln imports maven.

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/blob"
	"commandcenter/internal/config"
	"commandcenter/internal/format/maven"
	"commandcenter/internal/meta"
	"commandcenter/internal/meta/metatest"
	"commandcenter/internal/proxy"
	"commandcenter/internal/repo"
	"commandcenter/internal/resolve"
	"commandcenter/internal/upstream"
	"commandcenter/internal/vuln"
)

const centralURL = "https://central.example/maven2/"

// remote is the remote of the proxy central: bodies by URL (absent: 404),
// or status for every request when it is set.
type remote struct {
	pages  map[string]string
	status int
}

func (f *remote) get(_ context.Context, url string) (*http.Response, error) {
	status, body := f.status, ""
	if status == 0 {
		var ok bool
		if body, ok = f.pages[url]; ok {
			status = http.StatusOK
		} else {
			status = http.StatusNotFound
		}
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
}

type fwEnv struct {
	h      *maven.Handler
	reg    *repo.Registry
	db     *meta.DB
	store  *repo.Store
	remote *remote
}

// newFirewallEnv has the proxy central and the hosted release repository
// ext, whose firewall verifies uploads against central.
func newFirewallEnv(t *testing.T) *fwEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	b, err := blob.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	db, err := meta.Open(metatest.URL(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	reg := repo.NewRegistry(db, nil)
	for _, d := range []config.Repository{
		{Name: "central", Format: "maven", Type: "proxy", Remote: centralURL},
		{Name: "ext", Format: "maven", Type: "hosted", VersionPolicy: "release", WritePolicy: "allow_once",
			Firewall: &config.Firewall{Enabled: true, Verify: true, VerifyAgainst: "central"}},
		{Name: "public", Format: "maven", Type: "group", Members: []string{"ext", "central"}},
	} {
		if _, err := reg.CreateDef(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	e := &fwEnv{reg: reg, db: db, remote: &remote{pages: map[string]string{}}}
	svc := &vuln.Service{DB: db, Repos: reg, TempDir: dir}
	t.Cleanup(svc.Close) // before the database closes
	svc.Upstream = func(_ context.Context, rp *repo.Repository) upstream.Getter {
		if rp.Name != "central" {
			t.Errorf("Upstream asked for %q", rp.Name)
		}
		return e.remote.get
	}
	store := &repo.Store{Blobs: map[string]*blob.Store{repo.DefaultStore: b}, DB: db, Now: time.Now, Lookup: reg.Get}
	store.Admit = func(ctx context.Context, rp *repo.Repository, path string, sums blob.Sums) (string, error) {
		v, err := svc.Admit(ctx, rp, path, sums)
		return v.State, err
	}
	store.Firewall = svc.Firewall
	e.store = store
	e.h = maven.New(store, &resolve.Resolver{Store: store, Fetcher: proxy.New(store, http.DefaultClient, 1)})
	return e
}

func (e *fwEnv) do(method, path, body string) *httptest.ResponseRecorder {
	return e.doIn("ext", method, path, body)
}

func (e *fwEnv) doIn(repoName, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, "/repository/"+repoName+"/"+path, strings.NewReader(body))
	e.h.Serve(w, r, e.reg.Get(repoName), path)
	return w
}

// official publishes content at path on the remote: its .sha1.
func (e *fwEnv) official(path, content string) {
	sum := sha1.Sum([]byte(content))
	e.remote.pages[centralURL+path+".sha1"] = hex.EncodeToString(sum[:])
}

// verdict is the recorded verdict of content at path, "state/reason", or "none".
func (e *fwEnv) verdict(t *testing.T, path, content string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	v, err := e.db.Verdict(context.Background(), "ext", path, hex.EncodeToString(sum[:]))
	if errors.Is(err, meta.ErrNotFound) {
		return "none"
	}
	if err != nil {
		t.Fatal(err)
	}
	return v.State + "/" + v.Reason
}

const (
	dirPath   = "org/springframework/boot/spring-boot/3.5.0/"
	pomPath   = dirPath + "spring-boot-3.5.0.pom"
	jarPath   = dirPath + "spring-boot-3.5.0.jar"
	srcPath   = dirPath + "spring-boot-3.5.0-sources.jar"
	metaPath  = "org/springframework/boot/spring-boot/maven-metadata.xml"
	pomBody   = `<project><modelVersion>4.0.0</modelVersion><groupId>org.springframework.boot</groupId><artifactId>spring-boot</artifactId><version>3.5.0</version></project>`
	metaBody  = `<metadata><groupId>org.springframework.boot</groupId><artifactId>spring-boot</artifactId><versioning><versions><version>3.5.0</version></versions></versioning></metadata>`
	jarBody   = "official jar"
	srcBody   = "rebuilt sources"
	sha1Of    = "da39a3ee5e6b4b0d3255bfef95601890afd80709"
	pendingHd = "pending"
)

// TestDeployVerifiedRepo deploys as mvn deploy does (each file, then its
// checksum files, then the GA metadata) to a repository that verifies
// against central, which publishes the POM and the jar but not the sources:
// each file is judged on its own, and the refusal of the sources leaves the
// verdicts of the others as they were (Review Focus 1).
func TestDeployVerifiedRepo(t *testing.T) {
	e := newFirewallEnv(t)
	e.official(pomPath, pomBody)
	e.official(jarPath, jarBody)
	for _, put := range []struct{ path, body string }{
		{pomPath, pomBody}, {pomPath + ".sha1", sha1Of}, {pomPath + ".md5", "x"},
		{jarPath, jarBody}, {jarPath + ".sha1", sha1Of},
		{metaPath, metaBody}, {metaPath + ".sha1", sha1Of},
	} {
		if w := e.do(http.MethodPut, put.path, put.body); w.Code != http.StatusCreated || w.Header().Get(repo.FirewallHeader) != "" {
			t.Fatalf("PUT %s: %d %q %v", put.path, w.Code, w.Body, w.Header())
		}
	}
	w := e.do(http.MethodPut, srcPath, srcBody)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "not-upstream") {
		t.Fatalf("PUT sources: %d %q", w.Code, w.Body)
	}
	for path, want := range map[string]string{
		pomPath: "passed/", jarPath: "passed/", srcPath: "rejected/not-upstream",
	} {
		body := map[string]string{pomPath: pomBody, jarPath: jarBody, srcPath: srcBody}[path]
		if got := e.verdict(t, path, body); got != want {
			t.Errorf("verdict of %s = %s, want %s", path, got, want)
		}
	}
	if got := e.verdict(t, metaPath, metaBody); got != "none" {
		t.Errorf("maven-metadata.xml was judged: %s", got)
	}
	if w := e.do(http.MethodGet, srcPath, ""); w.Code != http.StatusNotFound {
		t.Errorf("GET of the refused sources: %d, want 404 (not recorded)", w.Code)
	}
	if w := e.do(http.MethodGet, jarPath, ""); w.Code != http.StatusOK || w.Body.String() != jarBody {
		t.Errorf("GET jar: %d %q", w.Code, w.Body)
	}
	// The metadata rebuilt from the stored files names the version.
	if w := e.do(http.MethodGet, metaPath, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<version>3.5.0</version>") {
		t.Errorf("GET maven-metadata.xml: %d %q", w.Code, w.Body)
	}
}

// TestDeployPendingHeader: a remote that cannot answer (503) leaves the
// file stored pending, with Maven's 201 and the firewall header.
func TestDeployPendingHeader(t *testing.T) {
	e := newFirewallEnv(t)
	e.remote.status = http.StatusServiceUnavailable
	w := e.do(http.MethodPut, pomPath, pomBody)
	if w.Code != http.StatusCreated || w.Header().Get(repo.FirewallHeader) != pendingHd {
		t.Fatalf("PUT pom: %d %q %v", w.Code, w.Body, w.Header())
	}
	if got := e.verdict(t, pomPath, pomBody); got != "pending/no-evidence" {
		t.Fatalf("verdict %s, want pending/no-evidence", got)
	}
	if w := e.do(http.MethodPut, pomPath+".sha1", sha1Of); w.Code != http.StatusCreated || w.Header().Get(repo.FirewallHeader) != "" {
		t.Fatalf("PUT pom.sha1: %d %v", w.Code, w.Header())
	}
}

// TestGroupDoesNotServePendingMember (Review Focus 3): a group whose hosted
// member holds a pending file answers the member's 403, and does not fall
// through to the proxy behind it, which has a file at the same path.
func TestGroupDoesNotServePendingMember(t *testing.T) {
	e := newFirewallEnv(t)
	e.remote.status = http.StatusServiceUnavailable
	if w := e.do(http.MethodPut, jarPath, "internal jar"); w.Code != http.StatusCreated || w.Header().Get(repo.FirewallHeader) != pendingHd {
		t.Fatalf("PUT jar: %d %q %v", w.Code, w.Body, w.Header())
	}
	if _, err := e.store.Put(context.Background(), "central", jarPath, "application/java-archive", strings.NewReader(jarBody)); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		w := e.doIn("public", method, jarPath, "")
		if w.Code != http.StatusForbidden || w.Body.String() == jarBody {
			t.Fatalf("%s through the group: %d %q, want 403", method, w.Code, w.Body)
		}
		if method == http.MethodGet && !strings.Contains(w.Body.String(), "pending verification against the official repository") {
			t.Fatalf("GET body %q", w.Body)
		}
		if w := e.do(method, jarPath, ""); w.Code != http.StatusForbidden {
			t.Fatalf("%s from ext: %d", method, w.Code)
		}
	}
	// The proxy alone still serves its copy.
	if w := e.doIn("central", http.MethodGet, jarPath, ""); w.Code != http.StatusOK || w.Body.String() != jarBody {
		t.Fatalf("GET from central: %d %q", w.Code, w.Body)
	}
}
