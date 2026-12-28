package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"commandcenter/internal/blob"
	"commandcenter/internal/cluster"
	"commandcenter/internal/config"
	"commandcenter/internal/logsafe"
	"commandcenter/internal/meta"
	"commandcenter/internal/repo"
)

// Blob replication between nodes (cluster.replication): every node keeps
// the file blob stores on its own disk, one replica of them, and writes
// each blob to the other replicas through their internal API. replication
// is this node's replica: its registration, the replica list the stores
// write to (blob.Peers) and the quorum the readiness checks.

// forcedRefreshEvery bounds how often freshList re-reads the replica list
// before its time: listings of the sessions of a gone replica, however
// many, cost the database one read a second at most.
var forcedRefreshEvery = time.Second

// replicaListMaxAge bounds how stale the cached replica list gets: the
// list is re-read this often, and the replica's row renewed every
// meta.HeartbeatEvery, with the node's. A var for tests.
var replicaListMaxAge = 5 * time.Second

type replication struct {
	self      string // the replica id (cluster.LoadReplicaID)
	node      string // this process's node id
	advertise string
	dataDir   string
	db        *meta.DB
	store     *repo.Store // the live blob stores, whose tmp/ the hourly pass sweeps; nil in tests that set none
	client    *cluster.Client
	sig       *cluster.Signer
	serverTLS *tls.Config // nil: plain HTTP on the internal port
	log       *slog.Logger

	mu       sync.RWMutex
	replicas []meta.Replica // every replica, by the last refresh

	// force (a semaphore of one) serializes the refreshes freshList forces,
	// at most one per forcedRefreshEvery; forcedAt is the last one's start.
	force           chan struct{}
	forcedAt        time.Time
	forcedRefreshes atomic.Int64 // for tests

	regMu      sync.Mutex
	registered bool
	// lost: another node holds the replica now (TouchReplica said so). This
	// node neither counts itself nor reports a quorum until a touch succeeds.
	lost atomic.Bool

	stats replicationStats // replication_admin.go

	loop     sync.Once
	stop     context.CancelFunc
	done     chan struct{}
	shutdown sync.Once
}

// newReplication prepares this node's replica: it needs the secret key (the
// nodes sign their requests with a key derived from it) and reads or
// creates the replica id in dataDir. It registers nothing: register does,
// once the node joined.
func newReplication(cfg *config.Config, db *meta.DB, nodeID string, key []byte, log *slog.Logger) (*replication, error) {
	if len(key) == 0 {
		return nil, errors.New("cluster.replication needs the secret key, which the nodes sign their requests with: set " +
			secretKeyEnv + " or secretKeyFile")
	}
	self, err := cluster.LoadReplicaID(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("replica id: %w", err)
	}
	sig, err := cluster.NewSigner(key)
	if err != nil {
		return nil, err
	}
	clientTLS, serverTLS, err := clusterTLS(cfg.Cluster.TLS)
	if err != nil {
		return nil, err
	}
	return &replication{self: self, node: nodeID, advertise: cfg.Cluster.AdvertiseURL, dataDir: cfg.DataDir, db: db,
		client: cluster.NewClient(self, sig, clientTLS), sig: sig, serverTLS: serverTLS,
		log: log.With("replica", self), done: make(chan struct{}), force: make(chan struct{}, 1)}, nil
}

// clusterTLS builds the TLS of the internal port from cluster.tls: the
// server's certificate, and the CA the peers' certificates are checked
// against (the system's when caFile is empty). Without certFile the port
// speaks plain HTTP.
func clusterTLS(c config.ClusterTLS) (client, server *tls.Config, err error) {
	client = &tls.Config{MinVersion: tls.VersionTLS12}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, nil, fmt.Errorf("cluster.tls.caFile: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, nil, fmt.Errorf("cluster.tls.caFile %s holds no PEM certificate", c.CAFile)
		}
		client.RootCAs = pool
	}
	if c.CertFile == "" {
		return client, nil, nil
	}
	cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("cluster.tls: %w", err)
	}
	return client, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}, nil
}

// register records that this node serves the replica (the node must have
// joined: a replica is in use while its node is live) and reads the
// replica list. It fails with meta.ErrReplicaInUse while another live node
// has the replica: two nodes on one data directory.
func (r *replication) register(ctx context.Context) error {
	r.regMu.Lock()
	defer r.regMu.Unlock()
	if r.registered {
		return nil
	}
	rep, err := r.db.RegisterReplica(ctx, r.self, r.advertise, r.node)
	if err != nil {
		return fmt.Errorf("register replica %s: %w", r.self, err)
	}
	r.registered = true
	r.log.Info("serving a replica of the file blob stores", "state", string(rep.State), "advertiseURL", r.advertise)
	return r.refresh(ctx)
}

// start keeps the replica list fresh, and the replica's row renewed once
// registered, until close.
func (r *replication) start() {
	r.loop.Do(func() {
		ctx, stop := context.WithCancel(context.Background())
		r.stop = stop
		go r.run(ctx)
	})
}

func (r *replication) run(ctx context.Context) {
	defer close(r.done)
	tick := time.NewTicker(min(replicaListMaxAge, meta.HeartbeatEvery))
	defer tick.Stop()
	var touched, expired, sampled time.Time
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		var err error
		if time.Since(touched) >= meta.HeartbeatEvery {
			touched = time.Now() // every HeartbeatEvery, however long the touch takes
			err = r.touch(ctx)
		}
		err = errors.Join(err, r.refresh(ctx)) // the list even when the touch failed
		if err != nil && !failing && ctx.Err() == nil {
			r.log.Warn("could not renew this replica's registration or re-read the replica list; the loaded list stays in force", "err", logsafe.Err(err))
		}
		failing = err != nil
		if time.Since(sampled) >= backlogSampleEvery {
			sampled = time.Now()
			if err := r.sampleBacklog(ctx); err != nil && ctx.Err() == nil {
				r.log.Debug("could not sample the replication backlog", "err", logsafe.Err(err))
			}
		}
		if time.Since(expired) >= sessionExpireEvery {
			expired = time.Now()
			if err := r.hourly(ctx); err != nil && ctx.Err() == nil {
				r.log.Warn("could not forget expired upload sessions or the backlog of decommissioned replicas; the next pass retries", "err", logsafe.Err(err))
			}
		}
	}
}

// sessionExpireEvery is how often each node sweeps its stores' tmp/ and
// forgets the upload session rows older than blob.SessionMaxAge and the
// backlog of decommissioned replicas (hourly).
const sessionExpireEvery = time.Hour

// hourly is the loop's hourly cleanup: sweepTmp, expireSessions, then, as
// a backstop, any backlog rows of a decommissioned replica (no node drains
// them; meta.DB.PruneDecommissionedBacklog says why there should be none).
func (r *replication) hourly(ctx context.Context) error {
	r.sweepTmp()
	err := r.expireSessions(ctx)
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	n, perr := r.db.PruneDecommissionedBacklog(pctx)
	if n > 0 {
		r.log.Info("dropped the backlog of decommissioned replicas", "rows", n)
	}
	return errors.Join(err, perr)
}

// sweepTmp removes the stale temp files and upload sessions of every
// store's tmp/ (blob.Store.SweepTmp). With replication each node's data
// directory is its own, and so are its stores' tmp/ directories: the
// leader's compaction and delete-temp-files tasks sweep only the leader's.
// A failure is logged; the next pass retries.
func (r *replication) sweepTmp() {
	if r.store == nil {
		return
	}
	for _, name := range r.store.StoreNames() {
		bs := r.store.StoreByName(name)
		if bs == nil {
			continue
		}
		n, err := bs.SweepTmp()
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			r.log.Warn("could not sweep stale temp files", "blobStore", name, "removed", n, "err", logsafe.Err(err))
		} else if n > 0 {
			r.log.Info("removed stale temp files and upload sessions", "blobStore", name, "removed", n)
		}
	}
}

// expireSessions forgets the upload sessions started more than
// blob.SessionMaxAge ago, the age the tmp sweep removes both kinds' files
// at: the rows a sweep did not report (the one at a store's open) or a
// replica gone for good left behind. Every node runs it; the DELETE is
// idempotent.
func (r *replication) expireSessions(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	n, err := r.db.ExpireUploadSessions(ctx, time.Now().Add(-blob.SessionMaxAge))
	if n > 0 {
		r.log.Info("forgot expired upload sessions", "sessions", n)
	}
	return err
}

// touch renews the replica's row; a row a restored database lacks is
// registered again, and so is one another node holds, which RegisterReplica
// takes back only once that node is no longer alive. While another live
// node holds the replica, this one is lost: it stops counting itself and
// reporting a quorum.
func (r *replication) touch(ctx context.Context) error {
	r.regMu.Lock()
	registered := r.registered
	r.regMu.Unlock()
	if !registered {
		return nil
	}
	err := r.db.TouchReplica(ctx, r.self, r.node, r.diskFree())
	if errors.Is(err, meta.ErrNotFound) || errors.Is(err, meta.ErrReplicaInUse) {
		if _, rerr := r.db.RegisterReplica(ctx, r.self, r.advertise, r.node); rerr == nil || errors.Is(err, meta.ErrNotFound) {
			err = rerr
		}
	}
	switch {
	case errors.Is(err, meta.ErrReplicaInUse):
		if !r.lost.Swap(true) {
			r.log.Error("another node took over this replica (two nodes use one data directory): this node no longer counts its copies toward the write quorum and is not writable", "err", logsafe.Err(err))
		}
	case err == nil:
		if r.lost.Swap(false) {
			r.log.Info("this node holds its replica again")
		}
	}
	return err
}

// refresh re-reads the replica list.
func (r *replication) refresh(ctx context.Context) error {
	_, err := r.reread(ctx)
	return err
}

// reread reads the replica list, caches it and returns it.
func (r *replication) reread(ctx context.Context) ([]meta.Replica, error) {
	ctx, cancel := context.WithTimeout(ctx, replicaListMaxAge)
	defer cancel()
	list, err := r.db.ListReplicas(ctx)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.replicas = list
	r.mu.Unlock()
	return list, nil
}

// close stops the loop, closes every blob store of store (they wait for
// their peer uploads) and gives up the replica, before the node leaves.
// Calling it again does nothing.
func (r *replication) close(store *repo.Store) {
	r.shutdown.Do(func() {
		if r.stop != nil {
			r.stop()
			<-r.done
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if store.Journal != nil { // its records go to the stores
			store.Journal.Flush(ctx)
		}
		for _, name := range store.StoreNames() {
			if bs := store.StoreByName(name); bs != nil {
				bs.Close()
			}
		}
		r.regMu.Lock()
		registered := r.registered
		r.regMu.Unlock()
		if registered {
			if err := r.db.ReleaseReplica(ctx, r.self, r.node); err != nil {
				r.log.Warn("could not release this replica; another node may take it over once this node's row expires", "err", logsafe.Err(err))
			}
		}
	})
}

// listen opens the internal port, its connections' receive buffers fixed
// as the public port's (sockBufListener): blob copies and forwarded uploads
// arrive on it.
func (r *replication) listen(addr string) (net.Listener, error) {
	raw, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	var ln net.Listener = sockBufListener{raw, false}
	if r.serverTLS != nil {
		ln = tls.NewListener(ln, r.serverTLS)
	}
	return ln, nil
}

// handler is the internal API over the live stores of store; forward
// serves the requests other nodes forward here (cluster.ForwardTarget).
func (r *replication) handler(store *repo.Store, forward http.Handler) http.Handler {
	return cluster.NewServer(r.self, r.sig, localStores{store}, forward)
}

// forwarder wraps h, the handler of api ("public" or "s3"), so that the
// requests of an upload session another replica holds go there.
func (r *replication) forwarder(api string, sessionOf func(*http.Request) (string, string, bool), h http.Handler) http.Handler {
	hc := r.client.HTTP()
	hc.Transport = countForwards{rt: hc.Transport, kind: forwardKind(api), stats: &r.stats}
	return cluster.Forwarder(api, r.self, sessionOf, r.sessionOwner, r.sig, hc, h)
}

// sessionOwner is the replica that holds a session, when it is another
// one that is alive: a decommissioned replica, or one whose node is gone,
// took the session with it, and this node answers that it is unknown. The
// owner and whether it is alive come from the database in the read that
// finds the session, not from the cached list: a node back from losing the
// database starts sessions as soon as it renewed its row
// (meta.DB.EnsureLive), sooner than any cache here would show it alive.
func (r *replication) sessionOwner(ctx context.Context, kind, id string) (cluster.Peer, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p, err := r.db.UploadSessionReplica(ctx, kind, id)
	if errors.Is(err, meta.ErrNotFound) || err == nil && p.ID == r.self {
		return cluster.Peer{}, false, nil // no session, its replica removed, or this one's
	}
	if err != nil {
		return cluster.Peer{}, false, err
	}
	return cluster.Peer{ID: p.ID, URL: p.AdvertiseURL}, p.State != meta.ReplicaDecommissioned && p.Alive, nil
}

// ownerIn finds replica id in list: live when it is not decommissioned and
// its node is alive.
func ownerIn(list []meta.Replica, id string) (x meta.Replica, live, found bool) {
	for _, x := range list {
		if x.ID == id {
			return x, x.State != meta.ReplicaDecommissioned && x.Alive, true
		}
	}
	return meta.Replica{}, false, false
}

// sessionRegistry records this replica's upload sessions in the database
// (repo.SessionRegistry).
type sessionRegistry struct{ r *replication }

// Start records the session once the other nodes see this node alive
// (meta.DB.EnsureLive): they forward its requests here only then.
func (s sessionRegistry) Start(ctx context.Context, kind, id, repo, info string) error {
	if err := s.r.db.EnsureLive(ctx); err != nil {
		return err
	}
	return s.r.db.StartUploadSession(ctx, meta.UploadSession{Kind: kind, ID: id, Repo: repo, Replica: s.r.self, Info: info})
}

func (s sessionRegistry) End(ctx context.Context, kind, id string) error {
	return s.r.db.EndUploadSession(ctx, kind, id)
}

// List leaves out the sessions of a replica that is gone as sessionOwner
// sees it (decommissioned, its node not alive, or no longer in the replica
// list, by a fresh list if the cached one has it so): their requests are
// answered as unknown.
func (s sessionRegistry) List(ctx context.Context, kind, repo string) ([]meta.UploadSession, error) {
	all, err := s.r.db.ListUploadSessions(ctx, kind, repo)
	if err != nil {
		return nil, err
	}
	cached := s.r.list()
	live := liveReplicas(cached)
	for _, x := range all {
		// As sessionOwner: a decommissioned replica is final.
		if p, _, known := ownerIn(cached, x.Replica); !live[x.Replica] && !(known && p.State == meta.ReplicaDecommissioned) {
			live = liveReplicas(s.r.freshList(ctx))
			break
		}
	}
	out := all[:0]
	for _, x := range all {
		if live[x.Replica] {
			out = append(out, x)
		}
	}
	return out, nil
}

// liveReplicas are the replicas of list that are not decommissioned and
// whose node is alive.
func liveReplicas(list []meta.Replica) map[string]bool {
	live := map[string]bool{}
	for _, x := range list {
		live[x.ID] = x.State != meta.ReplicaDecommissioned && x.Alive
	}
	return live
}

// localStores gives the internal API the local copy of a live file store.
type localStores struct{ s *repo.Store }

func (l localStores) Local(name string) (blob.LocalBackend, bool) {
	bs := l.s.StoreByName(name)
	if bs == nil {
		return nil, false
	}
	return bs.LocalBackend()
}

// freshList is the replica list read again now, unless another caller did
// within forcedRefreshEvery (then the cached list, which that read left):
// for a decision the cache could get wrong, such as a replica that seems
// gone because its node restarted since the last refresh. A caller waiting
// for another's read gives up with ctx and gets the cached list, and so
// does one whose read failed.
func (r *replication) freshList(ctx context.Context) []meta.Replica {
	select {
	case r.force <- struct{}{}:
	case <-ctx.Done():
		return r.list()
	}
	defer func() { <-r.force }()
	if time.Since(r.forcedAt) < forcedRefreshEvery {
		return r.list()
	}
	r.forcedAt = time.Now()
	r.forcedRefreshes.Add(1)
	list, err := r.reread(ctx)
	if err != nil {
		r.log.Debug("could not re-read the replica list", "err", logsafe.Err(err))
		return r.list()
	}
	return list
}

// list is the cached replica list.
func (r *replication) list() []meta.Replica {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.replicas
}

// HasQuorum reports whether enough active replicas are alive (their node
// has a live row) for a write: the readiness of
// /service/rest/v1/status/writable in replication mode.
func (r *replication) HasQuorum() bool {
	if r.lost.Load() {
		return false
	}
	active, alive := 0, 0
	for _, x := range r.list() {
		if x.State != meta.ReplicaActive {
			continue
		}
		active++
		if x.Alive {
			alive++
		}
	}
	return alive >= blob.Quorum(active)
}

// blob.Peers

func (r *replication) Self() blob.PeerRef { return blob.PeerRef{ID: r.self, URL: r.advertise} }

func (r *replication) SelfActive() bool {
	if r.lost.Load() {
		return false
	}
	for _, x := range r.list() {
		if x.ID == r.self {
			return x.State == meta.ReplicaActive
		}
	}
	return false
}

// Targets lists the replicas whose node is live before the others, as
// repairer.activePeers does: a read missing here falls back to them in
// this order.
func (r *replication) Targets() (active, joining []blob.PeerRef, activeCount int) {
	var down []blob.PeerRef // active, their node not live
	for _, x := range r.list() {
		if x.State == meta.ReplicaActive {
			activeCount++
		}
		if x.ID == r.self {
			continue
		}
		p := blob.PeerRef{ID: x.ID, URL: x.AdvertiseURL}
		switch {
		case x.State == meta.ReplicaActive && x.Alive:
			active = append(active, p)
		case x.State == meta.ReplicaActive:
			down = append(down, p)
		case x.State == meta.ReplicaJoining:
			joining = append(joining, p)
		}
	}
	return append(active, down...), joining, activeCount
}

func peer(p blob.PeerRef) cluster.Peer { return cluster.Peer{ID: p.ID, URL: p.URL} }

// countFailure counts err against peer p with count, unless ctx ended: the
// store cancels the uploads of a write that failed, and all on close.
func (r *replication) countFailure(ctx context.Context, p blob.PeerRef, err error, count func(string)) {
	if err != nil && ctx.Err() == nil {
		count(p.ID)
	}
}

func (r *replication) Put(ctx context.Context, p blob.PeerRef, store, sha string, size int64, open func() (io.ReadCloser, error)) error {
	err := r.client.TouchOrPut(ctx, peer(p), store, sha, size, open)
	r.countFailure(ctx, p, err, r.stats.peerWriteFailed)
	return err
}

func (r *replication) Get(ctx context.Context, p blob.PeerRef, store, sha, rng string) (io.ReadCloser, int64, error) {
	return r.client.GetBlob(ctx, peer(p), store, sha, rng)
}

func (r *replication) Stat(ctx context.Context, p blob.PeerRef, store, sha string) (blob.Info, error) {
	return r.client.StatBlob(ctx, peer(p), store, sha)
}

func (r *replication) RemoveIfOlder(ctx context.Context, p blob.PeerRef, store, sha string, cutoff time.Time) (bool, error) {
	removed, err := r.client.RemoveIfOlder(ctx, peer(p), store, sha, cutoff)
	r.countFailure(ctx, p, err, r.stats.peerRemoveFailed)
	return removed, err
}

func (r *replication) PutMeta(ctx context.Context, p blob.PeerRef, store, key string, data []byte) error {
	err := r.client.PutMeta(ctx, peer(p), store, key, data)
	r.countFailure(ctx, p, err, r.stats.peerWriteFailed)
	return err
}

func (r *replication) GetMeta(ctx context.Context, p blob.PeerRef, store, key string) ([]byte, error) {
	return r.client.GetMeta(ctx, peer(p), store, key)
}

func (r *replication) ListMeta(ctx context.Context, p blob.PeerRef, store, prefix string, fn func(key string) error) error {
	return r.client.ListMeta(ctx, peer(p), store, prefix, fn)
}

func (r *replication) RemoveMeta(ctx context.Context, p blob.PeerRef, store, key string) error {
	err := r.client.RemoveMeta(ctx, peer(p), store, key)
	r.countFailure(ctx, p, err, r.stats.peerRemoveFailed)
	return err
}

// NoQuorum counts a write the stores refused with blob.ErrNoQuorum
// (blob.QuorumObserver).
func (r *replication) NoQuorum(store string) { r.stats.quorumFailures.Add(1) }

// Queue records the copies the missing replicas lack, for the repair; a
// failure is logged (the full check finds them anyway).
func (r *replication) Queue(store, sha string, missing []blob.PeerRef) {
	items := make([]meta.BacklogItem, 0, len(missing))
	for _, p := range missing {
		items = append(items, meta.BacklogItem{Store: store, SHA256: sha, Replica: p.ID})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.db.QueueReplication(ctx, items); err != nil {
		r.log.Warn("could not queue the copies other replicas miss; the next full check fills them", "blobStore", store, "sha256", sha, "err", logsafe.Err(err))
	}
}
