package apt

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"strings"
	"testing"

	"commandcenter/internal/xz"
	"commandcenter/internal/zstd"
)

// TestDecodesRealPackages: packages built by dpkg-deb 1.22 (testdata
// hello-*.deb). The sum of data.tar is that of dpkg-deb --fsys-tarfile.
func TestDecodesRealPackages(t *testing.T) {
	const sum = "2fe89411dc01fe69f3e4196f092940edc43330df87614cd80d152fb8ed42a942"
	for _, name := range []string{"hello-xz.deb", "hello-zstd.deb"} {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := readDeb(bytes.NewReader(b))
		if err != nil || f.get("Homepage") != "https://example.test/hello" {
			t.Fatalf("%s: %v %v", name, f, err)
		}
		r := bytes.NewReader(b[8:])
		for {
			member, size, err := arHeader(r)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			body := io.LimitReader(r, size)
			if !strings.HasPrefix(member, "data.tar") {
				io.Copy(io.Discard, io.LimitReader(r, size+size%2))
				continue
			}
			var dec io.Reader
			if strings.HasSuffix(member, ".xz") {
				dec, err = xz.NewReader(body, xz.Options{})
			} else {
				dec, err = zstd.NewReader(body, zstd.Options{})
			}
			if err != nil {
				t.Fatalf("%s: %v", member, err)
			}
			h := sha256.New()
			if _, err := io.Copy(h, dec); err != nil || hex.EncodeToString(h.Sum(nil)) != sum {
				t.Fatalf("%s %s: %x, %v", name, member, h.Sum(nil), err)
			}
			break
		}
	}
}
