package pgp

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	pgparmor "github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// These tests look at the package only through its API and check what it
// signs with another reader (go-crypto's verifier, and sqv and gpg where
// they are installed).

// verified checks a detached and a cleartext signature of doc with the
// public key block pub and returns the two signature packets.
func verified(t *testing.T, pub string, doc []byte, detached, clear string) []*packet.Signature {
	t.Helper()
	ring, err := openpgp.ReadArmoredKeyRing(strings.NewReader(pub))
	if err != nil {
		t.Fatal(err)
	}
	ab, err := pgparmor.Decode(strings.NewReader(detached))
	if err != nil {
		t.Fatal(err)
	}
	raw := new(bytes.Buffer)
	raw.ReadFrom(ab.Body)
	sig, _, err := openpgp.VerifyDetachedSignature(ring, bytes.NewReader(doc), bytes.NewReader(raw.Bytes()), nil)
	if err != nil {
		t.Fatalf("detached signature: %v", err)
	}
	if _, _, err := openpgp.VerifyDetachedSignature(ring, strings.NewReader("Origin: other\n"), bytes.NewReader(raw.Bytes()), nil); err == nil {
		t.Fatal("a signature over other data verified")
	}
	block, rest := clearsign.Decode([]byte(clear))
	if block == nil || len(rest) != 0 {
		t.Fatalf("not a cleartext signature:\n%s", clear)
	}
	if strings.TrimSuffix(string(block.Plaintext), "\n") != strings.TrimSuffix(string(doc), "\n") {
		t.Fatalf("cleartext %q, want %q", block.Plaintext, doc)
	}
	armored := new(bytes.Buffer)
	armored.ReadFrom(block.ArmoredSignature.Body)
	csig, _, err := openpgp.VerifyDetachedSignature(ring, bytes.NewReader(block.Bytes), armored, nil)
	if err != nil {
		t.Fatalf("cleartext signature: %v", err)
	}
	return []*packet.Signature{sig, csig}
}

// signAll signs a Release file with the key block of testdata/name.asc,
// unlocked with pass, and verifies both signatures.
func signAll(t *testing.T, name, pass string) (*Key, []*packet.Signature) {
	t.Helper()
	armored := readTestdata(t, name+".asc")
	if pass != "" {
		var err error
		if armored, err = Unlock(armored, pass); err != nil {
			t.Fatal(err)
		}
	}
	k, err := ParsePrivateKey(armored)
	if err != nil {
		t.Fatal(err)
	}
	doc := []byte("Origin: test\nSuite: stable\n-dash\n")
	now := time.Now()
	detached, err := k.DetachSign(doc, now)
	if err != nil {
		t.Fatal(err)
	}
	clear, err := k.ClearSign(doc, now)
	if err != nil {
		t.Fatal(err)
	}
	sigs := verified(t, k.PublicKey(), doc, detached, clear)
	withTools(t, k.PublicKey(), doc, detached, clear)
	if _, err := PublicKeyID(k.PublicKey()); err != nil {
		t.Fatal(err)
	}
	return k, sigs
}

func TestSignsWithGpgKeys(t *testing.T) {
	for _, name := range []string{"rsa2048", "p256", "ed25519"} {
		t.Run(name, func(t *testing.T) { signAll(t, name, "") })
	}
}

func TestUnlockPassphrase(t *testing.T) {
	for _, name := range []string{"rsa3072-pass", "ed25519-pass", "ed25519-subkey-pass"} {
		t.Run(name, func(t *testing.T) {
			if _, err := Unlock(readTestdata(t, name+".asc"), "wrong"); err == nil {
				t.Fatal("a wrong passphrase unlocked the key")
			}
			signAll(t, name, "pass")
		})
	}
}

func TestSigningSubkeyPreferred(t *testing.T) {
	k, sigs := signAll(t, "ed25519-subkey-pass", "pass")
	const sub = "3AFFB2BAF075D4B94E5EC83E61EE801C6B022CCB"
	if k.SignerFingerprint() != sub || k.Fingerprint() == sub {
		t.Fatalf("primary %s signer %s", k.Fingerprint(), k.SignerFingerprint())
	}
	for _, s := range sigs {
		if s.IssuerKeyId == nil || *s.IssuerKeyId != 0x61EE801C6B022CCB {
			t.Fatalf("signed by %X", s.IssuerFingerprint)
		}
	}
}

// apt refuses SHA-1 and older: the digest is SHA-256, in v4 signatures.
func TestSHA256Digest(t *testing.T) {
	for _, name := range []string{"rsa2048", "p256", "ed25519"} {
		t.Run(name, func(t *testing.T) {
			_, sigs := signAll(t, name, "")
			for _, s := range sigs {
				if s.Hash.String() != "SHA-256" || s.Version != 4 {
					t.Fatalf("version %d signature with %s", s.Version, s.Hash)
				}
			}
		})
	}
}
