package yum

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"testing"
)

// TestDecodesRealPackages: a primary.xml compressed by zstd 1.6 and xz 5.8
// (testdata). The sum is that of the XML before compression.
func TestDecodesRealPackages(t *testing.T) {
	const sum = "57b8feec24cc9be7583e572ad8e5838014b4c6f049938b3c0ce5ed75392a606a"
	for _, name := range []string{"primary.xml.zst", "primary.xml.xz"} {
		f, err := os.Open("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		r, err := decompressed(f)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		h := sha256.New()
		if _, err := io.Copy(h, r); err != nil || hex.EncodeToString(h.Sum(nil)) != sum {
			t.Fatalf("%s: %x, %v", name, h.Sum(nil), err)
		}
	}
}
