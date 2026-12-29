package vuln

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	pathpkg "path"
	"strings"
	"time"

	"commandcenter/internal/auth"
	"commandcenter/internal/blob"
	"commandcenter/internal/component"
	"commandcenter/internal/events"
	"commandcenter/internal/logsafe"
	"commandcenter/internal/meta"
	"commandcenter/internal/repo"
	"commandcenter/internal/upstream"
)

// The upload firewall of hosted repositories: Admit judges a file before
// the format's handler stores it, Reverify judges again the files left
// pending. The verdicts are meta.UploadVerdict rows.

// Verdict states.
const (
	VerdictPassed   = "passed"
	VerdictPending  = "pending"
	VerdictRejected = "rejected"
	VerdictReleased = "released"
	VerdictAudit    = "audit"
)

// Verdict reasons.
const (
	ReasonVulnerability = "vulnerability"
	ReasonNamespace     = "namespace"
	ReasonMismatch      = "checksum-mismatch"
	ReasonNotUpstream   = "not-upstream"
	ReasonNoEvidence    = "no-evidence"
)

// verifyTimeout bounds one question to the remote of the verifyAgainst proxy.
var verifyTimeout = 15 * time.Second

// Verdict is the firewall's decision on one uploaded file: a state, and for
// any state but passed a reason; Detail says why in a sentence. The zero
// Verdict means the file is not judged.
type Verdict struct{ State, Reason, Detail string }

// Admit judges a file a client publishes to hosted repository rp, whose
// blob has sums, records the verdict and returns it. err is a *repo.Error
// 403 for a refusal in enforce mode; pending and audit return nil err.
//
// A repository other than a hosted one with an enabled firewall, and a file
// that is no package file (checksum files, maven-metadata.xml, PyPI
// signatures and metadata sidecars, paths of no component), get the zero
// Verdict and no row. Content already passed or released at the path (the
// same sha256) is not judged again.
func (s *Service) Admit(ctx context.Context, rp *repo.Repository, path string, sums blob.Sums) (Verdict, error) {
	fw := rp.Firewall
	if rp.Type != "hosted" || fw == nil || !fw.Enabled {
		return Verdict{}, nil
	}
	p, ok := uploadPackage(rp.Format, path)
	if !ok {
		return Verdict{}, nil
	}
	// The row of this content: the verdict of the file stored at path, if
	// it differs, stays until this upload replaces it.
	prev, err := s.DB.Verdict(ctx, rp.Name, path, sums.SHA256)
	switch {
	case errors.Is(err, meta.ErrNotFound):
	case err != nil:
		return Verdict{}, err
	case prev.State == VerdictReleased || prev.State == VerdictPassed: // this content is decided
		return Verdict{State: prev.State, Reason: prev.Reason, Detail: prev.Detail}, nil
	}
	v := s.judge(ctx, rp, p, path, sums)
	refused := v.State == VerdictRejected
	if fw.Audit() && v.State != VerdictPassed {
		v.State, refused = VerdictAudit, false
	}
	row := meta.UploadVerdict{Repo: rp.Name, Path: path, SHA256: sums.SHA256, Coordinate: p.Name, Version: p.Version,
		State: v.State, Reason: v.Reason, Detail: v.Detail, UploadedBy: auth.FromContext(ctx).Owner()}
	if err := s.DB.PutVerdict(context.WithoutCancel(ctx), row); err != nil {
		if !refused { // a pending file without its row would be served
			return Verdict{}, err
		}
		s.log().Warn("could not record a refused upload", "repo", rp.Name, "path", logsafe.Path(path), "err", logsafe.Err(err))
	}
	if !refused {
		return v, nil
	}
	if prev.State != VerdictRejected || prev.Reason != v.Reason {
		s.emit("firewall.blocked", auth.FromContext(ctx).Owner(), rp.Name, p.Coordinate(), blockedDetail(v))
	}
	return v, &repo.Error{Status: http.StatusForbidden, Msg: fmt.Sprintf("upload of %s %s refused by the firewall of repository %q (%s): %s",
		p.Ecosystem, p.Coordinate(), rp.Name, v.Reason, v.Detail)}
}

// blockedDetail is the detail of a firewall.blocked event of a hosted file.
func blockedDetail(v Verdict) string {
	return truncate("hosted "+v.Reason+": "+v.Detail, 500)
}

// uploadPackage is the OSV package of a file the upload firewall judges.
func uploadPackage(format, path string) (Package, bool) {
	file := pathpkg.Base(path)
	switch format {
	case "maven": // the checksum files and maven-metadata.xml are the server's to make
		for _, ext := range []string{".sha1", ".md5", ".sha256", ".sha512"} {
			if strings.HasSuffix(file, ext) {
				return Package{}, false
			}
		}
		if strings.HasPrefix(file, "maven-metadata.xml") {
			return Package{}, false
		}
	case "pypi": // a signature and the PEP 658 sidecar go with their file
		if strings.HasSuffix(file, ".asc") || strings.HasSuffix(file, ".metadata") {
			return Package{}, false
		}
	}
	group, name, version, ok := component.DeriveAsset(format, path)
	if !ok {
		return Package{}, false
	}
	return FromComponent(format, group, name, version)
}

// judge runs the checks of fw in order (namespaces, OSV, the official
// distribution) and returns the first refusal or pending, else passed.
func (s *Service) judge(ctx context.Context, rp *repo.Repository, p Package, path string, sums blob.Sums) Verdict {
	fw := rp.Firewall
	if len(fw.Namespaces) > 0 && !matchAny(fw.Namespaces, p.Name) {
		return Verdict{VerdictRejected, ReasonNamespace, fmt.Sprintf("%s is outside the namespaces of the repository (%s)",
			p.Name, strings.Join(fw.Namespaces, ", "))}
	}
	if !allowListed(fw.AllowList, p.Coordinate()) {
		res, err := s.Lookup(ctx, p)
		if err != nil { // as Firewall: the file is not refused for a failed lookup
			s.log().Warn("firewall lookup failed; the upload is not refused for it", "repo", rp.Name, "component", p.Coordinate(), "err", logsafe.Err(err))
		} else if block := Blocking(fw, res); len(block) > 0 {
			return Verdict{VerdictRejected, ReasonVulnerability, advisories(block)}
		}
	}
	if fw.Verify {
		return s.verify(ctx, rp, path, sums)
	}
	return Verdict{State: VerdictPassed}
}

// verify compares the file with the official distribution: the imported
// checksum bundles, then the cache of the verifyAgainst proxy, then its
// remote. A file none of them answers for is pending.
func (s *Service) verify(ctx context.Context, rp *repo.Repository, path string, sums blob.Sums) Verdict {
	c, err := s.DB.UpstreamChecksum(ctx, rp.Format, path)
	bundle := "no imported checksum bundle has the file"
	switch {
	case err == nil:
		return compareOfficial(upstream.Checksums{SHA1: c.SHA1, SHA256: c.SHA256, SHA512: c.SHA512}, sums, "the checksum bundle "+c.Bundle)
	case !errors.Is(err, meta.ErrNotFound):
		s.log().Warn("could not read the imported checksums", "repo", rp.Name, "path", logsafe.Path(path), "err", logsafe.Err(err))
		bundle = "the imported checksums could not be read"
	}
	px := s.verifyProxy(rp)
	if px == nil {
		return Verdict{VerdictPending, ReasonNoEvidence, bundle}
	}
	a, err := s.DB.GetAsset(ctx, px.Name, path)
	switch {
	case err == nil:
		return compareOfficial(upstream.Checksums{SHA1: a.SHA1, SHA256: a.BlobSHA256, SHA512: a.SHA512}, sums,
			fmt.Sprintf("the cache of proxy %q", px.Name))
	case !errors.Is(err, meta.ErrNotFound):
		s.log().Warn("could not read the proxy cache", "repo", px.Name, "path", logsafe.Path(path), "err", logsafe.Err(err))
	}
	var get upstream.Getter
	if s.Upstream != nil {
		get = s.Upstream(ctx, px)
	}
	if get == nil {
		return Verdict{VerdictPending, ReasonNoEvidence, fmt.Sprintf("neither a checksum bundle nor the cache of proxy %q has the file", px.Name)}
	}
	lctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	official, err := upstream.Lookup(lctx, get, rp.Format, px.RemoteURL.String(), path)
	switch {
	case errors.Is(err, upstream.ErrNotUpstream):
		return Verdict{VerdictRejected, ReasonNotUpstream, fmt.Sprintf("the remote of proxy %q does not publish the file", px.Name)}
	case err != nil: // unreachable, blocked, offline, an unusable answer: no evidence either way
		s.log().Info("the official repository did not answer for an upload", "repo", rp.Name, "proxy", px.Name, "path", logsafe.Path(path), "err", logsafe.Err(err))
		return Verdict{VerdictPending, ReasonNoEvidence, fmt.Sprintf("the remote of proxy %q could not be asked", px.Name)}
	}
	return compareOfficial(official, sums, fmt.Sprintf("the remote of proxy %q", px.Name))
}

// verifyProxy is the verifyAgainst proxy of rp, nil if it names none of
// rp's format (any more).
func (s *Service) verifyProxy(rp *repo.Repository) *repo.Repository {
	name := rp.Firewall.VerifyAgainst
	if name == "" {
		return nil
	}
	px := s.Repos.Get(name)
	if px == nil || px.Type != "proxy" || px.Format != rp.Format || px.RemoteURL == nil {
		return nil
	}
	return px
}

// compareOfficial judges sums against the official checksums from source. When
// they share no algorithm there is no evidence.
func compareOfficial(official upstream.Checksums, sums blob.Sums, source string) Verdict {
	if official.Matches(sums.SHA1, sums.SHA256, sums.SHA512) {
		return Verdict{State: VerdictPassed, Detail: "matches " + source}
	}
	shared := official.SHA1 != "" && sums.SHA1 != "" || official.SHA256 != "" && sums.SHA256 != "" || official.SHA512 != "" && sums.SHA512 != ""
	if !shared {
		return Verdict{VerdictPending, ReasonNoEvidence, source + " has no checksum to compare"}
	}
	return Verdict{VerdictRejected, ReasonMismatch, "the file differs from the official one (" + source + ")"}
}

// reverifyBatch is the pending verdicts Reverify reads at a time.
const reverifyBatch = 200

// orphanAge is how old a pending verdict without its stored file must be
// before Reverify deletes it: the upload judged it but never stored it.
var orphanAge = 24 * time.Hour

// Reverify re-judges pending verdicts of format (all formats if empty) and
// returns how many passed and were rejected. Each pending file is compared
// once more with the official distribution (verify); one still without
// evidence stays pending and moves behind the others. Every write is a
// compare and swap on the pending row, so a verdict an upload wrote during
// the pass stands. A pending verdict whose content is not stored at its path
// is deleted once older than orphanAge; a younger one is left (its upload
// may still be storing it), as are the files of a repository that no longer
// verifies.
func (s *Service) Reverify(ctx context.Context, format string) (passed, rejected int, err error) {
	start := time.Now().Truncate(time.Millisecond)
	seen := map[[3]string]bool{}
	for {
		rows, err := s.DB.PendingVerdicts(ctx, format, reverifyBatch)
		if err != nil {
			return passed, rejected, err
		}
		fresh := 0
		for _, v := range rows {
			key := [3]string{v.Repo, v.Path, v.SHA256}
			if !v.Updated.Before(start) || seen[key] { // judged during this pass: every older row is done
				continue
			}
			seen[key] = true
			fresh++
			state, err := s.reverifyOne(ctx, v)
			if err != nil {
				return passed, rejected, err
			}
			switch state {
			case VerdictPassed:
				passed++
			case VerdictRejected:
				rejected++
			}
		}
		if fresh == 0 {
			return passed, rejected, nil
		}
	}
}

// reverifyOne judges pending verdict v again and returns its new state, ""
// when it left the row as it was or another writer changed it first.
func (s *Service) reverifyOne(ctx context.Context, v meta.UploadVerdict) (string, error) {
	touch := func() (string, error) { // behind the other pending rows
		return "", s.DB.TouchPendingVerdict(ctx, v.Repo, v.Path, v.SHA256)
	}
	rp := s.Repos.Get(v.Repo)
	if rp == nil || rp.Type != "hosted" || rp.Firewall == nil || !rp.Firewall.Enabled || !rp.Firewall.Verify {
		return touch()
	}
	a, err := s.DB.GetAsset(ctx, v.Repo, v.Path)
	switch {
	case errors.Is(err, meta.ErrNotFound) || err == nil && a.BlobSHA256 != v.SHA256:
		if time.Since(v.Created) < orphanAge { // its upload may be storing it
			return touch()
		}
		_, err := s.DB.DeletePendingVerdict(ctx, v)
		return "", err
	case err != nil:
		s.log().Warn("could not read a pending file; it is judged again later", "repo", v.Repo, "path", logsafe.Path(v.Path), "err", logsafe.Err(err))
		return "", nil
	}
	got := s.verify(ctx, rp, v.Path, blob.Sums{SHA256: a.BlobSHA256, SHA1: a.SHA1, MD5: a.MD5, SHA512: a.SHA512, Size: a.Size})
	if got.State == VerdictRejected && rp.Firewall.Audit() {
		got.State = VerdictAudit
	}
	if got.State == VerdictPending {
		return touch()
	}
	next := v
	next.State, next.Reason, next.Detail, next.Updated = got.State, got.Reason, got.Detail, time.Time{}
	applied, err := s.DB.UpdatePendingVerdict(ctx, next)
	if err != nil || !applied {
		return "", err
	}
	subject := v.Coordinate + "@" + v.Version
	switch got.State {
	case VerdictPassed:
		s.emit("firewall.verified", events.System, v.Repo, subject, truncate(got.Detail, 500))
	case VerdictRejected:
		s.emit("firewall.blocked", events.System, v.Repo, subject, blockedDetail(got))
	}
	return got.State, nil
}

// uploadVerdict applies, at a download from hosted repository rp, the
// upload verdict of the content sha256 at path: a 403 for pending and
// rejected, nil for the other states and for content with no verdict (it
// was stored before the firewall was on). A verdict that cannot be read is
// a 503: the download fails closed.
func (s *Service) uploadVerdict(ctx context.Context, rp *repo.Repository, path, sha256 string) error {
	if _, ok := uploadPackage(rp.Format, path); !ok { // Admit records no verdict for it
		return nil
	}
	v, err := s.DB.Verdict(ctx, rp.Name, path, sha256)
	switch {
	case errors.Is(err, meta.ErrNotFound):
		return nil
	case err != nil:
		s.log().Warn("could not read the upload verdict; the file is not served", "repo", rp.Name, "path", logsafe.Path(path), "err", logsafe.Err(err))
		return repo.Errorf(http.StatusServiceUnavailable, "the firewall of repository %q could not read the verdict of %s", rp.Name, path)
	}
	switch v.State {
	case VerdictPending:
		return &repo.Error{Status: http.StatusForbidden, Msg: fmt.Sprintf("%s@%s in repository %q is pending verification against the official repository (%s)",
			v.Coordinate, v.Version, rp.Name, v.Detail)}
	case VerdictRejected:
		return &repo.Error{Status: http.StatusForbidden, Msg: fmt.Sprintf("%s@%s is refused by the firewall of repository %q (%s): %s",
			v.Coordinate, v.Version, rp.Name, v.Reason, v.Detail)}
	}
	return nil
}

// ReleaseUpload lets the content sha256 at path of a hosted repository be
// served: its verdict becomes released, keeping when its upload was judged
// (the list's order). The allow list does not change: another content at
// the path is judged as any upload. A verdict refused for a vulnerability is
// released with Release (the allow list), which also covers the component's
// next upload; ReleaseUpload answers 400 for it.
func (s *Service) ReleaseUpload(ctx context.Context, repoName, path, sha256 string) (meta.UploadVerdict, error) {
	if s.Repos.Get(repoName) == nil {
		return meta.UploadVerdict{}, repo.Errorf(http.StatusNotFound, "repository %q not found", repoName)
	}
	v, err := s.DB.Verdict(ctx, repoName, path, sha256)
	switch {
	case errors.Is(err, meta.ErrNotFound):
		return meta.UploadVerdict{}, repo.Errorf(http.StatusNotFound, "repository %q has no upload verdict for %s with that sha256", repoName, path)
	case err != nil:
		return meta.UploadVerdict{}, err
	case v.Reason == ReasonVulnerability:
		return meta.UploadVerdict{}, repo.Errorf(http.StatusBadRequest, "use /-/api/firewall/quarantine/release for vulnerabilities")
	}
	v.State, v.Updated = VerdictReleased, time.Now()
	if err := s.DB.PutVerdict(ctx, v); err != nil {
		return meta.UploadVerdict{}, err
	}
	return v, nil
}
