package upstream

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// A checksum bundle carries official checksums into a closed network. It is
// JSON Lines, optionally gzipped: a header line, then one line per file.

// bundleVersion is the only version of the format.
const bundleVersion = 1

// maxBundleLine bounds one line, so that a bundle cannot make the reader hold
// an unbounded one.
const maxBundleLine = 64 << 10

// maxBundlePath bounds the path of an entry: it is part of a database key,
// and a PostgreSQL btree entry holds at most about 2700 bytes.
const maxBundlePath = 2048

// BundleHeader is the first line of a bundle.
type BundleHeader struct {
	Version int       `json:"version"`
	Created time.Time `json:"created"`
	Remote  string    `json:"remote"` // the repository the checksums came from
	Tool    string    `json:"tool"`   // what made the bundle, with its version
}

// BundleEntry is the official checksums of one file; Path is its path in a
// hosted repository of Format.
type BundleEntry struct {
	Format     string `json:"format"` // maven, npm, pypi
	Path       string `json:"path"`
	Coordinate string `json:"coordinate"`
	Version    string `json:"version"`
	SHA1       string `json:"sha1,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	SHA512     string `json:"sha512,omitempty"`
}

// WriteBundle writes the header (with the format's Version) and the entries
// as JSON Lines. To compress the bundle, pass a gzip.Writer.
func WriteBundle(w io.Writer, h BundleHeader, entries []BundleEntry) error {
	h.Version = bundleVersion
	enc := json.NewEncoder(w)
	if err := enc.Encode(h); err != nil {
		return err
	}
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			return err
		}
	}
	return nil
}

// ReadBundle reads a bundle (gzip detected by magic bytes) and calls fn for
// each usable entry, its checksums in lower case. A line that is not usable is
// counted in bad and skipped: an unknown format, a path that is empty, longer
// than 2048 bytes, starts with "/", or holds a ".." segment, a backslash or a
// NUL, a coordinate or version with a NUL, a checksum that is no digest of its
// algorithm, or no checksum. err is that of an input that is
// no bundle or cannot be read to its end, or the first one fn returns.
func ReadBundle(r io.Reader, fn func(BundleEntry) error) (h BundleHeader, bad int, err error) {
	br := bufio.NewReader(r)
	var in io.Reader = br
	if magic, _ := br.Peek(2); bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return h, 0, err
		}
		defer zr.Close()
		in = zr
	}
	lines := bufio.NewScanner(in)
	lines.Buffer(nil, maxBundleLine)
	header := false
	for lines.Scan() {
		line := bytes.TrimSpace(lines.Bytes())
		if len(line) == 0 {
			continue
		}
		if !header {
			if err := json.Unmarshal(line, &h); err != nil {
				return h, 0, fmt.Errorf("bundle header: %w", err)
			}
			if h.Version != bundleVersion {
				return h, 0, fmt.Errorf("bundle version %d, want %d", h.Version, bundleVersion)
			}
			header = true
			continue
		}
		var e BundleEntry
		if json.Unmarshal(line, &e) != nil || !e.normalize() {
			bad++
			continue
		}
		if err := fn(e); err != nil {
			return h, bad, err
		}
	}
	if err := lines.Err(); err != nil {
		return h, bad, err
	}
	if !header {
		return h, 0, errors.New("no bundle header")
	}
	return h, bad, nil
}

// normalize lowercases the checksums of e and reports whether e is usable.
func (e *BundleEntry) normalize() bool {
	switch e.Format {
	case "maven", "npm", "pypi":
	default:
		return false
	}
	if strings.ContainsRune(e.Coordinate, 0) || strings.ContainsRune(e.Version, 0) {
		return false
	}
	if e.Path == "" || len(e.Path) > maxBundlePath || strings.HasPrefix(e.Path, "/") || strings.ContainsAny(e.Path, "\\\x00") ||
		slices.Contains(strings.Split(e.Path, "/"), "..") {
		return false
	}
	found := false
	for _, c := range []struct {
		sum   *string
		bytes int
	}{{&e.SHA1, 20}, {&e.SHA256, 32}, {&e.SHA512, 64}} {
		if *c.sum == "" {
			continue
		}
		if *c.sum = digest(*c.sum, c.bytes); *c.sum == "" {
			return false
		}
		found = true
	}
	return found
}
