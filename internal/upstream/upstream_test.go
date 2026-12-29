package upstream

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var (
	hex40 = strings.Repeat("ab", 20)
	hex64 = strings.Repeat("cd", 32)
)

func get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return http.DefaultClient.Do(req)
}

// serve answers each escaped request path with its body; others are 404.
func serve(t *testing.T, pages map[string]string) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := pages[r.URL.EscapedPath()]
		if !ok {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, body)
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

func lookup(format, base, path string) (Checksums, error) {
	return Lookup(context.Background(), get, format, base, path)
}

func wantErr(t *testing.T, format, base, path string, want error) {
	t.Helper()
	if c, err := lookup(format, base, path); !errors.Is(err, want) {
		t.Errorf("%s %s: %+v, %v, want %v", format, path, c, err, want)
	}
}

func want(t *testing.T, format, base, path string, sums Checksums) {
	t.Helper()
	if c, err := lookup(format, base, path); err != nil || c != sums {
		t.Errorf("%s %s: %+v, %v, want %+v", format, path, c, err, sums)
	}
}

func TestMavenSha1(t *testing.T) {
	const jar = "g/x/1.0/x-1.0.jar"
	base := serve(t, map[string]string{
		"/m2/" + jar + ".sha1":            strings.ToUpper(hex40) + "  x.jar\n",
		"/m2/g/x/1.0/x-1.0.pom.sha1":      "<html>not a checksum</html>",
		"/m2/g/x/1.0/x-1.0-big.jar.sha1":  hex40 + strings.Repeat(" ", maxBody),
		"/m2/g/x/1.0/x-1.0-none.jar.sha1": "",
	}) + "/m2"
	want(t, "maven", base, jar, Checksums{SHA1: hex40})
	want(t, "maven", base+"/", jar, Checksums{SHA1: hex40})
	wantErr(t, "maven", base, "g/x/2.0/x-2.0.jar", ErrNotUpstream)
	wantErr(t, "maven", base, "g/x/1.0/x-1.0.pom", ErrUnavailable)
	wantErr(t, "maven", base, "g/x/1.0/x-1.0-big.jar", ErrUnavailable)
	wantErr(t, "maven", base, "g/x/1.0/x-1.0-none.jar", ErrUnavailable)

	for status, sentinel := range map[int]error{410: ErrNotUpstream, 503: ErrUnavailable, 403: ErrUnavailable} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
		wantErr(t, "maven", ts.URL, jar, sentinel)
		ts.Close()
		wantErr(t, "maven", ts.URL, jar, ErrUnavailable) // connection refused
	}
}

// Maven Central often has no checksum file of a signature: the signature
// itself is read then.
func TestMavenSignatureWithoutSha1(t *testing.T) {
	const asc = "g/x/1.0/x-1.0.jar.asc"
	body := "-----BEGIN PGP SIGNATURE-----\n\niQIzBAABCAAd\n-----END PGP SIGNATURE-----\n"
	s1, s256, s512 := sha1.Sum([]byte(body)), sha256.Sum256([]byte(body)), sha512.Sum512([]byte(body))
	base := serve(t, map[string]string{
		"/" + asc:                         body,
		"/g/x/1.0/x-1.0.pom.asc":          strings.Repeat("a", 1<<20+1),
		"/g/x/1.0/x-1.0.jar":              "jar",
		"/g/x/1.0/x-1.0-page.jar.asc":     "<html>blocked</html>",
		"/g/x/1.0/x-1.0-cut.jar.asc":      "-----BEGIN PGP SIGNATURE-----\n\niQIz",
		"/g/x/1.0/x-1.0-sig.jar.asc":      body,
		"/g/x/1.0/x-1.0-sig.jar.asc.sha1": hex40,
	})
	want(t, "maven", base, asc, Checksums{SHA1: hex.EncodeToString(s1[:]), SHA256: hex.EncodeToString(s256[:]), SHA512: hex.EncodeToString(s512[:])})
	want(t, "maven", base, "g/x/1.0/x-1.0-sig.jar.asc", Checksums{SHA1: hex40}) // a published .sha1 wins
	wantErr(t, "maven", base, "g/x/1.0/x-1.0.pom.asc", ErrUnavailable)          // over 1 MiB
	wantErr(t, "maven", base, "g/x/2.0/x-2.0.jar.asc", ErrNotUpstream)          // both 404
	wantErr(t, "maven", base, "g/x/1.0/x-1.0-page.jar.asc", ErrUnavailable)     // a 200 that is no signature
	wantErr(t, "maven", base, "g/x/1.0/x-1.0-cut.jar.asc", ErrUnavailable)      // a truncated one
	wantErr(t, "maven", base, "g/x/1.0/x-1.0.jar", ErrNotUpstream)              // only a signature is read itself

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".sha1") {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	wantErr(t, "maven", down.URL, asc, ErrUnavailable)
}

func TestNpmIntegrity(t *testing.T) {
	sum := sha512.Sum512([]byte("tgz"))
	sri := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
	base := serve(t, map[string]string{
		"/demo": `{"name":"demo","versions":{
			"1.0.0":{"dist":{"tarball":"https://r.example/demo/-/demo-1.0.0.tgz","integrity":"` + sri + `","shasum":"` + hex40 + `"}},
			"0.9.0":{"dist":{"tarball":"https://r.example/demo/-/demo-0.9.0.tgz","shasum":"` + strings.ToUpper(hex40) + `"}},
			"0.8.0":{"dist":{"tarball":"https://r.example/demo/-/demo-0.8.0.tgz","integrity":"sha1-qqo=","shasum":"` + hex40 + `"}},
			"0.7.0":{"dist":{"tarball":"https://r.example/demo/-/demo-0.7.0.tgz","integrity":"sha512-AAAA"}},
			"0.6.0":{"dist":{"tarball":"https://r.example/demo/-/demo-0.6.0.tgz"}}}}`,
		"/@s%2fp":  `{"name":"@s/p","versions":{"1.0.0":{"dist":{"tarball":"https://r.example/@s/p/-/p-1.0.0.tgz","integrity":"` + sri + `"}}}}`,
		"/garbage": "<html>",
		"/empty":   `{}`,
		"/null":    `null`,
		"/error":   `{"error":"blocked"}`,
		"/other":   `{"name":"demo","versions":{}}`,
		"/gone":    `{"name":"gone"}`,
	})
	full := Checksums{SHA512: hex.EncodeToString(sum[:])}
	want(t, "npm", base, "demo/-/demo-1.0.0.tgz", full)
	want(t, "npm", base, "@s/p/-/p-1.0.0.tgz", full)
	want(t, "npm", base, "demo/-/demo-0.9.0.tgz", Checksums{SHA1: hex40})
	want(t, "npm", base, "demo/-/demo-0.8.0.tgz", Checksums{SHA1: hex40})
	wantErr(t, "npm", base, "demo/-/demo-2.0.0.tgz", ErrNotUpstream)
	wantErr(t, "npm", base, "absent/-/absent-1.0.0.tgz", ErrNotUpstream)
	wantErr(t, "npm", base, "demo/package.json", ErrNotUpstream)
	wantErr(t, "npm", base, "demo/-/demo-0.7.0.tgz", ErrUnavailable)
	wantErr(t, "npm", base, "demo/-/demo-0.6.0.tgz", ErrUnavailable)
	wantErr(t, "npm", base, "garbage/-/garbage-1.0.0.tgz", ErrUnavailable)
	for _, name := range []string{"empty", "null", "error", "other"} {
		wantErr(t, "npm", base, name+"/-/"+name+"-1.0.0.tgz", ErrUnavailable)
	}
	wantErr(t, "npm", base, "gone/-/gone-1.0.0.tgz", ErrNotUpstream) // every version unpublished
}

func TestNpmVersionDocument(t *testing.T) {
	const other = "0000000000000000000000000000000000000000"
	doc := func(name, version, sum string) string {
		return `{"name":"` + name + `","version":"` + version + `","dist":{"shasum":"` + sum + `"}}`
	}
	packument := func(name string) string {
		return `{"name":"` + name + `","versions":{"1.0.0":{"dist":{"tarball":"https://r.example/` + name + `/-/p-1.0.0.tgz","shasum":"` + other + `"}}}}`
	}
	for _, c := range []struct {
		title, name string
		status      int    // of the version document
		body        string // of the version document
		sum         string // "" when the lookup must fail
		packument   int    // requests for the packument
	}{
		{"used", "p", 200, doc("p", "1.0.0", hex40), hex40, 0},
		{"scoped", "@s/p", 200, doc("@s/p", "1.0.0", hex40), hex40, 0},
		{"404", "p", 404, "", other, 1},
		{"405", "@s/p", 405, "", other, 1},
		{"other version", "p", 200, doc("p", "2.0.0", hex40), other, 1},
		{"other name", "p", 200, doc("q", "1.0.0", hex40), other, 1},
		{"unparseable", "p", 200, "<html>", other, 1},
		{"503", "p", 503, "", "", 0},
		{"no checksum", "p", 200, doc("p", "1.0.0", ""), "", 0},
	} {
		escaped := strings.Replace(c.name, "/", "%2f", 1)
		hits := 0
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.EscapedPath() {
			case "/" + escaped + "/1.0.0":
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			case "/" + escaped:
				hits++
				io.WriteString(w, packument(c.name))
			default:
				t.Errorf("%s: unexpected request %s", c.title, r.URL.EscapedPath())
			}
		}))
		got, err := lookup("npm", ts.URL, c.name+"/-/p-1.0.0.tgz")
		ts.Close()
		if c.sum == "" && !errors.Is(err, ErrUnavailable) || c.sum != "" && (err != nil || got != Checksums{SHA1: c.sum}) {
			t.Errorf("%s: %+v, %v", c.title, got, err)
		}
		if hits != c.packument {
			t.Errorf("%s: %d packument requests, want %d", c.title, hits, c.packument)
		}
	}
}

func TestPypiSimpleHash(t *testing.T) {
	base := serve(t, map[string]string{
		"/simple/demo/": `<!DOCTYPE html><html><body>
			<a href="../../packages/ab/demo-1.0-py3-none-any.whl#sha256=` + strings.ToUpper(hex64) + `" data-requires-python="&gt;=3">demo-1.0-py3-none-any.whl</a>
			<a href='https://files.example/demo-1.0%2Blocal.tar.gz#sha256=` + hex64 + `'>demo-1.0+local.tar.gz</a>
			<a href="demo-0.9.tar.gz#md5=00">demo-0.9.tar.gz</a></body></html>`,
		"/simple/demo-pkg/":    `<a href="Demo_Pkg-1.0.tar.gz#sha256=` + hex64 + `">Demo_Pkg-1.0.tar.gz</a>`,
		"/simple/python-2to3/": `<a href="python-2to3-1.0.tar.gz#sha256=` + hex64 + `">python-2to3-1.0.tar.gz</a>`,
		"/simple/garbage/":     `{"files":[]}`,
		"/simple/blocked/":     `<!DOCTYPE html><html><body><a href="https://portal.example/login">Sign in</a></body></html>`,
		"/simple/emptied/":     `<!DOCTYPE html><html><head><meta name="pypi:repository-version" content="1.0"></head><body></body></html>`,
	})
	sums := Checksums{SHA256: hex64}
	want(t, "pypi", base, "packages/demo/demo-1.0-py3-none-any.whl", sums)
	want(t, "pypi", base, "packages/demo/demo-1.0+local.tar.gz", sums)
	want(t, "pypi", base, "packages/demo-pkg/Demo_Pkg-1.0.tar.gz", sums)
	want(t, "pypi", base, "Demo_Pkg-1.0.tar.gz", sums)
	want(t, "pypi", base, "packages/python-2to3/python-2to3-1.0.tar.gz", sums)
	wantErr(t, "pypi", base, "packages/demo/demo-2.0.tar.gz", ErrNotUpstream)
	wantErr(t, "pypi", base, "packages/absent/absent-1.0.tar.gz", ErrNotUpstream)
	wantErr(t, "pypi", base, "packages/demo/noversion.tar.gz", ErrNotUpstream)
	wantErr(t, "pypi", base, "packages/demo/demo-0.9.tar.gz", ErrUnavailable)
	wantErr(t, "pypi", base, "packages/garbage/garbage-1.0.tar.gz", ErrUnavailable)
	wantErr(t, "pypi", base, "packages/blocked/blocked-1.0.tar.gz", ErrUnavailable)
	wantErr(t, "pypi", base, "packages/emptied/emptied-1.0.tar.gz", ErrNotUpstream)
}

func TestLookupTimeout(t *testing.T) {
	stop := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/body/") {
			w.(http.Flusher).Flush() // the headers arrive, the body does not
		}
		<-stop
	}))
	defer ts.Close()
	defer close(stop)
	for _, base := range []string{ts.URL, ts.URL + "/body"} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		if _, err := Lookup(ctx, get, "maven", base, "g/x/1.0/x-1.0.jar"); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: %v, want ErrUnavailable", base, err)
		}
		cancel()
	}
}

func TestMatches(t *testing.T) {
	c := Checksums{SHA1: hex40, SHA256: hex64}
	up := strings.ToUpper
	for _, m := range []struct {
		sha1, sha256, sha512 string
		want                 bool
	}{
		{up(hex40), up(hex64), "", true},
		{hex40, "", "", true},
		{hex40, hex64, "ff", true}, // c has no sha512
		{hex40, hex40, "", false},
		{"", "", "ff", false},
		{"", "", "", false},
	} {
		if got := c.Matches(m.sha1, m.sha256, m.sha512); got != m.want {
			t.Errorf("Matches(%q, %q, %q) = %v", m.sha1, m.sha256, m.sha512, got)
		}
	}
	if (Checksums{}).Matches(hex40, hex64, "") {
		t.Error("no checksums matched")
	}
}
