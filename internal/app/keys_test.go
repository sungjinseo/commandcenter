package app

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"

	"commandcenter/internal/config"
)

func TestWarnUnusableKeys(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("../pgp/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, nil))
	warnUnusableKeys(log, config.Repository{Name: "good", SigningKey: read("ed25519.asc"), GPGPublicKey: read("ed25519.pub")})
	if out.Len() != 0 {
		t.Fatalf("warned about good keys: %s", &out)
	}
	warnUnusableKeys(log, config.Repository{Name: "old", SigningKey: read("ed25519-expired.asc"), GPGPublicKey: "nope"})
	for _, want := range []string{"level=WARN", "signingKey", "repo=old", "has expired", "gpgPublicKey"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in %s", want, &out)
		}
	}
}
