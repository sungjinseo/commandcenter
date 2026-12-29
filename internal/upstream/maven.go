package upstream

import (
	"context"
	"crypto/sha1"
	"fmt"
	"strings"
)

// maven reads the .sha1 file next to path, which every file of a Maven
// repository has, poms and jars alike.
func maven(ctx context.Context, get Getter, base, path string) (Checksums, error) {
	b, err := fetch(ctx, get, base+escapePath(path)+".sha1")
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
