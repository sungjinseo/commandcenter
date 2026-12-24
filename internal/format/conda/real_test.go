package conda

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"testing"

	"commandcenter/internal/zstd"
)

// TestDecodesRealPackages: a .conda whose members zstd 1.6 compressed
// (testdata). The sum is that of the info tarball before compression.
func TestDecodesRealPackages(t *testing.T) {
	const sum = "8a50ccbfde26359b38f99b8895bb5029bd2e304401273065fa7a3a46462c4f36"
	b, err := os.ReadFile("testdata/foo-1.0-py_0.conda")
	if err != nil {
		t.Fatal(err)
	}
	index, about, err := readConda(bytes.NewReader(b), int64(len(b)), "foo-1.0-py_0")
	if err != nil || index["name"] != "foo" || about["summary"] != "a real package" {
		t.Fatalf("%v %v %v", index, about, err)
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	f, err := zr.Open("info-foo-1.0-py_0.tar.zst")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec, err := zstd.NewReader(f, zstd.Options{})
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, dec); err != nil || hex.EncodeToString(h.Sum(nil)) != sum {
		t.Fatalf("%x, %v", h.Sum(nil), err)
	}
}
