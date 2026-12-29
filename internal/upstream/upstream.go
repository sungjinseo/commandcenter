// Package upstream asks an official repository for the checksums it
// publishes of a file. It is a leaf package, used by the server and by the
// CLI that builds checksum bundles for closed networks.
package upstream

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Checksums are lower-case hex digests; one the repository does not publish
// is empty.
type Checksums struct{ SHA1, SHA256, SHA512 string }

var (
	// ErrNotUpstream: the repository answers 404 or 410, or its document does
	// not list the version or file.
	ErrNotUpstream = errors.New("not in the official repository")
	// ErrUnavailable: the repository cannot be reached or its answer cannot be
	// used (connection failure, timeout, any other status, unreadable body).
	ErrUnavailable = errors.New("official repository unavailable")
)

// Getter does one GET; the server passes proxy.Fetcher.Request bound to the
// verifyAgainst proxy, the CLI passes an http.Client.
type Getter func(ctx context.Context, url string) (*http.Response, error)

// errNotAllowed marks a 405 answer, which is also an ErrUnavailable.
var errNotAllowed = errors.New("method not allowed")

// maxBody bounds a document read from the repository.
const maxBody = 16 << 20

// Lookup returns the official checksums of the file at path (the hosted
// layout of format) from the repository at base.
func Lookup(ctx context.Context, get Getter, format, base, path string) (Checksums, error) {
	base = strings.TrimRight(base, "/") + "/"
	switch format {
	case "maven":
		return maven(ctx, get, base, path)
	case "npm":
		return npm(ctx, get, base, path)
	case "pypi":
		return pypi(ctx, get, base, path)
	}
	return Checksums{}, fmt.Errorf("no official checksums for format %q", format)
}

// Matches reports whether sums agrees with every checksum c has (at least one).
// Only checksums present on both sides are compared; case does not matter.
func (c Checksums) Matches(sha1, sha256, sha512 string) bool {
	compared := false
	for _, p := range [][2]string{{c.SHA1, sha1}, {c.SHA256, sha256}, {c.SHA512, sha512}} {
		if p[0] == "" || p[1] == "" {
			continue
		}
		if !strings.EqualFold(p[0], p[1]) {
			return false
		}
		compared = true
	}
	return compared
}

// fetch returns the body, of at most limit bytes, of a 200 answer to a GET of
// target.
func fetch(ctx context.Context, get Getter, target string, limit int) ([]byte, error) {
	resp, err := get(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusGone:
		return nil, ErrNotUpstream
	case http.StatusMethodNotAllowed:
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, errNotAllowed)
	default:
		return nil, fmt.Errorf("%w: status %d", ErrUnavailable, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if len(b) > limit {
		return nil, fmt.Errorf("%w: answer over %d bytes", ErrUnavailable, limit)
	}
	return b, nil
}

// digest returns s in lower case if it is n bytes of hex, "" otherwise.
func digest(s string, n int) string {
	if b, err := hex.DecodeString(s); err != nil || len(b) != n {
		return ""
	}
	return strings.ToLower(s)
}

// escapePath percent-encodes a slash-separated path for a URL.
func escapePath(p string) string { return (&url.URL{Path: p}).EscapedPath() }
