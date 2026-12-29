package vuln

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	Added      int      `json:"added"`
	Same       int      `json:"same"`      // stored before with the same checksums
	Conflicts  []string `json:"conflicts"` // paths stored with other checksums: kept as they were
	Bad        int      `json:"bad"`       // unusable lines
	Reverified struct {
		Passed   int `json:"passed"`
		Rejected int `json:"rejected"`
	} `json:"reverified"`
}

// importRows is the entries of one format held before they are stored.
const importRows = 1000

// ImportChecksums stores the checksum bundle read from r, reports it as an
// activity event of actor, and judges again the pending files of the formats
// it has checksums of. A bundle that cannot be read to its end stores nothing
// (an *ArchiveError). The stored rows name the bundle by the first 12 digits
// of its sha256.
func (s *Service) ImportChecksums(ctx context.Context, r io.Reader, actor string) (ChecksumImport, error) {
	res := ChecksumImport{Conflicts: []string{}}
	sum := sha256.New()
	path, err := s.spool(io.TeeReader(r, sum), "checksum-bundle-*", int64(s.Settings(ctx).MaxImportMiB)<<20)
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
	// The whole file first: a truncated or broken one is not half imported.
	if _, _, err := upstream.ReadBundle(f, func(upstream.BundleEntry) error { return nil }); err != nil {
		return res, &ArchiveError{Msg: "not a checksum bundle: " + err.Error()}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return res, err
	}

	pending := map[string][]meta.UpstreamChecksum{}
	formats := map[string]bool{} // those with checksums of the bundle stored
	store := func(format string) error {
		added, same, conflicts, err := s.DB.PutUpstreamChecksums(ctx, pending[format])
		res.Added, res.Same, res.Conflicts = res.Added+added, res.Same+same, append(res.Conflicts, conflicts...)
		if added+same > 0 {
			formats[format] = true
		}
		pending[format] = pending[format][:0]
		return err
	}
	_, res.Bad, err = upstream.ReadBundle(f, func(e upstream.BundleEntry) error {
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
	if err != nil {
		return res, err
	}
	s.emit("firewall.checksums.import", actor, "", bundle, fmt.Sprintf("%d added, %d same, %d conflicts, %d unusable",
		res.Added, res.Same, len(res.Conflicts), res.Bad))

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
