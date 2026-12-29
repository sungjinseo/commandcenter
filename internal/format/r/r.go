// Package r implements R (CRAN-style) repositories, what install.packages(),
// remotes, pak and renv read: /repository/<repo>/ is the repository, its
// directories (CRAN's src/contrib for sources, bin/windows/contrib/<R.x>
// and bin/macosx[/<build>]/contrib/<R.x> for binaries, or any layout of
// their own) hold the packages and the PACKAGES, PACKAGES.gz and
// PACKAGES.rds that list them. A hosted repository takes packages by PUT
// and keeps the three index files of each directory itself, regenerated in
// the transaction of every upload and delete; a proxy caches a mirror's
// files at their paths; a group answers a file from the first member that
// has it and lists a package name once per directory, from the first member
// that lists it (PACKAGES.gz and PACKAGES.rds derived from that merge).
package r

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"

	"commandcenter/internal/auth"
	"commandcenter/internal/blob"
	"commandcenter/internal/cleanup"
	"commandcenter/internal/component"
	"commandcenter/internal/logsafe"
	"commandcenter/internal/meta"
	"commandcenter/internal/proxy"
	"commandcenter/internal/repo"
	"commandcenter/internal/resolve"
)

// Handler serves R repositories. Reads need Read, uploads Add (the
// server's default rule); overwriting a package under writePolicy allow
// needs Edit, checked here.
type Handler struct {
	Store    *repo.Store
	Resolver *resolve.Resolver
	Auth     *auth.Authenticator
	Now      func() time.Time
}

func New(store *repo.Store, resolver *resolve.Resolver, authn *auth.Authenticator) *Handler {
	return &Handler{Store: store, Resolver: resolver, Auth: authn, Now: time.Now}
}

func (h *Handler) Serve(w http.ResponseWriter, r *http.Request, rp *repo.Repository, p string) {
	if err := h.serve(w, r, rp, p); err != nil {
		repo.WriteError(w, r, err)
	}
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request, rp *repo.Repository, p string) error {
	if err := checkPath(p); err != nil {
		return err
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if p == "" || strings.HasSuffix(p, "/") {
			return repo.ErrNotFound
		}
		return h.get(w, r, rp, p)
	case http.MethodPut:
		target, err := repo.WriteTarget(rp)
		if err != nil {
			return repo.WithAllow(err, "GET, HEAD")
		}
		return h.upload(w, r, target, p)
	}
	allow := "GET, HEAD"
	if repo.AcceptsWrites(rp) {
		allow += ", PUT"
	}
	return repo.MethodNotAllowed(allow, "method %s not allowed", r.Method)
}

// checkPath refuses paths that escape or alias the tree (as raw does).
func checkPath(p string) error {
	if strings.HasPrefix(p, "/") || strings.ContainsAny(p, `\?#;`) || strings.Contains(p, "//") {
		return repo.Errorf(http.StatusBadRequest, "invalid path %q", p)
	}
	for _, s := range strings.Split(p, "/") {
		if s == "." || s == ".." {
			return repo.Errorf(http.StatusBadRequest, "invalid path %q", p)
		}
	}
	return nil
}

// doc classifies p as an index file of a directory that can hold uploads
// (upload): the file (PACKAGES, PACKAGES.gz or PACKAGES.rds) and the
// directory, or "".
func doc(p string) (file, dir string) {
	dir, file = path.Split(p)
	dir = strings.TrimSuffix(dir, "/")
	switch file {
	case "PACKAGES", "PACKAGES.gz", "PACKAGES.rds":
		if strings.Contains(dir, "/") {
			return file, dir
		}
	}
	return "", ""
}

// isMetadata reports whether a proxy re-checks p every metadataMaxAge:
// everything but a package archive, which never changes at its path. A
// mirror rewrites the rest in place: PACKAGES*, the Meta/ databases remotes
// and pak read, web/packages/packages.rds, Views.rds and so on.
func isMetadata(p string) bool {
	return !strings.HasSuffix(p, ".tar.gz") && !strings.HasSuffix(p, ".tgz") && !strings.HasSuffix(p, ".zip")
}

// get serves a file of rp. Index files are metadata, packages content. A
// group merges the members' indexes of a directory (merged) and derives
// PACKAGES.gz and PACKAGES.rds from the merge. A hosted repository or group
// without an index yet answers an empty one, so install.packages() of
// another repository's package does not warn about this one.
func (h *Handler) get(w http.ResponseWriter, r *http.Request, rp *repo.Repository, p string) error {
	ctx := r.Context()
	if err := rp.OfflineAhead(); err != nil {
		return err
	}
	file, dir := doc(p)
	if rp.Type == "group" && file != "" {
		a, err := h.merged(ctx, rp, dir, p)
		if repo.StatusOf(err) == http.StatusNotFound {
			return serveEmpty(w, r, file, dir)
		}
		if err != nil {
			return err
		}
		if file != "PACKAGES" {
			if a, err = h.derived(ctx, rp, dir, file, a); err != nil {
				return err
			}
		}
		repo.ServeAsset(w, r, h.Store, a)
		return nil
	}
	kind := proxy.Content
	if isMetadata(p) {
		kind = proxy.Metadata
	}
	t := proxy.Target{Key: p, Remote: p, NotHTML: true}
	if file == "PACKAGES" || file == "PACKAGES.gz" {
		t = indexTarget(p, p)
	}
	res, err := h.Resolver.LookupTarget(ctx, rp, t, kind)
	if repo.StatusOf(err) == http.StatusNotFound && file != "" && rp.Type == "hosted" {
		return serveEmpty(w, r, file, dir)
	}
	if err != nil {
		return err
	}
	proxy.SetStaleHeader(w, res)
	repo.ServeAsset(w, r, h.Store, res.Asset)
	return nil
}

// indexTarget is the fetch of a directory's PACKAGES or PACKAGES.gz. It decides
// whose a package name is in a group (merged): what a remote refuses or
// answers with what is no such index fails closed.
func indexTarget(p, route string) proxy.Target {
	return proxy.Target{Key: p, Remote: p, Route: route, DeniedIsFailure: true, Check: func(_ context.Context, body io.ReadSeeker, s blob.Sums) (blob.Sums, error) {
		return s, checkIndex(p, body)
	}}
}

// checkIndex looks at the start of the index file p: gzip for PACKAGES.gz, and
// for PACKAGES a first stanza with a Package field, or nothing at all (a
// directory without packages).
func checkIndex(p string, body io.Reader) error {
	if strings.HasSuffix(p, ".gz") {
		_, err := repo.CheckContent(p, "", body)
		return err
	}
	lines := bufio.NewScanner(body)
	empty := true
	for lines.Scan() {
		switch line := lines.Text(); {
		case strings.HasPrefix(line, "Package:"):
			return nil
		case strings.TrimSpace(line) != "":
			empty = false
		case !empty:
			return errors.New("an index whose first stanza names no package")
		}
	}
	if !empty || lines.Err() != nil {
		return errors.New("not an index of packages")
	}
	return nil
}

// memberIndex is leaf member m's index of dir: its PACKAGES, or PACKAGES.gz
// when that is all it has, as a Nexus hosted repository publishes. route is
// the request's path, which a proxy's routing rule sees.
func (h *Handler) memberIndex(ctx context.Context, m *repo.Repository, dir, route string) (meta.Asset, error) {
	lookup := func(file string) (proxy.Result, error) {
		return h.Resolver.LookupTarget(ctx, m, indexTarget(dir+"/"+file, route), proxy.Metadata)
	}
	res, err := lookup("PACKAGES")
	if repo.StatusOf(err) == http.StatusNotFound {
		res, err = lookup("PACKAGES.gz")
	}
	return res.Asset, err
}

// merged is group rp's <dir>/PACKAGES (mergePackages), stored in its
// namespace and reused until a member's index changes. A member that fails
// is left out only while no later member answers: a later (public) member
// never stands in for an earlier (internal) one. For a binary directory the
// source index of every member but the last is read too, as the names it
// lists are that member's there as well. mergeMembers lists every member's
// versions and leaves a failing member out, whoever comes after it.
func (h *Handler) merged(ctx context.Context, rp *repo.Repository, dir, route string) (meta.Asset, error) {
	leaves := resolve.Leaves(rp)
	src := sourceDir(dir)
	if rp.MergeMembers {
		src = ""
	}
	members := make([]member, len(leaves))
	sum := sha256.New()
	var failed error
	found := false
	look := func(m *repo.Repository, d string) (*meta.Asset, error) {
		a, err := h.memberIndex(ctx, m, d, route)
		switch {
		case err == nil && failed != nil && !rp.MergeMembers:
			return nil, failed
		case err == nil:
			io.WriteString(sum, d+" "+a.BlobSHA256+"\n")
			return &a, nil
		case repo.StatusOf(err) != http.StatusNotFound:
			slog.Warn("group member index failed", "group", rp.Name, "member", m.Name, "dir", d, "err", logsafe.Err(err))
			failed = cmp.Or(failed, err)
		}
		return nil, nil
	}
	for i, m := range leaves {
		var err error
		if members[i].index, err = look(m, dir); err != nil {
			return meta.Asset{}, err
		}
		found = found || members[i].index != nil
		if src != "" && i < len(leaves)-1 {
			if members[i].source, err = look(m, src); err != nil {
				return meta.Asset{}, err
			}
		}
	}
	switch {
	case !found && failed != nil:
		return meta.Asset{}, failed
	case !found:
		return meta.Asset{}, repo.ErrNotFound
	}
	fp := fmt.Sprintf("%s%v:%x", mergePrefix, rp.MergeMembers, sum.Sum(nil))
	key := dir + "/PACKAGES"
	if a, err := h.Store.Get(ctx, rp.Name, key); err == nil && a.RemoteETag == fp {
		return a, nil
	}
	// One build at a time, as resolve.Merged does: 16 R clients that came
	// after the CRAN proxy's index changed took a 128 MiB server down, each
	// building PACKAGES.rds from the 7.5 MB merge.
	unlock, err := h.Store.Lock(ctx, "r\x00"+rp.Name+"\x00"+key)
	if err != nil {
		return meta.Asset{}, err
	}
	defer unlock()
	if a, err := h.Store.Get(ctx, rp.Name, key); err == nil && a.RemoteETag == fp {
		return a, nil
	}
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		pw.CloseWithError(h.mergePackages(pw, members, rp.MergeMembers))
	}()
	a, err := h.Store.Put(ctx, rp.Name, key, ctText, pr, func(a *meta.Asset) { a.RemoteETag = fp })
	pr.Close() // unblocks the merger if Put stopped early
	<-done
	return a, err
}

func serveEmpty(w http.ResponseWriter, r *http.Request, file, dir string) error {
	b, ct := index(file, dir, nil)
	repo.ServeText(w, r, string(b), ct, time.Time{})
	return nil
}

// index renders one of a directory's index files from its stanzas.
func index(file, dir string, ss []stanza) (body []byte, contentType string) {
	var b bytes.Buffer
	writeIndex(&b, file, dir, ss)
	return b.Bytes(), indexType(file)
}

func indexType(file string) string {
	switch file {
	case "PACKAGES.gz":
		return ctGzip
	case "PACKAGES.rds":
		return ctRDS
	}
	return ctText
}

// writeIndex writes one of a directory's index files from its stanzas, the
// gzipped ones compressed as gzip.NewWriter does, without a name or mtime,
// so the same stanzas give the same bytes.
func writeIndex(w io.Writer, file, dir string, ss []stanza) error {
	if file == "PACKAGES" {
		return render(w, ss)
	}
	gz := gzip.NewWriter(w)
	var err error
	if file == "PACKAGES.rds" {
		err = writeRDS(gz, columns(dir, ss), ss)
	} else {
		err = render(gz, ss)
	}
	return cmp.Or(err, gz.Close())
}

// derived is the group's <dir>/<file> made from its merged PACKAGES,
// stored in the group's namespace and reused until the merge changes
// (the fingerprint is the merged document's blob, as resolve.Merged
// keeps a member fingerprint).
func (h *Handler) derived(ctx context.Context, rp *repo.Repository, dir, file string, merged meta.Asset) (meta.Asset, error) {
	fp := "r:" + merged.BlobSHA256
	key := dir + "/" + file
	if a, err := h.Store.Get(ctx, rp.Name, key); err == nil && a.RemoteETag == fp {
		return a, nil
	}
	unlock, err := h.Store.Lock(ctx, "r\x00"+rp.Name+"\x00"+key) // as merged does
	if err != nil {
		return meta.Asset{}, err
	}
	defer unlock()
	if a, err := h.Store.Get(ctx, rp.Name, key); err == nil && a.RemoteETag == fp {
		return a, nil
	}
	f, err := h.Store.Open(merged)
	if err != nil {
		return meta.Asset{}, err
	}
	defer f.Close()
	ss, err := parsePackages(f)
	if err != nil {
		return meta.Asset{}, fmt.Errorf("merged %s of %q: %w", key, rp.Name, err)
	}
	// Written as it is stored: the file itself is megabytes for CRAN.
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		pw.CloseWithError(writeIndex(pw, file, dir, ss))
	}()
	a, err := h.Store.Put(ctx, rp.Name, key, indexType(file), pr, func(a *meta.Asset) { a.RemoteETag = fp })
	pr.Close() // unblocks the writer if Put stopped early
	<-done
	return a, err
}

// upload takes a package into hosted rp: `PUT <dir>/<pkg>_<version>.tar.gz`
// (.zip under bin/windows, .tgz under bin/macosx) with the file as the body
// (curl --upload-file). Any directory at least two levels deep will do, as
// in Nexus: an R client reads a directory's PACKAGES wherever it is. The
// blob is written first and its DESCRIPTION read back from it (Package and
// Version must be the file name's: R builds the download URL from them),
// then the row, the file and the directory's rebuilt index files are
// recorded in one transaction under the repository's lock. An existing
// package is a 409 unless writePolicy is allow, when replacing it needs Edit.
func (h *Handler) upload(w http.ResponseWriter, r *http.Request, rp *repo.Repository, p string) error {
	ctx := r.Context()
	if rp.WritePolicy == "deny" {
		return repo.Errorf(http.StatusBadRequest, "repository %q is read-only", rp.Name)
	}
	dir, name, version, ok := component.SplitR(p)
	if !ok || !strings.Contains(dir, "/") {
		return badPackage(uploadForm, p)
	}
	sums, err := h.Store.WriteBlob(rp.Name, r.Body, nil)
	if err != nil {
		return uploadErr(err)
	}
	if sums.Size == 0 {
		return badPackage("empty upload")
	}
	rw, err := h.readStored(rp, sums, p)
	if err != nil {
		return err
	}
	pending, err := h.Store.AdmitUpload(ctx, rp, p, sums)
	if err != nil {
		return err
	}
	attrs, err := json.Marshal(rw)
	if err != nil {
		return err
	}
	now := repo.PublishedAt(ctx, h.Now()).UTC()
	ct := ctGzip
	if component.RExt(dir) == ".zip" {
		ct = ctZip
	}
	rowName := dir + "/" + name
	unlock, err := h.Store.Lock(ctx, "r\x00"+rp.Name)
	if err != nil {
		return err
	}
	defer unlock()
	err = h.Store.Tx(ctx, rp, func(tx *meta.Tx) error {
		pkg := meta.Package{Repo: rp.Name, Format: "r", Name: rowName, Version: version, Attrs: string(attrs), CreatedAt: now}
		switch err := tx.InsertPackage(ctx, pkg); {
		case errors.Is(err, meta.ErrExists) && rp.WritePolicy != "allow":
			return repo.Errorf(http.StatusConflict, "package %s already exists in repository %q", p, rp.Name)
		case errors.Is(err, meta.ErrExists) && !h.Auth.Permits(ctx, rp.Name, auth.Edit):
			return repo.Errorf(http.StatusForbidden, "user %q may not overwrite %s", auth.FromContext(ctx).User, p)
		case errors.Is(err, meta.ErrExists):
			if err := tx.UpdatePackage(ctx, rp.Name, rowName, version, pkg.Attrs); err != nil {
				return err
			}
		case err != nil:
			return err
		}
		if err := tx.PutAsset(ctx, h.Store.PublishedAsset(ctx, rp.Name, p, ct, sums)); err != nil {
			return err
		}
		return h.rebuild(ctx, tx, rp, dir)
	})
	if err != nil {
		return err
	}
	h.Store.Emit(r, "upload", rp.Name, component.Component{Group: dir, Name: name, Version: version}.Label(), p)
	if pending {
		repo.MarkPending(w)
	}
	w.WriteHeader(http.StatusCreated)
	return nil
}

// readStored parses the stored blob, so the upload is never buffered in memory.
func (h *Handler) readStored(rp *repo.Repository, sums blob.Sums, p string) (row, error) {
	f, err := h.Store.Open(meta.Asset{Repo: rp.Name, BlobSHA256: sums.SHA256})
	if err != nil {
		return row{}, err
	}
	defer f.Close()
	return parse(f, sums, p)
}

// rowsOf lists the rows of dir (names <dir>/<pkg>), by package then version.
func rowsOf(ctx context.Context, tx *meta.Tx, rp *repo.Repository, dir string) ([]row, error) {
	names, err := tx.ListPackageNames(ctx, rp.Name)
	if err != nil {
		return nil, err
	}
	var out []row
	for _, name := range names {
		if rest, ok := strings.CutPrefix(name, dir+"/"); !ok || strings.Contains(rest, "/") {
			continue
		}
		pkgs, err := tx.ListPackages(ctx, rp.Name, name)
		if err != nil {
			return nil, err
		}
		for _, p := range pkgs {
			var r row
			if err := json.Unmarshal([]byte(p.Attrs), &r); err != nil {
				return nil, fmt.Errorf("package %s %s of %q: %w", p.Name, p.Version, rp.Name, err)
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// rebuild writes dir's PACKAGES, PACKAGES.gz and PACKAGES.rds from rp's
// rows, in the transaction that changed them.
func (h *Handler) rebuild(ctx context.Context, tx *meta.Tx, rp *repo.Repository, dir string) error {
	rows, err := rowsOf(ctx, tx, rp, dir)
	if err != nil {
		return err
	}
	ss := make([]stanza, 0, len(rows))
	for _, r := range rows {
		ss = append(ss, stanzaOf(r))
	}
	sortStanzas(ss)
	for _, file := range []string{"PACKAGES", "PACKAGES.gz", "PACKAGES.rds"} {
		b, ct := index(file, dir, ss)
		sums, err := h.Store.WriteBlob(rp.Name, bytes.NewReader(b), nil)
		if err != nil {
			return err
		}
		if err := tx.PutAsset(ctx, h.Store.NewAsset(rp.Name, dir+"/"+file, ct, sums)); err != nil {
			return err
		}
	}
	return nil
}

// DeleteComponent removes one package of a hosted repository (its group
// is the directory): the row and the file, and rebuilds the
// directory's index files, in one transaction under the repository's
// lock, for the web UI's delete and cleanup policies. A package that is
// gone already is not an error, and one that changed since an evaluation
// is skipped (cleanup.CheckUnchanged). Proxies use the generic proxy deleter.
func (h *Handler) DeleteComponent(ctx context.Context, rp *repo.Repository, c component.Component, actor string) (component.Result, error) {
	if rp.Format != "r" || rp.Type != "hosted" {
		return component.Result{}, fmt.Errorf("r component delete in %s %s repository %q: %w", rp.Format, rp.Type, rp.Name, component.ErrNotSupported)
	}
	if err := c.CheckTarget(rp.Name, rp.Format); err != nil {
		return component.Result{}, err
	}
	if c.Group == "" || c.Name == "" || c.Version == "" {
		return component.Result{}, fmt.Errorf("r component %q is incomplete: directory, package and version are needed", c.Label())
	}
	file := c.Group + "/" + c.Name + "_" + c.Version + component.RExt(c.Group)
	if _, _, _, ok := component.SplitR(file); !ok || !strings.Contains(c.Group, "/") {
		return component.Result{}, fmt.Errorf("r component %q is not a package of a repository directory", c.Label())
	}
	unlock, err := h.Store.Lock(ctx, "r\x00"+rp.Name)
	if err != nil {
		return component.Result{}, err
	}
	defer unlock()
	rowGone := false
	var res component.Result
	err = h.Store.Tx(ctx, rp, func(tx *meta.Tx) error {
		rowGone, res = false, component.Result{}
		switch a, err := tx.GetAsset(ctx, rp.Name, file); {
		case err == nil:
			if err := cleanup.CheckUnchanged(c, []meta.Asset{a}); err != nil {
				return err
			}
		case !errors.Is(err, meta.ErrNotFound):
			return err
		}
		switch err := tx.DeletePackage(ctx, rp.Name, c.Group+"/"+c.Name, c.Version); {
		case err == nil:
			rowGone = true
		case !errors.Is(err, meta.ErrNotFound):
			return err
		}
		switch size, err := tx.DeleteAsset(ctx, rp.Name, file); {
		case err == nil:
			res.Add(size)
		case !errors.Is(err, meta.ErrNotFound):
			return err
		}
		if !rowGone && res.Assets == 0 {
			return nil
		}
		return h.rebuild(ctx, tx, rp, c.Group)
	})
	if err != nil {
		return component.Result{}, err
	}
	if rowGone || res.Assets > 0 {
		h.Store.EmitAs("delete", actor, rp.Name, c.Label(), fmt.Sprintf("assets=%d", res.Assets))
	}
	return res, nil
}
