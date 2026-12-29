package upstream

import (
	"bytes"
	"compress/gzip"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

var hex128 = strings.Repeat("ef", 64)

func readAll(t *testing.T, data []byte) (BundleHeader, []BundleEntry, int, error) {
	t.Helper()
	var got []BundleEntry
	h, bad, err := ReadBundle(bytes.NewReader(data), func(e BundleEntry) error {
		got = append(got, e)
		return nil
	})
	return h, got, bad, err
}

func TestBundleRoundTrip(t *testing.T) {
	h := BundleHeader{Version: 1, Created: time.Date(2026, 12, 29, 1, 2, 3, 0, time.UTC), Remote: "https://repo1.maven.org/maven2/", Tool: "commandcenter 0.9"}
	entries := []BundleEntry{
		{Format: "maven", Path: "g/a/1/a-1.jar", Coordinate: "g:a", Version: "1", SHA1: hex40, SHA256: hex64},
		{Format: "npm", Path: "x/-/x-1.0.0.tgz", Coordinate: "x", Version: "1.0.0", SHA512: hex128},
	}
	var plain bytes.Buffer
	if err := WriteBundle(&plain, h, entries); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(plain.String(), "\n"); n != 3 {
		t.Fatalf("%d lines:\n%s", n, plain.String())
	}
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	if err := WriteBundle(zw, h, entries); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"plain": plain.Bytes(), "gzip": zipped.Bytes()} {
		gh, got, bad, err := readAll(t, data)
		if err != nil || bad != 0 || gh != h || !slices.Equal(got, entries) {
			t.Errorf("%s: %+v %+v bad=%d %v", name, gh, got, bad, err)
		}
	}
}

func TestReadBundleRejects(t *testing.T) {
	lines := []string{
		`{"version":1,"created":"2026-12-29T00:00:00Z","remote":"r","tool":"t"}`,
		`{"format":"maven","path":"../x","sha1":"` + hex40 + `"}`,
		`{"format":"maven","path":"/abs","sha1":"` + hex40 + `"}`,
		`{"format":"maven","path":"a\\b","sha1":"` + hex40 + `"}`,
		`{"format":"maven","path":"g/none.jar"}`,
		`{"format":"cargo","path":"g/a.jar","sha1":"` + hex40 + `"}`,
		`{"format":"maven","path":"g/Upper.jar","sha1":"` + strings.ToUpper(hex40) + `"}`,
	}
	_, got, bad, err := readAll(t, []byte(strings.Join(lines, "\n")+"\n"))
	if err != nil || bad != 5 || len(got) != 1 || got[0].SHA1 != hex40 || got[0].Path != "g/Upper.jar" {
		t.Fatalf("%+v bad=%d %v", got, bad, err)
	}

	// Also not usable: a NUL, a ".." segment inside, no path, a checksum that
	// is no digest of its algorithm, a line that is no JSON.
	lines = []string{lines[0],
		`{"format":"maven","path":"a\u0000b","sha1":"` + hex40 + `"}`,
		`{"format":"maven","path":"a/../b","sha1":"` + hex40 + `"}`,
		`{"format":"maven","sha1":"` + hex40 + `"}`,
		`{"format":"maven","path":"g/a.jar","sha1":"` + hex40 + `","sha256":"abcd"}`,
		`not json`,
		`{"format":"maven","path":"g/c.jar","coordinate":"g\u0000c","sha1":"` + hex40 + `"}`,
		`{"format":"maven","path":"g/v.jar","version":"1\u0000","sha1":"` + hex40 + `"}`,
		`{"format":"maven","path":"` + strings.Repeat("p", 2049) + `","sha1":"` + hex40 + `"}`, // past a PostgreSQL key
		`{"format":"maven","path":"` + strings.Repeat("p", 2048) + `","sha1":"` + hex40 + `"}`, // the longest taken
	}
	_, got, bad, err = readAll(t, []byte(strings.Join(lines, "\n")))
	if err != nil || bad != 8 || len(got) != 1 || len(got[0].Path) != 2048 {
		t.Fatalf("%+v bad=%d %v", got, bad, err)
	}
}

func TestReadBundleUnusable(t *testing.T) {
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	WriteBundle(zw, BundleHeader{}, []BundleEntry{{Format: "maven", Path: "a.jar", SHA1: hex40}})
	zw.Close()
	for name, data := range map[string]string{
		"empty":         "",
		"no header":     `{"format":"maven","path":"a.jar","sha1":"` + hex40 + `"}`,
		"not json":      "PK\x03\x04",
		"other version": `{"version":2}`,
		"truncated":     zipped.String()[:zipped.Len()-6],
		"long line":     `{"version":1}` + "\n" + strings.Repeat("x", 1<<20),
	} {
		if _, _, _, err := readAll(t, []byte(data)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	stop := errors.New("stop")
	if _, _, err := ReadBundle(bytes.NewReader(zipped.Bytes()), func(BundleEntry) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("fn error: %v", err)
	}
}
