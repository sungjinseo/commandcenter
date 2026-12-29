package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"commandcenter/internal/blob"
	"commandcenter/internal/component"
	"commandcenter/internal/meta"
)

// Move is a repository's change of blob store in progress (the
// repository.change-blobstore task): its blobs are read from Target, else
// from Source, and written to Target until the task switches the
// repository to Target. State is the task's: copying, switching, failed,
// or interrupted for a move a restart found unfinished. Copied and Total
// count the blobs of the copy pass.
type Move struct {
	Source, Target, State string
	Copied, Total         int64
}

// BeginMove routes repo's blob I/O for a move from source to target (or
// replaces the state of the move under way).
func (s *Store) BeginMove(repo, source, target, state string) {
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	if s.moves == nil {
		s.moves = map[string]*Move{}
	}
	s.moves[repo] = &Move{Source: source, Target: target, State: state}
}

// MoveOf returns repo's move in progress, if any.
func (s *Store) MoveOf(repo string) (Move, bool) {
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	if m := s.moves[repo]; m != nil {
		return *m, true
	}
	return Move{}, false
}

// SetMoveState updates the state and counts of repo's move, if it has one.
func (s *Store) SetMoveState(repo, state string, copied, total int64) {
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	if m := s.moves[repo]; m != nil {
		m.State, m.Copied, m.Total = state, copied, total
	}
}

// EndMove drops repo's move: its blobs go by its blobStore again.
func (s *Store) EndMove(repo string) {
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	delete(s.moves, repo)
}

// Moving returns, sorted, the repositories whose move comes from or goes to
// the named store: garbage collection keeps their blobs in both, and the
// store cannot be deleted meanwhile.
func (s *Store) Moving(store string) []string {
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	var out []string
	for repo, m := range s.moves {
		if m.Source == store || m.Target == store {
			out = append(out, repo)
		}
	}
	sort.Strings(out)
	return out
}

// writing counts a blob write to repo while no move routes it to the
// target: WaitWrites waits for the writes that may have gone to the old
// store. It returns the function that ends the count.
func (s *Store) writing(repo string) func() {
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	if s.moves[repo] != nil {
		return func() {}
	}
	if s.writes == nil {
		s.writes = map[string]int{}
	}
	s.writes[repo]++
	return func() {
		s.moveMu.Lock()
		defer s.moveMu.Unlock()
		if s.writes[repo]--; s.writes[repo] <= 0 {
			delete(s.writes, repo)
		}
	}
}

// WaitWrites returns once the blob writes this node began to a moving
// repository before it learned of the move (BeginMove) have finished.
func (s *Store) WaitWrites(ctx context.Context) error {
	for {
		s.moveMu.Lock()
		n := 0
		for repo := range s.moves {
			n += s.writes[repo]
		}
		s.moveMu.Unlock()
		if n == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// SyncMoves brings the moves in line with the stored ones
// (blob_store_moves), which another node may have begun or ended: a move
// this node did not know routes the repository's blobs at once, as
// "interrupted" (ui shows "copying" while its task runs on a node), and one
// whose row went ends. Callers hold the registry lock, under which every
// move row changes, after the registry re-read the repositories: a move
// that ended has its target as the repository's store by then.
func (s *Store) SyncMoves(ctx context.Context) error {
	rows, err := s.DB.ListBlobStoreMoves(ctx)
	if err != nil {
		return err
	}
	stored := map[string]bool{}
	for _, m := range rows {
		stored[m.Repo] = true
		if cur, ok := s.MoveOf(m.Repo); !ok || cur.Source != m.Source || cur.Target != m.Target {
			s.BeginMove(m.Repo, m.Source, m.Target, "interrupted")
		}
	}
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	for repo := range s.moves {
		if !stored[repo] {
			delete(s.moves, repo)
		}
	}
	return nil
}

// Sync returns once every node applied the blob stores, groups and moves
// stored now and finished the blob writes it began before (WaitWrites; a
// group's SetGroup waits for its own): SyncNodes on PostgreSQL, else this
// node's WaitWrites. A move task syncs before it copies, and a group
// member's removal before it copies the member's blobs. Never call it with
// the registry lock held: the other nodes take it to apply the change.
func (s *Store) Sync(ctx context.Context) error {
	if s.SyncNodes != nil {
		return s.SyncNodes(ctx)
	}
	return s.WaitWrites(ctx)
}

// SetBlobStore ends a blob store move of the named repository: in one
// transaction check runs (an error from it changes nothing), the stored
// blobStore becomes store and the move row goes (meta.DB.SwitchBlobStore),
// then the published definition follows. The repository keeps its
// incarnation (Gen), so requests in flight carry on.
func (r *Registry) SetBlobStore(ctx context.Context, name, store string, check func(*meta.Tx) error) error {
	unlock, err := r.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	cur := r.Get(name)
	if cur == nil {
		return Errorf(http.StatusNotFound, "repository %q not found", name)
	}
	def := cloneDef(cur.Repository)
	def.BlobStore = store
	if err := r.checkStore(def); err != nil {
		return err
	}
	if err := r.db.SwitchBlobStore(ctx, name, store, check); err != nil {
		if errors.Is(err, meta.ErrNotFound) {
			return Errorf(http.StatusNotFound, "repository %q not found", name)
		}
		return err
	}
	list := r.definitions()
	for i := range list {
		if list[i].Name == name {
			list[i] = def
		}
	}
	r.snap.Store(newSnapshot(list, r.gens()))
	r.written(ctx)
	return nil
}

// ComponentImporter is implemented by the format handlers that can take a
// component from another hosted repository of their format (a staging
// move). ImportComponent copies c, a component of src, into dst: its rows
// and asset rows, its blobs into dst's store when the stores differ, under
// the format's locks, and updates dst's derived metadata. A file or version
// that exists in dst is a 409 *Error unless overwrite (writePolicy allow and
// the caller may edit), when it is replaced. The copy is published at the
// move: its rows, files and the times its format's documents give (npm's
// time, Helm's created, PyPI's upload_time, NuGet's published, yum's <time
// file>) carry the time of the move, not src's, as a client's age gate reads
// them. Before anything is written (ImportBlobs), a file src's upload
// firewall holds (pending, rejected) fails the whole component, and dst's
// upload firewall judges every file: a refusal fails the whole component, a
// file held pending is copied and not served. It returns the asset rows of src it copied;
// nothing is changed in src.
type ComponentImporter interface {
	ImportComponent(ctx context.Context, src, dst *Repository, c component.Component, overwrite bool) ([]meta.Asset, error)
}

// CheckImport is the importers' guard: src and dst are distinct hosted
// repositories of format, and c belongs to src.
func CheckImport(src, dst *Repository, c component.Component, format string) error {
	if src.Type != "hosted" || dst.Type != "hosted" || src.Format != format || dst.Format != format || src.Name == dst.Name {
		return fmt.Errorf("%s import from %s %s repository %q into %s %s repository %q: %w",
			format, src.Format, src.Type, src.Name, dst.Format, dst.Type, dst.Name, component.ErrNotSupported)
	}
	return c.CheckTarget(src.Name, format)
}

// Exists is the importers' conflict error.
func Exists(what, repoName string) error {
	return Errorf(http.StatusConflict, "%s already exists in repository %q", what, repoName)
}

// ImportBlobs prepares the import of assets, rows of src, into dst before
// an importer writes them. A file the upload firewall of src holds is not
// taken (Held), and the upload firewall of dst judges each file as an
// upload (AdmitImported): a refusal is returned and nothing is copied, so
// the importer writes none of the component. Then dst's blob store gets
// the blobs: nothing is copied when both use the same store (blobs are
// content addressed); otherwise each blob is streamed over and its sha256
// checked.
func (s *Store) ImportBlobs(ctx context.Context, src, dst *Repository, assets []meta.Asset) error {
	for _, a := range assets {
		if err := s.Held(ctx, src, a); err != nil {
			return err
		}
	}
	if err := s.AdmitImported(ctx, dst, assets); err != nil {
		return err
	}
	from, err := s.BlobStore(src.Name)
	if err != nil {
		return err
	}
	to, err := s.BlobStore(dst.Name)
	if err != nil {
		return err
	}
	if from == to {
		return nil
	}
	for _, a := range assets {
		if err := s.copyBlob(a, dst.Name); err != nil {
			return err
		}
	}
	return nil
}

// Held refuses to take a, a file of hosted repository src, elsewhere while
// the upload firewall of src holds its content: a verdict pending or
// rejected (vuln.VerdictPending, vuln.VerdictRejected) is a 403, whatever
// the firewall's current setting, so that a move into a repository without
// a firewall cannot make it downloadable; a verdict that cannot be read is
// a 503 (fail closed). Content with no verdict, passed, released or audit
// is taken.
func (s *Store) Held(ctx context.Context, src *Repository, a meta.Asset) error {
	v, err := s.DB.Verdict(ctx, src.Name, a.Path, a.BlobSHA256)
	switch {
	case errors.Is(err, meta.ErrNotFound):
		return nil
	case err != nil:
		return Errorf(http.StatusServiceUnavailable, "the upload verdict of %s in repository %q could not be read: %v", a.Path, src.Name, err)
	case v.State == "pending" || v.State == "rejected":
		return Errorf(http.StatusForbidden, "%s is held by the upload firewall of repository %q (%s, %s): release it before moving it",
			a.Path, src.Name, v.State, v.Reason)
	}
	return nil
}

// AdmitImported asks the upload firewall (AdmitUpload) about each of
// assets, rows of another repository, as uploads to dst: the write paths
// that take stored files from elsewhere (a staging move, a repository
// import) judge them as a client's upload is judged. The first error, the
// firewall's 403 included, is returned. A file the firewall holds pending
// may be written: its verdict keeps it from being served.
func (s *Store) AdmitImported(ctx context.Context, dst *Repository, assets []meta.Asset) error {
	for _, a := range assets {
		if _, err := s.AdmitUpload(ctx, dst, a.Path, AssetSums(a)); err != nil {
			return err
		}
	}
	return nil
}

// AssetSums are the digests of a's blob.
func AssetSums(a meta.Asset) blob.Sums {
	return blob.Sums{SHA256: a.BlobSHA256, SHA1: a.SHA1, MD5: a.MD5, SHA512: a.SHA512, Size: a.Size}
}

func (s *Store) copyBlob(a meta.Asset, dst string) error {
	f, err := s.Open(a)
	if err != nil {
		return fmt.Errorf("%s: %w", a.Path, err)
	}
	defer f.Close()
	_, err = s.WriteBlob(dst, f, func(sums blob.Sums) error {
		if sums.SHA256 != a.BlobSHA256 {
			return fmt.Errorf("%s: the copy has sha256 %s, not %s", a.Path, sums.SHA256, a.BlobSHA256)
		}
		return nil
	})
	return err
}

// PutImported writes assets, rows of another repository, into dst in tx,
// with their digests and now as their times. An asset dst has already is a
// conflict (Exists) unless overwrite.
func PutImported(ctx context.Context, tx *meta.Tx, dst string, assets []meta.Asset, overwrite bool, now time.Time) error {
	now = now.UTC().Truncate(time.Millisecond)
	for _, a := range assets {
		a.CreatedAt, a.LastModified, a.CheckedAt = now, now, now
		switch _, err := tx.GetAsset(ctx, dst, a.Path); {
		case err == nil && !overwrite:
			return Exists(a.Path, dst)
		case err != nil && !errors.Is(err, meta.ErrNotFound):
			return err
		}
		a.Repo = dst
		if err := tx.PutAsset(ctx, a); err != nil {
			return err
		}
	}
	return nil
}

// Restamp returns attrs, a JSON object, with key set to v: for an importer
// whose format keeps a version's publish time in its attrs.
func Restamp(attrs, key string, v any) (string, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(attrs), &m); err != nil {
		return "", err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	m[key] = b
	out, err := json.Marshal(m)
	return string(out), err
}

// InsertImported inserts rows, package rows of another repository, into
// dst in tx, created now. A version dst has already is a conflict (Exists)
// unless overwrite, when its attrs are replaced.
func InsertImported(ctx context.Context, tx *meta.Tx, dst string, rows []meta.Package, overwrite bool, now time.Time) error {
	for _, p := range rows {
		p.Repo, p.CreatedAt = dst, now.UTC()
		switch err := tx.InsertPackage(ctx, p); {
		case errors.Is(err, meta.ErrExists) && !overwrite:
			return Exists(p.Name+" "+p.Version, dst)
		case errors.Is(err, meta.ErrExists):
			if err := tx.UpdatePackage(ctx, dst, p.Name, p.Version, p.Attrs); err != nil {
				return err
			}
		case err != nil:
			return err
		}
	}
	return nil
}
