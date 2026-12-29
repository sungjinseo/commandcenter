package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"commandcenter/internal/config"
)

// The upload firewall of hosted repositories.
//
//   - upload_verdicts: what the firewall decided about each uploaded file,
//     keyed by (repo, path, sha256): each content of a path has its own row,
//     so judging an upload never changes the verdict of the stored file
//     before the upload replaces it. The rows go with their repository.
//   - upstream_checksums: the official checksums of imported bundles, keyed
//     by format and path, so every repository of a format shares them.

// UploadVerdict is the firewall's decision on one file of a hosted repository.
type UploadVerdict struct {
	Repo, Path, SHA256, Coordinate, Version string
	State, Reason, Detail, UploadedBy       string
	Created, Updated                        time.Time
}

const verdictCols = `v.repo, v.path, v.sha256, v.coordinate, v.version, v.state, v.reason, v.detail, v.uploaded_by, v.created_at, v.updated_at`

func scanVerdict(row scanner) (UploadVerdict, error) {
	var v UploadVerdict
	var created, updated int64
	err := row.Scan(&v.Repo, &v.Path, &v.SHA256, &v.Coordinate, &v.Version, &v.State, &v.Reason, &v.Detail, &v.UploadedBy, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return UploadVerdict{}, ErrNotFound
	}
	if err != nil {
		return UploadVerdict{}, err
	}
	v.Created, v.Updated = fromMs(created), fromMs(updated)
	return v, nil
}

// PutVerdict stores v, replacing the verdict of its (repo, path, sha256).
// It is an upload's judgement, so Created becomes when that upload judged
// the content (Reverify's orphan clock); a zero Created or Updated means now.
func (d *DB) PutVerdict(ctx context.Context, v UploadVerdict) error {
	now := time.Now()
	if v.Created.IsZero() {
		v.Created = now
	}
	if v.Updated.IsZero() {
		v.Updated = now
	}
	_, err := d.sql.ExecContext(ctx, `INSERT INTO upload_verdicts(repo, path, sha256, coordinate, version, state, reason, detail, uploaded_by, created_at, updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(repo, path, sha256) DO UPDATE SET coordinate = excluded.coordinate, version = excluded.version,
  state = excluded.state, reason = excluded.reason, detail = excluded.detail, uploaded_by = excluded.uploaded_by,
  created_at = excluded.created_at, updated_at = excluded.updated_at`,
		v.Repo, v.Path, v.SHA256, v.Coordinate, v.Version, v.State, v.Reason, v.Detail, v.UploadedBy, toMs(v.Created), toMs(v.Updated))
	return err
}

// Verdict returns the verdict of the content sha256 at path, or ErrNotFound
// when it has none.
func (d *DB) Verdict(ctx context.Context, repo, path, sha256 string) (UploadVerdict, error) {
	return scanVerdict(d.sql.QueryRowContext(ctx, `SELECT `+verdictCols+` FROM upload_verdicts v WHERE v.repo = ? AND v.path = ? AND v.sha256 = ?`,
		repo, path, sha256))
}

// UpdatePendingVerdict sets the state, reason, detail and Updated of v's
// (repo, path, sha256) row while that row is pending, and reports whether
// it did (a compare and swap: an upload that judged the content meanwhile
// wins). The other columns are the upload's and stay; a zero Updated means
// now.
func (d *DB) UpdatePendingVerdict(ctx context.Context, v UploadVerdict) (bool, error) {
	if v.Updated.IsZero() {
		v.Updated = time.Now()
	}
	res, err := d.sql.ExecContext(ctx, `UPDATE upload_verdicts SET state = ?, reason = ?, detail = ?, updated_at = ?
WHERE repo = ? AND path = ? AND sha256 = ? AND state = 'pending'`,
		v.State, v.Reason, v.Detail, toMs(v.Updated), v.Repo, v.Path, v.SHA256)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// TouchPendingVerdict sets updated_at of the row of (repo, path, sha256) to
// now while it is pending, so PendingVerdicts returns it after the others.
func (d *DB) TouchPendingVerdict(ctx context.Context, repo, path, sha256 string) error {
	_, err := d.sql.ExecContext(ctx, `UPDATE upload_verdicts SET updated_at = ? WHERE repo = ? AND path = ? AND sha256 = ? AND state = 'pending'`,
		toMs(time.Now()), repo, path, sha256)
	return err
}

// DeletePendingVerdict removes the row of v's (repo, path, sha256) while it
// is pending and was last written at v.Updated (as read), and reports
// whether it did: an upload that judged the content again keeps its row.
func (d *DB) DeletePendingVerdict(ctx context.Context, v UploadVerdict) (bool, error) {
	res, err := d.sql.ExecContext(ctx, `DELETE FROM upload_verdicts WHERE repo = ? AND path = ? AND sha256 = ? AND state = 'pending' AND updated_at = ?`,
		v.Repo, v.Path, v.SHA256, toMs(v.Updated))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// deleteFileVerdicts removes, as t commits, the verdicts of the files t
// deleted: a deleted file's verdict goes with it. A verdict stays when t
// stored the same content at the path again (an upload that replaces a
// file deletes it first), and so do the verdicts of other content at the
// path: one may be an upload's being stored now, and a refused one ages out
// (DeleteRejectedVerdicts).
func (t *Tx) deleteFileVerdicts(ctx context.Context) error {
	for _, d := range t.deleted {
		if _, err := t.q.ExecContext(ctx, `DELETE FROM upload_verdicts v WHERE v.repo = ? AND v.path = ? AND v.sha256 = ?
  AND NOT EXISTS (SELECT 1 FROM assets a WHERE a.repo = v.repo AND a.path = v.path AND a.blob_sha256 = v.sha256)`, d[0], d[1], d[2]); err != nil {
			return err
		}
	}
	return nil
}

// DeleteRejectedVerdicts removes the rejected verdicts last written before
// before whose content is not stored at their path (refused uploads, which
// store nothing), and returns how many went.
func (d *DB) DeleteRejectedVerdicts(ctx context.Context, before time.Time) (int64, error) {
	res, err := d.sql.ExecContext(ctx, `DELETE FROM upload_verdicts v WHERE v.state = 'rejected' AND v.updated_at < ?
  AND NOT EXISTS (SELECT 1 FROM assets a WHERE a.repo = v.repo AND a.path = v.path AND a.blob_sha256 = v.sha256)`, toMs(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteVerdict removes every verdict of a path, if it has any.
func (d *DB) DeleteVerdict(ctx context.Context, repo, path string) error {
	_, err := d.sql.ExecContext(ctx, `DELETE FROM upload_verdicts WHERE repo = ? AND path = ?`, repo, path)
	return err
}

// ListVerdicts returns the verdicts of repo in state ("" means any, for
// both), the most recently created first, at most limit.
func (d *DB) ListVerdicts(ctx context.Context, repo, state string, limit int) ([]UploadVerdict, error) {
	q := `SELECT ` + verdictCols + ` FROM upload_verdicts v WHERE TRUE`
	args := []any{}
	if repo != "" {
		q += ` AND v.repo = ?`
		args = append(args, repo)
	}
	if state != "" {
		q += ` AND v.state = ?`
		args = append(args, state)
	}
	return d.queryVerdicts(ctx, q+` ORDER BY v.created_at DESC, v.repo, v.path, v.sha256 LIMIT ?`, append(args, limit)...)
}

// PendingVerdicts returns the pending verdicts of the repositories of format
// ("" means any), at most limit. The least recently judged come first, so
// files that stay pending do not keep the others past the limit.
func (d *DB) PendingVerdicts(ctx context.Context, format string, limit int) ([]UploadVerdict, error) {
	q := `SELECT ` + verdictCols + ` FROM upload_verdicts v JOIN repositories r ON r.name = v.repo WHERE v.state = 'pending'`
	args := []any{}
	if format != "" {
		q += ` AND r.format = ?`
		args = append(args, format)
	}
	return d.queryVerdicts(ctx, q+` ORDER BY v.updated_at, v.repo, v.path, v.sha256 LIMIT ?`, append(args, limit)...)
}

func (d *DB) queryVerdicts(ctx context.Context, q string, args ...any) ([]UploadVerdict, error) {
	rows, err := d.sql.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UploadVerdict
	for rows.Next() {
		v, err := scanVerdict(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// UpstreamChecksum is the official checksums of one file, from an imported
// bundle. Path is the file's path in a repository of Format; a checksum the
// bundle did not have is "".
type UpstreamChecksum struct {
	Format, Path, SHA1, SHA256, SHA512, Coordinate, Version, Bundle string
	Imported                                                        time.Time
}

// sameFile reports whether c and o have at least one checksum in common and
// none that differs.
func (c UpstreamChecksum) sameFile(o UpstreamChecksum) bool {
	common := false
	for _, p := range [][2]string{{c.SHA1, o.SHA1}, {c.SHA256, o.SHA256}, {c.SHA512, o.SHA512}} {
		if p[0] == "" || p[1] == "" {
			continue
		}
		if p[0] != p[1] {
			return false
		}
		common = true
	}
	return common
}

// checksumBatch is the rows PutUpstreamChecksums writes per transaction, so
// that a large bundle does not hold the write lock past other writers'
// lock_timeout.
const checksumBatch = 500

// PutUpstreamChecksums inserts rows. A row whose (format, path) is stored is
// never written over: it counts in same when its checksums agree with the
// stored ones, and its path is returned in conflicts when they do not (or
// none can be compared). A zero Imported means now.
//
// The rows are committed in batches: after an error the counts cover the
// committed ones, and putting the same rows again finishes the rest.
func (d *DB) PutUpstreamChecksums(ctx context.Context, rows []UpstreamChecksum) (added, same int, conflicts []string, err error) {
	now := time.Now()
	for batch := range slices.Chunk(rows, checksumBatch) {
		var a, s int
		var c []string
		err := d.Tx(ctx, func(tx *Tx) error {
			for _, row := range batch {
				if row.Imported.IsZero() {
					row.Imported = now
				}
				old, err := upstreamChecksum(ctx, tx.q, row.Format, row.Path)
				switch {
				case errors.Is(err, ErrNotFound):
					if _, err := tx.q.ExecContext(ctx, `INSERT INTO upstream_checksums(format, path, sha1, sha256, sha512, coordinate, version, bundle, imported_at)
VALUES(?,?,?,?,?,?,?,?,?)`, row.Format, row.Path, row.SHA1, row.SHA256, row.SHA512, row.Coordinate, row.Version, row.Bundle, toMs(row.Imported)); err != nil {
						return err
					}
					a++
				case err != nil:
					return err
				case old.sameFile(row):
					s++
				default:
					c = append(c, row.Path)
				}
			}
			return nil
		})
		if err != nil {
			return added, same, conflicts, err
		}
		added, same, conflicts = added+a, same+s, append(conflicts, c...)
	}
	return added, same, conflicts, nil
}

// UpstreamChecksum returns the imported checksums of a file, or ErrNotFound.
func (d *DB) UpstreamChecksum(ctx context.Context, format, path string) (UpstreamChecksum, error) {
	return upstreamChecksum(ctx, d.sql, format, path)
}

func upstreamChecksum(ctx context.Context, q querier, format, path string) (UpstreamChecksum, error) {
	c := UpstreamChecksum{Format: format, Path: path}
	var imported int64
	err := q.QueryRowContext(ctx, `SELECT sha1, sha256, sha512, coordinate, version, bundle, imported_at
FROM upstream_checksums WHERE format = ? AND path = ?`, format, path).Scan(&c.SHA1, &c.SHA256, &c.SHA512, &c.Coordinate, &c.Version, &c.Bundle, &imported)
	if errors.Is(err, sql.ErrNoRows) {
		return UpstreamChecksum{}, ErrNotFound
	}
	if err != nil {
		return UpstreamChecksum{}, err
	}
	c.Imported = fromMs(imported)
	return c, nil
}

// schemaUploadGate is the first schema that holds back the files a hosted
// repository's firewall has pending or rejected. An older build would serve
// them.
const schemaUploadGate = 11

// raiseCompatFor raises compat to schemaUploadGate when def is a hosted
// repository with its firewall enabled: every write of a definition
// (ImportRepositories, CreateRepositoryGen, UpdateRepositoryGen) calls it
// in its transaction, so no such repository is stored while a build that
// would serve its pending files can run.
func raiseCompatFor(ctx context.Context, q querier, def config.Repository) error {
	if def.Type != "hosted" || def.Firewall == nil || !def.Firewall.Enabled {
		return nil
	}
	if err := raiseCompat(ctx, q, schemaUploadGate); err != nil {
		return fmt.Errorf("repository %q: the upload firewall: %w", def.Name, err)
	}
	return nil
}

// Compat returns the oldest schema version a build must have to run on the
// database.
func (d *DB) Compat(ctx context.Context) (int, error) {
	_, c, err := readSchema(ctx, d.sql)
	return c, err
}
