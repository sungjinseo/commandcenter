package pgp

import (
	"bytes"
	"crypto"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// The gpg vectors: keys made with gpg 2.4.7 (Debian trixie) and exported
// with --export-secret-keys --armor (ed25519-subkey-pass.asc with
// --export-secret-subkeys: the primary key is a stub), their public keys
// with --export --armor (*.pub). The passphrase is "pass"; gpg protects
// the secret parts with AES-128 and an iterated, salted SHA-1 S2K.
// (at 0: now)
var gpgVectors = []struct {
	file, pass string
	algo       packet.PublicKeyAlgorithm
	primary    string // fingerprint
	signer     string // the key gpg would sign with
	at         int64  // when to sign: after the key was made (sqv refuses older signatures)
}{
	{"rsa3072-pass", "pass", packet.PubKeyAlgoRSA, "01E709FE43B5B38376B97EA7CECCFBD974D69FDE", "01E709FE43B5B38376B97EA7CECCFBD974D69FDE", 1793343300},
	{"ed25519-pass", "pass", packet.PubKeyAlgoEdDSA, "C0674DF600CDA8973A9CDFEF8C27E0EE5113A229", "C0674DF600CDA8973A9CDFEF8C27E0EE5113A229", 1793343300},
	// certify-only primary key (a stub here), an ed25519 signing subkey and a cv25519 encryption subkey
	{"ed25519-subkey-pass", "pass", packet.PubKeyAlgoEdDSA, "6B2E737E0B4E4A8957105BEA6E5D92599CE883E3", "3AFFB2BAF075D4B94E5EC83E61EE801C6B022CCB", 1793343300},
	{"p256", "", packet.PubKeyAlgoECDSA, "0C2A70403ABF593D1CA6AB69DA171749AD9C86A3", "0C2A70403ABF593D1CA6AB69DA171749AD9C86A3", 1793343300},
	{"ed25519", "", packet.PubKeyAlgoEdDSA, "B85EEC5B5E6CD310CCC4D768BF64406B8B67F88C", "B85EEC5B5E6CD310CCC4D768BF64406B8B67F88C", 1793343300},
	// a signing subkey that expired a second after it was made: the primary key signs
	{"p384", "", packet.PubKeyAlgoECDSA, "0F1998E86C48456EB0EE544BED7EF4FFA103B575", "0F1998E86C48456EB0EE544BED7EF4FFA103B575", 0},
	{"p521", "", packet.PubKeyAlgoECDSA, "6286C769C8F540D61038A472850FF3DCFEF5D5E2", "6286C769C8F540D61038A472850FF3DCFEF5D5E2", 0},
	// SHA-1 self-signatures, as old gpg made them
	{"rsa2048-sha1cert", "", packet.PubKeyAlgoRSA, "11F44873EB18F0BE3F326E4592987B189D8A7F49", "11F44873EB18F0BE3F326E4592987B189D8A7F49", 0},
	// a DSA primary key, which only certifies, and an RSA signing subkey
	{"dsa-rsa-sub", "", packet.PubKeyAlgoRSA, "D1DDCB4D0A169270C1F7282E6C86393DFDA84D03", "807EEDDDB669D59E22499275222C8A89E1BF248E", 0},
	// a signing subkey that expired a second after it was made: the primary key signs
	{"ed25519-expired-sub", "", packet.PubKeyAlgoEdDSA, "55B22FB3EA6666DEDF8F9C55DB318BCE6558CD70", "55B22FB3EA6666DEDF8F9C55DB318BCE6558CD70", 1793345600},
}

func readTestdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGPGVectors(t *testing.T) {
	doc := []byte("Origin: test\nSuite: stable\n-dash\n")
	for _, v := range gpgVectors {
		t.Run(v.file, func(t *testing.T) {
			now := time.Now()
			if v.at != 0 {
				now = time.Unix(v.at, 0)
			}
			armored := readTestdata(t, v.file+".asc")
			if v.pass != "" {
				if _, err := ParsePrivateKey(armored); err == nil || !strings.Contains(err.Error(), "passphrase-protected") {
					t.Fatalf("protected key without its passphrase: %v", err)
				}
				if _, err := Unlock(armored, "wrong"); err == nil || !strings.Contains(err.Error(), "wrong passphrase") {
					t.Fatalf("wrong passphrase: %v", err)
				}
				var err error
				if armored, err = Unlock(armored, v.pass); err != nil {
					t.Fatal(err)
				}
				if again, err := Unlock(armored, "anything"); err != nil || again != armored {
					t.Fatalf("unlocking an unlocked key: %v", err)
				}
			}
			k, err := ParsePrivateKey(armored)
			if err != nil {
				t.Fatal(err)
			}
			if k.Fingerprint() != v.primary || k.SignerFingerprint() != v.signer || k.signer.PubKeyAlgo != v.algo {
				t.Fatalf("primary %s signer %s algo %d", k.Fingerprint(), k.SignerFingerprint(), k.signer.PubKeyAlgo)
			}
			// the public key block is what gpg --export writes
			want := body(t, readTestdata(t, v.file+".pub"))
			if !bytes.Equal(normalized(t, body(t, k.PublicKey())), normalized(t, want)) {
				t.Fatal("public key block differs from gpg's export")
			}
			detached, err := k.DetachSign(doc, now)
			if err != nil {
				t.Fatal(err)
			}
			clear, err := k.ClearSign(doc, now)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range verified(t, readTestdata(t, v.file+".pub"), doc, detached, clear) {
				if s.PubKeyAlgo != v.algo || strings.ToUpper(bytesHex(s.IssuerFingerprint)) != v.signer || s.Hash != digestFor(v.file) {
					t.Fatalf("signature fields %+v", s)
				}
			}
			// sqv refuses the SHA-1 self-signature of the key itself
			if v.file != "rsa2048-sha1cert" {
				withTools(t, readTestdata(t, v.file+".pub"), doc, detached, clear)
			}
		})
	}
}

// digestFor is the hash a vector's signatures use: SHA-256, or the one the
// size of the curve asks for.
func digestFor(file string) crypto.Hash {
	switch file {
	case "p384":
		return crypto.SHA384
	case "p521":
		return crypto.SHA512
	}
	return crypto.SHA256
}

func bytesHex(b []byte) string { return hex.EncodeToString(b) }

// normalized re-encodes a binary key block's packets in the new format, so
// gpg's old-format headers compare equal to ours.
func normalized(t *testing.T, b []byte) []byte {
	t.Helper()
	pkts, err := packets(b)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for _, p := range pkts {
		if p.Tag == 12 { // gpg's trust packets
			continue
		}
		if err := p.Serialize(&out); err != nil {
			t.Fatal(err)
		}
	}
	return out.Bytes()
}

// withTools verifies the signatures with sqv (what apt uses on Debian 13)
// and gpg --verify when they are installed: an implementation that is
// not ours. The test image (golang, Debian) has both.
func withTools(t *testing.T, pubKey string, doc []byte, detached, clear string) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pub := write("key.asc", pubKey)
	data, sig, in := write("Release", string(doc)), write("Release.gpg", detached), write("InRelease", clear)
	if sqv, err := exec.LookPath("sqv"); err == nil {
		if out, err := exec.Command(sqv, "--keyring", pub, sig, data).CombinedOutput(); err != nil {
			t.Fatalf("sqv: %v\n%s", err, out)
		}
		if out, err := exec.Command(sqv, "--keyring", pub, sig, write("Other", "Origin: other\n")).CombinedOutput(); err == nil {
			t.Fatalf("sqv verified a signature over other data\n%s", out)
		}
	} else {
		t.Log("sqv is not installed")
	}
	if gpg, err := exec.LookPath("gpg"); err == nil {
		home := filepath.Join(dir, "gnupg")
		os.Mkdir(home, 0o700)
		run := func(args ...string) ([]byte, error) {
			return exec.Command(gpg, append([]string{"--homedir", home, "--batch", "--no-autostart"}, args...)...).CombinedOutput()
		}
		if out, err := run("--import", pub); err != nil {
			t.Fatalf("gpg --import: %v\n%s", err, out)
		}
		for _, args := range [][]string{{"--verify", in}, {"--verify", sig, data}} {
			if out, err := run(args...); err != nil || !strings.Contains(string(out), "Good signature") {
				t.Fatalf("gpg %v: %v\n%s", args, err, out)
			}
		}
	} else {
		t.Log("gpg is not installed")
	}
}

func TestUnlockErrors(t *testing.T) {
	good := readTestdata(t, "ed25519-pass.asc")
	for name, c := range map[string]struct{ in, want string }{
		"not armor": {"x", "not an ASCII-armored"},
		"public":    {readTestdata(t, "ed25519-pass.pub"), "not an ASCII-armored pgp private key block"},
	} {
		if _, err := Unlock(c.in, "pass"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// a flipped ciphertext octet is a failed check, never a key
	pkts, err := packets(body(t, good))
	if err != nil {
		t.Fatal(err)
	}
	pkts[0].Contents[len(pkts[0].Contents)-3] ^= 1
	if _, err := Unlock(block(t, pkts), "pass"); err == nil || !strings.Contains(err.Error(), "wrong passphrase") {
		t.Fatalf("corrupted secret part: %v", err)
	}
	// without its signing subkey, a block whose primary key may only
	// certify (and is a stub) has no key to sign with
	unlocked, err := Unlock(readTestdata(t, "ed25519-subkey-pass.asc"), "pass")
	if err != nil {
		t.Fatal(err)
	}
	if pkts, err = packets(body(t, unlocked)); err != nil {
		t.Fatal(err)
	}
	var kept []*packet.OpaquePacket
	skip := false
	for _, p := range pkts {
		if p.Tag == tagSecretSubkey {
			skip = p.Contents[5] == byte(packet.PubKeyAlgoEdDSA)
		}
		if !skip {
			kept = append(kept, p)
		}
	}
	if _, err := ParsePrivateKey(block(t, kept)); err == nil || !strings.Contains(err.Error(), "may not sign") {
		t.Fatalf("certify-only stub: %v", err)
	}
}

// block is a private key block of pkts.
func block(t *testing.T, pkts []*packet.OpaquePacket) string {
	t.Helper()
	var out bytes.Buffer
	for _, p := range pkts {
		if err := p.Serialize(&out); err != nil {
			t.Fatal(err)
		}
	}
	a, err := armored("PGP PRIVATE KEY BLOCK", out.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return a
}
