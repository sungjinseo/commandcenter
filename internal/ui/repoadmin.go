package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"commandcenter/internal/auth"
	"commandcenter/internal/config"
	"commandcenter/internal/logsafe"
	"commandcenter/internal/pgp"
	"commandcenter/internal/repo"
)

// Repository create/update/delete API (plan 9 Decision 6).
//
// config.Repository carries the remote credentials, so it is never marshalled
// into a response: these DTOs are the only wire shapes, and they expose the
// credentials only as passwordSet / bearerTokenSet.

func (u *UI) repoAdminRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /-/api/repositories/{name}/config", u.getRepoConfig)
	mux.HandleFunc("POST /-/api/repositories", u.createRepo)
	mux.HandleFunc("PUT /-/api/repositories/{name}", u.updateRepo)
	mux.HandleFunc("DELETE /-/api/repositories/{name}", u.deleteRepo)
	mux.HandleFunc("POST /-/api/repositories/{name}/invalidate-cache", u.invalidateCache)
}

// invalidateCache makes a proxy's cached content stale and forgets its
// misses; a group does so for every proxy it reaches (repo.Registry.InvalidateCache).
// It takes the edit right on the repository named, as in Nexus: a group's
// holder needs none on its members, and nothing but a revalidation follows.
func (u *UI) invalidateCache(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !u.requireRepoAdmin(w, r, name, u.repoFormat(name), auth.Edit, true) {
		return
	}
	proxies, err := u.Repos.InvalidateCache(r.Context(), name)
	if err != nil {
		u.writeRepoError(w, r, err)
		return
	}
	u.emit(r, "repo.invalidate-cache", name, name, strings.Join(proxies, ","))
	writeJSON(w, http.StatusOK, map[string]any{"invalidated": append([]string{}, proxies...)})
}

// repoAuthRequest is the request form of remoteAuth. An empty password or
// bearer token on update keeps the stored one unless the matching clear flag
// is set.
type repoAuthRequest struct {
	Username         string `json:"username"`
	Password         string `json:"password"`
	BearerToken      string `json:"bearerToken"`
	ClearPassword    bool   `json:"clearPassword"`
	ClearBearerToken bool   `json:"clearBearerToken"`
}

// repoRequest is the body of POST and PUT. Durations are config-format
// strings ("24h", "-1", or "" for the default); anonymousRead null or absent
// means inherit.
type repoRequest struct {
	Name       string           `json:"name"`
	Format     string           `json:"format"`
	Type       string           `json:"type"`
	Remote     string           `json:"remote"`
	RemoteAuth *repoAuthRequest `json:"remoteAuth"`
	// ClearRemoteHiddenParts stores the remote as submitted even when it is the
	// stripped form of a stored remote with userinfo or a query.
	ClearRemoteHiddenParts bool     `json:"clearRemoteHiddenParts"`
	MetadataMaxAge         string   `json:"metadataMaxAge"`
	ContentMaxAge          string   `json:"contentMaxAge"`
	NegativeCacheTTL       string   `json:"negativeCacheTTL"`
	Members                []string `json:"members"`
	WriteMember            string   `json:"writeMember"`
	// MergeMembers (npm, pypi and yum groups): answer a package (yum: a
	// path's repodata/) from every member that has it, merged, instead of
	// the first one alone.
	MergeMembers bool `json:"mergeMembers"`
	// RoutingRule names the proxy's routing rule; "" is none.
	RoutingRule   string `json:"routingRule"`
	VersionPolicy string `json:"versionPolicy"`
	WritePolicy   string `json:"writePolicy"`
	Depth         int    `json:"depth"` // yum hosted: 0 to 5
	AnonymousRead *bool  `json:"anonymousRead"`
	// CleanupPolicy: absent (null) keeps the stored policy on update and
	// means none on create; "" clears it; a name sets it.
	CleanupPolicy *string `json:"cleanupPolicy"`
	// CleanupPolicies sets every cleanup policy, in order, like
	// CleanupPolicy for one (absent keeps, [] clears). With both,
	// cleanupPolicies applies unless cleanupPolicy differs from its first
	// name: a client that knows only cleanupPolicy changed it.
	CleanupPolicies *[]string `json:"cleanupPolicies"`
	// Online null or absent means online on create and unchanged on update.
	Online *bool `json:"online"`
	// BlobStore is set on create (empty defaults to "default"); it is immutable,
	// so an update must repeat it or leave it empty.
	BlobStore string `json:"blobStore"`
	// apt hosted: distribution and component ("" for the defaults), and the
	// signing key, write-only: an empty one on update keeps the stored key
	// unless clearSigningKey is set. signingKeyPassphrase unlocks a
	// passphrase-protected signingKey given with it: the key is stored
	// decrypted (sealed at rest) and the passphrase is not kept.
	Distribution         string `json:"distribution"`
	Component            string `json:"component"`
	SigningKey           string `json:"signingKey"`
	SigningKeyPassphrase string `json:"signingKeyPassphrase"`
	ClearSigningKey      bool   `json:"clearSigningKey"`
	// apt proxy: distribution (above) is the remote's; flat marks a flat
	// remote; enforceDistribution answers 404 for other distributions.
	Flat                bool `json:"flat"`
	EnforceDistribution bool `json:"enforceDistribution"`
	// terraform hosted: the ASCII-armored GPG public key the provider
	// download documents list (not a secret: returned as stored).
	GPGPublicKey string `json:"gpgPublicKey"`
	// Content handling: hosted strictContentTypeValidation; raw and gitlfs
	// contentDisposition ("" or "inline", "attachment").
	StrictContentTypeValidation bool   `json:"strictContentTypeValidation"`
	ContentDisposition          string `json:"contentDisposition"`
	// LayoutPolicy (maven hosted and proxy): "strict" or "permissive";
	// absent (null) keeps the stored one on update and means strict on create.
	LayoutPolicy *string `json:"layoutPolicy"`
	// Proxy remote: blocked never asks the remote; autoBlock null or absent
	// means true.
	Blocked   bool  `json:"blocked"`
	AutoBlock *bool `json:"autoBlock"`
	// Firewall (proxy and hosted): absent (null) keeps the stored one on
	// update and means none on create.
	Firewall *config.Firewall `json:"firewall"`
	// Replication (proxy only): pull replication; absent (null) keeps the
	// stored one on update and means none on create.
	Replication *config.Replication `json:"replication"`
	// Evaluation (hosted and proxy): "enabled", "disabled", or "inherit"
	// (or "") to follow the vulnerability settings; absent (null) keeps the
	// stored value on update and means inherit on create.
	Evaluation *string `json:"evaluation"`

	// NegativeCacheEnabled (proxy) false records no misses; null or absent
	// means true on create and unchanged on update.
	NegativeCacheEnabled *bool `json:"negativeCacheEnabled"`
	// Connection (proxy) overrides the outbound HTTP settings; absent (null)
	// keeps the stored one on update and means none on create, {} clears it.
	Connection *config.Connection `json:"connection"`
	// Nexus is what the Nexus API keeps for its clients (config.NexusKept);
	// absent (null) keeps the stored values on update and means none on create.
	Nexus *config.NexusKept `json:"nexus"`
}

// repoAuthResponse never carries a secret.
type repoAuthResponse struct {
	Username       string `json:"username"`
	PasswordSet    bool   `json:"passwordSet"`
	BearerTokenSet bool   `json:"bearerTokenSet"`
}

type repoConfigResponse struct {
	Name                 string            `json:"name"`
	Format               string            `json:"format"`
	Type                 string            `json:"type"`
	Remote               string            `json:"remote"`
	RemoteHasHiddenParts bool              `json:"remoteHasHiddenParts"`
	RemoteAuth           *repoAuthResponse `json:"remoteAuth"`
	MetadataMaxAge       string            `json:"metadataMaxAge"`
	ContentMaxAge        string            `json:"contentMaxAge"`
	NegativeCacheTTL     string            `json:"negativeCacheTTL"`
	Members              []string          `json:"members"`
	WriteMember          string            `json:"writeMember"`
	MergeMembers         bool              `json:"mergeMembers,omitempty"`
	RoutingRule          string            `json:"routingRule"`
	VersionPolicy        string            `json:"versionPolicy"`
	WritePolicy          string            `json:"writePolicy"`
	Depth                int               `json:"depth"`
	AnonymousRead        *bool             `json:"anonymousRead"`
	CleanupPolicy        string            `json:"cleanupPolicy"`   // the first of cleanupPolicies, "" if none
	CleanupPolicies      []string          `json:"cleanupPolicies"` // every policy, in order
	Online               bool              `json:"online"`
	BlobStore            string            `json:"blobStore"`
	Distribution         string            `json:"distribution,omitempty"`
	Component            string            `json:"component,omitempty"`
	SigningKeySet        bool              `json:"signingKeySet"`
	Flat                 bool              `json:"flat,omitempty"`
	EnforceDistribution  bool              `json:"enforceDistribution,omitempty"`
	GPGPublicKey         string            `json:"gpgPublicKey,omitempty"`

	StrictContentTypeValidation bool          `json:"strictContentTypeValidation"`
	ContentDisposition          string        `json:"contentDisposition"`
	LayoutPolicy                string        `json:"layoutPolicy,omitempty"` // maven hosted and proxy: strict or permissive
	Blocked                     bool          `json:"blocked"`
	AutoBlock                   bool          `json:"autoBlock"`
	Firewall                    *firewallJSON `json:"firewall,omitempty"` // proxies and hosted repositories of a format with OSV data
	// Proxies of a format with pull replication: its settings, and the
	// source the remote names (null when it names no hosted repository).
	Replication       *config.Replication `json:"replication,omitempty"`
	ReplicationSource *replicationSource  `json:"replicationSource,omitempty"`
	Evaluation        string              `json:"evaluation"` // inherit, enabled or disabled

	NegativeCacheEnabled bool               `json:"negativeCacheEnabled"` // proxies; false for the other types
	Connection           *config.Connection `json:"connection"`           // proxies; null when unset
}

// replicationSource is the instance and hosted repository a proxy's remote
// names (config.ReplicationSource), without credentials.
type replicationSource struct {
	URL        string `json:"url"`
	Repository string `json:"repository"`
}

// firewallJSON is a proxy's or hosted repository's firewall with its
// defaults applied. verify, verifyAgainst and namespaces are hosted only.
type firewallJSON struct {
	Enabled              bool     `json:"enabled"`
	BlockMalicious       bool     `json:"blockMalicious"`
	BlockSeverityAtLeast string   `json:"blockSeverityAtLeast"`
	AllowList            []string `json:"allowList"`
	Mode                 string   `json:"mode"` // enforce or audit
	Verify               bool     `json:"verify"`
	VerifyAgainst        string   `json:"verifyAgainst"`
	Namespaces           []string `json:"namespaces"`
}

func firewallOf(d config.Repository) *firewallJSON {
	if d.Type != "proxy" && d.Type != "hosted" || !config.FirewallFormats[d.Format] {
		return nil
	}
	out := &firewallJSON{BlockMalicious: true, BlockSeverityAtLeast: "none", AllowList: []string{}, Mode: "enforce", Namespaces: []string{}}
	if f := d.Firewall; f != nil {
		out.Enabled, out.BlockMalicious, out.AllowList = f.Enabled, f.MalwareBlocked(), append(out.AllowList, f.AllowList...)
		if f.BlockSeverityAtLeast != "" {
			out.BlockSeverityAtLeast = f.BlockSeverityAtLeast
		}
		out.Mode = cmp.Or(f.Mode, "enforce")
		out.Verify, out.VerifyAgainst, out.Namespaces = f.Verify, f.VerifyAgainst, append(out.Namespaces, f.Namespaces...)
	}
	return out
}

// publicRemote drops the userinfo, query and fragment of a remote, which may
// embed credentials (see the repository detail endpoint).
// ok is false when remote does not parse; callers must not treat that as a
// match with anything.
func publicRemote(remote string) (pub string, hidden, ok bool) {
	ru, err := url.Parse(remote)
	if err != nil {
		return "", false, false
	}
	hidden = ru.User != nil || ru.RawQuery != "" || ru.ForceQuery || ru.Fragment != ""
	ru.User = nil
	ru.RawQuery, ru.ForceQuery, ru.Fragment, ru.RawFragment = "", false, "", ""
	return ru.String(), hidden, true
}

func repoConfigJSON(d config.Repository) repoConfigResponse {
	pub, hidden, _ := publicRemote(d.Remote)
	out := repoConfigResponse{
		Name: d.Name, Format: d.Format, Type: d.Type,
		Remote:               pub,
		RemoteHasHiddenParts: hidden,
		MetadataMaxAge:       d.MetadataMaxAge.Text(),
		ContentMaxAge:        d.ContentMaxAge.Text(),
		NegativeCacheTTL:     d.NegativeCacheTTL.Text(),
		Members:              append([]string{}, d.Members...),
		WriteMember:          d.WriteMember,
		MergeMembers:         d.MergeMembers,
		RoutingRule:          d.RoutingRule,
		VersionPolicy:        d.VersionPolicy,
		WritePolicy:          d.WritePolicy,
		Depth:                d.Depth,
		CleanupPolicy:        d.CleanupPolicy,
		CleanupPolicies:      append([]string{}, d.CleanupPolicyNames()...),
		Online:               d.IsOnline(),
		BlobStore:            d.BlobStore,
		Distribution:         d.Distribution,
		Component:            d.Component,
		SigningKeySet:        d.SigningKey != "",
		Flat:                 d.Flat,
		EnforceDistribution:  d.EnforceDistribution,
		GPGPublicKey:         d.GPGPublicKey,

		StrictContentTypeValidation: d.StrictContentTypeValidation,
		ContentDisposition:          d.ContentDisposition,
		Blocked:                     d.Blocked,
		AutoBlock:                   d.Type == "proxy" && d.AutoBlocks(),
		Firewall:                    firewallOf(d),
		Evaluation:                  cmp.Or(d.Evaluation, "inherit"),

		NegativeCacheEnabled: d.Type == "proxy" && (d.NegativeCacheEnabled == nil || *d.NegativeCacheEnabled),
		Connection:           config.CleanConnection(d.Connection),
	}
	if d.Format == "maven" && d.Type != "group" {
		out.LayoutPolicy = cmp.Or(d.LayoutPolicy, "strict")
	}
	if d.Type == "proxy" && config.ReplicationFormats[d.Format] {
		out.Replication = &config.Replication{}
		if d.Replication != nil {
			*out.Replication = *d.Replication
		}
		if base, name, ok := config.ReplicationSource(pub); ok {
			out.ReplicationSource = &replicationSource{URL: base, Repository: name}
		}
	}
	if d.AnonymousRead != nil {
		v := *d.AnonymousRead
		out.AnonymousRead = &v
	}
	if a := d.RemoteAuth; a != nil {
		out.RemoteAuth = &repoAuthResponse{Username: a.Username, PasswordSet: a.Password != "", BearerTokenSet: a.BearerToken != ""}
	}
	return out
}

// definition converts a request into a definition, or returns the problem.
func (b *repoRequest) definition() (config.Repository, repo.ClearSecrets, error) {
	d := config.Repository{
		Name: b.Name, Format: b.Format, Type: b.Type, Remote: b.Remote,
		Members: b.Members, WriteMember: b.WriteMember, MergeMembers: b.MergeMembers, RoutingRule: b.RoutingRule,
		VersionPolicy: b.VersionPolicy, WritePolicy: b.WritePolicy, Depth: b.Depth,
		AnonymousRead: b.AnonymousRead, Online: b.Online,
		BlobStore:    b.BlobStore,
		Distribution: b.Distribution, Component: b.Component, SigningKey: b.SigningKey,
		Flat: b.Flat, EnforceDistribution: b.EnforceDistribution,
		GPGPublicKey:                strings.TrimSpace(b.GPGPublicKey),
		StrictContentTypeValidation: b.StrictContentTypeValidation, ContentDisposition: b.ContentDisposition,
		Blocked: b.Blocked, AutoBlock: b.AutoBlock,
		Firewall: b.Firewall, Replication: b.Replication,
		NegativeCacheEnabled: b.NegativeCacheEnabled, Connection: config.CleanConnection(b.Connection),
	}
	clear := repo.ClearSecrets{SigningKey: b.ClearSigningKey, KeepFirewall: b.Firewall == nil, KeepReplication: b.Replication == nil,
		KeepEvaluation: b.Evaluation == nil, KeepConnection: b.Connection == nil, KeepLayoutPolicy: b.LayoutPolicy == nil,
		KeepNexus: b.Nexus == nil}
	if b.Nexus != nil {
		d.Nexus = *b.Nexus
	}
	if b.LayoutPolicy != nil && *b.LayoutPolicy != "strict" {
		d.LayoutPolicy = *b.LayoutPolicy
	}
	if b.SigningKeyPassphrase != "" {
		if b.SigningKey == "" {
			return d, clear, &repo.ValidationError{Errors: []string{fmt.Sprintf("repository %q: signingKeyPassphrase goes with the signingKey it unlocks (a stored key has none)", b.Name)}}
		}
		key, err := pgp.Unlock(b.SigningKey, b.SigningKeyPassphrase)
		if err != nil {
			return d, clear, &repo.ValidationError{Errors: []string{fmt.Sprintf("repository %q: signingKey: %v", b.Name, err)}}
		}
		d.SigningKey = key
	}
	if b.Evaluation != nil && *b.Evaluation != "inherit" {
		d.Evaluation = *b.Evaluation
	}
	first := ""
	if b.CleanupPolicies != nil && len(*b.CleanupPolicies) > 0 {
		first = (*b.CleanupPolicies)[0]
	}
	switch {
	case b.CleanupPolicies != nil && (b.CleanupPolicy == nil || *b.CleanupPolicy == first):
		d.SetCleanupPolicies(*b.CleanupPolicies)
	case b.CleanupPolicy != nil:
		d.CleanupPolicy = *b.CleanupPolicy
	default:
		clear.KeepCleanupPolicy = true // update only; create ignores it
	}
	for _, f := range []struct {
		field string
		in    string
		out   *config.Duration
	}{
		{"metadataMaxAge", b.MetadataMaxAge, &d.MetadataMaxAge},
		{"contentMaxAge", b.ContentMaxAge, &d.ContentMaxAge},
		{"negativeCacheTTL", b.NegativeCacheTTL, &d.NegativeCacheTTL},
	} {
		v, err := config.ParseDuration(f.in)
		if err != nil {
			return d, clear, &repo.ValidationError{Errors: []string{f.field + ": " + err.Error()}}
		}
		*f.out = v
	}
	if a := b.RemoteAuth; a != nil {
		d.RemoteAuth = &config.RemoteAuth{Username: a.Username, Password: a.Password, BearerToken: a.BearerToken}
		clear.Password = clear.Password || a.ClearPassword
		clear.BearerToken = clear.BearerToken || a.ClearBearerToken
	}
	return d, clear, nil
}

// writeRepoError maps registry errors: validation 400 with the list, the
// registry's HTTP errors (404, 409) as they are, anything else 500.
func (u *UI) writeRepoError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *repo.ValidationError
	var he *repo.Error
	switch {
	case errors.As(err, &ve):
		first := "invalid repository"
		if len(ve.Errors) > 0 {
			first = ve.Errors[0]
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": first, "errors": ve.Errors})
	case errors.As(err, &he):
		writeError(w, he.Status, he.Msg)
	default:
		u.fail(w, r, err)
	}
}

// repoFormat is the format of the named repository, "" when there is none.
func (u *UI) repoFormat(name string) string {
	if rp := u.Repos.Get(name); rp != nil {
		return rp.Format
	}
	return ""
}

// membersAdministered answers 403 and reports false when a delegated
// (non-admin) repository administrator lists a group member it may not
// administer: a group would otherwise open that repository's content to
// whoever may read the group.
func (u *UI) membersAdministered(w http.ResponseWriter, r *http.Request, members []string) bool {
	p := principal(r)
	for _, m := range members {
		if !u.Auth.CanAdminRepo(p, m, u.repoFormat(m), auth.Read) {
			writeError(w, http.StatusForbidden, "you may not administer group member "+m)
			return false
		}
	}
	return true
}

func (u *UI) getRepoConfig(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !u.requireRepoAdmin(w, r, name, u.repoFormat(name), auth.Read, false) {
		return
	}
	rp := u.Repos.Get(name)
	if rp == nil {
		writeError(w, http.StatusNotFound, "repository not found")
		return
	}
	writeJSON(w, http.StatusOK, repoConfigJSON(rp.Repository))
}

func (u *UI) createRepo(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireInteractive(w, r); !ok || !requireUIHeader(w, r) {
		return
	}
	var body repoRequest
	if !decodeBody(w, r, &body) {
		return
	}
	if !u.requireRepoAdmin(w, r, "", body.Format, auth.Add, true) || !u.membersAdministered(w, r, body.Members) {
		return
	}
	def, _, err := body.definition()
	if err == nil {
		// The registry checks the blob store exists, under the lock that
		// blob-store create and delete take too.
		def, err = u.Repos.CreateDef(r.Context(), def)
	}
	if err != nil {
		u.writeRepoError(w, r, err)
		return
	}
	u.repoCache.reset()  // a name may be re-used; do not show the old counts (QA L-8)
	u.storeCache.reset() // nor its store's
	u.emit(r, "repo.create", def.Name, def.Name, def.Format+"/"+def.Type)
	writeJSON(w, http.StatusCreated, repoConfigJSON(def))
}

func (u *UI) updateRepo(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !u.requireRepoAdmin(w, r, name, u.repoFormat(name), auth.Edit, true) {
		return
	}
	var body repoRequest
	if !decodeBody(w, r, &body) || !u.membersAdministered(w, r, body.Members) {
		return
	}
	def, clear, err := body.definition()
	old := u.Repos.Get(name)
	if err == nil {
		// The form shows the remote without userinfo/query (and says so with
		// remoteHasHiddenParts); sending that back unchanged must not strip
		// them from the stored remote, unless clearRemoteHiddenParts asks.
		if cur := old; cur != nil && cur.Remote != "" && !body.ClearRemoteHiddenParts {
			if pub, _, ok := publicRemote(cur.Remote); ok && def.Remote == pub {
				def.Remote = cur.Remote
			}
		}
		def, err = u.Repos.UpdateDef(r.Context(), name, def, clear)
	}
	if err != nil {
		u.writeRepoError(w, r, err)
		return
	}
	u.emit(r, "repo.update", def.Name, def.Name, def.Format+"/"+def.Type)
	if old != nil && def.Format == "apt" && def.Type == "hosted" &&
		(old.Distribution != def.Distribution || old.Component != def.Component || old.SigningKey != def.SigningKey) {
		u.rebuildApt(r, def.Name)
	}
	writeJSON(w, http.StatusOK, repoConfigJSON(def))
}

// rebuildApt regenerates the dists/ of apt hosted repository name after
// its distribution, component or signing key changed, so apt sees the
// change now rather than after the next upload. A failure leaves the
// update in place: the next request for the missing files regenerates
// them, and so does repository.rebuild-metadata.
func (u *UI) rebuildApt(r *http.Request, name string) {
	rp := u.Repos.Get(name)
	if u.Tasks == nil || u.Tasks.Rebuilders["apt"] == nil || rp == nil {
		return
	}
	if err := u.Tasks.Rebuilders["apt"].RebuildMetadata(context.WithoutCancel(r.Context()), rp, func(string, ...any) {}); err != nil && u.Log != nil {
		u.Log.Warn("could not regenerate the apt metadata after a repository update", "repository", name, "err", logsafe.Err(err))
	}
}

func (u *UI) deleteRepo(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !u.requireRepoAdmin(w, r, name, u.repoFormat(name), auth.Delete, true) {
		return
	}
	// The delete removes the roles' privileges on the repository (QA N-25):
	// a role edit read before it must not write one back (final review I3).
	unlock, ok := u.lockAccess(w, r)
	if !ok {
		return
	}
	defer unlock()
	detail := "" // format/type, as on create: the webhooks name them
	if rp := u.Repos.Get(name); rp != nil {
		detail = rp.Format + "/" + rp.Type
	}
	if err := u.Repos.Delete(r.Context(), name); err != nil {
		u.writeRepoError(w, r, err)
		return
	}
	u.repoCache.reset()
	u.storeCache.reset()
	u.emit(r, "repo.delete", name, name, detail)
	w.WriteHeader(http.StatusNoContent)
}
