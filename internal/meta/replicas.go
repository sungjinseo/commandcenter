package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Blob replication between nodes: the replicas (one per data directory), the
// copies still owed to them and the replica holding each upload session.

// schemaReplicas is the first schema that replicates blobs. An older build
// would write them to its own disk alone.
const schemaReplicas = 10

// ReplicaState is a replica's place in the write quorum.
type ReplicaState string

const (
	ReplicaJoining        ReplicaState = "joining" // receives writes, not counted yet
	ReplicaActive         ReplicaState = "active"
	ReplicaDecommissioned ReplicaState = "decommissioned" // removed for good
)

// Replica is one copy of the blob stores: a data directory, known by the id
// kept in it.
type Replica struct {
	ID, AdvertiseURL, NodeID string // NodeID: the process using it
	State                    ReplicaState
	LastSeen, CreatedAt      time.Time
	Alive                    bool  // NodeID has a live row in nodes
	DiskFree                 int64 // free bytes of its data directory at its last heartbeat; -1 unknown
}

// ErrReplicaInUse refuses a replica id another live node holds: two nodes
// share one data directory.
var ErrReplicaInUse = errors.New("replica is in use by another live node")

// RegisterReplica records that node nodeID serves replica id at
// advertiseURL: a new replica starts joining, a known one keeps its state.
// The first registration of an id raises compat to schemaReplicas. It
// returns ErrReplicaInUse while the row's node is another one that is live
// (its row in nodes has a heartbeat newer than NodeTTL: Join first), and an
// error for a decommissioned replica.
func (d *DB) RegisterReplica(ctx context.Context, id, advertiseURL, nodeID string) (Replica, error) {
	var out Replica
	err := d.Tx(ctx, func(tx *Tx) error {
		// FOR UPDATE: a heartbeat of the current owner waits, then finds
		// the row taken over.
		r, err := scanReplica(tx.q.QueryRowContext(ctx, replicaSelect+` WHERE id = ? FOR UPDATE`, NodeTTL.Milliseconds(), id))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if err := raiseCompat(ctx, tx.q, schemaReplicas); err != nil {
				return fmt.Errorf("register replica %s: %w", id, err)
			}
			_, err = tx.q.ExecContext(ctx, `INSERT INTO replicas(id, advertise_url, node_id, state, last_seen, created_at)
VALUES(?, ?, ?, ?, `+dbNow+`, `+dbNow+`)`, id, advertiseURL, nodeID, string(ReplicaJoining))
		case err != nil:
			return err
		case r.State == ReplicaDecommissioned:
			return fmt.Errorf("replica %s was removed: start it with an empty data directory", id)
		case r.NodeID != nodeID && r.Alive:
			return ErrReplicaInUse
		default:
			_, err = tx.q.ExecContext(ctx, `UPDATE replicas SET advertise_url = ?, node_id = ?, last_seen = `+dbNow+` WHERE id = ?`,
				advertiseURL, nodeID, id)
		}
		if err != nil {
			return err
		}
		out, err = scanReplica(tx.q.QueryRowContext(ctx, replicaSelect+` WHERE id = ?`, NodeTTL.Milliseconds(), id))
		return err
	})
	if err != nil {
		return Replica{}, err
	}
	return out, nil
}

// replicaSelect takes NodeTTL in ms as its first argument. A replica is held
// only while its node is live, so one whose node shut down cleanly (its row
// is gone) is free at once.
const replicaSelect = `SELECT id, advertise_url, node_id, state, last_seen, created_at, disk_free,
  EXISTS(SELECT 1 FROM nodes n WHERE n.id = replicas.node_id AND n.heartbeat_at > ` + dbNow + ` - ?) FROM replicas`

func scanReplica(s interface{ Scan(...any) error }) (Replica, error) {
	var r Replica
	var state string
	var seen, created int64
	if err := s.Scan(&r.ID, &r.AdvertiseURL, &r.NodeID, &state, &seen, &created, &r.DiskFree, &r.Alive); err != nil {
		return Replica{}, err
	}
	r.State, r.LastSeen, r.CreatedAt = ReplicaState(state), fromMs(seen), fromMs(created)
	return r, nil
}

// TouchReplica renews the replica's row for its owner, on every heartbeat,
// with the free bytes of its data directory (-1 unknown). It returns ErrReplicaInUse once another node took the replica over, and
// ErrNotFound if there is no such row (a restored database): register again.
func (d *DB) TouchReplica(ctx context.Context, id, nodeID string, diskFree int64) error {
	res, err := d.sql.execFree(ctx, `UPDATE replicas SET last_seen = `+dbNow+`, disk_free = ? WHERE id = ? AND node_id = ?`, diskFree, id, nodeID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	var one int
	err = d.sql.QueryRowContext(ctx, `SELECT 1 FROM replicas WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return ErrReplicaInUse
}

// ReleaseReplica gives up node nodeID's hold on the replica, on shutdown. It
// does nothing if another node holds it by now.
func (d *DB) ReleaseReplica(ctx context.Context, id, nodeID string) error {
	_, err := d.sql.execFree(ctx, `UPDATE replicas SET node_id = '' WHERE id = ? AND node_id = ?`, id, nodeID)
	return err
}

// ListReplicas returns every replica, decommissioned ones too, oldest first.
func (d *DB) ListReplicas(ctx context.Context) ([]Replica, error) {
	rows, err := d.sql.QueryContext(ctx, replicaSelect+` ORDER BY created_at, id`, NodeTTL.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Replica
	for rows.Next() {
		r, err := scanReplica(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ActivateReplica makes the replica active if it is still joining and held
// by node nodeID; false when it is not (decommissioned or taken over since).
func (d *DB) ActivateReplica(ctx context.Context, id, nodeID string) (bool, error) {
	res, err := d.sql.ExecContext(ctx, `UPDATE replicas SET state = ? WHERE id = ? AND state = ? AND node_id = ?`,
		string(ReplicaActive), id, string(ReplicaJoining), nodeID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetReplicaState sets a replica's state, or returns ErrNotFound.
func (d *DB) SetReplicaState(ctx context.Context, id string, s ReplicaState) error {
	res, err := d.sql.ExecContext(ctx, `UPDATE replicas SET state = ? WHERE id = ?`, string(s), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// MinActiveReplicas is the fewest active replicas DecommissionReplica
// leaves: a write needs two copies (blob.Quorum).
const MinActiveReplicas = 2

// ErrTooFewReplicas refuses a decommission that would leave fewer than
// MinActiveReplicas active replicas.
var ErrTooFewReplicas = fmt.Errorf("at least %d active replicas must remain", MinActiveReplicas)

// DecommissionReplica removes the replica for good: it leaves the write
// quorum and the write targets, and the backlog queued for it goes with it.
// active is the number of active replicas after; changed is false when it
// was decommissioned already. It returns ErrNotFound for an unknown id and
// ErrTooFewReplicas, changing nothing, when an active replica would leave
// fewer than MinActiveReplicas active ones.
func (d *DB) DecommissionReplica(ctx context.Context, id string) (active int, changed bool, err error) {
	err = d.Tx(ctx, func(tx *Tx) error {
		// Every row locked: two decommissions at once count one after the other.
		rows, err := tx.q.QueryContext(ctx, `SELECT id, state FROM replicas ORDER BY id FOR UPDATE`)
		if err != nil {
			return err
		}
		var state ReplicaState
		found := false
		active = 0
		for rows.Next() {
			var rid, st string
			if err := rows.Scan(&rid, &st); err != nil {
				rows.Close()
				return err
			}
			if ReplicaState(st) == ReplicaActive {
				active++
			}
			if rid == id {
				found, state = true, ReplicaState(st)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		switch {
		case !found:
			return ErrNotFound
		case state == ReplicaDecommissioned:
			return nil
		case state == ReplicaActive && active-1 < MinActiveReplicas:
			return ErrTooFewReplicas
		}
		if state == ReplicaActive {
			active--
		}
		if _, err := tx.q.ExecContext(ctx, `UPDATE replicas SET state = ? WHERE id = ?`, string(ReplicaDecommissioned), id); err != nil {
			return err
		}
		_, err = tx.q.ExecContext(ctx, `DELETE FROM replication_backlog WHERE replica = ?`, id)
		changed = err == nil
		return err
	})
	if err != nil {
		return 0, false, err
	}
	return active, changed, nil
}

// BacklogItem is one blob a replica is still owed.
type BacklogItem struct {
	Store, SHA256, Replica string
	Queued                 time.Time // set by the database
}

// QueueReplication adds items to the backlog; one already there keeps its
// place. An item for a decommissioned replica is dropped: a node whose
// cached list still names it as a write target owes it nothing.
func (d *DB) QueueReplication(ctx context.Context, items []BacklogItem) error {
	if len(items) == 0 {
		return nil
	}
	return d.Tx(ctx, func(tx *Tx) error {
		for _, it := range items {
			if _, err := tx.q.ExecContext(ctx, `INSERT INTO replication_backlog(store, sha256, replica, queued_at)
SELECT ?, ?, ?, `+dbNow+` WHERE NOT EXISTS(SELECT 1 FROM replicas WHERE id = ? AND state = ?)
ON CONFLICT DO NOTHING`, it.Store, it.SHA256, it.Replica, it.Replica, string(ReplicaDecommissioned)); err != nil {
				return err
			}
		}
		return nil
	})
}

// TakeBacklog returns up to limit of the replica's items, oldest first. They
// stay queued until DoneBacklog.
func (d *DB) TakeBacklog(ctx context.Context, replica string, limit int) ([]BacklogItem, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT store, sha256, replica, queued_at FROM replication_backlog
WHERE replica = ? ORDER BY queued_at, store, sha256 LIMIT ?`, replica, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BacklogItem
	for rows.Next() {
		var it BacklogItem
		var queued int64
		if err := rows.Scan(&it.Store, &it.SHA256, &it.Replica, &queued); err != nil {
			return nil, err
		}
		it.Queued = fromMs(queued)
		out = append(out, it)
	}
	return out, rows.Err()
}

// DoneBacklog removes items from the backlog.
func (d *DB) DoneBacklog(ctx context.Context, items []BacklogItem) error {
	if len(items) == 0 {
		return nil
	}
	return d.Tx(ctx, func(tx *Tx) error {
		for _, it := range items {
			if _, err := tx.q.ExecContext(ctx, `DELETE FROM replication_backlog WHERE replica = ? AND store = ? AND sha256 = ?`,
				it.Replica, it.Store, it.SHA256); err != nil {
				return err
			}
		}
		return nil
	})
}

// PruneDecommissionedBacklog removes the backlog of the decommissioned
// replicas, which no node drains, and returns how many rows. It is a
// backstop: DecommissionReplica deletes the replica's backlog and
// QueueReplication adds none for a decommissioned replica, and both run
// under the database's write lock (Tx), so no write's row slips in
// between. Rows get there only another way, such as a state set directly
// (SetReplicaState) or a database restored with them.
func (d *DB) PruneDecommissionedBacklog(ctx context.Context) (int, error) {
	res, err := d.sql.ExecContext(ctx, `DELETE FROM replication_backlog WHERE replica IN (SELECT id FROM replicas WHERE state = ?)`,
		string(ReplicaDecommissioned))
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// BacklogLen returns the number of queued items of each replica that has any.
func (d *DB) BacklogLen(ctx context.Context) (map[string]int64, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT replica, COUNT(*) FROM replication_backlog GROUP BY replica`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var replica string
		var n int64
		if err := rows.Scan(&replica, &n); err != nil {
			return nil, err
		}
		out[replica] = n
	}
	return out, rows.Err()
}

// UploadSession is a chunked upload whose files are on one replica's disk.
type UploadSession struct {
	ID, Kind, Repo, Replica string    // Kind: "docker", "s3"
	Started                 time.Time // zero on start: the database's now
	// Info is what the format lists the session with (S3: the upload's
	// sidecar, for ListMultipartUploads); "" for none.
	Info string
}

// StartUploadSession records which replica holds a new session.
func (d *DB) StartUploadSession(ctx context.Context, s UploadSession) error {
	_, err := d.sql.ExecContext(ctx, `INSERT INTO upload_sessions(kind, id, repo, replica, started_at, info)
VALUES(?, ?, ?, ?, COALESCE(NULLIF(?::bigint, 0), `+dbNow+`), ?)`, s.Kind, s.ID, s.Repo, s.Replica, toMs(s.Started), s.Info)
	return err
}

// UploadSessionOwner returns the replica holding the session, or ErrNotFound.
func (d *DB) UploadSessionOwner(ctx context.Context, kind, id string) (replica string, err error) {
	err = d.sql.QueryRowContext(ctx, `SELECT replica FROM upload_sessions WHERE kind = ? AND id = ?`, kind, id).Scan(&replica)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return replica, err
}

// UploadSessionReplica returns the replica holding the session as the
// database has it now: its state, and Alive by its node's heartbeat. It
// returns ErrNotFound when there is no such session, and when its replica
// is no longer listed.
func (d *DB) UploadSessionReplica(ctx context.Context, kind, id string) (Replica, error) {
	r, err := scanReplica(d.sql.QueryRowContext(ctx, replicaSelect+`
WHERE id = (SELECT s.replica FROM upload_sessions s WHERE s.kind = ? AND s.id = ?)`, NodeTTL.Milliseconds(), kind, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Replica{}, ErrNotFound
	}
	return r, err
}

// EndUploadSession forgets a session; one that is gone already is no error.
func (d *DB) EndUploadSession(ctx context.Context, kind, id string) error {
	_, err := d.sql.ExecContext(ctx, `DELETE FROM upload_sessions WHERE kind = ? AND id = ?`, kind, id)
	return err
}

// ListUploadSessions returns repo's sessions of kind, oldest first.
func (d *DB) ListUploadSessions(ctx context.Context, kind, repo string) ([]UploadSession, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT id, kind, repo, replica, started_at, info FROM upload_sessions
WHERE kind = ? AND repo = ? ORDER BY started_at, id`, kind, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UploadSession
	for rows.Next() {
		var s UploadSession
		var started int64
		if err := rows.Scan(&s.ID, &s.Kind, &s.Repo, &s.Replica, &started, &s.Info); err != nil {
			return nil, err
		}
		s.Started = fromMs(started)
		out = append(out, s)
	}
	return out, rows.Err()
}

// ExpireUploadSessions forgets the sessions started before olderThan and
// returns how many.
func (d *DB) ExpireUploadSessions(ctx context.Context, olderThan time.Time) (int, error) {
	res, err := d.sql.ExecContext(ctx, `DELETE FROM upload_sessions WHERE started_at < ?`, toMs(olderThan))
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// blobPage is how many blobs StreamBlobsInRepos reads at a time. A var for
// tests.
var blobPage = 1000

// StreamBlobsInRepos calls fn for each distinct blob the assets of repos
// reference, in sha order, and stops at fn's first error. It reads in pages
// and holds no connection or snapshot while fn runs, however long it takes.
func (d *DB) StreamBlobsInRepos(ctx context.Context, repos []string, fn func(sha string, size int64) error) error {
	if len(repos) == 0 {
		return nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(repos)), ",")
	q := `SELECT blob_sha256, MAX(size) FROM assets WHERE blob_sha256 > ? AND repo IN (` + marks + `)
GROUP BY blob_sha256 ORDER BY blob_sha256 LIMIT ?`
	args := make([]any, 0, len(repos)+2)
	args = append(args, "")
	for _, r := range repos {
		args = append(args, r)
	}
	args = append(args, blobPage)
	type ref struct {
		sha  string
		size int64
	}
	for {
		rows, err := d.sql.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		var page []ref
		for rows.Next() {
			var b ref
			if err := rows.Scan(&b.sha, &b.size); err != nil {
				rows.Close()
				return err
			}
			page = append(page, b)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, b := range page {
			if err := fn(b.sha, b.size); err != nil {
				return err
			}
		}
		if len(page) < blobPage {
			return nil
		}
		args[0] = page[len(page)-1].sha
	}
}
