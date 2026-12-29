package upstream

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// maven reads the .sha1 file next to path, which every file of a Maven
// repository has, poms and jars alike. Maven Central often has none of a
// signature (.asc): that small file is then read and summed here.
func maven(ctx context.Context, get Getter, base, path string) (Checksums, error) {
	b, err := fetch(ctx, get, base+escapePath(path)+".sha1", maxBody)
	if errors.Is(err, ErrNotUpstream) && strings.HasSuffix(path, ".asc") {
		return signature(ctx, get, base+escapePath(path))
	}
	if err != nil {
		return Checksums{}, err
	}
	// The digest may be followed by the file name.
	if f := strings.Fields(string(b)); len(f) > 0 {
		if sum := digest(f[0], sha1.Size); sum != "" {
			return Checksums{SHA1: sum}, nil
		}
	}
	return Checksums{}, fmt.Errorf("%w: %s.sha1 holds no SHA-1", ErrUnavailable, path)
}

// maxSignature bounds a .asc file read to sum it.
const maxSignature = 1 << 20

// signature returns the checksums of the file at target itself. Only an
// ASCII-armored signature is summed: any other 200, such as a block page, says
// nothing about the file.
func signature(ctx context.Context, get Getter, target string) (Checksums, error) {
	b, err := fetch(ctx, get, target, maxSignature)
	if err != nil {
		return Checksums{}, err
	}
	if t := bytes.TrimSpace(b); !bytes.HasPrefix(t, []byte("-----BEGIN PGP SIGNATURE-----")) ||
		!bytes.HasSuffix(t, []byte("-----END PGP SIGNATURE-----")) {
		return Checksums{}, fmt.Errorf("%w: the answer is no PGP signature", ErrUnavailable)
	}
	s1, s256, s512 := sha1.Sum(b), sha256.Sum256(b), sha512.Sum512(b)
	return Checksums{SHA1: hex.EncodeToString(s1[:]), SHA256: hex.EncodeToString(s256[:]), SHA512: hex.EncodeToString(s512[:])}, nil
}
