package pgp

import (
	"bytes"
	"crypto"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// The keys of these tests are made with go-crypto: what gpg would not
// export, or not without an interactive session.

func newEntity(t *testing.T, c *packet.Config) *openpgp.Entity {
	t.Helper()
	e, err := openpgp.NewEntity("Test", "", "t@example.test", c)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func edConfig() *packet.Config { return &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA} }

// privateBlock is the armored private key block of e; with sign, its
// self-signatures are made again from what e now says.
func privateBlock(t *testing.T, e *openpgp.Entity, sign bool) string {
	t.Helper()
	var b bytes.Buffer
	write := e.SerializePrivateWithoutSigning
	if sign {
		write = e.SerializePrivate
	}
	if err := write(&b, nil); err != nil {
		t.Fatal(err)
	}
	a, err := armored("PGP PRIVATE KEY BLOCK", b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func refused(t *testing.T, name, key, want string) {
	t.Helper()
	if _, err := ParsePrivateKey(key); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: %v, want %q", name, err, want)
	}
}

func TestRefusedAlgorithms(t *testing.T) {
	for name, c := range map[string]struct {
		config packet.Config
		want   string
	}{
		"v6":         {packet.Config{V6Keys: true, Algorithm: packet.PubKeyAlgoEd25519}, "version 6 key"},
		"v4 Ed25519": {packet.Config{Algorithm: packet.PubKeyAlgoEd25519}, "algorithm 27"},
		"RSA 1024":   {packet.Config{RSABits: 1024}, "use 2048 or more"},
		"brainpool":  {packet.Config{Algorithm: packet.PubKeyAlgoECDSA, Curve: packet.CurveBrainpoolP256}, "P-256, P-384 or P-521"},
		"secp256k1":  {packet.Config{Algorithm: packet.PubKeyAlgoECDSA, Curve: packet.CurveSecP256k1, RejectCurves: map[packet.Curve]bool{}}, "P-256, P-384 or P-521"},
		"Ed448":      {packet.Config{Algorithm: packet.PubKeyAlgoEdDSA, Curve: packet.Curve448}, "Ed25519"},
	} {
		refused(t, name, privateBlock(t, newEntity(t, &c.config), false), c.want)
	}
}

func TestExpiry(t *testing.T) {
	made := time.Now().Add(-48 * time.Hour)
	c := edConfig()
	c.Time = func() time.Time { return made }
	c.KeyLifetimeSecs = 24 * 3600
	refused(t, "expired", privateBlock(t, newEntity(t, c), false), "has expired")
	refused(t, "expired, from gpg", readTestdata(t, "ed25519-expired.asc"), "has expired")

	// a key that expires while it is loaded no longer signs
	c = edConfig()
	c.KeyLifetimeSecs = 3600
	k, err := ParsePrivateKey(privateBlock(t, newEntity(t, c), false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.DetachSign([]byte("a\n"), time.Now().Add(2*time.Hour)); err == nil || !strings.Contains(err.Error(), "has expired") {
		t.Errorf("DetachSign after expiry: %v", err)
	}
	if _, err := k.ClearSign([]byte("a\n"), time.Now().Add(2*time.Hour)); err == nil || !strings.Contains(err.Error(), "has expired") {
		t.Errorf("ClearSign after expiry: %v", err)
	}

	// a key dated after the clock
	c = edConfig()
	c.Time = func() time.Time { return time.Now().Add(24 * time.Hour) }
	refused(t, "future", privateBlock(t, newEntity(t, c), false), "has expired")
}

func TestRevoked(t *testing.T) {
	e := newEntity(t, edConfig())
	if err := e.RevokeKey(packet.NoReason, "", nil); err != nil {
		t.Fatal(err)
	}
	refused(t, "revoked key", privateBlock(t, e, false), "the key is revoked")

	// a revocation dated after the clock counts as well
	e = newEntity(t, edConfig())
	later := &packet.Config{Time: func() time.Time { return time.Now().Add(24 * time.Hour) }}
	if err := e.RevokeKey(packet.KeySuperseded, "", later); err != nil {
		t.Fatal(err)
	}
	refused(t, "revoked later", privateBlock(t, e, false), "the key is revoked")

	// a revoked signing subkey leaves the primary key to sign
	e = newEntity(t, edConfig())
	if err := e.AddSigningSubkey(edConfig()); err != nil {
		t.Fatal(err)
	}
	sub := &e.Subkeys[len(e.Subkeys)-1]
	k, err := ParsePrivateKey(privateBlock(t, e, false))
	if err != nil {
		t.Fatal(err)
	}
	if k.SignerFingerprint() == k.Fingerprint() {
		t.Fatal("the signing subkey was not chosen")
	}
	if err := e.RevokeSubkey(sub, packet.NoReason, "", later); err != nil {
		t.Fatal(err)
	}
	if k, err = ParsePrivateKey(privateBlock(t, e, false)); err != nil {
		t.Fatal(err)
	}
	if k.SignerFingerprint() != k.Fingerprint() {
		t.Fatalf("a revoked subkey signs: %s", k.SignerFingerprint())
	}
}

func TestRefusedBlocks(t *testing.T) {
	e := newEntity(t, edConfig())
	for _, id := range e.Identities {
		id.SelfSignature.FlagsValid = false
	}
	refused(t, "no key flags", privateBlock(t, e, true), "may not sign")

	good := privateBlock(t, newEntity(t, edConfig()), false)
	pkts, err := packets(body(t, good))
	if err != nil {
		t.Fatal(err)
	}
	// primary, user ID, self-signature, subkey, binding
	tampered := *pkts[2]
	tampered.Contents = bytes.Clone(tampered.Contents)
	tampered.Contents[len(tampered.Contents)-1] ^= 1
	refused(t, "bad self-signature", block(t, []*packet.OpaquePacket{pkts[0], pkts[1], &tampered}), "unreadable key")
	refused(t, "no self-signature", block(t, []*packet.OpaquePacket{pkts[0], pkts[1]}), "unreadable key")
	refused(t, "no user ID", block(t, []*packet.OpaquePacket{pkts[0]}), "without any identities")
	refused(t, "unbound subkey", block(t, []*packet.OpaquePacket{pkts[0], pkts[1], pkts[2], pkts[3]}), "unreadable key")
	refused(t, "two keys", block(t, append(append([]*packet.OpaquePacket{}, pkts...), pkts...)), "more than one primary key")
	refused(t, "subkey first", block(t, pkts[3:]), "subkey before the primary key")
	refused(t, "public packet", block(t, append(append([]*packet.OpaquePacket{}, pkts...), &packet.OpaquePacket{Tag: tagPublicKey, Contents: pkts[0].Contents})), "public key packet")
	// a revocation go-crypto cannot read (an unknown hash) is not skipped
	unknown := &packet.OpaquePacket{Tag: tagSignature, Contents: []byte{4, byte(packet.SigTypeKeyRevocation), 22, 99, 0, 0, 0, 0, 0, 0}}
	refused(t, "unreadable revocation", block(t, append(append([]*packet.OpaquePacket{}, pkts...), unknown)), "unreadable revocation")
}

// protected is a key block whose secret parts are encrypted as c says.
func protected(t *testing.T, c *packet.Config) string {
	t.Helper()
	e := newEntity(t, edConfig())
	if err := e.EncryptPrivateKeys([]byte("pw"), c); err != nil {
		t.Fatal(err)
	}
	return privateBlock(t, e, false)
}

func TestUnlockProtection(t *testing.T) {
	ok := protected(t, &packet.Config{DefaultCipher: packet.CipherAES256, DefaultHash: crypto.SHA256})
	unlocked, err := Unlock(ok, "pw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePrivateKey(unlocked); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ in, want string }{
		"CAST5": {protected(t, &packet.Config{DefaultCipher: packet.CipherCAST5}), "cipher 3 is not supported"},
		"AEAD":  {protected(t, &packet.Config{AEADConfig: &packet.AEADConfig{}}), "protection 253 is not supported"},
		"MD5":   {md5S2K(t, ok), "unreadable key packet"},
	} {
		if _, err := Unlock(c.in, "pw"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// md5S2K changes the string-to-key hash of the primary key of a protected
// block to MD5, which follows the usage, cipher and S2K type octets.
func md5S2K(t *testing.T, key string) string {
	t.Helper()
	pkts, err := packets(body(t, key))
	if err != nil {
		t.Fatal(err)
	}
	pk, err := secretKey(pkts[0])
	if err != nil {
		t.Fatal(err)
	}
	var pub bytes.Buffer
	if err := pk.PublicKey.SerializeForHash(&pub); err != nil {
		t.Fatal(err)
	}
	pkts[0].Contents[pub.Len()-3+3] = 1
	return block(t, pkts)
}
