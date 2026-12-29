package pypi_test

// The upload firewall at the PyPI upload: the real verdict engine
// (vuln.Service.Admit) behind repo.Store.Admit. An external test package,
// as vuln imports pypi.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"commandcenter/internal/blob"
	"commandcenter/internal/config"
	"commandcenter/internal/format/pypi"
	"commandcenter/internal/meta"
	"commandcenter/internal/meta/metatest"
	"commandcenter/internal/proxy"
	"commandcenter/internal/repo"
	"commandcenter/internal/vuln"
)

// sdist is a minimal sdist of name and version: <base>/PKG-INFO in a
// gzipped tar, with the extra metadata lines.
func sdist(name, version, base string, extra ...string) []byte {
	md := "Metadata-Version: 2.1\nName: " + name + "\nVersion: " + version + "\n" + strings.Join(extra, "")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: base + "/PKG-INFO", Size: int64(len(md)), Mode: 0o644, Typeflag: tar.TypeReg})
	tw.Write([]byte(md))
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// twine is the form twine upload sends for the sdist file of name and
// version: the fields, then the file (fileFirst: the file, then the fields,
// as another client may).
func twine(name, version, file string, content []byte, fileFirst ...bool) (string, *bytes.Buffer) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part := func() {
		fw, _ := mw.CreateFormFile("content", file)
		fw.Write(content)
	}
	if len(fileFirst) > 0 && fileFirst[0] {
		part()
	}
	for _, kv := range [][2]string{{":action", "file_upload"}, {"protocol_version", "1"}, {"name", name}, {"version", version}, {"filetype", "sdist"}} {
		mw.WriteField(kv[0], kv[1])
	}
	if len(fileFirst) == 0 || !fileFirst[0] {
		part()
	}
	mw.Close()
	return mw.FormDataContentType(), &buf
}

// TestUploadNamespace: an internal repository whose namespaces are
// ^acme- takes acme-lib and refuses requests (403 namespace), which is then
// not listed.
func TestUploadNamespace(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	b, _ := blob.Open(dir)
	db, err := meta.Open(metatest.URL(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	reg := repo.NewRegistry(db, nil)
	if _, err := reg.CreateDef(ctx, config.Repository{Name: "py-internal", Format: "pypi", Type: "hosted", WritePolicy: "allow_once",
		Firewall: &config.Firewall{Enabled: true, Namespaces: []string{"^acme-"}}}); err != nil {
		t.Fatal(err)
	}
	svc := &vuln.Service{DB: db, Repos: reg, TempDir: dir}
	t.Cleanup(svc.Close) // before the database closes
	store := &repo.Store{Blobs: map[string]*blob.Store{repo.DefaultStore: b}, DB: db, Now: time.Now, Lookup: reg.Get}
	store.Admit = func(ctx context.Context, rp *repo.Repository, path string, sums blob.Sums) (string, error) {
		v, err := svc.Admit(ctx, rp, path, sums)
		return v.State, err
	}
	h := pypi.New(store, proxy.New(store, http.DefaultClient, 1), func() string { return "http://repo.test" })
	rp := reg.Get("py-internal")
	serve := func(method, path, ct string, body *bytes.Buffer) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		var r *http.Request
		if body != nil {
			r = httptest.NewRequest(method, "/repository/py-internal/"+path, body)
			r.Header.Set("Content-Type", ct)
		} else {
			r = httptest.NewRequest(method, "/repository/py-internal/"+path, nil)
		}
		h.Serve(w, r, rp, path)
		return w
	}

	ct, body := twine("acme-lib", "1.0", "acme_lib-1.0.tar.gz", sdist("acme-lib", "1.0", "acme_lib-1.0"))
	if w := serve(http.MethodPost, "", ct, body); w.Code != http.StatusOK || w.Header().Get(repo.FirewallHeader) != "" {
		t.Fatalf("upload of acme-lib: %d %s %v", w.Code, w.Body, w.Header())
	}
	ct, body = twine("requests", "2.32.3", "requests-2.32.3.tar.gz", sdist("requests", "2.32.3", "requests-2.32.3"))
	w := serve(http.MethodPost, "", ct, body)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "namespace") || !strings.Contains(w.Body.String(), "^acme-") {
		t.Fatalf("upload of requests: %d %s", w.Code, w.Body)
	}
	if w := serve(http.MethodGet, "simple/requests/", "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("simple page of the refused requests: %d %s", w.Code, w.Body)
	}
	if w := serve(http.MethodGet, "simple/acme-lib/", "", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "acme_lib-1.0.tar.gz") {
		t.Fatalf("simple page of acme-lib: %d %s", w.Code, w.Body)
	}

	// Another file under a stored name (writePolicy allow_once), its form
	// fields after the file, is refused before the firewall judges it: no
	// verdict for it.
	ct, body = twine("acme-lib", "1.0", "acme_lib-1.0.tar.gz", sdist("acme-lib", "1.0", "acme_lib-1.0", "Summary: again\n"), true)
	if w := serve(http.MethodPost, "", ct, body); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "already exists") {
		t.Fatalf("second upload of acme_lib-1.0.tar.gz: %d %s", w.Code, w.Body)
	}
	if vs, err := db.ListVerdicts(ctx, "py-internal", "", 10); err != nil || len(vs) != 2 {
		t.Fatalf("verdicts %+v %v, want those of the first two uploads", vs, err)
	}
}
