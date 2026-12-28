package pgp

import (
	"bytes"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	pgparmor "github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// testdata/rsa2048.asc: gpg 2.3 `--quick-gen-key rsa2048` without a
// passphrase plus an rsa2048 encryption subkey, exported with
// --export-secret-keys --armor (old-format packet headers). locked.asc is
// a key with a passphrase.
const (
	keyID       = "8DF1B5FF5D95FA5B"
	fingerprint = "3ACFED104C683E9D165E5CEA8DF1B5FF5D95FA5B"
)

func testKey(t *testing.T) *Key {
	t.Helper()
	k, err := ParsePrivateKey(readTestdata(t, "rsa2048.asc"))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// body is the binary content of an armored block.
func body(t *testing.T, armored string) []byte {
	t.Helper()
	b, err := pgparmor.Decode(strings.NewReader(armored))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(b.Body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func tags(t *testing.T, raw []byte) []uint8 {
	t.Helper()
	pkts, err := packets(raw)
	if err != nil {
		t.Fatal(err)
	}
	var out []uint8
	for _, p := range pkts {
		out = append(out, p.Tag)
	}
	return out
}

func TestParsePrivateKey(t *testing.T) {
	k := testKey(t)
	if k.KeyID() != keyID || k.Fingerprint() != fingerprint || k.SignerFingerprint() != fingerprint {
		t.Fatalf("key id %s fingerprint %s signer %s", k.KeyID(), k.Fingerprint(), k.SignerFingerprint())
	}
	// the public key block: primary, user id, self-sig, subkey, binding sig
	raw := body(t, k.PublicKey())
	want := []uint8{tagPublicKey, tagUserID, tagSignature, tagPublicSubkey, tagSignature}
	if got := tags(t, raw); !bytes.Equal(got, want) {
		t.Fatalf("public block packets %v, want %v", got, want)
	}
	if !strings.HasPrefix(k.PublicKey(), "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\n") || !strings.HasSuffix(k.PublicKey(), "-----END PGP PUBLIC KEY BLOCK-----\n") {
		t.Fatalf("armor:\n%s", k.PublicKey())
	}
	// the same block again, ignoring a Version: header and CRLF
	again := strings.ReplaceAll(strings.Replace(k.PublicKey(), "-----\n\n", "-----\nVersion: test\nComment: x\n\n", 1), "\n", "\r\n")
	if raw2, err := unarmor(again, "PGP PUBLIC KEY BLOCK"); err != nil || !bytes.Equal(raw, raw2) {
		t.Fatalf("armor with headers: %v", err)
	}
}

func TestParseErrors(t *testing.T) {
	locked := readTestdata(t, "locked.asc")
	good := readTestdata(t, "rsa2048.asc")
	corrupt := strings.Replace(good, "=J6jy", "=AAAA", 1)
	for name, c := range map[string]struct{ in, want string }{
		"passphrase": {locked, "passphrase-protected"},
		"not armor":  {"hello", "not an ASCII-armored"},
		"public":     {testKey(t).PublicKey(), "not an ASCII-armored pgp private key block"},
		"crc":        {corrupt, "checksum mismatch"},
		"no end":     {strings.SplitN(good, "=J6jy", 2)[0], "no END line"},
		"base64":     {"-----BEGIN PGP PRIVATE KEY BLOCK-----\n\n!!!!\n-----END PGP PRIVATE KEY BLOCK-----\n", "not valid base64"},
		"too large":  {good + strings.Repeat(" ", maxArmored), "larger than"},
	} {
		_, err := ParsePrivateKey(c.in)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// binary that is not a key block
	for _, bad := range [][]byte{{0x00}, {0xc5}, {0xc5, 5, 1}, {0xc5, 224}, {0x95, 1}, {0xcd, 1, 'x'}} {
		in, _ := armored("PGP PRIVATE KEY BLOCK", bad)
		if _, err := ParsePrivateKey(in); err == nil {
			t.Errorf("no error for % x", bad)
		}
	}
}

// signature is the one signature packet of an armored signature.
func signature(t *testing.T, armored string) *packet.Signature {
	t.Helper()
	p, err := packet.NewReader(bytes.NewReader(body(t, armored))).Next()
	if err != nil {
		t.Fatal(err)
	}
	s, ok := p.(*packet.Signature)
	if !ok {
		t.Fatalf("packet %T", p)
	}
	return s
}

func TestDetachSign(t *testing.T) {
	k := testKey(t)
	now := time.Now().Truncate(time.Second)
	doc := []byte("Origin: test\nSuite: stable\n")
	armored, err := k.DetachSign(doc, now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(armored, "-----BEGIN PGP SIGNATURE-----\n\n") || !strings.HasSuffix(armored, "-----END PGP SIGNATURE-----\n") {
		t.Fatalf("armor:\n%s", armored)
	}
	s := signature(t, armored)
	if s.Version != 4 || s.SigType != packet.SigTypeBinary || !s.CreationTime.Equal(now) ||
		s.IssuerKeyId == nil || *s.IssuerKeyId != 0x8DF1B5FF5D95FA5B || len(s.Notations) != 0 {
		t.Fatalf("signature fields %+v", s)
	}
	// deterministic (PKCS#1 v1.5, no salt notation): the same input signs
	// the same, so a regenerated Release.gpg does not change without cause
	if again, _ := k.DetachSign(doc, now); again != armored {
		t.Fatal("signature differs between runs")
	}
	// a key that did not exist yet does not sign
	if _, err := k.DetachSign(doc, time.Unix(0, 0)); err == nil {
		t.Fatal("signed before the key was made")
	}
}

func TestClearSign(t *testing.T) {
	k := testKey(t)
	now := time.Now()
	const header = "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256\n\n"
	for text, want := range map[string]string{
		// a dash line and a missing final newline; blanks ending a line
		// are not signed, and are not written
		"Origin: test  \nSuite: stable\t\n-dash line\n\nLast": "Origin: test\nSuite: stable\n- -dash line\n\nLast\n",
		// text that already ends with a newline gets no second one
		"A: 1\n":   "A: 1\n",
		"A: 1\n\n": "A: 1\n\n",
	} {
		out, err := k.ClearSign([]byte(text), now)
		if err != nil {
			t.Fatal(err)
		}
		got, sig, ok := strings.Cut(strings.TrimPrefix(out, header), "-----BEGIN PGP SIGNATURE-----")
		if !strings.HasPrefix(out, header) || !ok || got != want || !strings.HasSuffix(sig, "-----END PGP SIGNATURE-----\n") {
			t.Fatalf("%q: framework:\n%q", text, out)
		}
		// gpg and gpgv up to 2.4 need the armor checksum
		if !regexp.MustCompile(`\n=[A-Za-z0-9+/]{4}\n-----END PGP SIGNATURE-----\n$`).MatchString(sig) {
			t.Fatalf("%q: no armor checksum:\n%s", text, sig)
		}
		if s := signature(t, "-----BEGIN PGP SIGNATURE-----"+sig); s.SigType != packet.SigTypeText || s.Version != 4 {
			t.Fatalf("signature fields %+v", s)
		}
	}
}

func TestPublicKeyID(t *testing.T) {
	k := testKey(t)
	id, err := PublicKeyID(k.PublicKey())
	if err != nil || id != k.KeyID() {
		t.Fatalf("PublicKeyID = %q, %v; want %q", id, err, k.KeyID())
	}
	if _, err := PublicKeyID("nope"); err == nil {
		t.Fatal("garbage accepted")
	}
	// gpg --armor --export of an ed25519 key with a cv25519 subkey: the
	// primary key's id, as gpg --list-keys --keyid-format long shows it.
	if id, err := PublicKeyID(gpgEd25519Public); err != nil || id != "07BB5F69718F7C89" {
		t.Fatalf("gpg export: %q, %v", id, err)
	}
	// keys that may not sign here still have an id
	b, err := os.ReadFile("testdata/ed25519-expired.pub")
	if err != nil {
		t.Fatal(err)
	}
	if id, err := PublicKeyID(string(b)); err != nil || id != "16CDEB371260FAF3" {
		t.Fatalf("expired key: %q, %v", id, err)
	}
}

const gpgEd25519Public = `-----BEGIN PGP PUBLIC KEY BLOCK-----

mDMEauKcjxYJKwYBBAHaRw8BAQdAWb+7JIhw9YyJK5ekNm1dw6Mt+dQs+muo4Pj8
56VVeFy0GFRGIFRlc3QgPHRmQGV4YW1wbGUuY29tPoiUBBMWCgA8FiEEc/zGzH8+
FR8uhfH5B7tfaXGPfIkFAmrinI8CGwMFCwkIBwIDIgIBBhUKCQgLAgQWAgMBAh4H
AheAAAoJEAe7X2lxj3yJYMYBAMEdBi+9zGpF1Xw/ludgCobUm6zkMKx69/dmEccT
D6fbAP986bcflKqmd5sDrM2Su4P5pzo/vYnMxPqnWW8a7xkoA7g4BGrinJUSCisG
AQQBl1UBBQEBB0BVOG9RD8XHqqK74L/xXlM+rL/d4d3ynn+v52mgSIYFIgMBCAeI
eAQYFgoAIBYhBHP8xsx/PhUfLoXx+Qe7X2lxj3yJBQJq4pyVAhsMAAoJEAe7X2lx
j3yJvVgBALkp4ojqDNB70YpGo9Kp1Gs0837kuUW3zXAJbcfrUQVFAP9aBIRU4bjf
tLBOztB4Eq/SG0lOBmVlCvnRhjboEvvUAg==
=pU3b
-----END PGP PUBLIC KEY BLOCK-----
`
