package upstream

import (
	"context"
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	pathpkg "path"
	"strings"
)

// npmDist is the "dist" object of one version of a package.
type npmDist struct {
	Tarball   string `json:"tarball"`
	Integrity string `json:"integrity"`
	Shasum    string `json:"shasum"`
}

// checksums returns the sha512 integrity of d, or else its shasum.
func (d npmDist) checksums(path string) (Checksums, error) {
	// integrity is a space-separated list of "<algorithm>-<base64>".
	for _, sri := range strings.Fields(d.Integrity) {
		if enc, ok := strings.CutPrefix(sri, "sha512-"); ok {
			if sum, err := base64.StdEncoding.DecodeString(enc); err == nil && len(sum) == sha512.Size {
				return Checksums{SHA512: hex.EncodeToString(sum)}, nil
			}
		}
	}
	if sum := digest(d.Shasum, sha1.Size); sum != "" {
		return Checksums{SHA1: sum}, nil
	}
	return Checksums{}, fmt.Errorf("%w: no usable checksum of %s", ErrUnavailable, path)
}

// npm returns the checksums of the version whose tarball is at path, from the
// document of that version or else from the package document, which for some
// packages is over maxBody. path is laid out as npm.TarballKey
// (internal/format/npm/route.go) stores it: "<name>/-/<file>", where name may
// be "@scope/name".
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
	doc := base + strings.Join(segs, "%2f")

	// The file is "<name without scope>-<version>.tgz" (npm.TarballFile).
	version, named := strings.CutPrefix(file, pathpkg.Base(name)+"-")
	version, tgz := strings.CutSuffix(version, ".tgz")
	if named && tgz && version != "" {
		b, err := fetch(ctx, get, doc+"/"+url.PathEscape(version), maxBody)
		switch {
		case err == nil:
			var v struct {
				Name    string  `json:"name"`
				Version string  `json:"version"`
				Dist    npmDist `json:"dist"`
			}
			if json.Unmarshal(b, &v) == nil && v.Name == name && v.Version == version {
				return v.Dist.checksums(path)
			}
		case !errors.Is(err, ErrNotUpstream) && !errors.Is(err, errNotAllowed):
			return Checksums{}, err
		}
	}

	b, err := fetch(ctx, get, doc, maxBody)
	if err != nil {
		return Checksums{}, err
	}
	var pkg struct {
		Name     string `json:"name"`
		Versions map[string]struct {
			Dist npmDist `json:"dist"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		return Checksums{}, fmt.Errorf("%w: package document of %s: %w", ErrUnavailable, name, err)
	}
	if pkg.Name != name {
		return Checksums{}, fmt.Errorf("%w: the answer is not the package document of %s", ErrUnavailable, name)
	}
	for _, v := range pkg.Versions {
		if u, err := url.Parse(v.Dist.Tarball); err == nil && pathpkg.Base(u.Path) == file {
			return v.Dist.checksums(path)
		}
	}
	return Checksums{}, ErrNotUpstream
}
