package pgp

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// Unlock returns the ASCII-armored private key block armored with the
// secret part of every key decrypted with passphrase and stored in the
// clear, the form ParsePrivateKey reads (gpg --export-secret-keys of a key
// with a passphrase). Keys already in the clear and gpg's stubs are kept
// as they are. A wrong passphrase is an error.
func Unlock(armoredKey, passphrase string) (string, error) {
	raw, err := unarmor(armoredKey, "PGP PRIVATE KEY BLOCK")
	if err != nil {
		return "", err
	}
	pkts, err := packets(raw)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	for _, p := range pkts {
		if p.Tag == tagSecretKey || p.Tag == tagSecretSubkey {
			pk, err := secretKey(p)
			if err != nil {
				return "", err
			}
			if pk.Encrypted {
				if err := checkProtection(pk, p.Contents); err != nil {
					return "", err
				}
				if err := pk.Decrypt([]byte(passphrase)); err != nil {
					return "", fmt.Errorf("wrong passphrase for the private key (or a damaged key): %w", err)
				}
				if err := pk.Serialize(&out); err != nil {
					return "", err
				}
				continue
			}
		}
		if err := p.Serialize(&out); err != nil {
			return "", err
		}
	}
	return armored("PGP PRIVATE KEY BLOCK", out.Bytes())
}

// checkProtection allows what gpg exports protect a key with: a SHA-1
// check or checksum (usage 254 or 255) over AES or 3DES, with a key derived
// by MD5, SHA-1 or SHA-2 (go-crypto itself refuses MD5). go-crypto would
// also read SHA-3, and AEAD protection, whose Argon2 takes the memory the
// key asks for. contents is pk's packet: after the public fields come the
// usage, cipher, S2K type and S2K hash octets (§5.5.3).
func checkProtection(pk *packet.PrivateKey, contents []byte) error {
	var pub bytes.Buffer
	if err := pk.PublicKey.SerializeForHash(&pub); err != nil {
		return err
	}
	n := pub.Len() - 3 // without the 0x99 and length the hash starts with
	if len(contents) < n+4 {
		return errors.New("truncated secret key packet")
	}
	if usage := contents[n]; usage != 254 && usage != 255 {
		return fmt.Errorf("secret key protection %d is not supported (gpg exports use 254)", usage)
	}
	switch c := packet.CipherFunction(contents[n+1]); c {
	case packet.Cipher3DES, packet.CipherAES128, packet.CipherAES192, packet.CipherAES256:
	default:
		return fmt.Errorf("secret key cipher %d is not supported (AES and 3DES are)", c)
	}
	switch h := contents[n+3]; h {
	case 1, 2, 8, 9, 10, 11: // MD5, SHA-1, SHA-256, SHA-384, SHA-512, SHA-224
		return nil
	default:
		return fmt.Errorf("string-to-key hash %d is not supported", h)
	}
}
