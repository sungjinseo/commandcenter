package vuln

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"

	"commandcenter/internal/meta"
	"commandcenter/internal/upstream"
)

// Importing checksum bundles (internal/upstream) for closed networks.

// ChecksumImport is what importing a checksum bundle did.
type ChecksumImport struct {
	Added         int      `json:"added"`
	Same          int      `json:"same"`          // stored before with the same checksums
	Conflicts     []string `json:"conflicts"`     // paths stored with other checksums, kept as they were; the first maxConflicts
	ConflictCount int      `json:"conflictCount"` // all of them
	Bad           int      `json:"bad"`           // unusable lines
	Reverified    struct {
		Passed   int `json:"passed"`
		Rejected int `json:"rejected"`
	} `json:"reverified"`
}

const (
	importRows   = 1000 // entries of one format held before they are stored
	maxConflicts = 1000 // conflicting paths listed in the answer
)

// ImportChecksums stores the checksum bundle read from r, reports it as an
// activity event of actor, and judges again the pending files of the formats
// it has checksums of. The bundle, and what it inflates to, may be at most
// maxImportMiB and maxUpload bytes (0: no upload limit), else ErrTooLarge. A
// bundle that is too large or cannot be read to its end (an *ArchiveError)
// stores nothing. The stored rows name the bundle by the first 12 digits of
// its sha256.
func (s *Service) ImportChecksums(ctx context.Context, r io.Reader, actor string, maxUpload int64) (ChecksumImport, error) {
	res := ChecksumImport{Conflicts: []string{}}
	sum := sha256.New()
	limit := int64(s.Settings(ctx).MaxImportMiB) << 20
	if maxUpload > 0 {
		limit = min(limit, maxUpload)
	}
	path, err := s.spool(io.TeeReader(r, sum), "checksum-bundle-*", limit)
	if err != nil {
		return res, err
	}
	defer os.Remove(path)
	bundle := "sha256:" + hex.EncodeToString(sum.Sum(nil))[:12]

	f, err := os.Open(path)
	if err != nil {
		return res, err
	}
	defer f.Close()
	// The whole file first: a truncated, broken or oversized one is not half
	// imported.
	lines, err := inflate(f, limit)
	if err == nil {
		_, _, err = upstream.ReadBundle(lines, func(upstream.BundleEntry) error { return nil })
	}
	switch {
	case errors.Is(err, errEntryTooLarge):
		return res, ErrTooLarge
	case err != nil:
		return res, &ArchiveError{Msg: "not a checksum bundle: " + err.Error()}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return res, err
	}

	pending := map[string][]meta.UpstreamChecksum{}
	formats := map[string]bool{} // those with checksums of the bundle stored
	store := func(format string) error {
		added, same, conflicts, err := s.DB.PutUpstreamChecksums(ctx, pending[format])
		res.Added, res.Same, res.ConflictCount = res.Added+added, res.Same+same, res.ConflictCount+len(conflicts)
		res.Conflicts = append(res.Conflicts, conflicts[:min(len(conflicts), maxConflicts-len(res.Conflicts))]...)
		if added+same > 0 {
			formats[format] = true
		}
		pending[format] = pending[format][:0]
		return err
	}
	lines, err = inflate(f, limit)
	if err != nil {
		return res, err
	}
	_, res.Bad, err = upstream.ReadBundle(lines, func(e upstream.BundleEntry) error {
		pending[e.Format] = append(pending[e.Format], meta.UpstreamChecksum{Format: e.Format, Path: e.Path, SHA1: e.SHA1,
			SHA256: e.SHA256, SHA512: e.SHA512, Coordinate: e.Coordinate, Version: e.Version, Bundle: bundle})
		if len(pending[e.Format]) < importRows {
			return nil
		}
		return store(e.Format)
	})
	for _, format := range slices.Sorted(maps.Keys(pending)) {
		if err == nil {
			err = store(format)
		}
	}
	if err == nil || res.Added > 0 { // as importFile: what was stored is reported
		s.emit("firewall.checksums.import", actor, "", bundle, fmt.Sprintf("%d added, %d same, %d conflicts, %d unusable",
			res.Added, res.Same, res.ConflictCount, res.Bad))
	}
	if err != nil {
		return res, err
	}

	for _, format := range slices.Sorted(maps.Keys(formats)) {
		passed, rejected, err := s.Reverify(ctx, format)
		res.Reverified.Passed += passed
		res.Reverified.Rejected += rejected
		if err != nil {
			return res, fmt.Errorf("the checksums are stored, but judging the pending files again failed: %w", err)
		}
	}
	return res, nil
}

// inflate is what the bundle in r holds, gunzipped if it is gzipped, failing
// with errEntryTooLarge past limit bytes. ReadBundle would gunzip a second
// layer itself, without a bound, so one is refused.
func inflate(r io.Reader, limit int64) (io.Reader, error) {
	br := bufio.NewReader(r)
	if !gzipped(br) {
		return br, nil
	}
	zr, err := gzip.NewReader(br)
	if err != nil {
		return nil, err
	}
	out := bufio.NewReader(&limitReader{r: zr, n: limit})
	if gzipped(out) {
		return nil, errors.New("gzipped more than once")
	}
	return out, nil
}

func gzipped(br *bufio.Reader) bool {
	magic, _ := br.Peek(2)
	return bytes.Equal(magic, []byte{0x1f, 0x8b})
}
