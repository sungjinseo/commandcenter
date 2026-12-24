// Package pgp is the little of OpenPGP an apt repository needs: a v4
// private key read from its ASCII armor (Unlock removes its passphrase
// first), its public key block, and signatures of a Release file, detached
// (Release.gpg) or cleartext (InRelease), made with the key's signing
// subkey or its primary key: RSA, ECDSA (NIST curves) or EdDSA (Ed25519,
// as gpg writes it). The digest is SHA-256, SHA-384 with a P-384 key and
// SHA-512 with a P-521 key.
// golang.org/x/crypto/openpgp is deprecated and affected by GO-2026-5932,
// so this uses the maintained ProtonMail fork, github.com/ProtonMail/go-crypto.
// Nothing here verifies what it signs; the tests do, with go-crypto and,
// where they are installed, with sqv and gpg.
package pgp

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// Packet tags (RFC 4880 §4.3).
const (
	tagSignature    = 2
	tagSecretKey    = 5
	tagPublicKey    = 6
	tagSecretSubkey = 7
	tagUserID       = 13
	tagPublicSubkey = 14
	tagUserAttr     = 17
)

// maxArmored bounds a key block read from the configuration.
const maxArmored = 1 << 20

// ErrPassphrase is ParsePrivateKey's error for a passphrase-protected key.
var ErrPassphrase = errors.New("the private key is passphrase-protected; give its passphrase or export it without one")

// Key is a parsed private key block: the key that signs (a signing subkey,
// or the primary key) and the public key block.
type Key struct {
	entity *openpgp.Entity   // without the subkeys that may not sign here
	signer *packet.PublicKey // the key of entity that signs
	public string            // the armored public key block
}

// ParsePrivateKey reads an ASCII-armored OpenPGP private key block of v4
// keys (gpg --export-secret-keys --armor, or --export-secret-subkeys).
// The key that signs is the newest subkey bound with the signing flag, not
// revoked or expired, whose secret part the block holds, as gpg chooses,
// else the primary key if its flags allow signing. It must be RSA (2048
// bits or more), ECDSA on P-256, P-384 or P-521, or Ed25519, and not
// passphrase-protected (see Unlock). The self-signatures and subkey
// bindings must verify, and the primary key and its user ID must be valid
// now. Every key's public part goes into the public key block.
//
// A passphrase-protected key is refused with ErrPassphrase.
func ParsePrivateKey(armored string) (*Key, error) {
	raw, err := unarmor(armored, "PGP PRIVATE KEY BLOCK")
	if err != nil {
		return nil, err
	}
	public, err := publicBlock(raw)
	if err != nil {
		return nil, err
	}
	e, err := readEntity(raw)
	if err != nil {
		return nil, err
	}
	if len(e.Revocations) > 0 {
		return nil, errors.New("the key is revoked")
	}
	// go-crypto chooses among the subkeys left: it does not look for the
	// secret part, and takes a revocation dated later as not yet one.
	e.Subkeys = slices.DeleteFunc(e.Subkeys, func(s openpgp.Subkey) bool {
		return s.PrivateKey == nil || s.PrivateKey.Dummy() || len(s.Revocations) > 0 || !canSign(s.PublicKey.PubKeyAlgo)
	})
	now := time.Now()
	k, ok := e.SigningKey(now)
	switch {
	case !ok:
		return nil, whyNoSigner(e, now)
	case k.PrivateKey == nil || k.PrivateKey.Dummy():
		return nil, errors.New("the block holds no secret part of a signing key (exported with --export-secret-subkeys without a signing subkey?)")
	case k.PrivateKey.Encrypted:
		return nil, ErrPassphrase
	}
	if err := checkSigner(k.PublicKey); err != nil {
		return nil, err
	}
	return &Key{entity: e, signer: k.PublicKey, public: public}, nil
}

// checkLengths refuses the two length forms that keys never use and that
// go-crypto reads: an old-format indeterminate length and a new-format
// partial body length (§4.2). It reads the packet headers only.
func checkLengths(b []byte) error {
	for len(b) > 0 {
		if b[0]&0x80 == 0 {
			return errors.New("not an OpenPGP packet")
		}
		// the octets of the header, and those that hold the body length
		var hdr, from int
		switch {
		case b[0]&0x40 == 0: // old format: the length type
			if b[0]&3 == 3 {
				return errors.New("indeterminate packet length is not supported")
			}
			hdr, from = 1+1<<(b[0]&3), 1
		case len(b) < 2 || b[1] < 192:
			hdr, from = 2, 1
		case b[1] < 224:
			hdr, from = 3, 1
		case b[1] == 255:
			hdr, from = 6, 2
		default:
			return errors.New("partial body lengths are not supported")
		}
		if len(b) < hdr {
			return errors.New("truncated packet header")
		}
		n := 0
		for _, c := range b[from:hdr] {
			n = n<<8 | int(c)
		}
		if b[0]&0x40 != 0 && hdr == 3 {
			n = (int(b[1])-192)<<8 + int(b[2]) + 192
		}
		if n < 0 || n > len(b)-hdr {
			return errors.New("truncated packet")
		}
		b = b[hdr+n:]
	}
	return nil
}

// packets splits a binary key block into its packets, unparsed.
func packets(raw []byte) ([]*packet.OpaquePacket, error) {
	if err := checkLengths(raw); err != nil {
		return nil, err
	}
	var out []*packet.OpaquePacket
	r := packet.NewOpaqueReader(bytes.NewReader(raw))
	for {
		p, err := r.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("malformed key block: %w", err)
		}
		out = append(out, p)
	}
}

// secretKey reads a secret key or subkey packet: version 4, of an
// algorithm gpg writes for v4 keys.
func secretKey(p *packet.OpaquePacket) (*packet.PrivateKey, error) {
	if len(p.Contents) < 6 {
		return nil, errors.New("truncated key packet")
	}
	if v := p.Contents[0]; v != 4 {
		return nil, fmt.Errorf("version %d key: only version 4 keys are supported", v)
	}
	switch algo := p.Contents[5]; algo {
	case 1, 2, 3, 16, 17, 18, 19, 22: // RSA, ElGamal, DSA, ECDH, ECDSA, EdDSA
	default:
		return nil, fmt.Errorf("public key algorithm %d is not supported", algo)
	}
	parsed, err := p.Parse()
	if err != nil {
		return nil, fmt.Errorf("unreadable key packet: %w", err)
	}
	pk, ok := parsed.(*packet.PrivateKey)
	if !ok {
		return nil, errors.New("unreadable key packet")
	}
	return pk, nil
}

// publicBlock checks the shape of a private key block, one primary key
// and its subkeys, and returns its armored public key block: the packets
// as they are, with the secret parts dropped.
func publicBlock(raw []byte) (string, error) {
	pkts, err := packets(raw)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	primary := false
	for _, p := range pkts {
		switch p.Tag {
		case tagSecretKey, tagSecretSubkey:
			if p.Tag == tagSecretKey && primary {
				return "", errors.New("more than one primary key in the block")
			}
			if p.Tag == tagSecretSubkey && !primary {
				return "", errors.New("a subkey before the primary key")
			}
			primary = true
			pk, err := secretKey(p)
			if err != nil {
				return "", err
			}
			err = pk.PublicKey.Serialize(&out)
			if err != nil {
				return "", err
			}
			continue
		case tagPublicKey, tagPublicSubkey:
			return "", errors.New("a public key packet in the private key block")
		case tagSignature:
			// go-crypto skips a signature it cannot read; a revocation
			// (of a key or a subkey) must not be lost that way.
			if c := p.Contents; len(c) > 1 && c[0] == 4 && (c[1] == byte(packet.SigTypeKeyRevocation) || c[1] == byte(packet.SigTypeSubkeyRevocation)) {
				if _, err := p.Parse(); err != nil {
					return "", fmt.Errorf("unreadable revocation: %w", err)
				}
			}
		case tagUserID, tagUserAttr:
		default:
			continue
		}
		if err := p.Serialize(&out); err != nil {
			return "", err
		}
	}
	if !primary {
		return "", errors.New("no private key packet in the block")
	}
	return armored("PGP PUBLIC KEY BLOCK", out.Bytes())
}

// readEntity reads the one key of a binary block with go-crypto, which
// verifies its self-signatures and subkey bindings.
func readEntity(raw []byte) (*openpgp.Entity, error) {
	r := packet.NewReader(bytes.NewReader(raw))
	e, err := openpgp.ReadEntity(r)
	if err != nil {
		return nil, fmt.Errorf("unreadable key: %w", err)
	}
	if _, err := r.Next(); err != io.EOF {
		return nil, errors.New("unreadable key: packets after the key")
	}
	return e, nil
}

func canSign(a packet.PublicKeyAlgorithm) bool {
	switch a {
	case packet.PubKeyAlgoRSA, packet.PubKeyAlgoRSASignOnly, packet.PubKeyAlgoECDSA, packet.PubKeyAlgoEdDSA:
		return true
	}
	return false
}

// whyNoSigner says why go-crypto found no key of e that may sign at now.
func whyNoSigner(e *openpgp.Entity, now time.Time) error {
	sig, id := e.PrimarySelfSignature()
	switch {
	case sig == nil:
		return errors.New("the key has no self-signature")
	case e.PrimaryKey.KeyExpired(sig, now):
		return errors.New("the key has expired (or is dated after this server's clock): extend it and export it again")
	case sig.SigExpired(now):
		return errors.New("the key's self-signature has expired (or is dated after this server's clock)")
	case id != nil && id.Revoked(now):
		return errors.New("the key's user ID is revoked")
	}
	return errors.New("the key has no signing subkey with its secret part, and the primary key may not sign")
}

// checkSigner holds the signing key to the algorithms and sizes accepted.
func checkSigner(pk *packet.PublicKey) error {
	switch pk.PubKeyAlgo {
	case packet.PubKeyAlgoRSA, packet.PubKeyAlgoRSASignOnly:
		pub, ok := pk.PublicKey.(*rsa.PublicKey)
		if !ok {
			return errors.New("malformed RSA public key")
		}
		if n := pub.N.BitLen(); n < 2048 {
			return fmt.Errorf("RSA key of %d bits: use 2048 or more", n)
		}
	case packet.PubKeyAlgoECDSA:
		switch c, err := pk.Curve(); {
		case err != nil:
			return err
		case c != packet.CurveNistP256 && c != packet.CurveNistP384 && c != packet.CurveNistP521:
			return errors.New("ECDSA keys must be on P-256, P-384 or P-521")
		}
	case packet.PubKeyAlgoEdDSA:
		if c, err := pk.Curve(); err != nil || c != packet.Curve25519 {
			return errors.New("EdDSA keys must be Ed25519")
		}
	default:
		return fmt.Errorf("the signing key must be RSA, ECDSA or Ed25519 (public key algorithm %d)", pk.PubKeyAlgo)
	}
	return nil
}

// KeyID is the long key ID (16 hex digits) of the primary key, as apt-key
// and `gpg --list-keys` show it.
func (k *Key) KeyID() string { return fmt.Sprintf("%016X", k.entity.PrimaryKey.KeyId) }

// Fingerprint is the primary key's v4 fingerprint, 40 hex digits.
func (k *Key) Fingerprint() string { return fmt.Sprintf("%X", k.entity.PrimaryKey.Fingerprint) }

// SignerFingerprint is the fingerprint of the key that signs: a subkey's
// or the primary key's.
func (k *Key) SignerFingerprint() string { return fmt.Sprintf("%X", k.signer.Fingerprint) }

// PublicKey is the ASCII-armored public key block: the key block's user
// IDs, signatures and subkeys with the secret parts dropped, as `gpg
// --export --armor` writes it.
func (k *Key) PublicKey() string { return k.public }

// config is how k signs at now.
func (k *Key) config(now time.Time) *packet.Config {
	no := false
	return &packet.Config{
		DefaultHash:  crypto.SHA256,
		Time:         func() time.Time { return now },
		SigningKeyId: k.signer.KeyId,
		// no random salt notation: RSA and Ed25519 sign the same input
		// the same way, so a regenerated Release.gpg does not change
		NonDeterministicSignaturesViaNotation: &no,
	}
}

// signingKey is the chosen key, if it may still sign at now.
func (k *Key) signingKey(now time.Time) (openpgp.Key, error) {
	key, ok := k.entity.SigningKeyById(now, k.signer.KeyId)
	if !ok {
		return key, whyNoSigner(k.entity, now)
	}
	return key, nil
}

// DetachSign signs data as a binary document and returns the armored
// signature (Release.gpg).
func (k *Key) DetachSign(data []byte, now time.Time) (string, error) {
	if _, err := k.signingKey(now); err != nil {
		return "", err
	}
	var out bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&out, k.entity, bytes.NewReader(data), k.config(now)); err != nil {
		return "", err
	}
	out.WriteByte('\n')
	return out.String(), nil
}

// ClearSign returns text in the cleartext signature framework (RFC 4880
// §7): the text, dash-escaped and without the blanks that end its lines,
// followed by the armored signature of its canonical form (InRelease).
func (k *Key) ClearSign(text []byte, now time.Time) (string, error) {
	key, err := k.signingKey(now)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	w, err := clearsign.Encode(&out, key.PrivateKey, k.config(now))
	if err != nil {
		return "", err
	}
	// Close ends the last line itself; a newline written here would add an
	// empty line to the text.
	if _, err := w.Write(bytes.TrimSuffix(text, []byte("\n"))); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return withChecksum(out.String())
}

// withChecksum armors the signature of a cleartext signature again, with
// the checksum go-crypto leaves out there: gpg and gpgv up to 2.4 (apt
// before Debian 13) may exit with an error on a good signature whose armor
// ends without one.
func withChecksum(signed string) (string, error) {
	i := strings.LastIndex(signed, "-----BEGIN PGP SIGNATURE-----")
	if i < 0 {
		return "", errors.New("no signature in the cleartext signature")
	}
	block, err := armor.Decode(strings.NewReader(signed[i:]))
	if err != nil {
		return "", err
	}
	sig, err := io.ReadAll(block.Body)
	if err != nil {
		return "", err
	}
	again, err := armored("PGP SIGNATURE", sig)
	return signed[:i] + again, err
}

// ---- armor (§6) ----

// armored is b in ASCII armor.
func armored(kind string, b []byte) (string, error) {
	var out bytes.Buffer
	w, err := armor.Encode(&out, kind, nil)
	if err != nil {
		return "", err
	}
	if _, err := w.Write(b); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	out.WriteByte('\n')
	return out.String(), nil
}

// unarmor decodes the first block of the given kind. go-crypto's armor
// reader ignores the checksum, so the block is read here: header lines are
// skipped, the base64 body ends at the "=CRC" line or the END line, and
// the CRC, when present, must match.
func unarmor(s, kind string) ([]byte, error) {
	if len(s) > maxArmored {
		return nil, fmt.Errorf("key block is larger than %d bytes", maxArmored)
	}
	_, rest, ok := strings.Cut(s, "-----BEGIN "+kind+"-----")
	if !ok {
		return nil, errors.New("not an ASCII-armored " + strings.ToLower(kind))
	}
	lines := strings.Split(rest, "\n")[1:] // after the rest of the BEGIN line
	var body strings.Builder
	var crc string
	inBody := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "-----END "):
			if !inBody {
				return nil, errors.New("empty key block")
			}
			raw, err := base64.StdEncoding.DecodeString(body.String())
			if err != nil {
				return nil, errors.New("key block is not valid base64")
			}
			if crc != "" {
				want, err := base64.StdEncoding.DecodeString(crc)
				if err != nil || !bytes.Equal(want, crc24(raw)) {
					return nil, errors.New("key block checksum mismatch")
				}
			}
			return raw, nil
		case !inBody && line == "":
			inBody = true // headers end at the blank line
		case !inBody && strings.Contains(line, ":"):
			// an armor header (Version:, Comment:)
		case !inBody:
			inBody = true // no headers: the body starts at once
			body.WriteString(line)
		case strings.HasPrefix(line, "="):
			crc = line[1:]
		default:
			body.WriteString(line)
		}
	}
	return nil, errors.New("key block has no END line")
}

func crc24(b []byte) []byte {
	crc := uint32(0xb704ce)
	for _, c := range b {
		crc ^= uint32(c) << 16
		for i := 0; i < 8; i++ {
			crc <<= 1
			if crc&0x1000000 != 0 {
				crc ^= 0x1864cfb
			}
		}
	}
	return []byte{byte(crc >> 16), byte(crc >> 8), byte(crc)}
}

// PublicKeyID reads an ASCII-armored OpenPGP public key block (gpg
// --export --armor) and returns the long key ID (16 hex digits) of its v4
// primary key, as Terraform's registry protocol lists signing keys. The
// key may be of any algorithm go-crypto reads; it need not be able to sign.
func PublicKeyID(armored string) (string, error) {
	raw, err := unarmor(armored, "PGP PUBLIC KEY BLOCK")
	if err != nil {
		return "", err
	}
	pkts, err := packets(raw)
	if err != nil {
		return "", err
	}
	for _, p := range pkts {
		if p.Tag != tagPublicKey {
			continue
		}
		if len(p.Contents) < 6 || p.Contents[0] != 4 {
			return "", errors.New("only v4 keys are supported")
		}
		parsed, err := p.Parse()
		if err != nil {
			return "", fmt.Errorf("unreadable key packet: %w", err)
		}
		pk, ok := parsed.(*packet.PublicKey)
		if !ok {
			return "", errors.New("unreadable key packet")
		}
		return fmt.Sprintf("%016X", pk.KeyId), nil
	}
	return "", errors.New("no public key packet in the block")
}
