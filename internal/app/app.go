// Package app wires the Command Center components together.
package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"commandcenter/internal/auth"
	"commandcenter/internal/blob"
	"commandcenter/internal/cleanup"
	"commandcenter/internal/cluster"
	"commandcenter/internal/config"
	"commandcenter/internal/events"
	"commandcenter/internal/format/apt"
	"commandcenter/internal/format/cargo"
	"commandcenter/internal/format/cocoapods"
	"commandcenter/internal/format/composer"
	"commandcenter/internal/format/conan"
	"commandcenter/internal/format/conda"
	"commandcenter/internal/format/docker"
	"commandcenter/internal/format/gitlfs"
	"commandcenter/internal/format/golang"
	"commandcenter/internal/format/helm"
	"commandcenter/internal/format/huggingface"
	"commandcenter/internal/format/maven"
	"commandcenter/internal/format/npm"
	"commandcenter/internal/format/nuget"
	"commandcenter/internal/format/p2"
	"commandcenter/internal/format/pypi"
	"commandcenter/internal/format/r"
	"commandcenter/internal/format/raw"
	"commandcenter/internal/format/rubygems"
	"commandcenter/internal/format/swift"
	"commandcenter/internal/format/terraform"
	"commandcenter/internal/format/yum"
	"commandcenter/internal/logring"
	"commandcenter/internal/logsafe"
	"commandcenter/internal/mail"
	"commandcenter/internal/meta"
	"commandcenter/internal/metrics"
	"commandcenter/internal/nexusapi"
	"commandcenter/internal/pgp"
	"commandcenter/internal/proxy"
	pullrepl "commandcenter/internal/replication"
	"commandcenter/internal/repo"
	"commandcenter/internal/resolve"
	"commandcenter/internal/s3api"
	"commandcenter/internal/server"
	"commandcenter/internal/sysinfo"
	"commandcenter/internal/tasks"
	"commandcenter/internal/transfer"
	"commandcenter/internal/ui"
	"commandcenter/internal/upstream"
	"commandcenter/internal/vuln"
	"commandcenter/internal/webhook"
)

type App struct {
	Config   *config.Config
	DB       *meta.DB
	Store    *repo.Store
	Auth     *auth.Authenticator
	Registry *repo.Registry
	Handler  http.Handler
	S3       http.Handler // the S3-compatible API (s3api.Handler), served on Config.S3.Listen; nil while that is empty
	// Internal is the API the replicas call each other on (cluster.NewServer),
	// served on Config.Cluster.Listen; nil without cluster.replication.
	Internal http.Handler
	Metrics  *metrics.Recorder // download and request counters; flushed by Serve
	Mail     *mail.Sender      // failure and test e-mail; Close drains its queue
	Events   *events.Recorder  // activity events; written by a goroutine that Close stops
	Deleters *cleanup.Registry // per-format component deleters used by cleanup
	// DockerKey signs the Docker registry's and Conan's bearer tokens: the
	// key every node shares (meta.DB.TokenKey).
	DockerKey []byte
	Tasks     *tasks.Service      // scheduled tasks; the scheduler runs while Serve does
	Webhooks  *webhook.Dispatcher // webhook deliveries, sent while Serve runs; Close stops it before the database closes
	Vuln      *vuln.Service       // vulnerability data and the firewall; Close waits for its index build
	UI        *ui.UI              // the web UI: RefreshUsage runs on the leader while Serve does (usageLoop); the CLI's configuration export and apply (confcode.go)
	// Node is this process's id in the nodes table (hostname-xxxx, new for
	// every start), in every log record ("node") and in the metrics.
	Node   string
	member *meta.Member // the node's registration: Join (AsServer, or Serve) until Serve returns
	repl   *replication // this node's replica of the file blob stores; nil without cluster.replication
	repair *repairer    // fills and cleans repl's disk while Serve runs; nil without cluster.replication
	log    *slog.Logger

	// syncNodes's requests waiting for answers, by id, and answerSync's
	// in progress (nodesync.go).
	syncMu      sync.Mutex
	syncWait    map[string]chan string
	syncAnswers sync.Once
	syncing     sync.Map
}

// Version is reported by the UI; cmd/commandcenter sets it before New.
var Version = "dev"

// maxConcurrentFetches bounds simultaneous remote downloads (spec §7).
const maxConcurrentFetches = 32

// maxConns bounds the connections served at once. When it is reached,
// server.LimitConns closes an idle or slow-header one to make room; only
// while all serve requests do new ones wait in the listen backlog. Measured,
// a connection costs 14-25 KiB (idle, sending headers, or stalled in a body)
// plus about 1.6 times the header bytes it sent, at most ~40 KiB with
// maxHeaderBytes: 1024 stay within ~40 MiB of the 80 MiB GOMEMLIMIT.
const maxConns = 1024

// socketCost is what a connection can hold outside Go: the kernel's receive
// buffer (net.ipv4.tcp_rmem, 128 KiB by default) with what a client sent and
// nobody read, say an upload refused before its body is read, which net/http
// keeps for 500 ms. The kernel charges it to the container, and GOMEMLIMIT
// does not see it: 1024 such connections killed a 128 MiB container.
const socketCost = 160 << 10

// minConns is the fewest connections connLimit allows, however small the
// container.
const minConns = 64

// connLimit is how many connections fit in a container limit (bytes; 0: none)
// beside the Go heap's limit goLimit: maxConns, or what the difference holds
// when that is less. A goLimit that leaves nothing (GOMEMLIMIT unset, or above
// the limit) leaves a third of the limit.
func connLimit(limit, goLimit int64) int {
	if limit <= 0 {
		return maxConns
	}
	spare := limit - goLimit
	if spare < limit/3 {
		spare = limit / 3
	}
	return int(min(max(spare/socketCost, minConns), maxConns))
}

// maxHeaderBytes bounds a request's headers (431 above it). Go's default of
// 1 MiB lets one connection cost ~1.5 MiB while it sends them.
const maxHeaderBytes = 16 << 10

// Option adjusts how New builds the App.
type Option func(*options)

type options struct {
	logs     *logring.Ring
	logLevel *slog.LevelVar
	audit    *slog.Logger
	serve    bool
}

// AsServer registers the process as a node in New, right after the
// database upgrade and before anything starts (the webhook poller among
// them), beside the other servers on the database (high availability).
// The serve command passes it; Serve
// registers when New did not, and the CLI commands that run beside a
// server do not register.
func AsServer() Option { return func(o *options) { o.serve = true } }

// WithLogLevel lets the UI's logging API change level, the root logger's
// level, at run time.
func WithLogLevel(level *slog.LevelVar) Option { return func(o *options) { o.logLevel = level } }

// WithAuditLog writes one record per activity event to audit (events.Recorder.Audit):
// a logger of its own, so that neither the log level nor the log ring touches them.
func WithAuditLog(audit *slog.Logger) Option { return func(o *options) { o.audit = audit } }

// WithLogRing serves the log viewer from ring, which the caller's logger feeds
// (see logring.NewHandler).
func WithLogRing(ring *logring.Ring) Option { return func(o *options) { o.logs = ring } }

func New(cfg *config.Config, log *slog.Logger, opts ...Option) (*App, error) {
	var o options
	for _, f := range opts {
		f(&o)
	}
	node := meta.NewNodeID()
	log = log.With("node", node)
	db, err := OpenDB(cfg)
	if err != nil {
		return nil, err
	}
	key, err := useSecretKey(cfg, log, db)
	if err != nil {
		db.Close()
		return nil, err
	}
	// Replication: the key and the replica id first, then the node joins
	// (a replica is held by a live node) and registers the replica, then
	// the stores open replicated.
	var repl *replication
	var peers blob.Peers // nil (not a nil *replication): stores open as before
	if cfg.Cluster.Replication {
		if repl, err = newReplication(cfg, db, node, key, log); err != nil {
			db.Close()
			return nil, err
		}
		peers = repl
	}
	var member *meta.Member
	if o.serve {
		if member, err = join(context.Background(), db, node, log); err != nil {
			db.Close()
			return nil, err
		}
	} // db.Close leaves the registry on the error returns below
	fail := func(err error) (*App, error) {
		if repl != nil && member != nil { // the replica stays free for the node that should have it
			member.Leave(context.Background())
		}
		db.Close()
		return nil, err
	}
	if repl != nil {
		if member != nil {
			err = repl.register(context.Background())
		} else { // a CLI command beside the node serving this replica
			err = repl.refresh(context.Background())
		}
		if err != nil {
			return fail(err)
		}
	}
	blobs, unopened, err := openBlobStores(cfg, db, peers, log)
	if err != nil {
		return fail(err)
	}
	a, err := build(cfg, log, blobs, repl, db, o, node)
	if err != nil {
		return fail(err)
	}
	for name, err := range unopened {
		a.Store.SetUnopened(name, err)
	}
	a.member = member
	if repl != nil {
		a.repl = repl
		a.repair = newRepairer(a, repl)
		// The requests of an upload session another replica holds go there,
		// and the ones forwarded here reach the handler the client called.
		a.Handler = repl.forwarder("public", cluster.DockerSessionOf, a.Handler)
		apis := map[string]http.Handler{"public": a.Handler}
		if a.S3 != nil {
			a.S3 = repl.forwarder("s3", cluster.S3SessionOf, a.S3)
			apis["s3"] = a.S3
		}
		a.Internal = repl.handler(a.Store, cluster.ForwardTarget(apis))
		a.UI.Replication = replicationAdmin{a}
		a.UI.BlobReplica = replicationAdmin{a}
		a.Tasks.BlobReplica = replicationAdmin{a}
		repl.start()
	}
	return a, nil
}

// join registers the process as node in the nodes table (meta.Join).
func join(ctx context.Context, db *meta.DB, node string, log *slog.Logger) (*meta.Member, error) {
	host, _ := os.Hostname()
	return db.Join(ctx, node, host, Version, log)
}

// databaseEnv holds the URL of the PostgreSQL metadata database, so that it
// can come from a Kubernetes Secret; database.url in the config file gives
// it instead. One of them is required.
const databaseEnv = "COMMANDCENTER_DATABASE_URL"

// OpenDB opens the metadata database, PostgreSQL at the URL in
// COMMANDCENTER_DATABASE_URL or database.url. Every command that uses the
// database opens it here.
// The URL is never logged or put in an error: it may hold a password.
func OpenDB(cfg *config.Config) (*meta.DB, error) {
	url := os.Getenv(databaseEnv)
	src := databaseEnv
	switch {
	case url != "" && cfg.Database.URL != "":
		return nil, fmt.Errorf("set %s or database.url, not both", databaseEnv)
	case url == "":
		url, src = cfg.Database.URL, "database.url"
	}
	if url == "" {
		return nil, errors.New("no database configured: set database.url (or " + databaseEnv + ") to a PostgreSQL URL")
	}
	if !meta.IsPostgresURL(url) {
		return nil, fmt.Errorf("%s must be a postgres:// or postgresql:// URL", src)
	}
	db, err := meta.Open(url)
	if err != nil {
		return nil, fmt.Errorf("open metadata db: %w", err)
	}
	if n := cfg.Database.MaxConns; n > 0 {
		db.SetMaxOpenConns(n)
	}
	return db, nil
}

// secretKeyEnv holds the key that encrypts the stored secrets; secretKeyFile
// in the config file names a file holding it instead (QA N-29).
const secretKeyEnv = "COMMANDCENTER_SECRET_KEY"

// useSecretKey gives db the secret key, if one is configured, checks that
// it is the key the database was started with (the same on every node,
// meta.DB.CheckSecretKey) and seals the secrets still stored in
// plain text. Without a key secrets stay plain text, as before, and one
// warning says so. The key is never logged; it is returned (nil if none).
func useSecretKey(cfg *config.Config, log *slog.Logger, db *meta.DB) ([]byte, error) {
	key, err := secretKey(cfg)
	if err != nil {
		return nil, err
	}
	if key != nil {
		if err := db.SetSecretKey(key); err != nil {
			return nil, err
		}
	}
	if err := db.CheckSecretKey(context.Background()); err != nil {
		return nil, err
	}
	if key == nil {
		log.Warn("no secret key is configured: the SMTP password, the LDAP bind password, proxy remoteAuth " +
			"credentials and the key that signs Docker and Conan tokens are stored in the database in plain text; set " +
			secretKeyEnv + " or secretKeyFile to encrypt them")
		return nil, nil
	}
	n, err := db.SealSecrets(context.Background())
	if err != nil {
		return nil, fmt.Errorf("stored secrets: %w", err)
	}
	if n > 0 {
		log.Info("encrypted the stored secrets that were plain text", "rows", n)
	}
	return key, nil
}

// tokenKey returns the key that signs the Docker and Conan bearer tokens:
// the one stored for every node, so a token one node issued verifies on
// another.
func tokenKey(db *meta.DB) ([]byte, error) {
	key, err := db.TokenKey(context.Background())
	if err != nil {
		return nil, fmt.Errorf("registry token key: %w", err)
	}
	return key, nil
}

// secretKey returns the key in COMMANDCENTER_SECRET_KEY or in the file
// secretKeyFile names, or nil when neither is set.
func secretKey(cfg *config.Config) ([]byte, error) {
	val := os.Getenv(secretKeyEnv)
	switch {
	case val != "" && cfg.SecretKeyFile != "":
		return nil, fmt.Errorf("set %s or secretKeyFile, not both", secretKeyEnv)
	case cfg.SecretKeyFile != "":
		return readSecretKey(cfg.SecretKeyFile, "secretKeyFile")
	case val == "":
		return nil, nil
	}
	return decodeSecretKey(val, secretKeyEnv)
}

// readSecretKey reads the key in the file at path, which the setting or flag
// name gives.
func readSecretKey(path, name string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		// Without the path: it is the key itself when that was given
		// here by mistake instead of the file holding it.
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return nil, fmt.Errorf("%s: cannot read the file it names: %w", name, err)
	}
	return decodeSecretKey(string(b), name+" "+path)
}

// decodeSecretKey decodes the key val holds; src says where val is from.
func decodeSecretKey(val, src string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(val))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("%s must hold 32 random bytes in base64 (make them with: head -c 32 /dev/urandom | base64)", src)
	}
	return key, nil
}

// RotateSecretKey seals the stored secrets with the key in newKeyFile (the
// -new-key-file of "secret-key rotate") instead of the configured one, as
// meta.DB.RotateSecretKey does, and returns how many had the configured key
// and how many were plain text. The server must be stopped meanwhile and
// started with the new key afterwards: it keeps the key it started with.
func RotateSecretKey(cfg *config.Config, newKeyFile string) (resealed, plain int, err error) {
	newKey, err := readSecretKey(newKeyFile, "-new-key-file")
	if err != nil {
		return 0, 0, err
	}
	key, err := secretKey(cfg)
	if err != nil {
		return 0, 0, err
	}
	db, err := OpenDB(cfg)
	if err != nil {
		return 0, 0, err
	}
	defer db.Close()
	if key != nil {
		if err := db.SetSecretKey(key); err != nil {
			return 0, 0, err
		}
	}
	resealed, plain, err = db.RotateSecretKey(context.Background(), newKey)
	if err != nil {
		return 0, 0, fmt.Errorf("stored secrets (nothing was changed): %w", err)
	}
	return resealed, plain, nil
}

// openBlobStores seeds the default blob store (its tree stays at
// <dataDir>/blobs, so nothing moves; its row's path is refreshed to the
// current dataDir) and opens every stored store at repo.StoreRoot, returning
// the name→store map used for routing and garbage collection. The default
// store is always present. Any other store that does not open is logged and
// returned in unopened instead, so the node starts: its repositories answer
// 503, and the store opens on a later SyncStores once it can. With peers
// (replication) the file stores open replicated.
func openBlobStores(cfg *config.Config, db *meta.DB, peers blob.Peers, log *slog.Logger) (stores map[string]*blob.Store, unopened map[string]error, err error) {
	ctx := context.Background()
	if err := db.SeedBlobStore(ctx, repo.DefaultStore, cfg.DataDir); err != nil {
		return nil, nil, fmt.Errorf("seed default blob store: %w", err)
	}
	rows, err := db.ListBlobStores(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list blob stores: %w", err)
	}
	stores = make(map[string]*blob.Store, len(rows))
	unopened = map[string]error{}
	failed := func(bs meta.BlobStore, err error) error {
		err = fmt.Errorf("open blob store %q at %s: %w", bs.Name, repo.StoreRoot(cfg.DataDir, bs), err)
		if bs.Name == repo.DefaultStore {
			return err
		}
		log.Error("a blob store did not open: its repositories answer 503 until it does (retried every few seconds)", "err", logsafe.Err(err))
		unopened[bs.Name] = err
		return nil
	}
	var groups []meta.BlobStore // opened once their members are
	for _, bs := range rows {
		if bs.Type == meta.BlobStoreGroup {
			groups = append(groups, bs)
			continue
		}
		s, err := repo.OpenStoreWith(cfg.DataDir, bs, peers)
		if err != nil {
			if err := failed(bs, err); err != nil {
				return nil, nil, err
			}
			continue
		}
		stores[bs.Name] = s
	}
	for _, bs := range groups {
		s, err := repo.OpenGroup(cfg.DataDir, bs, func(name string) *blob.Store { return stores[name] })
		if err != nil {
			failed(bs, err) // a group is never the default store
			continue
		}
		stores[bs.Name] = s
	}
	if stores[repo.DefaultStore] == nil { // defensive: the seed guarantees it
		s, err := repo.OpenStoreWith(cfg.DataDir, meta.BlobStore{Name: repo.DefaultStore}, peers)
		if err != nil {
			return nil, nil, fmt.Errorf("open default blob store: %w", err)
		}
		stores[repo.DefaultStore] = s
	}
	return stores, unopened, nil
}

// build wires the components over the opened blob stores; repl is nil
// without replication.
func build(cfg *config.Config, log *slog.Logger, blobs map[string]*blob.Store, repl *replication, db *meta.DB, o options, node string) (*App, error) {
	hasStore := func(name string) bool { return blobs[name] != nil } // before the map is shared
	defs, imported, err := loadRepositories(cfg, log, db, hasStore)
	if err != nil {
		return nil, err
	}
	store := &repo.Store{Blobs: blobs, DB: db, Now: time.Now}
	if repl != nil {
		store.Peers = repl // the file stores another node creates open replicated too
		repl.store = store // its hourly pass sweeps their tmp/
		store.WatchSessions(sessionRegistry{repl})
	}
	// Every commit of content rows is journaled into its blob store, from
	// the first write on (before anything that writes starts).
	store.Journal = repo.NewJournal(store, node, log)
	db.OnCommit = store.Journal.Record
	if _, err := db.LoadRecoveryMode(context.Background()); err != nil {
		return nil, fmt.Errorf("load recovery mode: %w", err)
	}
	recorder := metrics.New(db)
	store.Downloads = recorder.Download
	store.Used = recorder.Used
	fetcher := proxy.New(store, proxy.NewClient(), maxConcurrentFetches)
	fetcher.Stats = recorder
	resolver := &resolve.Resolver{Store: store, Fetcher: fetcher}

	authn, err := loadAccess(cfg, log, db)
	if err != nil {
		return nil, err
	}
	// baseURL and maxUploadMiB are read per request from the live snapshot.
	settings := authn.Snapshot().Settings()
	// The outbound HTTP settings and the trust store apply to every client
	// of the proxy package (and LDAP, SMTP) on every settings change.
	authn.OnSettings = proxy.SetSettings
	proxy.SetSettings(settings)
	baseURL := func() string { return strings.TrimRight(authn.Snapshot().Settings().BaseURL, "/") }
	goH, mavenH, rawH := golang.New(store, resolver), maven.New(store, resolver), raw.New(store, resolver)
	goH.Auth, mavenH.Auth, rawH.Auth = authn, authn, authn // overwrites need Edit
	npmH, pypiH := npm.New(store, resolver, authn, baseURL), pypi.New(store, fetcher, baseURL)
	pypiH.Auth = authn // overwrites need Edit
	cargoH := cargo.New(store, fetcher, authn, baseURL)
	helmH := helm.New(store, fetcher, authn)
	yumH := yum.New(store, resolver, authn)
	nugetH := nuget.New(store, fetcher, authn, baseURL)
	aptH := apt.New(store, resolver, authn)
	composerH := composer.New(store, fetcher, authn, baseURL)
	condaH := conda.New(store, resolver, authn)
	gemsH := rubygems.New(store, fetcher, authn)
	gitlfsH := gitlfs.New(store, authn, baseURL)
	rH := r.New(store, resolver, authn)
	p2H := p2.New(store, fetcher) // proxy and group only: its proxies use the generic deleter
	swiftH := swift.New(store, fetcher, authn, baseURL)
	podsH := cocoapods.New(store, fetcher, baseURL)
	hfH := huggingface.New(store, fetcher, baseURL)
	terraformH := terraform.New(store, fetcher, authn, baseURL)
	dockerKey, err := tokenKey(db)
	if err != nil {
		return nil, err
	}
	dockerH := docker.New(store, docker.NewFetcher(store, maxConcurrentFetches), authn, nil, baseURL, dockerKey) // Repos: the registry, below
	dockerH.MaxUpload = func() int64 { return int64(authn.Snapshot().Settings().MaxUploadMiB) << 20 }
	conanH := conan.New(store, conan.NewFetcher(store, maxConcurrentFetches), authn, baseURL, dockerKey)
	authn.Bearers = append(authn.Bearers, conanH.VerifyToken) // Conan login tokens
	handlers := map[string]repo.Handler{"go": goH, "maven": mavenH, "npm": npmH, "pypi": pypiH, "cargo": cargoH, "docker": dockerH, "raw": rawH, "helm": helmH, "nuget": nugetH, "yum": yumH, "apt": aptH, "composer": composerH, "conda": condaH, "rubygems": gemsH, "gitlfs": gitlfsH, "r": rH, "conan": conanH, "p2": p2H, "swift": swiftH, "cocoapods": podsH, "huggingface": hfH, "terraform": terraformH}
	// Hosted deletes go through the format handlers, which share their locks
	// with uploads; proxies of every format use the generic deleter.
	deleters := cleanup.NewRegistry(store)
	deleters.Register("go", "hosted", goH)
	deleters.Register("maven", "hosted", mavenH)
	deleters.Register("npm", "hosted", npmH)
	deleters.Register("pypi", "hosted", pypiH)
	deleters.Register("cargo", "hosted", cargoH)   // the UI's delete only: cleanup skips Cargo hosted
	deleters.Register("docker", "hosted", dockerH) // the UI's delete only: cleanup skips docker too
	deleters.Register("raw", "hosted", rawH)
	deleters.Register("helm", "hosted", helmH)
	deleters.Register("yum", "hosted", yumH)
	deleters.Register("nuget", "hosted", nugetH)
	deleters.Register("apt", "hosted", aptH)
	deleters.Register("composer", "hosted", composerH)
	deleters.Register("conda", "hosted", condaH)
	deleters.Register("rubygems", "hosted", gemsH)
	deleters.Register("gitlfs", "hosted", gitlfsH)
	deleters.Register("r", "hosted", rH)
	deleters.Register("conan", "hosted", conanH)
	deleters.Register("swift", "hosted", swiftH)
	deleters.Register("terraform", "hosted", terraformH)
	for _, r := range defs {
		if handlers[r.Format] == nil {
			return nil, fmt.Errorf("repository %q: format %q is not implemented yet", r.Name, r.Format)
		}
	}
	taskSvc := &tasks.Service{DB: db, Deleters: deleters, Maven: mavenH, Metrics: recorder, Log: log, Store: store,
		Rebuilders: map[string]repo.MetadataRebuilder{"apt": aptH, "yum": yumH, "helm": helmH, "conda": condaH, "r": rH},
		RunTimeout: time.Duration(cfg.TaskRunTimeoutHours) * time.Hour}
	taskSvc.Rebuilders["npm"] = npmH
	taskSvc.OwnerGone = authn.TokenOwnerGone // security.purge-api-keys
	taskSvc.Docker = dockerH                 // docker.gc
	if err := taskSvc.Seed(context.Background()); err != nil {
		return nil, err
	}
	if imported && slices.ContainsFunc(defs, verifiesUploads) {
		if _, err := taskSvc.EnsureVerifyPending(context.Background()); err != nil {
			return nil, fmt.Errorf("create the firewall.verify-pending task: %w", err)
		}
	}
	if taskSvc.Transfer, err = newTransfer(cfg, db, store, handlers, map[string]transfer.RebuildFunc{
		"maven": func(ctx context.Context, rp *repo.Repository, logf func(string, ...any)) error {
			res, err := mavenH.RebuildMetadata(ctx, rp, 0, logf)
			if err == nil && (res.Failed > 0 || res.Truncated) {
				err = fmt.Errorf("%d maven-metadata.xml documents failed (truncated: %v): run repository.rebuild-metadata", res.Failed, res.Truncated)
			}
			return err
		},
		"npm": npmH.RebuildMetadata, "helm": helmH.RebuildMetadata, "yum": yumH.RebuildMetadata, "apt": aptH.RebuildMetadata,
		"conda": condaH.RebuildMetadata, "r": rH.RebuildMetadata, "rubygems": gemsH.RebuildMetadata,
	}); err != nil {
		return nil, err
	}

	// The registry's snapshot is the stored one, with each repository's gen;
	// other nodes write the database too.
	registry := repo.NewRegistry(db, defs)
	if err := registry.Reload(context.Background()); err != nil {
		return nil, fmt.Errorf("load repositories: %w", err)
	}
	store.CheckGen = true

	// Started only after the checks above can no longer fail, so an error return
	// never leaves the writer running against a database New is about to close.
	evts := events.New(db)
	evts.Node, evts.Audit = node, o.audit
	// Every event goes through the webhook dispatcher to the recorder; Serve
	// starts sending the deliveries.
	hooks := &webhook.Dispatcher{DB: db, Next: evts, Repos: registry, Log: log, Node: node}
	if err := hooks.Start(); err != nil {
		evts.Close()
		return nil, err
	}
	store.Events = hooks
	// The commits' content rows also make the component and asset events
	// of the nexus webhooks. Set before anything that writes content runs.
	db.OnCommit = func(ctx context.Context, at time.Time, cs []meta.Change) {
		store.Journal.Record(ctx, at, cs)
		hooks.Changes(ctx, at, cs)
	}
	mailer := mail.New(log, hooks)
	taskSvc.Mail = mailer

	registry.Policies = cleanup.PolicyLookup(db)
	// A hosted repository whose firewall verifies uploads needs the task
	// that judges its pending uploads again. The save is done: a failure
	// is logged.
	registry.OnSave = func(ctx context.Context, def config.Repository) {
		if !verifiesUploads(def) {
			return
		}
		if _, err := taskSvc.EnsureVerifyPending(context.WithoutCancel(ctx)); err != nil {
			log.Warn("could not create the firewall.verify-pending task; pending uploads are judged again only when a checksum bundle is imported",
				"repository", def.Name, "err", logsafe.Err(err))
		}
	}
	dockerH.Repos = registry
	// Routing rules: loaded once here, reloaded by the UI after a change,
	// and applied by both fetchers before any remote request.
	rules, err := db.ListRoutingRules(context.Background())
	if err == nil {
		err = registry.SetRoutingRules(rules)
	}
	if err != nil {
		return nil, fmt.Errorf("load routing rules: %w", err)
	}
	fetcher.RouteAllowed, dockerH.Fetcher.RouteAllowed = registry.RouteAllowed, registry.RouteAllowed
	for _, rp := range registry.Snapshot().Sorted {
		if rp.RoutingRule != "" && registry.Route(rp.RoutingRule) == nil {
			log.Warn("repository names a routing rule that does not exist; every path goes to the remote until the rule is created or the repository edited",
				"repository", rp.Name, "routingRule", rp.RoutingRule)
		}
	}
	// Route each repository's blob I/O to the store it names; an unknown or
	// empty name resolves to the default store.
	store.StoreFor = func(name string) string {
		if rp := registry.Get(name); rp != nil {
			return repo.StoreOf(rp.Repository)
		}
		return ""
	}
	registry.HasStore = store.Routable // a group member's blobs are routed by its group
	// A repository naming a missing store cannot read or write blobs; GC
	// keeps its blobs everywhere. Say so once per repository; do not refuse
	// to start.
	for _, name := range repo.OrphanRepos(registry.Snapshot(), store.HasStore) {
		log.Error("repository names a blob store that does not exist; its blobs cannot be read or written until the store is restored",
			"repository", name, "blobStore", repo.StoreOf(registry.Get(name).Repository))
	}
	if err := restoreMoves(db, store, registry, log); err != nil {
		hooks.Close()
		evts.Close()
		return nil, err
	}
	store.Live = func(rp *repo.Repository) bool {
		cur := registry.Get(rp.Name)
		return cur != nil && cur.Gen == rp.Gen
	}
	// A registry write validates against the blob stores and
	// users, roles and settings as every node left them.
	var storeErr string
	registry.Refresh = func(ctx context.Context) error {
		if err := store.SyncStores(ctx, cfg.DataDir); err != nil && err.Error() != storeErr {
			log.Error("could not open a blob store another node created or changed; it stays unusable on this node", "err", logsafe.Err(err))
			storeErr = err.Error() // once per failure: Refresh runs every few seconds; the registry lock is held
		} else if err == nil {
			storeErr = ""
		}
		if err := store.SyncMoves(ctx); err != nil { // after the repositories: a move that ended has its target
			return err
		}
		return authn.Reload(ctx)
	}
	store.Lookup = registry.Get // contentDisposition on downloads
	authn.AnonymousRead = registry.AnonymousRead
	authn.RepoFormat = func(name string) string {
		if rp := registry.Get(name); rp != nil {
			return rp.Format
		}
		return ""
	}
	warnUnknownRoleRepos(log, authn.Snapshot(), registry.Snapshot())
	// A repository delete removed the roles' privileges on it (QA N-25). The
	// registry's write lock is still held, so the live snapshot drops them
	// before a repository of that name can be created again.
	registry.OnDelete = func(ctx context.Context, name string, roles []string) {
		store.EndMove(name) // its move row went with the repository
		if len(roles) == 0 {
			return
		}
		if err := authn.Reload(context.Background()); err != nil { // the delete is done, even if its client is gone
			log.Warn("could not reload users, roles and settings after a repository delete; the removed privileges stay in force until the next reload",
				"repository", name, "err", logsafe.Err(err))
		}
		db.Notify(context.Background(), "access") // the other nodes drop them too
		log.Warn("removed the privileges on a deleted repository from roles", "repository", name, "roles", strings.Join(roles, ", "))
		actor := auth.FromContext(ctx).Owner()
		for _, id := range roles {
			hooks.Emit("role.update", actor, name, id, "removed repo:"+name)
		}
	}

	authn.Log = log // redacted LDAP failures, sign-in throttling
	// Crowd goes through the proxy settings and the trust store, and may
	// reach the class of address its URL resolves to.
	authn.CrowdHTTP = func(u *url.URL) *http.Client { return proxy.NewClientFor(u, nil) }
	if o.logLevel != nil { // PUT /-/api/logging on another node
		db.Subscribe("loglevel", func(arg string) {
			var l slog.Level
			if l.UnmarshalText([]byte(arg)) == nil {
				o.logLevel.Set(l)
			}
		})
	}
	authn.Sessions = auth.NewSessions(db, authn.SessionIdle)
	authn.Shared = db // the nodes share the sign-in throttle and the SSO identities
	a := &App{Config: cfg, DB: db, Store: store, Auth: authn, Registry: registry, Metrics: recorder, Events: evts, Mail: mailer, Deleters: deleters, DockerKey: dockerKey, Webhooks: hooks, Node: node, log: log}
	taskSvc.Repos, taskSvc.Events = registry, hooks
	taskSvc.Transfer.Repos, taskSvc.Transfer.Events = registry, hooks
	taskSvc.GC = func(ctx context.Context, store string) (int, int64, error) {
		// The scope is the stores, groups, moves and repositories every
		// node left, not a few seconds old.
		if err := registry.Resync(ctx); err != nil {
			return 0, 0, err
		}
		if store == "" {
			return a.GC(ctx, time.Hour)
		}
		return a.GCStore(ctx, store, time.Hour)
	}
	a.Tasks = taskSvc
	store.SyncNodes = a.syncNodes
	// Vulnerability data and the firewall (proxy quarantine, hosted upload
	// verdicts), asked before every file a format handler serves.
	vulnSvc := &vuln.Service{DB: db, Repos: registry, Events: hooks, TempDir: cfg.DataDir, Log: log}
	store.Firewall = vulnSvc.Firewall
	// The upload firewall of hosted repositories asks the remote of their
	// verifyAgainst proxy through the proxy's egress, credentials and
	// auto-block; Admit bounds each question (15 s).
	vulnSvc.Upstream = func(_ context.Context, px *repo.Repository) upstream.Getter {
		if !px.IsOnline() {
			return nil
		}
		return func(ctx context.Context, u string) (*http.Response, error) { return fetcher.Request(ctx, px, u) }
	}
	store.Admit = func(ctx context.Context, rp *repo.Repository, path string, sums blob.Sums) (string, error) {
		v, err := vulnSvc.Admit(ctx, rp, path, sums)
		return v.State, err
	}
	taskSvc.Vuln, a.Vuln = vulnSvc, vulnSvc
	webUI := &ui.UI{
		Repos:    registry,
		Auth:     authn,
		DB:       db,
		Store:    store,
		BaseURL:  baseURL,
		Version:  Version,
		Node:     node,
		Started:  time.Now(),
		Tasks:    a.Tasks,
		Log:      log,
		Events:   hooks,
		Mail:     mailer,
		Logs:     o.logs,
		Metrics:  recorder,
		LogLevel: o.logLevel,

		Config:     cfg,
		DataDir:    cfg.DataDir,
		FetchSlots: fetcher.Slots,
		Remote:     fetcher.Remote,
		Deleters:   deleters,
		Webhooks:   hooks,
		Vuln:       vulnSvc,
	}
	a.UI = webUI
	// MaxUpload is only the fallback for a Server without Auth; the live
	// maxUploadMiB setting is what is enforced.
	nexus := &nexusapi.Handler{Repos: registry, Auth: authn, DB: db, BaseURL: baseURL, UI: webUI, TempDir: cfg.DataDir, Store: store}
	if repl != nil {
		nexus.Quorum = repl.HasQuorum // writable needs enough live replicas
	}
	// Staging selects components with the search API's matching and moves
	// them with the format handlers that can take one in.
	webUI.FindComponents = nexus.Find
	webUI.Importers = map[string]repo.ComponentImporter{"maven": mavenH, "npm": npmH, "raw": rawH, "pypi": pypiH, "nuget": nugetH, "helm": helmH, "yum": yumH}
	srv := &server.Server{Registry: registry, Handlers: handlers, Auth: authn, Log: log,
		MaxUpload: int64(settings.MaxUploadMiB) << 20, UI: webUI, Nexus: nexus, Requests: recorder.Request, Docker: dockerH,
		ReadOnly: func() string { return recoveryRefusal(db.Recovery()) },
		Seen:     recorder.Seen}
	srv.Unavailable = func(rp *repo.Repository) string {
		if rp.Type == "group" { // its members answer for themselves
			return ""
		}
		name := repo.StoreOf(rp.Repository)
		if store.Unopened(name) == "" {
			return ""
		}
		return fmt.Sprintf("blob store %q of this repository is not available on this node", name)
	}
	srv.TerraformDiscovery = func() []byte {
		return terraform.RootDiscovery(registry.Snapshot().Sorted, authn.Snapshot().Settings().TerraformDefaultRepository, baseURL())
	}
	a.Handler = srv.Handler()
	if cfg.S3.Listen != "" {
		a.S3 = &s3api.Handler{Registry: registry, Store: store, Auth: authn, Region: cfg.S3.Region, Log: log,
			ReadOnly: srv.ReadOnly, Unavailable: srv.Unavailable, Requests: recorder.Request, Seen: recorder.Seen}
	}
	// The component upload API and single-file deletes (DELETE /v1/assets/{id})
	// hand their requests to the repository endpoint.
	nexus.ServeRepository = srv.ServeRepository
	// Pull replication prefetches through the repository endpoint, as a
	// HEAD that fills the cache: the server's checks and the format handler
	// apply, and nothing is read back from the blob store or counted as a
	// download.
	taskSvc.Replication = &pullrepl.Service{DB: db, Store: store, Fetcher: fetcher,
		Prefetch: func(ctx context.Context, rp *repo.Repository, p, actor string) int {
			if actor == "" {
				actor = "system"
			}
			req, err := http.NewRequestWithContext(proxy.FillOnHead(auth.WithPrincipal(ctx, auth.Principal{User: actor, Admin: true})), http.MethodHead,
				(&url.URL{Path: "/repository/" + rp.Name + "/" + p}).String(), nil)
			if err != nil {
				return 0
			}
			req.SetPathValue("name", rp.Name)
			req.SetPathValue("path", p)
			w := &statusOnly{h: http.Header{}}
			srv.ServeRepository(w, req)
			if w.status == 0 {
				return http.StatusOK
			}
			return w.status
		}}
	return a, nil
}

// statusOnly is a ResponseWriter that keeps only the status.
type statusOnly struct {
	h      http.Header
	status int
}

func (w *statusOnly) Header() http.Header { return w.h }
func (w *statusOnly) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}
func (w *statusOnly) Write(b []byte) (int, error) { w.WriteHeader(http.StatusOK); return len(b), nil }

// loadRepositories imports cfg.Repositories into the database on the first
// start, then returns the stored definitions (plan 9 Decision 1) and whether
// it imported them.
func loadRepositories(cfg *config.Config, log *slog.Logger, db *meta.DB, hasStore func(string) bool) ([]config.Repository, bool, error) {
	ctx := context.Background()
	done, err := db.RepositoriesImported(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("load repositories: %w", err)
	}
	// The section only matters for the import; afterwards a problem in it
	// is part of the "ignored" warning, not a startup failure.
	if !done && cfg.RepositoriesErr != nil {
		return nil, false, cfg.RepositoriesErr
	}
	if !done {
		var errs []error
		for _, r := range cfg.Repositories {
			if r.Type != "group" && !hasStore(repo.StoreOf(r)) {
				errs = append(errs, fmt.Errorf("repository %q: unknown blob store %q", r.Name, repo.StoreOf(r)))
			}
		}
		if err := errors.Join(errs...); err != nil {
			return nil, false, fmt.Errorf("import repositories: %w", err)
		}
	}
	imported, err := db.ImportRepositories(ctx, cfg.Repositories)
	if err != nil {
		return nil, false, fmt.Errorf("import repositories: %w", err)
	}
	if imported {
		log.Info("imported repositories from the config file into the metadata database", "count", len(cfg.Repositories))
	} else if len(cfg.Repositories) > 0 || cfg.RepositoriesErr != nil {
		file := cfg.Path
		if file == "" {
			file = "config file"
		}
		attrs := []any{"file", file}
		if cfg.RepositoriesErr != nil {
			attrs = append(attrs, "sectionError", cfg.RepositoriesErr.Error())
		}
		log.Warn("the repositories section of "+file+" is ignored: repositories were imported on the first start "+
			"and are now managed in the web UI", attrs...)
	}
	defs, err := db.ListRepositories(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("load repositories: %w", err)
	}
	var plain []string // proxies whose remote URL holds credentials the secret key does not seal
	// Older builds stored negative durations and groups listing a member
	// twice; serve them (0-length cache, members once) instead of refusing
	// to start. Only a create or update is held to the new rules (C1).
	for i := range defs {
		if notes := config.NormalizeStored(&defs[i]); len(notes) > 0 {
			log.Warn("stored repository definition has values this version no longer accepts; "+
				"they are used as noted until the repository is edited",
				"repo", defs[i].Name, "notes", strings.Join(notes, "; "))
		}
		if u, err := url.Parse(defs[i].Remote); err == nil && (u.User != nil || u.RawQuery != "") {
			plain = append(plain, defs[i].Name)
		}
		warnUnusableKeys(log, defs[i])
	}
	if len(plain) > 0 && db.HasSecretKey() { // names only: the URL holds the secret
		log.Warn("the remote URL of these proxies holds a user name, password or query, which the secret key does "+
			"not encrypt: it is stored in the database in plain text; give a user name and password in remoteAuth instead",
			"repos", strings.Join(plain, ", "))
	}
	if err := config.ValidateRepositories(defs); err != nil {
		return nil, false, fmt.Errorf("stored repositories are invalid: %w", err)
	}
	return defs, imported, nil
}

// warnUnusableKeys reports the stored keys of a repository that pgp does
// not read, which ValidateRepositories does not hold the start to.
func warnUnusableKeys(log *slog.Logger, r config.Repository) {
	if r.SigningKey != "" {
		if _, err := pgp.ParsePrivateKey(r.SigningKey); err != nil {
			log.Warn("the stored signingKey of a repository cannot sign: its metadata is not regenerated and its "+
				"public key is not served until a new key is saved", "repo", r.Name, "err", err)
		}
	}
	if r.GPGPublicKey != "" {
		if _, err := pgp.PublicKeyID(r.GPGPublicKey); err != nil {
			log.Warn("the stored gpgPublicKey of a repository cannot be read: downloads list no signing key "+
				"until a new key is saved", "repo", r.Name, "err", err)
		}
	}
}

// loadAccess imports cfg's users, roles and settings into the database on the
// first start (plan 12), then opens the Authenticator over the database. On
// later starts the config keys are ignored with one warning naming them.
func loadAccess(cfg *config.Config, log *slog.Logger, db *meta.DB) (*auth.Authenticator, error) {
	ctx := context.Background()
	done, err := db.AccessImported(ctx)
	if err != nil {
		return nil, fmt.Errorf("load users, roles and settings: %w", err)
	}
	// The users and roles sections only matter for the import; afterwards a
	// problem in them is part of the "ignored" warning, not a startup failure.
	if accessErr := errors.Join(cfg.AccessErr, cfg.SettingsErr); !done && accessErr != nil {
		return nil, accessErr
	}
	imported, err := db.ImportAccess(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("import users, roles and settings: %w", err)
	}
	if imported {
		log.Info("imported users, roles and settings from the config file into the metadata database", "users", len(cfg.Users), "roles", len(cfg.Roles))
	} else {
		var keys []string
		for _, k := range config.AccessKeys {
			if cfg.Present[k] {
				keys = append(keys, k)
			}
		}
		if len(keys) > 0 {
			file := cfg.Path
			if file == "" {
				file = "config file"
			}
			attrs := []any{"file", file, "keys", strings.Join(keys, ",")}
			if accessErr := errors.Join(cfg.AccessErr, cfg.SettingsErr); accessErr != nil {
				attrs = append(attrs, "sectionError", accessErr.Error())
			}
			log.Warn("the "+strings.Join(keys, ", ")+" keys of "+file+" are ignored: users, roles and settings were imported "+
				"on the first start and are now managed in the web UI", attrs...)
		}
	}
	authn, err := auth.Open(ctx, db, db)
	if err != nil {
		return nil, fmt.Errorf("load users, roles and settings: %w", err)
	}
	// A placeholder hash (the config example's) fails every login of its
	// user without a word; say so on every start until it is reset (QA L-2).
	users, err := db.ListUsers(ctx)
	if err != nil {
		return nil, fmt.Errorf("load users: %w", err)
	}
	for _, u := range users {
		if u.Source == meta.SourceLocal && u.Status == meta.StatusActive && !auth.HashUsable(u.PasswordHash) {
			log.Warn("local user cannot sign in with a password: its stored password hash is not a bcrypt hash; "+
				"set a new password in the web UI or with \"commandcenter user reset-password\"", "user", u.ID)
		}
	}
	// Older builds stored a baseURL with user info, query or fragment (QA
	// N-24); it is served as is until changed. The value is not logged: it
	// may hold a password.
	if err := meta.ValidateBaseURL(authn.Snapshot().Settings().BaseURL); err != nil {
		log.Warn("the stored baseURL is no longer accepted; change it in the general settings", "err", err.Error())
	}
	return authn, nil
}

// warnUnknownRoleRepos logs roles with a privilege on a repository the
// registry lacks, as an older version or the config import may have left.
func warnUnknownRoleRepos(log *slog.Logger, a *auth.Snapshot, s *repo.Snapshot) {
	for _, role := range a.Roles() {
		for _, p := range role.Privileges {
			name, ok := strings.CutPrefix(p.Target, "repo:")
			if !ok || s.ByName[name] != nil {
				continue
			}
			log.Warn("role grants privileges on a repository that does not exist", "role", role.ID, "repository", name)
		}
	}
}

// recoveryAtStart turns recovery mode on (recovery.atStart), unless it is
// on already: every node of a cluster does at start, so it is idempotent.
// It never turns recovery mode off.
func (a *App) recoveryAtStart(ctx context.Context) error {
	rm, err := a.DB.LoadRecoveryMode(ctx)
	if err != nil {
		return fmt.Errorf("recovery.atStart: reading the recovery mode: %w", err)
	}
	if rm.Enabled {
		a.log.Info("recovery mode is on (recovery.atStart)")
		return nil
	}
	rm = meta.RecoveryMode{Enabled: true, Since: time.Now().UTC().Truncate(time.Second), By: events.System,
		Message: "turned on at start (recovery.atStart)"}
	if err := a.DB.SetRecoveryMode(ctx, rm); err != nil {
		return fmt.Errorf("recovery.atStart: turning recovery mode on: %w", err)
	}
	if a.Tasks != nil && a.Tasks.Events != nil {
		repo.EmitContext(ctx, a.Tasks.Events, "settings.update", events.System, "", "recoveryMode", "on")
	}
	a.log.Warn("recovery mode turned on at start", "by", "recovery.atStart")
	return nil
}

// shutdownTimeout bounds how long Serve drains requests once ctx is cancelled.
// docker-compose.yml's stop_grace_period must be longer, or Docker kills the
// process mid-drain (TestComposeStopGracePeriod).
const shutdownTimeout = 30 * time.Second

// drainDelay is how long a node keeps serving after SIGTERM
// while its readiness (GET /service/rest/v1/status/writable) answers 503,
// so load balancers and Kubernetes endpoints stop sending it requests
// before it stops taking connections. The image has no shell for a preStop
// sleep. A var for tests.
var drainDelay = 5 * time.Second

// Serve runs the HTTP server until ctx is cancelled, then drains requests for
// up to shutdownTimeout. The node is registered (see AsServer) for as long:
// on cancel it first turns unready, for drainDelay, and its row
// goes after everything else stopped.
func (a *App) Serve(ctx context.Context) error {
	if a.member == nil {
		m, err := join(ctx, a.DB, a.Node, a.log)
		if err != nil {
			return err
		}
		a.member = m
	}
	defer a.member.Leave(context.Background())
	if a.Config.Recovery.AtStart {
		// Before the scheduler and the repair: a restored database's compact
		// is due at the first tick.
		if err := a.recoveryAtStart(ctx); err != nil {
			return err
		}
	}
	if a.repl != nil {
		if err := a.repl.register(ctx); err != nil { // New did not join
			return err
		}
		// After the listeners and the tasks stopped, before the node leaves:
		// the stores finish their peer uploads, then the replica is free.
		defer a.repl.close(a.Store)
		// The repair stops before the stores close.
		a.repair.start()
		defer a.repair.close()
	}
	srv := newHTTPServer(a.Handler)
	// The counters are flushed periodically; the final flush runs on every way
	// out, after the server stopped taking requests.
	mctx, stopMetrics := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		secs := a.Config.MetricsFlushSeconds
		if secs <= 0 {
			secs = 30
		}
		a.Metrics.Run(mctx, time.Duration(secs)*time.Second)
	}()
	defer func() {
		stopMetrics()
		<-runDone
		fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := a.Metrics.Flush(fctx); err != nil {
			a.log.Warn("could not flush metrics on shutdown", "err", logsafe.Err(err))
		}
	}()
	// The usage counters' components and monthly samples, on the leader.
	uctx, stopUsage := context.WithCancel(ctx)
	usageDone := make(chan struct{})
	go func() {
		defer close(usageDone)
		a.usageLoop(uctx)
	}()
	defer func() {
		stopUsage()
		<-usageDone
	}()
	// What another process or node changed applies at once or within
	// accessReloadEvery; the loop ends before Close closes the database.
	rctx, stopReload := context.WithCancel(ctx)
	reloadDone := make(chan struct{})
	go func() {
		defer close(reloadDone)
		a.follow(rctx)
	}()
	defer func() {
		stopReload()
		<-reloadDone
	}()
	// The scheduler stops (cancelling a run in progress) before the final
	// metrics flush and before Close closes the database. Webhook
	// deliveries are sent by a serving process only: a CLI command beside
	// it stores the ones its events make, and the server sends them.
	a.Tasks.Start(ctx)
	defer a.Tasks.Stop()
	a.Webhooks.Deliver()
	conns := connLimit(sysinfo.MemoryLimit(), debug.SetMemoryLimit(-1))
	if conns < maxConns {
		a.log.Info("connections limited by the container's memory limit", "connections", conns)
	}
	// The S3 API's listener takes a quarter of the connection budget.
	s3conns := 0
	if a.S3 != nil {
		s3conns = conns / 4
		conns -= s3conns
	}
	// The internal port first: the other replicas write to this one as soon
	// as it is registered.
	var internal *http.Server
	if a.Internal != nil {
		iln, err := a.repl.listen(a.Config.Cluster.Listen)
		if err != nil {
			return fmt.Errorf("cluster.listen: %w", err)
		}
		internal = newInternalServer(a.Internal)
		// The public port's budget again: the replicas' blob copies and the
		// uploads they forward hold socket memory as the clients' do.
		iln = server.LimitConns(internal, iln, conns)
		defer internal.Close() // on the error returns; a no-op after Shutdown
		go func() {
			a.log.Info("listening", "addr", a.Config.Cluster.Listen, "api", "cluster")
			if err := internal.Serve(iln); !errors.Is(err, http.ErrServerClosed) {
				a.log.Error("the internal port stopped; the other replicas cannot reach this one", "err", logsafe.Err(err))
			}
		}()
	}
	ln, err := net.Listen("tcp", a.Config.Listen)
	if err != nil {
		return err
	}
	ln = server.LimitConns(srv, sockBufListener{ln, false}, conns)
	errc := make(chan error, 2)
	go func() {
		a.log.Info("listening", "addr", a.Config.Listen)
		errc <- srv.Serve(ln)
	}()
	var s3srv *http.Server
	if a.S3 != nil {
		s3ln, err := net.Listen("tcp", a.Config.S3.Listen)
		if err != nil {
			srv.Close()
			return err
		}
		s3srv = newHTTPServer(a.S3)
		s3ln = server.LimitConns(s3srv, sockBufListener{s3ln, true}, s3conns)
		go func() {
			a.log.Info("listening", "addr", a.Config.S3.Listen, "api", "s3")
			errc <- s3srv.Serve(s3ln)
		}()
	}
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	a.log.Info("shutting down")
	a.member.Drain(context.Background())
	if drainDelay > 0 {
		a.log.Info("draining: readiness answers 503 so that load balancers stop sending requests here", "delay", drainDelay.String())
		time.Sleep(drainDelay)
	}
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if s3srv != nil {
		if err := s3srv.Shutdown(sctx); err != nil {
			s3srv.Close()
		}
		if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	if err := srv.Shutdown(sctx); err != nil {
		srv.Close()
		return err
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if internal != nil { // last: the other replicas write here while this node drains
		if err := internal.Shutdown(sctx); err != nil {
			internal.Close()
		}
	}
	return nil
}

// sockBufListener fixes each accepted connection's kernel buffers at
// socketCost: S3 clients upload many parts at once, and the kernel's
// autotuning grows the receive buffer of a connection read at disk speed
// towards net.ipv4.tcp_rmem's maximum (6 MiB), which the container is
// charged for (measured: 60 part uploads held 113 MiB of socket memory and
// got a 128 MiB container killed; on the main port 60 uploads of 16 MiB
// held 95 MB). The main port fixes only the receive side: its downloads keep
// the kernel's send autotuning, which a slow client does not grow the same way
// and which a fixed buffer would cap on long links.
type sockBufListener struct {
	net.Listener
	write bool // fix the send buffer too
}

func (l sockBufListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if tc, ok := c.(*net.TCPConn); ok {
		tc.SetReadBuffer(socketCost / 2) // the kernel doubles it
		if l.write {
			tc.SetWriteBuffer(socketCost / 2)
		}
	}
	return c, err
}

// newHTTPServer is the HTTP server Serve runs h on.
func newHTTPServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    maxHeaderBytes,
	}
}

// newInternalServer is the HTTP server of the internal port. Its clients are
// the other replicas, whose transfers the handlers bound.
func newInternalServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    maxHeaderBytes,
	}
}

// accessReloadEvery is how often Serve reloads users, roles and settings, so
// a change another process wrote ("commandcenter user reset-password" next
// to a running server, QA N-2) applies without a restart. A reload reads
// three small tables. It is the safety net of the notifications between
// nodes, and covers the repositories, routing rules, blob stores and
// webhooks too.
var accessReloadEvery = 5 * time.Second

// The cache topics of meta.DB.Notify: a node that changed what the others
// cache sends one after the commit, and every node re-reads it.
var followTopics = []string{"access", "registry", "routing", "blobstores", "moves", "webhooks", meta.RecoveryTopic}

// follow keeps this node's caches in step with the database until ctx
// ends: every accessReloadEvery, and at once when a node sends a topic's
// notification. A failed reload keeps what is loaded
// and is logged once per run of failures. It answers the other nodes'
// Store.Sync too (answerSync). (The log level, cleanup policy, flush and
// task stop notifications have their own subscribers.)
// usageEvery is how often the leader counts the changed repositories'
// components, samples the month's usage (ui.UI.RefreshUsage) and checks the
// blob stores' soft quotas (ui.UI.CheckQuotas).
// A var for tests.
var usageEvery = time.Minute

func (a *App) usageLoop(ctx context.Context) {
	tick := time.NewTicker(usageEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !a.DB.Leader() {
			continue
		}
		if err := a.UI.RefreshUsage(ctx, time.Now()); err != nil && ctx.Err() == nil {
			a.log.Warn("could not refresh the usage counters", "err", logsafe.Err(err))
		}
		a.UI.CheckQuotas(ctx)
	}
}

func (a *App) follow(ctx context.Context) {
	var mu sync.Mutex
	pending := map[string]bool{}
	kick := make(chan struct{}, 1)
	a.DB.Subscribe("storesync", a.answerSync)
	for _, topic := range followTopics {
		a.DB.Subscribe(topic, func(string) {
			mu.Lock()
			pending[topic] = true
			mu.Unlock()
			select {
			case kick <- struct{}{}:
			default:
			}
		})
	}
	tick := time.NewTicker(accessReloadEvery)
	defer tick.Stop()
	failing := map[string]bool{}
	for {
		todo := map[string]bool{"access": true, meta.RecoveryTopic: true}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			todo["registry"], todo["webhooks"] = true, true
		case <-kick:
			mu.Lock()
			todo, pending = pending, map[string]bool{}
			mu.Unlock()
		}
		for _, job := range []struct {
			name, what string
			run        func(context.Context) error
		}{
			{"access", "users, roles and settings", a.Auth.Reload},
			// one Resync re-reads the repositories, routing rules, blob stores and moves
			{"registry", "repositories, routing rules, blob stores and moves", a.Registry.Resync},
			{"webhooks", "webhooks", a.Webhooks.Reload},
			{meta.RecoveryTopic, "recovery mode", func(ctx context.Context) error { _, err := a.DB.LoadRecoveryMode(ctx); return err }},
		} {
			if !todo[job.name] && (job.name != "registry" || !todo["routing"] && !todo["blobstores"] && !todo["moves"]) {
				continue
			}
			// not accessReloadEvery itself: a test shortens that below what a reload takes
			jctx, cancel := context.WithTimeout(ctx, max(accessReloadEvery, 5*time.Second))
			err := job.run(jctx)
			cancel()
			if err != nil && !failing[job.name] && ctx.Err() == nil {
				a.log.Warn("could not reload the "+job.what+" from the database; the loaded ones stay in force", "err", logsafe.Err(err))
			}
			failing[job.name] = err != nil
		}
	}
}

// GC runs garbage collection over every blob store and returns the total
// number of blobs removed and the bytes they held. A store whose collection
// fails does not stop the others; the errors are joined, each naming its store.
func (a *App) GC(ctx context.Context, minAge time.Duration) (int, int64, error) {
	total, freed := 0, int64(0)
	var errs []error
	for _, name := range a.Store.StoreNames() {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if a.Store.GroupOf(name) != "" {
			continue // collected with its group
		}
		n, b, err := a.GCStore(ctx, name, minAge)
		total, freed = total+n, freed+b
		if err != nil {
			errs = append(errs, fmt.Errorf("blob store %q: %w", name, err))
		}
	}
	return total, freed, errors.Join(errs...)
}

// gcScope returns the repositories whose assets keep blobs of a named store
// (not the default one, see GCStore) alive: those repo.StoreOf assigns to it,
// plus every repository whose store cannot be resolved (defense in depth: GC
// never deletes for such a repository, whichever store its blobs ended up in).
// For a group, the repositories that name one of its members count too
// (none should: only a config file or a race could make one).
func (a *App) gcScope(storeName string) []string {
	snap := a.Registry.Snapshot()
	out := append(repo.ReposForStore(snap, storeName), repo.OrphanRepos(snap, a.Store.HasStore)...)
	if bs := a.Store.StoreByName(storeName); bs != nil {
		if cfg, ok := bs.Group(); ok {
			for _, m := range cfg.Members {
				out = append(out, repo.ReposForStore(snap, m.Name)...)
			}
		}
	}
	return append(out, a.Store.Moving(storeName)...) // a move keeps its blobs in both stores
}

// restoreMoves routes the repositories whose change of blob store a
// restart interrupted as during the move, so blobs written to the target
// stay readable until the move's task runs again and finishes it.
func restoreMoves(db *meta.DB, store *repo.Store, registry *repo.Registry, log *slog.Logger) error {
	moves, err := db.ListBlobStoreMoves(context.Background())
	if err != nil {
		return fmt.Errorf("load blob store moves: %w", err)
	}
	for _, m := range moves {
		store.BeginMove(m.Repo, m.Source, m.Target, "interrupted")
		log.Warn("a repository's move to another blob store is unfinished: it reads from both stores and writes to the new one; run its repository.change-blobstore task to finish it",
			"repository", m.Repo, "from", m.Source, "to", m.Target)
	}
	return nil
}

// GCStore removes blobs that no asset in the store's own repositories
// references and that are older than minAge, deleting only from that store's
// *blob.Store, and returns how many it removed and the bytes they held.
// "In use" is scoped to the store's repositories (gcScope) so that a blob
// shared by name across stores (dedup is per store) is never wrongly removed.
// The default store keeps every blob any asset references: a build without
// named stores (an unsupported downgrade) writes all repositories' blobs
// there, and those may be the only copies (QA N-30).
// The age guard protects uploads written but not yet recorded; the ModTime and
// in-use re-check immediately before removal protects uploads that raced the
// walk. A group is collected member by member, each copy of a blob on its
// own age, with the group's scope; a member is not collected on its own.
func (a *App) GCStore(ctx context.Context, storeName string, minAge time.Duration) (int, int64, error) {
	if storeName == "" {
		storeName = repo.DefaultStore
	}
	bs := a.Store.StoreByName(storeName)
	if bs == nil {
		return 0, 0, fmt.Errorf("unknown blob store %q", storeName)
	}
	if g := a.Store.GroupOf(storeName); g != "" {
		return 0, 0, fmt.Errorf("blob store %q is a member of the group %q: compact the group", storeName, g)
	}
	inUse, skip, err := a.gcInUse(ctx, storeName, minAge)
	if err != nil {
		return 0, 0, err
	}
	if skip {
		return 0, 0, errRecoveryGC
	}
	defer a.pruneJournal(ctx, storeName, bs)
	// The walk below sees only blobs; temp files a killed process left are swept here.
	if n, err := bs.SweepTmp(); err != nil {
		a.log.Warn("could not sweep stale temp files", "blobStore", storeName, "removed", n, "err", logsafe.Err(err))
	} else if n > 0 {
		a.log.Info("removed stale temp files", "blobStore", storeName, "removed", n)
	}
	cutoff := time.Now().Add(-minAge)
	cfg, isGroup := bs.Group()
	if !isGroup {
		return gcWalk(bs, inUse, cutoff)
	}
	removed, freed := 0, int64(0)
	var errs []error
	for _, m := range cfg.Members {
		ms := a.Store.StoreByName(m.Name)
		if ms == nil {
			errs = append(errs, fmt.Errorf("member %q is not open", m.Name))
			continue
		}
		ms.SweepTmp() // best effort, as above: a member's commits across filesystems spool there
		n, b, err := gcWalk(ms, inUse, cutoff)
		removed, freed = removed+n, freed+b
		if err != nil {
			errs = append(errs, fmt.Errorf("member %q: %w", m.Name, err))
		}
	}
	return removed, freed, errors.Join(errs...)
}

// gcInUse decides what compaction of the store (a top-level store or a
// group, not a member) keeps: inUse reports whether a blob is referenced
// in the store's scope (gcScope; the default store keeps every blob any
// asset references) or kept by the reconcile journal and pending reconcile
// plans (reconcileKeep, over minAge plus gcJournalWindow). skip is true when
// nothing may be deleted at all (recovery mode). Every path that deletes
// blobs no asset references decides with it.
func (a *App) gcInUse(ctx context.Context, storeName string, minAge time.Duration) (inUse func(sha string) (bool, error), skip bool, err error) {
	bs := a.Store.StoreByName(storeName)
	if bs == nil {
		return nil, false, fmt.Errorf("unknown blob store %q", storeName)
	}
	// Read now, not cached: another node may have just turned it on.
	if rm, err := a.DB.LoadRecoveryMode(ctx); err != nil {
		return nil, false, err
	} else if rm.Enabled {
		return nil, true, nil
	}
	keep, err := a.reconcileKeep(ctx, bs, minAge)
	if err != nil {
		return nil, false, err
	}
	inUse = func(sha string) (bool, error) { return a.DB.BlobInUse(ctx, sha) }
	if storeName != repo.DefaultStore {
		repos := a.gcScope(storeName)
		inUse = func(sha string) (bool, error) { return a.DB.BlobInUseInRepos(ctx, sha, repos) }
	}
	if len(keep) > 0 { // what a reconcile plan may add
		inDB := inUse
		inUse = func(sha string) (bool, error) {
			if keep[sha] {
				return true, nil
			}
			return inDB(sha)
		}
	}
	return inUse, false, nil
}

// gcWalk removes the blobs of bs that are older than cutoff and not inUse.
// On a replicated store the walk and the re-check see this node's copy, and
// the removal reaches every replica whose own copy is older than cutoff (one
// a dedup upload refreshed since stays); the counts are this node's.
func gcWalk(bs *blob.Store, inUse func(string) (bool, error), cutoff time.Time) (int, int64, error) {
	local := bs.LocalOnly() // a replicated Stat may answer for a peer's copy
	removed, freed := 0, int64(0)
	err := bs.Walk(func(sha string, mod time.Time) error {
		if mod.After(cutoff) {
			return nil
		}
		used, err := inUse(sha)
		if err != nil || used {
			return err
		}
		// Re-check right before removal: a concurrent upload may have refreshed
		// the blob or recorded an asset since the walk saw it.
		info, err := local.Stat(sha)
		if errors.Is(err, blob.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.ModTime.After(cutoff) {
			return nil
		}
		used, err = inUse(sha)
		if err != nil || used {
			return err
		}
		if err := bs.RemoveIfOlder(sha, cutoff); err != nil {
			return err
		}
		removed, freed = removed+1, freed+info.Size
		return nil
	})
	return removed, freed, err
}

// Close stops the event writer (it drains its queue first) and closes the database.
func (a *App) Close() error {
	if a.repl != nil { // as Serve leaves, when it did not run
		a.repl.close(a.Store)
		if a.member != nil {
			a.member.Leave(context.Background())
		}
	}
	a.Store.Journal.Close() // writes the records still queued
	a.Mail.Close()          // may still record a failed send as an event
	a.Webhooks.Close()
	a.Vuln.Close()
	a.Events.Close()
	return a.DB.Close()
}

// newTransfer builds repository export and import: under the export root in
// COMMANDCENTER_EXPORT_ROOT or exportRoot (an absolute path; neither
// disables them), with the formats' upload locks and index rebuilds.
func newTransfer(cfg *config.Config, db *meta.DB, store *repo.Store, handlers map[string]repo.Handler, rebuild map[string]transfer.RebuildFunc) (*transfer.Service, error) {
	root := os.Getenv(transfer.RootEnv)
	switch {
	case root != "" && cfg.ExportRoot != "":
		return nil, fmt.Errorf("set %s or exportRoot, not both", transfer.RootEnv)
	case root == "":
		root = cfg.ExportRoot
	}
	if root != "" && !filepath.IsAbs(root) {
		return nil, fmt.Errorf("exportRoot (%s) must be an absolute path", root)
	}
	lockers := map[string]transfer.Locker{}
	for format, h := range handlers {
		if l, ok := h.(transfer.Locker); ok {
			lockers[format] = l
		}
	}
	return &transfer.Service{DB: db, Store: store, Root: root, Version: Version, Lockers: lockers, Rebuild: rebuild}, nil
}

// verifiesUploads reports whether def is a hosted repository whose enabled
// firewall compares uploads with the official distribution.
func verifiesUploads(def config.Repository) bool {
	return def.Type == "hosted" && def.Firewall != nil && def.Firewall.Enabled && def.Firewall.Verify
}
