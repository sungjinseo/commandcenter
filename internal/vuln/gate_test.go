package vuln

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"commandcenter/internal/blob"
	"commandcenter/internal/config"
	"commandcenter/internal/meta"
	"commandcenter/internal/repo"
	"commandcenter/internal/upstream"
)

// fakeRemote is the Getter of the verifyAgainst proxy: pages by URL, an
// error for every request when err is set, and the number of requests.
type fakeRemote struct {
	pages map[string]string // URL -> body; absent answers 404
	err   error
	hook  func() // run once, before the first answer
	calls atomic.Int32
}

func (f *fakeRemote) get(_ context.Context, url string) (*http.Response, error) {
	f.calls.Add(1)
	if h := f.hook; h != nil {
		f.hook = nil
		h()
	}
	if f.err != nil {
		return nil, f.err
	}
	body, ok := f.pages[url]
	status := http.StatusOK
	if !ok {
		status = http.StatusNotFound
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
}

type gateEnv struct {
	*env
	remote *fakeRemote
}

const centralURL = "https://central.example/maven2/"

// newGateEnv is newEnv (offline) with Maven repositories: the proxy
// maven-central, and hosted ones with firewalls: maven-ext (verify against
// maven-central), maven-closed (verify with bundles only), maven-audit
// (verify, audit mode) and maven-internal (namespace ^com\.example\.).
func newGateEnv(t *testing.T) *gateEnv {
	t.Helper()
	e := &gateEnv{env: newEnv(t, "offline"), remote: &fakeRemote{pages: map[string]string{}}}
	for _, d := range []config.Repository{
		{Name: "maven-central", Format: "maven", Type: "proxy", Remote: centralURL},
		{Name: "maven-ext", Format: "maven", Type: "hosted", Firewall: &config.Firewall{Enabled: true, Verify: true, VerifyAgainst: "maven-central"}},
		{Name: "maven-closed", Format: "maven", Type: "hosted", Firewall: &config.Firewall{Enabled: true, Verify: true}},
		{Name: "maven-audit", Format: "maven", Type: "hosted", Firewall: &config.Firewall{Enabled: true, Verify: true, Mode: "audit"}},
		{Name: "maven-internal", Format: "maven", Type: "hosted", Firewall: &config.Firewall{Enabled: true, Namespaces: []string{`^com\.example\.`}}},
		{Name: "maven-plain", Format: "maven", Type: "hosted"},
	} {
		if _, err := e.s.Repos.CreateDef(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	e.s.Upstream = func(_ context.Context, rp *repo.Repository) upstream.Getter {
		if rp.Name != "maven-central" {
			t.Errorf("Upstream asked for %q", rp.Name)
		}
		return e.remote.get
	}
	return e
}

func sumsOf(content string) blob.Sums {
	h1, h256, h512 := sha1.Sum([]byte(content)), sha256.Sum256([]byte(content)), sha512.Sum512([]byte(content))
	return blob.Sums{SHA1: hex.EncodeToString(h1[:]), SHA256: hex.EncodeToString(h256[:]), SHA512: hex.EncodeToString(h512[:]),
		Size: int64(len(content))}
}

func (e *gateEnv) admit(t *testing.T, repoName, path, content string) (Verdict, error) {
	t.Helper()
	rp := e.s.Repos.Get(repoName)
	if rp == nil {
		t.Fatalf("no repository %q", repoName)
	}
	return e.s.Admit(ctx, rp, path, sumsOf(content))
}

// stored is the recorded verdict of content at path, "state/reason", or "none".
func (e *gateEnv) stored(t *testing.T, repoName, path, content string) string {
	t.Helper()
	v, err := e.s.DB.Verdict(ctx, repoName, path, sumsOf(content).SHA256)
	if errors.Is(err, meta.ErrNotFound) {
		return "none"
	}
	if err != nil {
		t.Fatal(err)
	}
	return v.State + "/" + v.Reason
}

func (e *gateEnv) bundle(t *testing.T, path, content string) {
	t.Helper()
	s := sumsOf(content)
	if _, _, conflicts, err := e.s.DB.PutUpstreamChecksums(ctx, []meta.UpstreamChecksum{{Format: "maven", Path: path, SHA1: s.SHA1,
		SHA256: s.SHA256, Bundle: "test.ccsum"}}); err != nil || len(conflicts) != 0 {
		t.Fatal(err, conflicts)
	}
}

func wantRefused(t *testing.T, err error, parts ...string) {
	t.Helper()
	if repo.StatusOf(err) != http.StatusForbidden {
		t.Fatalf("err %v, want 403", err)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Fatalf("err %q lacks %q", err, p)
		}
	}
}

const jar = "org/demo/lib/1.0/lib-1.0.jar"

func TestAdmitNamespace(t *testing.T) {
	e := newGateEnv(t)
	other := "com/other/x/1/x-1.jar"
	v, err := e.admit(t, "maven-internal", other, "x")
	wantRefused(t, err, "com.other:x", "namespace", `^com\.example\.`)
	if v.State != "rejected" || v.Reason != "namespace" || e.stored(t, "maven-internal", other, "x") != "rejected/namespace" {
		t.Fatalf("verdict %+v, stored %s", v, e.stored(t, "maven-internal", other, "x"))
	}
	ours := "com/example/app/x/1/x-1.jar" // com.example.app:x
	if v, err := e.admit(t, "maven-internal", ours, "x"); err != nil || v.State != "passed" || e.stored(t, "maven-internal", ours, "x") != "passed/" {
		t.Fatalf("ours: %+v %v", v, err)
	}
	if evs := e.ev.list(); len(evs) != 1 || !strings.HasPrefix(evs[0], "firewall.blocked maven-internal com.other:x@1 ") ||
		!strings.Contains(evs[0], "namespace") {
		t.Fatalf("events: %q", evs)
	}
	// The same refusal again is no new event.
	e.admit(t, "maven-internal", other, "x")
	if evs := e.ev.list(); len(evs) != 1 {
		t.Fatalf("events after a repeat: %q", evs)
	}
}

func TestAdmitMalicious(t *testing.T) {
	e := newGateEnv(t)
	mal := `{"id":"MAL-2024-0002","modified":"2024-05-01T00:00:00Z","summary":"Malicious code in com.example:evil",
"affected":[{"package":{"ecosystem":"Maven","name":"com.example.app:evil"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"}]}]}]}`
	if _, err := e.s.Import(ctx, bytes.NewReader(makeZip(t, [][2]string{{"MAL-2024-0002.json", mal}})), "admin"); err != nil {
		t.Fatal(err)
	}
	path := "com/example/app/evil/1.0/evil-1.0.jar"
	v, err := e.admit(t, "maven-internal", path, "evil")
	wantRefused(t, err, "com.example.app:evil@1.0", "vulnerability", "MAL-2024-0002")
	if v.State != "rejected" || v.Reason != "vulnerability" || !strings.Contains(v.Detail, "MAL-2024-0002") {
		t.Fatalf("verdict %+v", v)
	}
	// The allow list releases it, as on a proxy: Release with the verdict's
	// coordinate and version (the upload verdicts tab's Release), with no
	// quarantine row.
	row, err := e.s.DB.Verdict(ctx, "maven-internal", path, sumsOf("evil").SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if entry, err := e.s.Release(ctx, "maven-internal", row.Coordinate, row.Version); err != nil || entry != AllowEntry("com.example.app:evil", "1.0") {
		t.Fatalf("release: %q %v", entry, err)
	}
	if v, err := e.admit(t, "maven-internal", path, "evil"); err != nil || v.State != "passed" {
		t.Fatalf("allow-listed: %+v %v", v, err)
	}
}

func TestAdmitVerifyBundle(t *testing.T) {
	e := newGateEnv(t)
	e.bundle(t, jar, "official")
	if v, err := e.admit(t, "maven-closed", jar, "official"); err != nil || v.State != "passed" {
		t.Fatalf("same: %+v %v", v, err)
	}
	v, err := e.admit(t, "maven-closed", jar, "forged")
	wantRefused(t, err, "org.demo:lib@1.0", "checksum-mismatch", "test.ccsum")
	if v.State != "rejected" || v.Reason != "checksum-mismatch" || e.stored(t, "maven-closed", jar, "forged") != "rejected/checksum-mismatch" {
		t.Fatalf("forged: %+v", v)
	}
	// The bundle answers before the remote.
	if v, err := e.admit(t, "maven-ext", jar, "official"); err != nil || v.State != "passed" || e.remote.calls.Load() != 0 {
		t.Fatalf("ext: %+v %v, %d remote calls", v, err, e.remote.calls.Load())
	}
}

func TestAdmitVerifyProxyCache(t *testing.T) {
	e := newGateEnv(t)
	s := sumsOf("official")
	if err := e.s.DB.PutAsset(ctx, meta.Asset{Repo: "maven-central", Path: jar, BlobSHA256: s.SHA256, SHA1: s.SHA1, Size: s.Size,
		ContentType: "application/java-archive", CreatedAt: time.Now(), LastModified: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if v, err := e.admit(t, "maven-ext", jar, "official"); err != nil || v.State != "passed" {
		t.Fatalf("cached: %+v %v", v, err)
	}
	_, err := e.admit(t, "maven-ext", jar, "forged")
	wantRefused(t, err, "checksum-mismatch")
	if n := e.remote.calls.Load(); n != 0 {
		t.Fatalf("%d remote calls", n)
	}
}

func TestAdmitVerifyRemote(t *testing.T) {
	e := newGateEnv(t)
	e.remote.pages[centralURL+jar+".sha1"] = sumsOf("official").SHA1
	if v, err := e.admit(t, "maven-ext", jar, "official"); err != nil || v.State != "passed" {
		t.Fatalf("official: %+v %v", v, err)
	}
	_, err := e.admit(t, "maven-ext", jar, "forged")
	wantRefused(t, err, "checksum-mismatch")

	absent := "org/demo/lib/9.9/lib-9.9.jar"
	v, err := e.admit(t, "maven-ext", absent, "x")
	wantRefused(t, err, "org.demo:lib@9.9", "not-upstream")
	if v.State != "rejected" || v.Reason != "not-upstream" {
		t.Fatalf("absent: %+v", v)
	}

	e.remote.err = fmt.Errorf("%w: down", upstream.ErrUnavailable)
	v, err = e.admit(t, "maven-ext", "org/demo/lib/2.0/lib-2.0.jar", "x")
	if err != nil || v.State != "pending" || v.Reason != "no-evidence" || e.stored(t, "maven-ext", "org/demo/lib/2.0/lib-2.0.jar", "x") != "pending/no-evidence" {
		t.Fatalf("unavailable: %+v %v", v, err)
	}
}

// A remote the proxy holds back (blocked, offline) gives no evidence: the
// Getter's error is whatever the proxy returns.
func TestAdmitBlockedProxy(t *testing.T) {
	e := newGateEnv(t)
	e.remote.err = fmt.Errorf("remote blocked: %w", errors.New("repository maven-central is blocked"))
	if v, err := e.admit(t, "maven-ext", jar, "x"); err != nil || v.State != "pending" || v.Reason != "no-evidence" {
		t.Fatalf("%+v %v", v, err)
	}
	// No Getter at all is no remote either.
	e.s.Upstream = func(context.Context, *repo.Repository) upstream.Getter { return nil }
	if v, err := e.admit(t, "maven-ext", jar, "x"); err != nil || v.State != "pending" {
		t.Fatalf("nil getter: %+v %v", v, err)
	}
}

func TestAdmitVerifyNoProxy(t *testing.T) {
	e := newGateEnv(t)
	if v, err := e.admit(t, "maven-closed", jar, "x"); err != nil || v.State != "pending" || v.Reason != "no-evidence" {
		t.Fatalf("%+v %v", v, err)
	}
	if n := e.remote.calls.Load(); n != 0 {
		t.Fatalf("%d remote calls", n)
	}
}

func TestAdmitAudit(t *testing.T) {
	e := newGateEnv(t)
	e.bundle(t, jar, "official")
	v, err := e.admit(t, "maven-audit", jar, "forged")
	if err != nil || v.State != "audit" || v.Reason != "checksum-mismatch" || e.stored(t, "maven-audit", jar, "forged") != "audit/checksum-mismatch" {
		t.Fatalf("%+v %v", v, err)
	}
	other := "org/demo/lib/2.0/lib-2.0.jar"
	if v, err := e.admit(t, "maven-audit", other, "x"); err != nil || v.State != "audit" || v.Reason != "no-evidence" {
		t.Fatalf("no evidence: %+v %v", v, err)
	}
}

func TestAdmitReleasedSameHash(t *testing.T) {
	e := newGateEnv(t)
	e.bundle(t, jar, "official")
	if err := e.s.DB.PutVerdict(ctx, meta.UploadVerdict{Repo: "maven-closed", Path: jar, SHA256: sumsOf("patched").SHA256,
		Coordinate: "org.demo:lib", Version: "1.0", State: "released", Reason: "checksum-mismatch"}); err != nil {
		t.Fatal(err)
	}
	if v, err := e.admit(t, "maven-closed", jar, "patched"); err != nil || v.State != "released" || e.stored(t, "maven-closed", jar, "patched") != "released/checksum-mismatch" {
		t.Fatalf("same hash: %+v %v", v, err)
	}
	_, err := e.admit(t, "maven-closed", jar, "patched again")
	wantRefused(t, err, "checksum-mismatch")
	if got := e.stored(t, "maven-closed", jar, "patched again"); got != "rejected/checksum-mismatch" {
		t.Fatalf("new content: %s", got)
	}
	// The released content keeps its row.
	if got := e.stored(t, "maven-closed", jar, "patched"); got != "released/checksum-mismatch" {
		t.Fatalf("released content after a refused upload: %s", got)
	}
}

// Files that are no package file, or no component, get no verdict; nor do
// repositories without an enabled firewall.
func TestAdmitSkips(t *testing.T) {
	e := newGateEnv(t)
	for _, c := range [][2]string{
		{"maven-closed", jar + ".sha1"}, {"maven-closed", jar + ".md5"}, {"maven-closed", jar + ".asc.sha256"},
		{"maven-closed", "org/demo/lib/maven-metadata.xml"}, {"maven-closed", "org/demo/lib/maven-metadata.xml.sha512"},
		{"maven-closed", "archetype-catalog.xml"}, {"maven-closed", ".meta/prefixes.txt"},
		{"maven-plain", "lib.jar"}, {"maven-plain", jar}, {"maven-central", jar}, {"npm-hosted", "evil/-/evil-1.0.0.tgz"},
	} {
		if v, err := e.admit(t, c[0], c[1], "x"); err != nil || v != (Verdict{}) || e.stored(t, c[0], c[1], "x") != "none" {
			t.Errorf("%s %s: %+v %v", c[0], c[1], v, err)
		}
	}
	// A signature is a published file: it is compared.
	if v, _ := e.admit(t, "maven-closed", jar+".asc", "x"); v.State != "pending" {
		t.Fatalf("asc: %+v", v)
	}
}

// A Maven repository that verifies or has namespaces refuses a file of no
// component, which it could not judge; in audit mode it is stored, with no
// verdict.
func TestAdmitUnclassified(t *testing.T) {
	e := newGateEnv(t)
	for _, name := range []string{"maven-closed", "maven-internal"} {
		for _, path := range []string{"lib.jar", "org/demo/lib/1.0/other-2.0.jar"} {
			_, err := e.admit(t, name, path, "x")
			wantRefused(t, err, path, "names no Maven component")
			if got := e.stored(t, name, path, "x"); got != "none" {
				t.Errorf("%s %s: verdict %s recorded", name, path, got)
			}
		}
	}
	if v, err := e.admit(t, "maven-audit", "lib.jar", "x"); err != nil || v != (Verdict{}) || e.stored(t, "maven-audit", "lib.jar", "x") != "none" {
		t.Fatalf("audit: %+v %v", v, err)
	}
}

// A hosted file with no sha256 cannot have its verdict looked up: it is
// not served (fail closed).
func TestFirewallHostedNoSHA256(t *testing.T) {
	e := newGateEnv(t)
	if err := e.s.Firewall(ctx, "maven-closed", jar, ""); repo.StatusOf(err) != http.StatusServiceUnavailable {
		t.Fatalf("err %v, want 503", err)
	}
	if err := e.s.Firewall(ctx, "maven-plain", jar, ""); err != nil {
		t.Fatalf("no firewall: %v", err)
	}
}

// PruneRefused deletes the verdicts of refused uploads once they are old.
func TestPruneRefused(t *testing.T) {
	e := newGateEnv(t)
	e.admit(t, "maven-internal", jar, "outside")
	if n, err := e.s.PruneRefused(ctx); err != nil || n != 0 {
		t.Fatalf("young: %d %v", n, err)
	}
	defer func(d time.Duration) { refusedAge = d }(refusedAge)
	refusedAge = -time.Hour
	if n, err := e.s.PruneRefused(ctx); err != nil || n != 1 || e.stored(t, "maven-internal", jar, "outside") != "none" {
		t.Fatalf("old: %d %v", n, err)
	}
}

func TestReverify(t *testing.T) {
	e := newGateEnv(t)
	good, bad, still := "org/demo/lib/1.0/lib-1.0.jar", "org/demo/lib/1.0/lib-1.0.pom", "org/demo/lib/1.0/lib-1.0-sources.jar"
	for _, p := range []string{good, bad, still} {
		if v, err := e.admit(t, "maven-closed", p, "uploaded "+p); err != nil || v.State != "pending" {
			t.Fatalf("%s: %+v %v", p, v, err)
		}
		s := sumsOf("uploaded " + p)
		if err := e.s.DB.PutAsset(ctx, meta.Asset{Repo: "maven-closed", Path: p, BlobSHA256: s.SHA256, SHA1: s.SHA1, SHA512: s.SHA512,
			Size: s.Size, CreatedAt: time.Now(), LastModified: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	e.bundle(t, good, "uploaded "+good)
	e.bundle(t, bad, "the official pom")
	passed, rejected, err := e.s.Reverify(ctx, "maven")
	if err != nil || passed != 1 || rejected != 1 {
		t.Fatalf("reverify: %d %d %v", passed, rejected, err)
	}
	for p, want := range map[string]string{good: "passed/", bad: "rejected/checksum-mismatch", still: "pending/no-evidence"} {
		if got := e.stored(t, "maven-closed", p, "uploaded "+p); got != want {
			t.Errorf("%s: %s, want %s", p, got, want)
		}
	}
	kinds := map[string]int{}
	for _, ev := range e.ev.list() {
		kind, rest, _ := strings.Cut(ev, " ")
		if !strings.HasPrefix(rest, "maven-closed org.demo:lib@1.0 ") {
			t.Errorf("event %q", ev)
		}
		kinds[kind]++
	}
	if len(kinds) != 2 || kinds["firewall.verified"] != 1 || kinds["firewall.blocked"] != 1 {
		t.Fatalf("events: %v", kinds)
	}
	// Nothing more to decide; another format has none.
	if p, r, err := e.s.Reverify(ctx, "maven"); err != nil || p != 0 || r != 0 {
		t.Fatalf("again: %d %d %v", p, r, err)
	}
	if p, r, err := e.s.Reverify(ctx, "npm"); err != nil || p != 0 || r != 0 {
		t.Fatalf("npm: %d %d %v", p, r, err)
	}
}

// Reverify writes only over the row it read: a verdict an upload writes
// during the pass stands, here another content of the path uploaded while
// the remote is asked about the stored one.
func TestReverifyRace(t *testing.T) {
	e := newGateEnv(t)
	e.remote.err = errors.New("down")
	if v, err := e.admit(t, "maven-ext", jar, "official"); err != nil || v.State != "pending" {
		t.Fatalf("admit: %+v %v", v, err)
	}
	s := sumsOf("official")
	if err := e.s.DB.PutAsset(ctx, meta.Asset{Repo: "maven-ext", Path: jar, BlobSHA256: s.SHA256, SHA1: s.SHA1, Size: s.Size,
		CreatedAt: time.Now(), LastModified: time.Now()}); err != nil {
		t.Fatal(err)
	}
	e.remote.err = nil
	e.remote.pages[centralURL+jar+".sha1"] = s.SHA1
	newer := meta.UploadVerdict{Repo: "maven-ext", Path: jar, SHA256: sumsOf("newer").SHA256, Coordinate: "org.demo:lib", Version: "1.0",
		State: "pending", Reason: "no-evidence", Detail: "the newer upload"}
	e.remote.hook = func() {
		if err := e.s.DB.PutVerdict(ctx, newer); err != nil {
			t.Error(err)
		}
		// and the stored content is judged by an upload of it too
		if _, err := e.admit(t, "maven-ext", jar, "official"); err != nil {
			t.Error(err)
		}
	}
	passed, rejected, err := e.s.Reverify(ctx, "maven")
	if err != nil || rejected != 0 || passed != 0 {
		t.Fatalf("reverify: %d %d %v", passed, rejected, err)
	}
	got, err := e.s.DB.Verdict(ctx, "maven-ext", jar, newer.SHA256)
	if err != nil || got.State != "pending" || got.Detail != "the newer upload" {
		t.Fatalf("newer row: %+v %v", got, err)
	}
	if st := e.stored(t, "maven-ext", jar, "official"); st != "passed/" {
		t.Fatalf("stored content: %s", st)
	}
	for _, ev := range e.ev.list() {
		if strings.HasPrefix(ev, "firewall.verified") {
			t.Fatalf("event of a write that did not apply: %q", ev)
		}
	}
}

// A pending verdict whose content was never stored is deleted after a day;
// a younger one is kept for its upload to finish.
func TestReverifyOrphans(t *testing.T) {
	e := newGateEnv(t)
	old := meta.UploadVerdict{Repo: "maven-closed", Path: jar, SHA256: "aa", State: "pending", Reason: "no-evidence",
		Created: time.Now().Add(-25 * time.Hour), Updated: time.Now().Add(-25 * time.Hour)}
	young := meta.UploadVerdict{Repo: "maven-closed", Path: jar, SHA256: "bb", State: "pending", Reason: "no-evidence",
		Created: time.Now().Add(-time.Hour), Updated: time.Now().Add(-time.Hour)}
	for _, v := range []meta.UploadVerdict{old, young} {
		if err := e.s.DB.PutVerdict(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	if p, r, err := e.s.Reverify(ctx, ""); err != nil || p != 0 || r != 0 {
		t.Fatalf("reverify: %d %d %v", p, r, err)
	}
	if _, err := e.s.DB.Verdict(ctx, "maven-closed", jar, "aa"); !errors.Is(err, meta.ErrNotFound) {
		t.Fatalf("old orphan: %v", err)
	}
	got, err := e.s.DB.Verdict(ctx, "maven-closed", jar, "bb")
	if err != nil || got.State != "pending" || !got.Updated.After(young.Updated) {
		t.Fatalf("young orphan: %+v %v", got, err)
	}
}

// Content already passed at the path is not judged again (R12).
func TestAdmitPassedSameHash(t *testing.T) {
	e := newGateEnv(t)
	e.remote.pages[centralURL+jar+".sha1"] = sumsOf("official").SHA1
	for i := range 2 {
		if v, err := e.admit(t, "maven-ext", jar, "official"); err != nil || v.State != "passed" {
			t.Fatalf("upload %d: %+v %v", i, v, err)
		}
	}
	if n := e.remote.calls.Load(); n != 1 {
		t.Fatalf("%d remote calls, want 1", n)
	}
}

// An upload judging content again restarts its orphan clock: a re-upload of
// content first judged days ago, not yet stored, keeps its pending row.
func TestReverifyKeepsReupload(t *testing.T) {
	e := newGateEnv(t)
	days := time.Now().Add(-72 * time.Hour)
	if err := e.s.DB.PutVerdict(ctx, meta.UploadVerdict{Repo: "maven-closed", Path: jar, SHA256: sumsOf("a").SHA256,
		Coordinate: "org.demo:lib", Version: "1.0", State: "pending", Reason: "no-evidence", Created: days, Updated: days}); err != nil {
		t.Fatal(err)
	}
	b := sumsOf("b") // the file stored at the path is other content
	if err := e.s.DB.PutAsset(ctx, meta.Asset{Repo: "maven-closed", Path: jar, BlobSHA256: b.SHA256, SHA1: b.SHA1, Size: b.Size,
		CreatedAt: time.Now(), LastModified: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if v, err := e.admit(t, "maven-closed", jar, "a"); err != nil || v.State != "pending" {
		t.Fatalf("re-upload: %+v %v", v, err)
	}
	if _, _, err := e.s.Reverify(ctx, "maven"); err != nil {
		t.Fatal(err)
	}
	if got := e.stored(t, "maven-closed", jar, "a"); got != "pending/no-evidence" {
		t.Fatalf("re-uploaded content: %s", got)
	}
}

// A hosted download applies the upload verdict of the stored content:
// pending and rejected are refused, other content at the path and files
// with no verdict are served.
func TestFirewallHostedPending(t *testing.T) {
	e := newGateEnv(t)
	if v, _ := e.admit(t, "maven-closed", jar, "unverified"); v.State != "pending" {
		t.Fatalf("verdict %+v", v)
	}
	err := e.s.Firewall(ctx, "maven-closed", jar, sumsOf("unverified").SHA256)
	wantRefused(t, err, "org.demo:lib@1.0", "pending verification against the official repository")
	// Another content at the path has no verdict: stored before the firewall.
	if err := e.s.Firewall(ctx, "maven-closed", jar, sumsOf("older").SHA256); err != nil {
		t.Fatalf("no verdict: %v", err)
	}
	// Rejected (a namespace), with its reason.
	e.admit(t, "maven-internal", jar, "outside")
	wantRefused(t, e.s.Firewall(ctx, "maven-internal", jar, sumsOf("outside").SHA256), "org.demo:lib@1.0", "namespace")
	// Passed, released and audit are served.
	e.bundle(t, jar, "official")
	e.admit(t, "maven-closed", jar, "official")
	if err := e.s.Firewall(ctx, "maven-closed", jar, sumsOf("official").SHA256); err != nil {
		t.Fatalf("passed: %v", err)
	}
	if v, _ := e.admit(t, "maven-audit", jar, "unverified"); v.State != "audit" {
		t.Fatalf("audit verdict %+v", v)
	}
	if err := e.s.Firewall(ctx, "maven-audit", jar, sumsOf("unverified").SHA256); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if err := e.s.DB.PutVerdict(ctx, meta.UploadVerdict{Repo: "maven-closed", Path: jar, SHA256: sumsOf("released").SHA256,
		Coordinate: "org.demo:lib", Version: "1.0", State: "released"}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Firewall(ctx, "maven-closed", jar, sumsOf("released").SHA256); err != nil {
		t.Fatalf("released: %v", err)
	}
	// A repository without a firewall is not asked.
	if err := e.s.DB.PutVerdict(ctx, meta.UploadVerdict{Repo: "maven-plain", Path: jar, SHA256: sumsOf("x").SHA256,
		Coordinate: "org.demo:lib", Version: "1.0", State: "pending"}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Firewall(ctx, "maven-plain", jar, sumsOf("x").SHA256); err != nil {
		t.Fatalf("plain: %v", err)
	}
}

// A verdict that cannot be read refuses the download (fail closed); a file
// the upload firewall does not judge does not ask.
func TestFirewallHostedDBError(t *testing.T) {
	e := newGateEnv(t)
	e.s.DB.Close()
	err := e.s.Firewall(ctx, "maven-closed", jar, sumsOf("x").SHA256)
	if repo.StatusOf(err) != http.StatusServiceUnavailable {
		t.Fatalf("err %v, want 503", err)
	}
	if err := e.s.Firewall(ctx, "maven-closed", jar+".sha1", sumsOf("x").SHA256); err != nil {
		t.Fatalf("checksum file: %v", err)
	}
}

// An advisory published after the upload is caught at the download, as on a
// proxy.
func TestFirewallHostedOSV(t *testing.T) {
	e := newGateEnv(t)
	e.bundle(t, jar, "official")
	if v, err := e.admit(t, "maven-closed", jar, "official"); err != nil || v.State != "passed" {
		t.Fatalf("upload: %+v %v", v, err)
	}
	mal := `{"id":"MAL-2024-0003","modified":"2024-05-01T00:00:00Z","summary":"Malicious code in org.demo:lib",
"affected":[{"package":{"ecosystem":"Maven","name":"org.demo:lib"},"ranges":[{"type":"ECOSYSTEM","events":[{"introduced":"0"}]}]}]}`
	if _, err := e.s.Import(ctx, bytes.NewReader(makeZip(t, [][2]string{{"MAL-2024-0003.json", mal}})), "admin"); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, e.s.Firewall(ctx, "maven-closed", jar, sumsOf("official").SHA256), "org.demo:lib@1.0 is quarantined", "MAL-2024-0003")
	// Audit mode serves it.
	if err := e.s.Firewall(ctx, "maven-audit", jar, sumsOf("official").SHA256); err != nil {
		t.Fatalf("audit: %v", err)
	}
}

// A proxy in audit mode records what it would refuse and serves it.
func TestFirewallProxyAudit(t *testing.T) {
	e := newEnv(t, "online")
	if _, err := e.s.Repos.CreateDef(ctx, config.Repository{Name: "npm-audit", Format: "npm", Type: "proxy", Remote: "https://registry.example/",
		Firewall: &config.Firewall{Enabled: true, Mode: "audit", BlockSeverityAtLeast: "critical"}}); err != nil {
		t.Fatal(err)
	}
	e.osv.affected["npm|evil|1.0.0"] = []string{"MAL-2024-0001"}
	e.osv.vulns["MAL-2024-0001"] = malEvil
	if err := e.s.Firewall(ctx, "npm-audit", "evil/-/evil-1.0.0.tgz", ""); err != nil {
		t.Fatalf("audit refused: %v", err)
	}
	items, err := e.s.DB.ListQuarantine(ctx, "npm-audit", 10)
	if err != nil || len(items) != 1 || items[0].Name != "evil" || !items[0].Malicious {
		t.Fatalf("quarantine: %+v %v", items, err)
	}
	if evs := e.ev.list(); len(evs) != 1 || evs[0] != "firewall.blocked npm-audit evil@1.0.0 MAL-2024-0001" {
		t.Fatalf("events: %q", evs)
	}
}
