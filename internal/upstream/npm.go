package upstream

import (
	"context"
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	pathpkg "path"
	"strings"
)

// npm finds, in the package document, the version whose tarball has the file
// name of path and returns its sha512 integrity, or else its shasum. path is
// laid out as npm.TarballKey (internal/format/npm/route.go) stores it:
// "<name>/-/<file>", where name may be "@scope/name".
func npm(ctx context.Context, get Getter, base, path string) (Checksums, error) {
	name, file, ok := strings.Cut(path, "/-/")
	if !ok || name == "" || file == "" {
		return Checksums{}, ErrNotUpstream // not a tarball
	}
	// The registry takes a scoped name as one segment, "@scope%2fname".
	segs := strings.Split(name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	b, err := fetch(ctx, get, base+strings.Join(segs, "%2f"))
	if err != nil {
		return Checksums{}, err
	}
	var doc struct {
		Versions map[string]struct {
			Dist struct {
				Tarball   string `json:"tarball"`
				Integrity string `json:"integrity"`
				Shasum    string `json:"shasum"`
			} `json:"dist"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return Checksums{}, fmt.Errorf("%w: package document of %s: %w", ErrUnavailable, name, err)
	}
	for _, v := range doc.Versions {
		u, err := url.Parse(v.Dist.Tarball)
		if err != nil || pathpkg.Base(u.Path) != file {
			continue
		}
		// integrity is a space-separated list of "<algorithm>-<base64>".
		for _, sri := range strings.Fields(v.Dist.Integrity) {
			if enc, ok := strings.CutPrefix(sri, "sha512-"); ok {
				if sum, err := base64.StdEncoding.DecodeString(enc); err == nil && len(sum) == sha512.Size {
					return Checksums{SHA512: hex.EncodeToString(sum)}, nil
				}
			}
		}
		if sum := digest(v.Dist.Shasum, sha1.Size); sum != "" {
			return Checksums{SHA1: sum}, nil
		}
		return Checksums{}, fmt.Errorf("%w: no usable checksum of %s", ErrUnavailable, path)
	}
	return Checksums{}, ErrNotUpstream
}
