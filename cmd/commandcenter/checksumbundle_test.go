package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"commandcenter/internal/upstream"
)

// remote serves the given bodies by request path (as sent), 404 otherwise.
func remote(t *testing.T, pages map[string]string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := pages[r.URL.EscapedPath()]
		if !ok {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func folder(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, b := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func sha1Hex(b []byte) string { s := sha1.Sum(b); return hex.EncodeToString(s[:]) }

func jarWith(t *testing.T, props ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for i, p := range props {
		w, err := zw.Create(fmt.Sprintf("META-INF/maven/g/a%d/pom.properties", i))
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, p)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func bundleTarball(t *testing.T, packageJSON string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "package/package.json", Mode: 0o644, Size: int64(len(packageJSON)), Typeflag: tar.TypeReg})
	io.WriteString(tw, packageJSON)
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// bundle runs checksum-bundle and returns its output, the entries of the
// bundle by path and its error.
func bundle(t *testing.T, format, dir, url string, extra ...string) (string, map[string]upstream.BundleEntry, error) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "out.ccsum")
	var stdout bytes.Buffer
	err := run(append([]string{"checksum-bundle", "-format", format, "-dir", dir, "-out", out, "-remote", url}, extra...), nil, &stdout)
	b, rerr := os.ReadFile(out)
	if rerr != nil {
		t.Fatalf("no bundle: %v (run: %v, output %q)", rerr, err, stdout.String())
	}
	entries := map[string]upstream.BundleEntry{}
	h, bad, rerr := upstream.ReadBundle(bytes.NewReader(b), func(e upstream.BundleEntry) error {
		entries[e.Path] = e
		return nil
	})
	if rerr != nil || bad != 0 {
		t.Fatalf("ReadBundle: bad=%d err=%v", bad, rerr)
	}
	if h.Remote == "" || h.Created.IsZero() || h.Tool != "commandcenter "+version {
		t.Errorf("header = %+v", h)
	}
	sum := sha256.Sum256(b)
	if want := fmt.Sprintf("bundle %s sha256 %x, %d files\n", out, sum, len(entries)); !strings.HasSuffix(stdout.String(), want) {
		t.Errorf("output %q does not end with %q", stdout.String(), want)
	}
	return stdout.String(), entries, err
}

const pom = `<project><groupId>org.acme</groupId><artifactId>lib</artifactId><version>1.0</version></project>`

func TestChecksumBundleMavenLayout(t *testing.T) {
	jar := []byte("jar bytes")
	url := remote(t, map[string]string{
		"/org/acme/lib/1.0/lib-1.0.jar.sha1": sha1Hex(jar),
		"/org/acme/lib/1.0/lib-1.0.pom.sha1": sha1Hex([]byte(pom)) + "  lib-1.0.pom\n",
	})
	dir := folder(t, map[string][]byte{
		"org/acme/lib/1.0/lib-1.0.jar":          jar,
		"org/acme/lib/1.0/lib-1.0.pom":          []byte(pom),
		"org/acme/lib/1.0/lib-1.0.jar.sha1":     []byte("ignored"),
		"org/acme/lib/1.0/_remote.repositories": []byte("ignored"),
		"org/acme/lib/1.0/_maven.repositories":  []byte("ignored"),
		"org/acme/lib/maven-metadata.xml":       []byte("ignored"),
	})
	out, entries, err := bundle(t, "maven", dir, url)
	if err != nil || len(entries) != 2 || strings.Count(out, "\n") != 1 {
		t.Fatalf("err=%v entries=%v output=%q", err, entries, out)
	}
	e := entries["org/acme/lib/1.0/lib-1.0.jar"]
	s256, s512 := sha256.Sum256(jar), sha512.Sum512(jar)
	want := upstream.BundleEntry{Format: "maven", Path: "org/acme/lib/1.0/lib-1.0.jar", Coordinate: "org.acme:lib", Version: "1.0",
		SHA1: sha1Hex(jar), SHA256: hex.EncodeToString(s256[:]), SHA512: hex.EncodeToString(s512[:])}
	if e != want {
		t.Errorf("entry = %+v, want %+v", e, want)
	}
}

func TestChecksumBundleMavenFlat(t *testing.T) {
	// lib has pom.properties, among those of a shaded dependency; tool and its
	// sources jar have only the pom beside them.
	lib := jarWith(t, "groupId=com.shaded\nartifactId=dep\nversion=9\n", "#gen\ngroupId=org.acme\nartifactId=lib\nversion=1.0\n")
	toolPom := []byte(strings.Replace(pom, "lib", "tool", 1))
	tool, sources := []byte("tool"), []byte("tool sources")
	pages := map[string]string{
		"/org/acme/lib/1.0/lib-1.0.jar.sha1":           sha1Hex(lib),
		"/org/acme/tool/1.0/tool-1.0.jar.sha1":         sha1Hex(tool),
		"/org/acme/tool/1.0/tool-1.0.pom.sha1":         sha1Hex(toolPom),
		"/org/acme/tool/1.0/tool-1.0-sources.jar.sha1": sha1Hex(sources),
	}
	dir := folder(t, map[string][]byte{"lib-1.0.jar": lib, "tool-1.0.jar": tool, "tool-1.0.pom": toolPom, "tool-1.0-sources.jar": sources})
	out, entries, err := bundle(t, "maven", dir, remote(t, pages))
	if err != nil || len(entries) != len(pages) {
		t.Fatalf("err=%v entries=%v output=%q", err, entries, out)
	}
	for p := range pages {
		if _, ok := entries[strings.TrimPrefix(strings.TrimSuffix(p, ".sha1"), "/")]; !ok {
			t.Errorf("no entry for %s", p)
		}
	}
}

func TestChecksumBundleMismatch(t *testing.T) {
	good, bad := []byte("good"), []byte("tampered")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/g/good/1/good-1.jar.sha1":
			io.WriteString(w, sha1Hex(good))
		case "/g/bad/1/bad-1.jar.sha1":
			io.WriteString(w, sha1Hex([]byte("official")))
		case "/g/down/1/down-1.jar.sha1":
			w.WriteHeader(http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dir := folder(t, map[string][]byte{
		"g/good/1/good-1.jar": good, "g/bad/1/bad-1.jar": bad, "g/down/1/down-1.jar": good,
		"g/own/1/own-1.jar": good, "unknown.jar": []byte("no coordinates"),
	})
	out, entries, err := bundle(t, "maven", dir, srv.URL)
	if err == nil {
		t.Fatal("no error for files left out")
	}
	if len(entries) != 1 || entries["g/good/1/good-1.jar"].SHA1 == "" {
		t.Errorf("entries = %v", entries)
	}
	for _, line := range []string{"mismatch g/bad/1/bad-1.jar\n", "unavailable g/down/1/down-1.jar\n",
		"not-upstream g/own/1/own-1.jar\n", "not-upstream unknown.jar\n"} {
		if !strings.Contains(out, line) {
			t.Errorf("output %q lacks %q", out, line)
		}
	}
}

func TestChecksumBundleNpm(t *testing.T) {
	plain := bundleTarball(t, `{"name":"left","version":"1.0.0"}`)
	scoped := bundleTarball(t, `{"name":"@acme/ui","version":"v2.0.0+build.1"}`)
	integrity := func(b []byte) string {
		s := sha512.Sum512(b)
		return "sha512-" + base64.StdEncoding.EncodeToString(s[:])
	}
	url := remote(t, map[string]string{
		"/left/1.0.0":       `{"name":"left","version":"1.0.0","dist":{"integrity":"` + integrity(plain) + `"}}`,
		"/@acme%2fui/2.0.0": `{"name":"@acme/ui","version":"2.0.0","dist":{"integrity":"` + integrity(scoped) + `"}}`,
	})
	dir := folder(t, map[string][]byte{"left-1.0.0.tgz": plain, "acme-ui-2.0.0.tgz": scoped, "broken.tgz": []byte("no archive")})
	out, entries, err := bundle(t, "npm", dir, url)
	if err == nil || !strings.Contains(out, "not-upstream broken.tgz\n") || len(entries) != 2 {
		t.Fatalf("err=%v entries=%v output=%q", err, entries, out)
	}
	if e := entries["left/-/left-1.0.0.tgz"]; e.Coordinate != "left" || e.Version != "1.0.0" {
		t.Errorf("left = %+v", e)
	}
	if e := entries["@acme/ui/-/ui-2.0.0.tgz"]; e.Coordinate != "@acme/ui" || e.Version != "2.0.0" {
		t.Errorf("@acme/ui = %+v", e)
	}
}

func TestChecksumBundlePypi(t *testing.T) {
	wheel, sdist, dashed := []byte("wheel"), []byte("sdist"), []byte("dashed")
	link := func(file string, b []byte) string {
		return fmt.Sprintf(`<a href="../../files/%s#sha256=%x">%s</a>`, file, sha256.Sum256(b), file)
	}
	url := remote(t, map[string]string{
		"/simple/my-pkg/":      link("My_Pkg-1.0-py3-none-any.whl", wheel) + link("My.Pkg-1.0-1.tar.gz", sdist),
		"/simple/python-2to3/": link("python-2to3-1.0.tar.gz", dashed),
	})
	dir := folder(t, map[string][]byte{
		"My_Pkg-1.0-py3-none-any.whl": wheel, "My.Pkg-1.0-1.tar.gz": sdist, "python-2to3-1.0.tar.gz": dashed,
		"My_Pkg-1.0-py3-none-any.whl.asc": []byte("signature"),
	})
	out, entries, err := bundle(t, "pypi", dir, url, "-gzip")
	if err != nil || len(entries) != 3 {
		t.Fatalf("err=%v entries=%v output=%q", err, entries, out)
	}
	for p, v := range map[string]string{
		"packages/my-pkg/My_Pkg-1.0-py3-none-any.whl": "1.0",
		"packages/my-pkg/My.Pkg-1.0-1.tar.gz":         "1.0-1",
		"packages/python-2to3/python-2to3-1.0.tar.gz": "1.0",
	} {
		if e, ok := entries[p]; !ok || e.Version != v {
			t.Errorf("%s = %+v (%v)", p, e, ok)
		}
	}
}

// The bundle is what the server imports: plain or gzipped, no line of it is
// refused, the remote's credentials are not in it, and a bundle inside the
// folder is not taken for a file of it.
func TestChecksumBundleImportable(t *testing.T) {
	jar := []byte("jar")
	url := remote(t, map[string]string{"/g/a/1/a-1.jar.sha1": sha1Hex(jar)})
	dir := folder(t, map[string][]byte{"g/a/1/a-1.jar": jar})
	out := filepath.Join(dir, "out.ccsum")
	for _, gz := range []string{"-gzip=false", "-gzip=true", "-gzip=false"} {
		var stdout bytes.Buffer
		args := []string{"checksum-bundle", "-format", "maven", "-dir", dir, "-out", out,
			"-remote", strings.Replace(url, "://", "://user:secret@", 1), gz}
		if err := run(args, nil, &stdout); err != nil {
			t.Fatalf("%v: %s", err, stdout.String())
		}
		f, err := os.Open(out)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		h, bad, err := upstream.ReadBundle(f, func(upstream.BundleEntry) error { n++; return nil })
		f.Close()
		if err != nil || bad != 0 || n != 1 || h.Remote != url {
			t.Fatalf("%s: n=%d bad=%d err=%v remote=%q", gz, n, bad, err, h.Remote)
		}
	}
}

func TestChecksumBundleUsage(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "o")
	for _, args := range [][]string{
		{},
		{"-format", "go", "-dir", dir, "-out", out},
		{"-format", "npm", "-out", out},
		{"-format", "npm", "-dir", dir},
		{"-format", "npm", "-dir", filepath.Join(dir, "missing"), "-out", out},
		{"-format", "npm", "-dir", dir, "-out", out, "-remote", "ftp://x"},
	} {
		if err := run(append([]string{"checksum-bundle"}, args...), nil, io.Discard); err == nil {
			t.Errorf("%q: no error", args)
		}
		if _, err := os.Stat(out); err == nil {
			t.Fatalf("%q wrote a bundle", args)
		}
	}
}

func init() { bundleStderr = io.Discard } // keeps test output clean

// errorsOf captures what checksum-bundle writes to stderr during the test.
func errorsOf(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := bundleStderr
	bundleStderr = &buf
	t.Cleanup(func() { bundleStderr = old })
	return &buf
}

func TestChecksumBundleSkipsLinks(t *testing.T) {
	jar := []byte("jar")
	url := remote(t, map[string]string{"/g/a/1/a-1.jar.sha1": sha1Hex(jar)})
	dir := folder(t, map[string][]byte{"g/a/1/a-1.jar": jar})
	outside := folder(t, map[string][]byte{"a-1.jar": jar})
	for link, target := range map[string]string{
		"dangling.jar": filepath.Join(dir, "missing"),
		"linked.jar":   filepath.Join(outside, "a-1.jar"),
		"linkeddir":    outside,
	} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Skipf("cannot create symlinks: %v", err)
		}
	}
	// A link with a name that is not accounted for is not reported either.
	for _, link := range []string{"maven-metadata.xml", "g/a/1/a-1.jar.sha1", "_remote.repositories"} {
		if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, filepath.FromSlash(link))); err != nil {
			t.Fatal(err)
		}
	}
	out, entries, err := bundle(t, "maven", dir, url)
	if err == nil || len(entries) != 1 {
		t.Fatalf("err=%v entries=%v output=%q", err, entries, out)
	}
	for _, line := range []string{"skipped dangling.jar\n", "skipped linked.jar\n", "skipped linkeddir\n"} {
		if !strings.Contains(out, line) {
			t.Errorf("output %q lacks %q", out, line)
		}
	}
	if n := strings.Count(out, "skipped "); n != 3 {
		t.Errorf("%d skipped lines in %q, want 3", n, out)
	}
}

// A signature goes where its file went, also when the file's own name does
// not tell its coordinates.
func TestChecksumBundleMavenFlatSignature(t *testing.T) {
	jar, sig := jarWith(t, "groupId=org.acme\nartifactId=lib\nversion=1.0\n"), []byte("-----BEGIN PGP SIGNATURE-----\n\niQIz\n-----END PGP SIGNATURE-----\n")
	url := remote(t, map[string]string{
		"/org/acme/lib/1.0/lib-1.0.jar.sha1": sha1Hex(jar),
		"/org/acme/lib/1.0/lib-1.0.jar.asc":  string(sig),
	})
	dir := folder(t, map[string][]byte{"renamed.jar": jar, "renamed.jar.asc": sig})
	out, entries, err := bundle(t, "maven", dir, url)
	if err != nil || len(entries) != 2 || entries["org/acme/lib/1.0/lib-1.0.jar.asc"].SHA1 != sha1Hex(sig) {
		t.Fatalf("err=%v entries=%v output=%q", err, entries, out)
	}
}

// Why a file could not be placed or asked about goes to stderr; the remote's
// credentials are sent to it and appear nowhere.
func TestChecksumBundleReasons(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		auth = user + ":" + password
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	stderr := errorsOf(t)
	dir := folder(t, map[string][]byte{"g/a/1/a-1.jar": []byte("jar"), "unknown.jar": []byte("x")})
	out, _, _ := bundle(t, "maven", dir, strings.Replace(srv.URL, "://", "://token:secret@", 1))
	if auth != "token:secret" {
		t.Errorf("credentials = %q", auth)
	}
	if !strings.Contains(out, "unavailable g/a/1/a-1.jar\n") || !strings.Contains(out, "not-upstream unknown.jar\n") {
		t.Errorf("stdout = %q", out)
	}
	got := stderr.String()
	for _, want := range []string{"g/a/1/a-1.jar: ", "status 502", "unknown.jar: cannot place this file"} {
		if !strings.Contains(got, want) {
			t.Errorf("stderr %q lacks %q", got, want)
		}
	}
	srv.Close() // a transport error names the URL
	bundle(t, "maven", dir, strings.Replace(srv.URL, "://", "://token:secret@", 1))
	if s := stderr.String(); strings.Contains(s, "secret") || strings.Contains(s, "token") {
		t.Errorf("stderr holds the credentials: %q", s)
	}
}
