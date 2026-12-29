// Package config loads and validates the Command Center YAML configuration.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"commandcenter/internal/pgp"
)

// Duration is a time.Duration that unmarshals from strings like "24h".
// The value "-1" means "never expire". Zero (an empty string) means "use
// the default"; a written zero ("0", "0s", "0m") is Zero.
type Duration time.Duration

// Never marks a cache entry that never expires.
const Never Duration = -1

// Zero is a zero duration that was asked for, as opposed to the unset 0
// that ApplyRepositoryDefaults replaces with a default: a max age of Zero
// revalidates on every request, a negativeCacheTTL of Zero records no
// misses (Nexus's 0). It is stored and shown as "0s".
const Zero Duration = -2

// Off reports whether d caches nothing: Zero, or the 0 that NormalizeStored
// leaves for a negative duration an older build stored.
func (d Duration) Off() bool { return d == Zero || d == 0 }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	if s == "" {
		return fmt.Errorf("invalid duration %q", s)
	}
	v, err := ParseDuration(s)
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// Text renders d like the config file does: "" for zero (the default), "-1"
// for never, otherwise "24h", "10m", "30s" or Go duration syntax.
func (d Duration) Text() string {
	switch {
	case d == 0:
		return ""
	case d == Never:
		return "-1"
	case d == Zero:
		return "0s"
	}
	v := time.Duration(d)
	switch {
	case v%time.Hour == 0:
		return fmt.Sprintf("%dh", v/time.Hour)
	case v%time.Minute == 0:
		return fmt.Sprintf("%dm", v/time.Minute)
	case v%time.Second == 0:
		return fmt.Sprintf("%ds", v/time.Second)
	}
	return v.String()
}

// ParseDuration parses the config format: "" (unset), "-1" (never) or a Go
// duration, a zero one being Zero. It accepts negative durations, which
// older builds stored: the definition being created or updated rejects them
// (ValidateDefinition), and a stored row treats them as 0 (NormalizeStored;
// final review C1).
func ParseDuration(s string) (Duration, error) {
	switch s {
	case "":
		return 0, nil
	case "-1":
		return Never, nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", s, err)
	}
	if v == 0 {
		return Zero, nil
	}
	return Duration(v), nil
}

// MarshalJSON writes d as a string in the config format (see Text).
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.Text()) }

// UnmarshalJSON reads a string in the config format (see ParseDuration).
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"24h\" or \"-1\": %w", err)
	}
	v, err := ParseDuration(s)
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// Database is the PostgreSQL metadata database. URL is required unless
// COMMANDCENTER_DATABASE_URL gives it (the app reads it, see app.OpenDB).
type Database struct {
	URL      string `yaml:"url"`      // postgres:// or postgresql://; never logged (it may hold a password)
	MaxConns int    `yaml:"maxConns"` // connection pool size; 0: 10
}

type Config struct {
	Listen              string          `yaml:"listen"`
	BaseURL             string          `yaml:"baseURL"`
	DataDir             string          `yaml:"dataDir"`
	MemoryLimitMiB      int             `yaml:"memoryLimitMiB"`
	MaxUploadMiB        int             `yaml:"maxUploadMiB"`
	MetricsFlushSeconds int             `yaml:"metricsFlushSeconds"` // hidden: how often download/request counters are written (default 30)
	TaskRunTimeoutHours int             `yaml:"taskRunTimeoutHours"` // how long one task run may take before it is stopped (0: 6); the same on every node
	SecretKeyFile       string          `yaml:"secretKeyFile"`       // file holding the key that encrypts stored secrets (or COMMANDCENTER_SECRET_KEY)
	Database            Database        `yaml:"database"`
	AnonymousRead       bool            `yaml:"anonymousRead"`
	Users               []User          `yaml:"users"`
	Roles               map[string]Role `yaml:"roles"`
	Repositories        []Repository    `yaml:"repositories"`

	// RoutingRules and ContentSelectors are imported with users and roles on
	// the first start and managed in the web UI afterwards.
	RoutingRules     []RoutingRule     `yaml:"routingRules"`
	ContentSelectors []ContentSelector `yaml:"contentSelectors"`

	// ExportRoot is the directory repository export and import tasks read
	// and write under (or COMMANDCENTER_EXPORT_ROOT); empty disables them.
	ExportRoot string `yaml:"exportRoot"`

	// S3 serves the S3-compatible API (internal/s3api) on a listener of its
	// own; off while S3.Listen is empty.
	S3 S3 `yaml:"s3"`

	// Cluster replicates the file blob stores between nodes that each have
	// a dataDir of their own; off unless Cluster.Replication.
	Cluster Cluster `yaml:"cluster"`

	// Recovery is how the server starts after a database restore.
	Recovery Recovery `yaml:"recovery"`

	// Present names the top-level keys the file sets, so the app can warn
	// about keys that the database has superseded.
	Present map[string]bool `yaml:"-"`

	// Path is the file Load read the configuration from; empty for Parse.
	Path string `yaml:"-"`

	// RepositoriesErr reports a problem with the repositories section. Parse
	// does not fail on it: the section only matters until the first import.
	RepositoriesErr error `yaml:"-"`

	// AccessErr reports a problem with the users or roles sections. Like
	// RepositoriesErr it does not fail Parse: the sections only matter until
	// the first import (plan 12).
	AccessErr error `yaml:"-"`

	// SettingsErr reports a problem with the import-only baseURL or
	// maxUploadMiB keys. It does not fail Parse either: after the first
	// import the database holds the values and the keys are ignored.
	SettingsErr error `yaml:"-"`
}

// S3 is the S3-compatible API's listener ("host:port") and the region
// clients sign their requests for (default us-east-1).
type S3 struct {
	Listen string `yaml:"listen"`
	Region string `yaml:"region"`
}

// ClusterAdvertiseURLEnv overrides cluster.advertiseURL, so that nodes can
// share one file (in Kubernetes, the URL is built from the Pod name). Parse
// reads it, so that what it validates is the value in effect.
const ClusterAdvertiseURLEnv = "COMMANDCENTER_CLUSTER_ADVERTISE_URL"

// ClusterReplicationEnv (a bool: true, false, 1, 0, ...) and ClusterListenEnv
// override cluster.replication and cluster.listen when set, so that an
// installer (the Helm chart) can turn replication on whatever config file
// the node reads.
const (
	ClusterReplicationEnv = "COMMANDCENTER_CLUSTER_REPLICATION"
	ClusterListenEnv      = "COMMANDCENTER_CLUSTER_LISTEN"
)

// RecoveryAtStartEnv (a bool) overrides recovery.atStart when set, so that
// an operator can start the nodes on a restored database without editing
// their config file.
const RecoveryAtStartEnv = "COMMANDCENTER_RECOVERY_AT_START"

// Recovery is how the server starts after a database restore.
type Recovery struct {
	// AtStart turns recovery mode on in the database at start, before the
	// scheduled tasks and the blob repair run, so that neither removes the
	// blobs a restored database does not reference. It never turns
	// recovery mode off; remove it once the restore is reconciled.
	AtStart bool `yaml:"atStart"`
}

// Cluster is blob replication between nodes. With Replication false the
// other keys are ignored.
type Cluster struct {
	Replication   bool       `yaml:"replication"`
	Listen        string     `yaml:"listen"`       // the port between nodes (default ":8082")
	AdvertiseURL  string     `yaml:"advertiseURL"` // where the other nodes reach this one; see ClusterAdvertiseURLEnv
	TLS           ClusterTLS `yaml:"tls"`
	RepairEvery   Duration   `yaml:"repairEvery"`   // how often every blob is checked (default 24h)
	RepairRateMiB int        `yaml:"repairRateMiB"` // cap on receiving repaired blobs in MiB/s (default 100; 0: unlimited)
}

// ClusterTLS are the files of optional TLS between nodes.
type ClusterTLS struct {
	CertFile string `yaml:"certFile"`
	KeyFile  string `yaml:"keyFile"`
	CAFile   string `yaml:"caFile"`
}

type User struct {
	Name         string   `yaml:"name"`
	PasswordHash string   `yaml:"passwordHash"`
	Roles        []string `yaml:"roles"`
}

// Role grants write access to the named repositories ("*" means all).
// The role name "admin" is built in and grants everything.
type Role struct {
	Write []string `yaml:"write"`
}

// RoutingRule decides which paths a proxy may ask its remote for: BLOCK
// refuses the paths a matcher matches, ALLOW refuses every other path.
// Matchers are RE2 regular expressions matched against the request path
// with a leading "/" (Nexus uses Java regular expressions there).
type RoutingRule struct {
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Mode        string   `yaml:"mode"` // BLOCK | ALLOW
	Matchers    []string `yaml:"matchers"`
}

// ContentSelector names a csel expression that a "selector:<name>"
// privilege scopes to paths.
type ContentSelector struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	Expression  string `yaml:"expression"`
}

type RemoteAuth struct {
	Username    string `yaml:"username" json:"username,omitempty"`
	Password    string `yaml:"password" json:"password,omitempty"`
	BearerToken string `yaml:"bearerToken" json:"bearerToken,omitempty"`
}

type Repository struct {
	Name   string `yaml:"name" json:"name,omitempty"`
	Format string `yaml:"format" json:"format,omitempty"`
	Type   string `yaml:"type" json:"type,omitempty"`

	// proxy
	Remote           string      `yaml:"remote" json:"remote,omitempty"`
	RemoteAuth       *RemoteAuth `yaml:"remoteAuth" json:"remoteAuth,omitempty"`
	MetadataMaxAge   Duration    `yaml:"metadataMaxAge" json:"metadataMaxAge,omitempty"`
	ContentMaxAge    Duration    `yaml:"contentMaxAge" json:"contentMaxAge,omitempty"`
	NegativeCacheTTL Duration    `yaml:"negativeCacheTTL" json:"negativeCacheTTL,omitempty"`
	// NegativeCacheEnabled false records no misses whatever negativeCacheTTL
	// says (Nexus negativeCache.enabled); nil reads as true.
	NegativeCacheEnabled *bool `yaml:"negativeCacheEnabled,omitempty" json:"negativeCacheEnabled,omitempty"`
	// Connection overrides the outbound HTTP settings for this proxy (nil
	// follows them; connection.go).
	Connection *Connection `yaml:"connection,omitempty" json:"connection,omitempty"`
	// RoutingRule names the routing rule applied to remote requests (proxy
	// only; "" is none). The registry checks the rule exists.
	RoutingRule string `yaml:"routingRule,omitempty" json:"routingRule,omitempty"`
	// Firewall quarantines what the proxy serves by its known
	// vulnerabilities (proxy only; nil is none).
	Firewall *Firewall `yaml:"firewall,omitempty" json:"firewall,omitempty"`

	// group
	Members     []string `yaml:"members" json:"members,omitempty"`
	WriteMember string   `yaml:"writeMember" json:"writeMember,omitempty"`
	// MergeMembers makes an npm or PyPI group answer a package from every
	// member that has it, merged, as Nexus does, and a yum group list the
	// packages of every member at a path. Off (the default), the first
	// member that has the package (yum: the path) answers alone, so a public
	// package cannot stand in for or add versions to an internal one of the
	// same name (dependency confusion).
	MergeMembers bool `yaml:"mergeMembers,omitempty" json:"mergeMembers,omitempty"`

	// hosted
	VersionPolicy string `yaml:"versionPolicy" json:"versionPolicy,omitempty"` // maven only: release | snapshot | mixed
	WritePolicy   string `yaml:"writePolicy" json:"writePolicy,omitempty"`     // allow | allow_once | deny
	// Depth is where a yum hosted repository keeps its repodata/: 0 at the
	// root, listing every RPM; 1 to 5 in each directory that many segments
	// down, listing the RPMs under it (Nexus "repodata depth").
	Depth int `yaml:"depth,omitempty" json:"depth,omitempty"` // yum hosted only: 0 to 5

	// apt hosted: the dists/<distribution> and component the generated
	// Release and Packages files are published under (defaults "stable"
	// and "main"), and the ASCII-armored OpenPGP private key, without a
	// passphrase (the API and UI take one and store the key decrypted),
	// that signs them (Release.gpg, InRelease): RSA, ECDSA or Ed25519, its
	// signing subkey or primary key (pgp.ParsePrivateKey); without one the
	// repository is unsigned ([trusted=yes]). The key is sealed at rest
	// like the remote credentials.
	Distribution string `yaml:"distribution,omitempty" json:"distribution,omitempty"`
	Component    string `yaml:"component,omitempty" json:"component,omitempty"`
	SigningKey   string `yaml:"signingKey,omitempty" json:"signingKey,omitempty"`
	// apt proxy (Nexus's apt settings): Distribution is the remote's
	// distribution, informational unless EnforceDistribution answers 404
	// for every other dists/<name>/; Flat says the remote is a flat
	// repository (Release and Packages at its root, no dists/).
	Flat                bool `yaml:"flat,omitempty" json:"flat,omitempty"`
	EnforceDistribution bool `yaml:"enforceDistribution,omitempty" json:"enforceDistribution,omitempty"`

	// terraform hosted: the ASCII-armored OpenPGP public key whose private
	// key signed the uploaded providers' SHA256SUMS files; the download
	// documents list it (key id and armor) for terraform to verify with.
	GPGPublicKey string `yaml:"gpgPublicKey,omitempty" json:"gpgPublicKey,omitempty"`

	AnonymousRead *bool `yaml:"anonymousRead" json:"anonymousRead,omitempty"` // overrides Config.AnonymousRead

	// CleanupPolicy names the cleanup policy applied to this repository
	// (hosted and proxy only; never Cargo hosted). Whether the policy exists
	// and matches the format is checked by the registry, which can see the
	// stored policies (plan 11 Decision 5).
	CleanupPolicy string `yaml:"cleanupPolicy" json:"cleanupPolicy,omitempty"`
	// CleanupPolicies lists every cleanup policy applied to this repository,
	// in order, when there are several (each deletes on its own, as in
	// Nexus); CleanupPolicy is then the first, so a build that knows one
	// policy applies that one. With one policy only CleanupPolicy is set,
	// as before. A file may give either; the list wins.
	CleanupPolicies []string `yaml:"cleanupPolicies,omitempty" json:"cleanupPolicies,omitempty"`

	// Online is a pointer so that a definition stored before plan 12 (no
	// "online" key) reads as online; ApplyRepositoryDefaults sets nil to
	// true. An offline repository answers 503 and groups skip it; npm and
	// PyPI groups answer 503 instead unless a member before it has the
	// requested package.
	Online *bool `yaml:"online,omitempty" json:"online,omitempty"`

	// BlobStore names the file store this repository's blobs live in
	// (plan 12 Decision 7), chosen at creation and immutable afterwards.
	// ApplyRepositoryDefaults sets an empty value to "default" for non-group
	// repositories; group repositories have no blob store. A definition
	// stored before plan 12 (no "blobStore" key) resolves to "default".
	BlobStore string `yaml:"blobStore,omitempty" json:"blobStore,omitempty"`

	// StrictContentTypeValidation (hosted) refuses an upload whose content
	// contradicts what its path and declared type promise (repo.CheckContent):
	// a .jar that is not a zip, a text/* upload that sniffs as binary. Nexus's
	// "strict content type validation"; raw and maven check it (the other
	// formats parse every upload as a package anyway). A proxy with it does
	// not cache a remote file whose first bytes contradict its name (404, as
	// for a web page in place of an artifact). A group stores nothing; it
	// keeps the value the Nexus API wrote.
	StrictContentTypeValidation bool `yaml:"strictContentTypeValidation,omitempty" json:"strictContentTypeValidation,omitempty"`
	// ContentDisposition (raw and gitlfs; maven hosted and proxy) is the
	// Content-Disposition of downloads: "inline" (the default, "") or
	// "attachment". A Maven repository sends "inline" for its default.
	ContentDisposition string `yaml:"contentDisposition,omitempty" json:"contentDisposition,omitempty"`
	// LayoutPolicy (maven hosted and proxy) is Nexus's layout policy:
	// "strict" (the default, "") stores and fetches Maven files only;
	// "permissive" also stores and fetches any other path.
	LayoutPolicy string `yaml:"layoutPolicy,omitempty" json:"layoutPolicy,omitempty"`
	// AutoBlock (proxy; nil reads as true) stops asking a remote for a while
	// after consecutive failures (proxy auto-block); Blocked never asks it
	// (Nexus "blocked"): cached content is served stale, the rest is 502.
	AutoBlock *bool `yaml:"autoBlock,omitempty" json:"autoBlock,omitempty"`
	Blocked   bool  `yaml:"blocked,omitempty" json:"blocked,omitempty"`
	// Replication (proxy; nil is none) is pull replication (replication.go).
	Replication *Replication `yaml:"replication,omitempty" json:"replication,omitempty"`
	// Evaluation (hosted and proxy of a format with OSV data) overrides the
	// vulnerability settings' choice of the repositories repository.evaluate
	// monitors: "enabled", "disabled", or "" to follow them.
	Evaluation string `yaml:"evaluation,omitempty" json:"evaluation,omitempty"`
	// Nexus keeps what a Nexus client wrote for the settings of a Nexus
	// repository that change nothing here (NexusKept), so that it reads them
	// back as written; the Nexus API sets it.
	Nexus NexusKept `yaml:"nexus,omitempty" json:"nexus,omitzero"`
}

// NexusKept are the repository settings of the Nexus API that are kept for
// its clients and change nothing (as a connection's enableCircularRedirects
// and useTrustStore): the Terraform provider plans a change for every value
// that does not read back as it wrote it.
type NexusKept struct {
	// ProprietaryComponents (hosted) is component.proprietaryComponents,
	// the namespace protection of Nexus Firewall, which is not here.
	ProprietaryComponents bool `yaml:"proprietaryComponents,omitempty" json:"proprietaryComponents,omitempty"`
	// PathEnabled (docker) is docker.pathEnabled: every docker repository
	// is served by its path, /v2/<repository>/, whatever it says.
	PathEnabled bool `yaml:"pathEnabled,omitempty" json:"pathEnabled,omitempty"`
	// IndexType (docker proxy) is dockerProxy.indexType, "HUB" or
	// "REGISTRY" ("": by the remote's host): there is no docker search.
	IndexType string `yaml:"indexType,omitempty" json:"indexType,omitempty"`
	// QueryCacheItemMaxAge (nuget proxy) is nugetProxy.queryCacheItemMaxAge
	// in seconds (nil: Nexus's 3600): queries follow metadataMaxAge.
	QueryCacheItemMaxAge *int `yaml:"queryCacheItemMaxAge,omitempty" json:"queryCacheItemMaxAge,omitempty"`
	// DeployPolicy (yum hosted) is yum.deployPolicy "PERMISSIVE" at depth
	// 0, where it allows what "STRICT" does ("": STRICT).
	DeployPolicy string `yaml:"deployPolicy,omitempty" json:"deployPolicy,omitempty"`
	// Preemptive (proxy) is httpClient.authentication.preemptive: the
	// remote's credentials go with every request to it either way.
	Preemptive bool `yaml:"preemptive,omitempty" json:"preemptive,omitempty"`
	// BlobStore (group) is storage.blobStoreName: a group stores nothing.
	BlobStore string `yaml:"blobStore,omitempty" json:"blobStore,omitempty"`
}

// AutoBlocks reports whether a proxy auto-blocks; unset means yes.
func (r Repository) AutoBlocks() bool { return r.AutoBlock == nil || *r.AutoBlock }

// Firewall is the policy of a proxy (quarantine) or a hosted repository
// (upload gate) (internal/vuln, OSV data): the files of a component with a
// malicious-package advisory, or with an advisory rated at least
// BlockSeverityAtLeast ("none", "low", "medium", "high", "critical"; "" is
// "none"), are refused unless the component's name@version matches an
// AllowList entry (an RE2 expression). BlockMalicious nil means true.
// Mode "audit" records instead of refusing ("" is "enforce").
//
// Verify, VerifyAgainst and Namespaces are for hosted repositories only.
// Verify compares uploads with the official distribution, VerifyAgainst
// naming the proxy of the same format to ask; Namespaces (RE2 expressions on
// the component coordinate name) are the only names that may be uploaded.
// A repository has Verify or Namespaces, not both.
type Firewall struct {
	Enabled              bool     `yaml:"enabled" json:"enabled"`
	BlockMalicious       *bool    `yaml:"blockMalicious,omitempty" json:"blockMalicious,omitempty"`
	BlockSeverityAtLeast string   `yaml:"blockSeverityAtLeast,omitempty" json:"blockSeverityAtLeast,omitempty"`
	AllowList            []string `yaml:"allowList,omitempty" json:"allowList,omitempty"`
	Mode                 string   `yaml:"mode,omitempty" json:"mode,omitempty"`
	Verify               bool     `yaml:"verify,omitempty" json:"verify,omitempty"`
	VerifyAgainst        string   `yaml:"verifyAgainst,omitempty" json:"verifyAgainst,omitempty"`
	Namespaces           []string `yaml:"namespaces,omitempty" json:"namespaces,omitempty"`
}

// Audit reports whether the firewall only records what it would refuse.
func (f *Firewall) Audit() bool { return f.Mode == "audit" }

// MalwareBlocked reports whether malicious packages are refused: unless
// blockMalicious is false.
func (f *Firewall) MalwareBlocked() bool { return f.BlockMalicious == nil || *f.BlockMalicious }

// FirewallFormats are the formats with vulnerability data, the keys of
// vuln.Ecosystems (TestFirewallFormats keeps them equal).
var FirewallFormats = map[string]bool{"npm": true, "pypi": true, "maven": true, "go": true, "cargo": true, "nuget": true,
	"rubygems": true, "composer": true, "conan": true, "r": true}

// VerifyFormats are the formats whose uploads can be compared with the
// official distribution (firewall.verify).
var VerifyFormats = map[string]bool{"maven": true, "npm": true, "pypi": true}

// Limits of a firewall's allow list and namespaces.
const (
	MaxFirewallAllowList = 1000
	MaxFirewallEntryLen  = 512
)

var firewallSeverities = map[string]bool{"": true, "none": true, "low": true, "medium": true, "high": true, "critical": true}

// validateFirewall checks r's firewall: a proxy or hosted repository of a
// format with data, a known severity and mode, an allow list and namespaces
// of RE2 expressions within the limits, and the hosted-only fields on a
// hosted repository. A disabled, empty one is accepted on a repository other
// than a proxy (a form sends it). ValidateRepositories checks that
// verifyAgainst names a proxy.
func validateFirewall(r Repository) error {
	f := r.Firewall
	if f == nil {
		return nil
	}
	hostedOnly := f.Verify || f.VerifyAgainst != "" || len(f.Namespaces) > 0
	if r.Type != "proxy" && !f.Enabled && len(f.AllowList) == 0 && f.Mode == "" && !hostedOnly {
		return nil
	}
	switch {
	case r.Type != "proxy" && r.Type != "hosted":
		return fmt.Errorf("repository %q: firewall is only valid for proxy and hosted repositories", r.Name)
	case !FirewallFormats[r.Format]:
		return fmt.Errorf("repository %q: firewall: %s repositories have no vulnerability data (OSV)", r.Name, r.Format)
	case r.Type != "hosted" && hostedOnly:
		return fmt.Errorf("repository %q: firewall.verify, verifyAgainst and namespaces are only valid for hosted repositories", r.Name)
	case !firewallSeverities[f.BlockSeverityAtLeast]:
		return fmt.Errorf("repository %q: firewall.blockSeverityAtLeast must be none, low, medium, high or critical", r.Name)
	case f.Mode != "" && f.Mode != "enforce" && f.Mode != "audit":
		return fmt.Errorf("repository %q: firewall.mode must be \"enforce\" or \"audit\"", r.Name)
	case f.Verify && len(f.Namespaces) > 0:
		return fmt.Errorf("repository %q: firewall: \"verify\" and \"namespaces\" cannot be used together", r.Name)
	case f.Verify && !VerifyFormats[r.Format]:
		return fmt.Errorf("repository %q: firewall.verify is only supported for maven, npm and pypi", r.Name)
	case r.LayoutPolicy == "permissive" && (f.Verify || len(f.Namespaces) > 0):
		// A permissive repository stores paths of no component, which the
		// firewall can neither verify nor place in a namespace.
		return fmt.Errorf("repository %q: firewall.verify and namespaces cannot be used with layoutPolicy \"permissive\"", r.Name)
	}
	if err := validatePatterns(r.Name, "allowList", f.AllowList); err != nil {
		return err
	}
	return validatePatterns(r.Name, "namespaces", f.Namespaces)
}

// validatePatterns checks the firewall list named field of repository name.
func validatePatterns(name, field string, list []string) error {
	if len(list) > MaxFirewallAllowList {
		return fmt.Errorf("repository %q: firewall.%s holds at most %d entries", name, field, MaxFirewallAllowList)
	}
	for _, e := range list {
		if _, err := regexp.Compile(e); err != nil || e == "" || len(e) > MaxFirewallEntryLen {
			return fmt.Errorf("repository %q: firewall.%s: %q is not a regular expression of 1 to %d characters", name, field, e, MaxFirewallEntryLen)
		}
	}
	return nil
}

// IsOnline reports whether the repository serves requests; unset means online.
func (r Repository) IsOnline() bool { return r.Online == nil || *r.Online }

var (
	knownFormats = map[string]bool{"maven": true, "npm": true, "go": true, "pypi": true, "cargo": true, "docker": true, "raw": true, "helm": true, "yum": true, "nuget": true, "apt": true, "composer": true, "conda": true, "rubygems": true, "gitlfs": true, "r": true, "conan": true, "p2": true, "swift": true, "cocoapods": true, "huggingface": true, "terraform": true}
	// aptNameRE is a distribution or component name: path segments, as
	// apt's sources.list takes them ("stable", "bookworm-updates", "main").
	aptNameRE      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*(/[A-Za-z0-9][A-Za-z0-9._+-]*)*$`)
	knownTypes     = map[string]bool{"hosted": true, "proxy": true, "group": true}
	versionPolicys = map[string]bool{"release": true, "snapshot": true, "mixed": true}
	writePolicies  = map[string]bool{"allow": true, "allow_once": true, "deny": true}
)

// Load reads and validates the configuration file at path.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	c, err := Parse(b)
	if err != nil {
		return nil, err
	}
	c.Path = path
	return c, nil
}

// Parse decodes YAML, applies defaults and validates the result.
//
// The repositories section is decoded and validated on its own: once the
// repositories have been imported into the database it is ignored, so a
// problem there must not stop startup. Such a problem is reported in
// RepositoriesErr, and the app decides whether it matters.
func Parse(b []byte) (*Config, error) {
	rest, reposNode, err := splitRepositories(b)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	// Defaults a key's absence sets, where its zero value means something
	// of its own: decoding leaves them unless the key is there.
	c := Config{Cluster: Cluster{RepairRateMiB: 100}}
	if err := decodeStrict(rest, &c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if reposNode != nil {
		c.RepositoriesErr = decodeRepositories(reposNode, &c.Repositories)
	}
	c.Present = topLevelKeys(b)
	if err := c.applyClusterEnv(); err != nil {
		return nil, err
	}
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func decodeStrict(b []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	return dec.Decode(v)
}

// splitRepositories removes the top-level repositories entry from the
// document. It returns the remaining YAML and the entry's value node, or b
// unchanged and nil when there is no such entry.
func splitRepositories(b []byte) ([]byte, *yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, nil, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return b, nil, nil
	}
	m := doc.Content[0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value != "repositories" {
			continue
		}
		value := m.Content[i+1]
		m.Content = append(m.Content[:i:i], m.Content[i+2:]...)
		rest, err := yaml.Marshal(&doc)
		if err != nil {
			return nil, nil, err
		}
		return rest, value, nil
	}
	return b, nil, nil
}

// decodeRepositories decodes the repositories section strictly into out.
func decodeRepositories(n *yaml.Node, out *[]Repository) error {
	b, err := yaml.Marshal(n)
	if err != nil {
		return fmt.Errorf("repositories: %w", err)
	}
	var list []Repository
	if err := decodeStrict(b, &list); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("repositories: %w", err)
	}
	*out = list
	return nil
}

// applyClusterEnv applies ClusterReplicationEnv, ClusterListenEnv and
// RecoveryAtStartEnv; the advertise URL is applyDefaults'.
func (c *Config) applyClusterEnv() error {
	if v := os.Getenv(ClusterReplicationEnv); v != "" {
		on, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("%s must be true or false", ClusterReplicationEnv)
		}
		c.Cluster.Replication = on
	}
	if v := os.Getenv(ClusterListenEnv); v != "" {
		c.Cluster.Listen = v
	}
	if v := os.Getenv(RecoveryAtStartEnv); v != "" {
		on, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("%s must be true or false", RecoveryAtStartEnv)
		}
		c.Recovery.AtStart = on
	}
	return nil
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = ":8081"
	}
	if c.BaseURL == "" {
		c.BaseURL = "http://localhost:8081"
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.DataDir == "" {
		c.DataDir = "/data"
	}
	if c.MaxUploadMiB == 0 {
		c.MaxUploadMiB = 1024
	}
	if c.MetricsFlushSeconds == 0 {
		c.MetricsFlushSeconds = 30
	}
	if c.MemoryLimitMiB == 0 {
		c.MemoryLimitMiB = 80
	}
	if c.S3.Region == "" {
		c.S3.Region = "us-east-1"
	}
	if v := os.Getenv(ClusterAdvertiseURLEnv); v != "" {
		c.Cluster.AdvertiseURL = v
	}
	c.Cluster.AdvertiseURL = strings.TrimRight(c.Cluster.AdvertiseURL, "/")
	if c.Cluster.Listen == "" {
		c.Cluster.Listen = ":8082"
	}
	if c.Cluster.RepairEvery == 0 {
		c.Cluster.RepairEvery = Duration(24 * time.Hour)
	}
	for i := range c.Repositories {
		ApplyRepositoryDefaults(&c.Repositories[i])
	}
}

// MaxCleanupPolicies is how many cleanup policies one repository may have.
const MaxCleanupPolicies = 20

// CleanupPolicyNames returns the cleanup policies applied to r, in order:
// CleanupPolicies when set, else CleanupPolicy alone; nil when none.
func (r Repository) CleanupPolicyNames() []string {
	if len(r.CleanupPolicies) > 0 {
		return r.CleanupPolicies
	}
	if r.CleanupPolicy != "" {
		return []string{r.CleanupPolicy}
	}
	return nil
}

// SetCleanupPolicies sets the cleanup policies of r in their stored form
// (see CleanupPolicies), dropping empty names and repeats.
func (r *Repository) SetCleanupPolicies(names []string) {
	var list []string
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" && !slices.Contains(list, n) {
			list = append(list, n)
		}
	}
	r.CleanupPolicy, r.CleanupPolicies = "", nil
	if len(list) > 0 {
		r.CleanupPolicy = list[0]
	}
	if len(list) > 1 {
		r.CleanupPolicies = list
	}
}

// ApplyRepositoryDefaults fills the zero-valued fields of r with their defaults.
func ApplyRepositoryDefaults(r *Repository) {
	r.SetCleanupPolicies(r.CleanupPolicyNames())
	if r.MetadataMaxAge == 0 {
		r.MetadataMaxAge = Duration(24 * time.Hour)
	}
	if r.ContentMaxAge == 0 {
		r.ContentMaxAge = Never
	}
	if r.NegativeCacheTTL == 0 {
		r.NegativeCacheTTL = Duration(10 * time.Minute)
	}
	if r.Online == nil {
		online := true
		r.Online = &online
	}
	// Non-group repositories default to the "default" blob store; groups have
	// none (they serve from their members).
	if r.Type != "group" && r.BlobStore == "" {
		r.BlobStore = "default"
	}
	if r.Type == "proxy" && r.AutoBlock == nil {
		yes := true
		r.AutoBlock = &yes
	}
	if r.Type == "hosted" {
		if r.WritePolicy == "" {
			r.WritePolicy = "allow_once"
		}
		if r.Format == "maven" && r.VersionPolicy == "" {
			r.VersionPolicy = "release"
		}
		if r.Format == "apt" {
			if r.Distribution == "" {
				r.Distribution = "stable"
			}
			if r.Component == "" {
				r.Component = "main"
			}
		}
	}
}

func (c *Config) validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if c.MetricsFlushSeconds < 1 || c.MetricsFlushSeconds > 3600 {
		add("metricsFlushSeconds must be between 1 and 3600")
	}
	if c.Database.MaxConns < 0 || c.Database.MaxConns > 1000 {
		add("database.maxConns must be between 1 and 1000 (0: the default)")
	}
	if c.TaskRunTimeoutHours < 0 || c.TaskRunTimeoutHours > 720 {
		add("taskRunTimeoutHours must be between 1 and 720 (0: the default, 6)")
	}
	if !s3RegionRE.MatchString(c.S3.Region) {
		add("s3.region must be a region name such as us-east-1")
	}
	if c.S3.Listen != "" && c.S3.Listen == c.Listen {
		add("s3.listen must differ from listen")
	}
	if c.Cluster.Replication {
		errs = append(errs, c.Cluster.validate())
		if c.Cluster.Listen == c.Listen || c.Cluster.Listen == c.S3.Listen {
			add("cluster.listen must differ from listen and s3.listen")
		}
	}
	// baseURL and maxUploadMiB are import-only (plan 12): a problem is
	// reported in SettingsErr and only matters before the first import.
	var serrs []error
	if c.MaxUploadMiB < 0 || c.MaxUploadMiB > 1<<20 {
		serrs = append(serrs, errors.New("maxUploadMiB must be between 1 and 1048576"))
	}
	if err := ValidateBaseURL(c.BaseURL); err != nil {
		serrs = append(serrs, err)
	}
	c.SettingsErr = errors.Join(serrs...)

	// The repositories section is reported separately (see Parse).
	if c.RepositoriesErr == nil {
		// The section is only used for the one-time import, which creates
		// new rows: each definition gets the create-time checks too.
		var rerrs []error
		for _, r := range c.Repositories {
			rerrs = append(rerrs, ValidateDefinition(r))
		}
		c.RepositoriesErr = errors.Join(append(rerrs, ValidateRepositories(c.Repositories))...)
	}

	// Users and roles only matter until they are imported into the database
	// (plan 12), so their problems are reported in AccessErr, like
	// repositories, and the app decides whether they matter.
	c.AccessErr = ValidateAccess(c.Users, c.Roles)
	return errors.Join(errs...)
}

// validate checks a section with replication on. advertiseURL follows the
// rules of baseURL (peers' URLs are built by appending paths to it) and names
// a host. The error does not repeat it: it may hold a password.
func (c Cluster) validate() error {
	var errs []error
	if c.AdvertiseURL == "" {
		errs = append(errs, errors.New("cluster.advertiseURL is required with cluster.replication"))
	} else if u, err := url.Parse(c.AdvertiseURL); err != nil || u.Hostname() == "" || ValidateBaseURL(c.AdvertiseURL) != nil {
		errs = append(errs, errors.New("cluster.advertiseURL must be an absolute http(s) URL with a host name, without user info, query or fragment"))
	}
	if (c.TLS.CertFile == "") != (c.TLS.KeyFile == "") {
		errs = append(errs, errors.New("cluster.tls.certFile and cluster.tls.keyFile must be set together"))
	}
	if c.RepairEvery <= 0 {
		errs = append(errs, errors.New("cluster.repairEvery must be a positive duration"))
	}
	if c.RepairRateMiB < 0 {
		errs = append(errs, errors.New("cluster.repairRateMiB must not be negative"))
	}
	return errors.Join(errs...)
}

var s3RegionRE = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// ValidateBaseURL checks a baseURL: an absolute http(s) URL without user
// info, query or fragment. Clients get it as the prefix of every npm, PyPI
// and Cargo URL, so user info would hand its credentials to all of them, and
// a '?' or '#' (even with nothing after it) would cut every URL built on it
// (QA N-24). The error does not repeat the value: it may hold a password.
func ValidateBaseURL(v string) error {
	if u, err := url.Parse(v); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || strings.ContainsAny(v, "?#") {
		return errors.New("baseURL must be an absolute http(s) URL without user info, query or fragment")
	}
	return nil
}

// ValidateAccess checks the users and roles sections. A role's write entries
// may name repositories that exist only in the metadata database, so they
// are not checked here (plan 9 Decision 2).
func ValidateAccess(list []User, roles map[string]Role) error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	users := map[string]bool{}
	for _, u := range list {
		if u.Name == "" || users[u.Name] {
			add("invalid or duplicate user name %q", u.Name)
			continue
		}
		users[u.Name] = true
		if u.PasswordHash == "" {
			add("user %q: passwordHash is required", u.Name)
		}
		for _, role := range u.Roles {
			if _, ok := roles[role]; !ok && role != "admin" {
				add("user %q: unknown role %q", u.Name, role)
			}
		}
	}
	return errors.Join(errs...)
}

// durationFields lists the cache durations of r with their config names.
func durationFields(r *Repository) []namedDuration {
	return []namedDuration{
		{"metadataMaxAge", &r.MetadataMaxAge},
		{"contentMaxAge", &r.ContentMaxAge},
		{"negativeCacheTTL", &r.NegativeCacheTTL},
	}
}

type namedDuration struct {
	name string
	d    *Duration
}

// ValidateDefinition checks the rules that apply only to a definition being
// created or updated (API/UI, or the one-time import of the config file): no
// negative duration other than "-1" (never), no group member listed twice,
// no remote (or remoteAuth) except on a proxy and no versionPolicy on a
// group (QA L-9), no remote host that is not ASCII, which remote fetches
// refuse, and signing and GPG keys that pgp reads. Rows that older builds
// stored are not held to them; the app loads those through NormalizeStored
// instead (final review C1).
func ValidateDefinition(r Repository) error {
	var errs []error
	// Keys are checked here and not in ValidateRepositories: a stored key
	// that expired since, or that this version no longer accepts, must not
	// stop the start (the app warns and publishing fails).
	if r.SigningKey != "" {
		if _, err := pgp.ParsePrivateKey(r.SigningKey); err != nil {
			errs = append(errs, fmt.Errorf("repository %q: signingKey: %w", r.Name, err))
		}
	}
	if r.GPGPublicKey != "" {
		if _, err := pgp.PublicKeyID(r.GPGPublicKey); err != nil {
			errs = append(errs, fmt.Errorf("repository %q: gpgPublicKey: %w", r.Name, err))
		}
	}
	if r.Type != "proxy" && (r.Remote != "" || r.RemoteAuth != nil) {
		errs = append(errs, fmt.Errorf("repository %q: remote and remoteAuth are only valid for proxy repositories", r.Name))
	}
	if u, err := url.Parse(r.Remote); r.Type == "proxy" && err == nil && strings.ContainsFunc(u.Hostname(), func(c rune) bool { return c >= 0x80 }) {
		errs = append(errs, fmt.Errorf("repository %q: remote host %q is not ASCII; use its punycode form (xn--...)", r.Name, u.Hostname()))
	}
	if r.Type == "group" && r.VersionPolicy != "" {
		errs = append(errs, fmt.Errorf("repository %q: versionPolicy is not valid for group repositories", r.Name))
	}
	if r.Type != "proxy" && r.RoutingRule != "" {
		errs = append(errs, fmt.Errorf("repository %q: routingRule is only valid for proxy repositories", r.Name))
	}
	if err := validateFirewall(r); err != nil {
		errs = append(errs, err)
	}
	switch {
	case r.Evaluation != "" && r.Evaluation != "enabled" && r.Evaluation != "disabled":
		errs = append(errs, fmt.Errorf("repository %q: evaluation must be \"enabled\", \"disabled\" or empty (the vulnerability settings decide)", r.Name))
	case r.Evaluation != "" && r.Type == "group":
		errs = append(errs, fmt.Errorf("repository %q: evaluation is not valid for group repositories: set it on their members", r.Name))
	case r.Evaluation == "enabled" && !FirewallFormats[r.Format]:
		errs = append(errs, fmt.Errorf("repository %q: evaluation: %s repositories have no vulnerability data (OSV)", r.Name, r.Format))
	}
	if (r.Component != "" || r.SigningKey != "") && (r.Format != "apt" || r.Type != "hosted") {
		errs = append(errs, fmt.Errorf("repository %q: component and signingKey are only valid for apt hosted repositories", r.Name))
	}
	if r.Distribution != "" && (r.Format != "apt" || r.Type == "group") {
		errs = append(errs, fmt.Errorf("repository %q: distribution is only valid for apt hosted and proxy repositories", r.Name))
	}
	if r.MergeMembers && (r.Type != "group" || !slices.Contains([]string{"npm", "pypi", "r", "conda", "yum"}, r.Format)) {
		errs = append(errs, fmt.Errorf("repository %q: mergeMembers is only valid for npm, pypi, r, conda and yum groups", r.Name))
	}
	if (r.Flat || r.EnforceDistribution) && (r.Format != "apt" || r.Type != "proxy") {
		errs = append(errs, fmt.Errorf("repository %q: flat and enforceDistribution are only valid for apt proxy repositories", r.Name))
	}
	if r.EnforceDistribution && r.Distribution == "" {
		errs = append(errs, fmt.Errorf("repository %q: enforceDistribution needs a distribution", r.Name))
	}
	for _, f := range []struct{ name, v string }{{"distribution", r.Distribution}, {"component", r.Component}} {
		if f.v != "" && !aptNameRE.MatchString(f.v) {
			errs = append(errs, fmt.Errorf("repository %q: %s %q: use letters, digits, '.', '_', '+' and '-'", r.Name, f.name, f.v))
		}
	}
	if k := r.Nexus; k.IndexType != "" && k.IndexType != "HUB" && k.IndexType != "REGISTRY" ||
		k.DeployPolicy != "" && k.DeployPolicy != "STRICT" && k.DeployPolicy != "PERMISSIVE" ||
		k.QueryCacheItemMaxAge != nil && *k.QueryCacheItemMaxAge < 0 {
		errs = append(errs, fmt.Errorf("repository %q: nexus: indexType is HUB or REGISTRY, deployPolicy STRICT or PERMISSIVE, queryCacheItemMaxAge not negative", r.Name))
	}
	if r.ContentDisposition != "" {
		switch {
		case r.ContentDisposition != "inline" && r.ContentDisposition != "attachment":
			errs = append(errs, fmt.Errorf("repository %q: contentDisposition must be \"inline\" or \"attachment\"", r.Name))
		case r.Format == "maven" && r.Type == "group":
			errs = append(errs, fmt.Errorf("repository %q: contentDisposition is not valid for maven group repositories", r.Name))
		case r.Format != "raw" && r.Format != "gitlfs" && r.Format != "maven":
			errs = append(errs, fmt.Errorf("repository %q: contentDisposition is only valid for raw, gitlfs and maven repositories", r.Name))
		}
	}
	switch {
	case r.LayoutPolicy == "":
	case r.Format != "maven" || r.Type == "group":
		errs = append(errs, fmt.Errorf("repository %q: layoutPolicy is only valid for maven hosted and proxy repositories", r.Name))
	case r.LayoutPolicy != "strict" && r.LayoutPolicy != "permissive":
		errs = append(errs, fmt.Errorf("repository %q: layoutPolicy must be \"strict\" or \"permissive\"", r.Name))
	}
	if r.Type != "proxy" && (r.Blocked || (r.AutoBlock != nil && !*r.AutoBlock)) {
		errs = append(errs, fmt.Errorf("repository %q: blocked and autoBlock are only valid for proxy repositories", r.Name))
	}
	for _, f := range durationFields(&r) {
		if *f.d < 0 && *f.d != Never && *f.d != Zero {
			errs = append(errs, fmt.Errorf("repository %q: %s %q must not be negative (use \"-1\" for never)", r.Name, f.name, f.d.Text()))
		}
	}
	if r.GPGPublicKey != "" && (r.Format != "terraform" || r.Type != "hosted") {
		errs = append(errs, fmt.Errorf("repository %q: gpgPublicKey is only valid for terraform hosted repositories", r.Name))
	}
	seen := map[string]bool{}
	for _, m := range r.Members {
		if seen[m] {
			errs = append(errs, fmt.Errorf("repository %q: duplicate member %q", r.Name, m))
			continue
		}
		seen[m] = true
	}
	if err := validateReplication(r); err != nil {
		errs = append(errs, err)
	}
	if err := validateConnection(r); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// NormalizeStored makes a stored definition that an older build accepted
// usable: a negative duration other than "-1" becomes 0, which caches
// nothing as Zero does (as those builds behaved), a
// group member listed twice is kept once, and a remote outside a proxy or a
// group's versionPolicy (both unused) is dropped. It returns one note per
// change for the caller's warning; the stored row is not rewritten.
func NormalizeStored(r *Repository) []string {
	var notes []string
	if r.Type != "proxy" && (r.Remote != "" || r.RemoteAuth != nil) {
		notes = append(notes, "remote ignored: only proxy repositories have one")
		r.Remote, r.RemoteAuth = "", nil
	}
	if r.Type == "group" && r.VersionPolicy != "" {
		notes = append(notes, fmt.Sprintf("versionPolicy %q ignored: groups have none", r.VersionPolicy))
		r.VersionPolicy = ""
	}
	for _, f := range durationFields(r) {
		if *f.d < 0 && *f.d != Never && *f.d != Zero {
			notes = append(notes, fmt.Sprintf("%s %q is negative, treated as 0 (no caching)", f.name, f.d.Text()))
			*f.d = 0 // Off, as Zero
		}
	}
	if len(r.Members) > 1 {
		seen := map[string]bool{}
		out := make([]string, 0, len(r.Members))
		for _, m := range r.Members {
			if seen[m] {
				notes = append(notes, fmt.Sprintf("duplicate member %q ignored", m))
				continue
			}
			seen[m] = true
			out = append(out, m)
		}
		r.Members = out
	}
	return notes
}

// ValidateRepositories checks a complete list of repository definitions,
// defaults already applied. The result joins one error per problem (it
// implements Unwrap() []error), in list order; nil means the list is valid.
func ValidateRepositories(list []Repository) error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	repos := map[string]*Repository{}
	var order []*Repository
	for i := range list {
		r := &list[i]
		if r.Name == "" || strings.ContainsAny(r.Name, "/ \\") {
			add("invalid repository name %q", r.Name)
			continue
		}
		if repos[r.Name] != nil {
			add("duplicate repository name %q", r.Name)
			continue
		}
		repos[r.Name] = r
		order = append(order, r)
		if !knownFormats[r.Format] {
			add("repository %q: unknown format %q", r.Name, r.Format)
		}
		if !knownTypes[r.Type] {
			add("repository %q: unknown type %q", r.Name, r.Type)
		}
		if r.Type == "proxy" {
			if u, err := url.Parse(r.Remote); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				add("repository %q: proxy needs an http(s) remote", r.Name)
			}
		}
		if r.Type == "group" && len(r.Members) == 0 {
			add("repository %q: group needs members", r.Name)
		}
		if r.Type != "group" && (len(r.Members) > 0 || r.WriteMember != "") {
			add("repository %q: members/writeMember are only valid for groups", r.Name)
		}
		if r.Type == "group" && r.BlobStore != "" {
			add("repository %q: groups have no blob store", r.Name)
		}
		if r.VersionPolicy != "" {
			if r.Format != "maven" {
				add("repository %q: versionPolicy is only valid for maven", r.Name)
			} else if !versionPolicys[r.VersionPolicy] {
				add("repository %q: unknown versionPolicy %q", r.Name, r.VersionPolicy)
			}
		}
		if r.WritePolicy != "" && !writePolicies[r.WritePolicy] {
			add("repository %q: unknown writePolicy %q", r.Name, r.WritePolicy)
		}
		if r.Depth != 0 {
			if r.Format != "yum" || r.Type != "hosted" {
				add("repository %q: depth is only valid for yum hosted repositories", r.Name)
			} else if r.Depth < 0 || r.Depth > 5 {
				add("repository %q: depth must be 0 to 5", r.Name)
			}
		}
		if names := r.CleanupPolicyNames(); len(names) > 0 {
			switch {
			case len(names) > MaxCleanupPolicies:
				add("repository %q: at most %d cleanup policies", r.Name, MaxCleanupPolicies)
			case r.Type != "hosted" && r.Type != "proxy":
				add("repository %q: cleanupPolicy is only valid for hosted and proxy repositories", r.Name)
			case r.Format == "cargo" && r.Type == "hosted":
				add("repository %q: cleanup is not supported for cargo hosted repositories (yank crates, or delete versions in the web UI)", r.Name)
			case r.Format == "docker":
				add("repository %q: cleanup is not supported for docker repositories (delete manifests in the web UI or with the registry API)", r.Name)
			}
		}
		if r.Format == "gitlfs" && r.Type != "hosted" {
			add("repository %q: gitlfs supports hosted repositories only", r.Name)
		}
		if r.Format == "p2" && r.Type == "hosted" {
			add("repository %q: p2 supports proxy and group repositories only", r.Name)
		}
		if r.Format == "cocoapods" && r.Type != "proxy" {
			add("repository %q: cocoapods supports proxy repositories only", r.Name)
		}
		if r.Format == "huggingface" && r.Type != "proxy" {
			add("repository %q: huggingface supports proxy repositories only", r.Name)
		}
	}

	for _, r := range order {
		if f := r.Firewall; f != nil && f.VerifyAgainst != "" {
			if p := repos[f.VerifyAgainst]; p == nil || p.Type != "proxy" || p.Format != r.Format {
				add("repository %q: firewall.verifyAgainst %q must be a %s proxy repository", r.Name, f.VerifyAgainst, r.Format)
			}
		}
		if r.Type != "group" {
			continue
		}
		for _, m := range r.Members {
			mr := repos[m]
			switch {
			case mr == nil:
				add("repository %q: unknown member %q", r.Name, m)
			case mr.Format != r.Format:
				add("repository %q: member %q has format %s", r.Name, m, mr.Format)
			}
		}
		if r.WriteMember != "" {
			mr := repos[r.WriteMember]
			if mr == nil || mr.Type != "hosted" || !contains(r.Members, r.WriteMember) {
				add("repository %q: writeMember %q must be a hosted member", r.Name, r.WriteMember)
			}
		}
	}
	if name := findCycle(repos); name != "" {
		add("group cycle involving repository %q", name)
	}
	return errors.Join(errs...)
}

// findCycle returns the name of a group that is part of a membership cycle, or "".
func findCycle(repos map[string]*Repository) string {
	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	var visit func(name string) string
	visit = func(name string) string {
		switch state[name] {
		case visiting:
			return name
		case done:
			return ""
		}
		state[name] = visiting
		if r := repos[name]; r != nil {
			for _, m := range r.Members {
				if c := visit(m); c != "" {
					return c
				}
			}
		}
		state[name] = done
		return ""
	}
	for name := range repos {
		if c := visit(name); c != "" {
			return c
		}
	}
	return ""
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// topLevelKeys returns the keys of the document's top-level mapping.
func topLevelKeys(b []byte) map[string]bool {
	keys := map[string]bool{}
	var doc yaml.Node
	if yaml.Unmarshal(b, &doc) != nil || doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return keys
	}
	m := doc.Content[0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		keys[m.Content[i].Value] = true
	}
	return keys
}

// AccessKeys are the top-level keys imported into the database once
// (plan 12) and ignored afterwards.
var AccessKeys = []string{"users", "roles", "anonymousRead", "baseURL", "maxUploadMiB", "routingRules", "contentSelectors"}
