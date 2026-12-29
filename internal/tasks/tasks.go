// Package tasks runs the scheduled maintenance tasks (plan 11 Decision 7):
// blob store compaction, repository cleanup and Maven metadata rebuilds.
// Tasks are rows of the tasks table; a scheduler goroutine checks for due
// tasks every 30 s and runs at most one task at a time, which "run now"
// shares. With several nodes on one database the one at a time
// holds across them (the cluster lock tasks.run), only the leader (the
// scheduler lease) runs the due tasks, and a run shows on every node.
package tasks

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"commandcenter/internal/cleanup"
	"commandcenter/internal/format/maven"
	"commandcenter/internal/logsafe"
	"commandcenter/internal/meta"
	"commandcenter/internal/replication"
	"commandcenter/internal/repo"
	"commandcenter/internal/transfer"
	"commandcenter/internal/vuln"
)

// Task types.
const (
	TypeCompact = "blobstore.compact"
	TypeCleanup = "repository.cleanup"
	TypeRebuild = "repository.rebuild-metadata"
	TypeVerify  = "repository.verify-blobs"
	TypePurge   = "maven.purge-snapshots"
	TypeRecalc  = "blobstore.recalculate-size"
	TypeTemp    = "blobstore.delete-temp-files"

	TypePurgeUserTokens = "security.purge-expired-user-tokens"
	TypePurgeUnused     = "repository.purge-unused"
)

// Seed tasks (Decision 7): created on the first start of a new database
// (no task and no seed flag); the settings flag keeps a deleted seed from
// coming back. The compaction seed cannot be deleted. The cleanup seed
// (core-16, Nexus's "Cleanup service") applies the repositories' cleanup
// policies nightly; it is never added to a database that existed before
// it, where it would start deleting what no task deleted until then.
const (
	SeedID              = "compact-blobstore"
	CleanupSeedID       = "cleanup-service"
	seedFlag            = "tasks.seeded"
	seedSchedule        = "daily:03:00"
	cleanupSeedSchedule = "daily:01:00"
	// VerifySeedID retries the uploads the firewall has pending, hourly.
	VerifySeedID       = "firewall-verify-pending"
	verifySeedSchedule = "hourly:00"
)

// Defaults of the run limits.
const (
	DefaultInterval      = 30 * time.Second
	DefaultRunTimeout    = 6 * time.Hour
	DefaultMaxComponents = 5000
	maxNameLen           = 100
	maxCleanupRepos      = 1000
	// MaxNotifyEmail is how many failure notification addresses a task may have.
	MaxNotifyEmail = 20
)

// ErrNotFound is returned for a task that does not exist.
var ErrNotFound = meta.ErrNotFound

// ErrSeedTask refuses to delete the built-in compaction task: without it the
// blob store would never be compacted again, and it is not re-created on
// restart. Disable it instead.
var ErrSeedTask = errors.New("the built-in task " + SeedID + " cannot be deleted; disable it instead")

// BusyError refuses a run (or a delete) while a task is running.
type BusyError struct{ Running string }

func (e *BusyError) Error() string {
	if e.Running == "" {
		return "a task is already running"
	}
	return fmt.Sprintf("task %q is running", e.Running)
}

// Service owns the task definitions, the scheduler and the runs.
type Service struct {
	DB       *meta.DB
	Repos    *repo.Registry
	GC       func(ctx context.Context, store string) (int, int64, error) // blobstore.compact: blobs and bytes removed; store "" means all
	Deleters *cleanup.Registry                                           // repository.cleanup
	Maven    *maven.Handler                                              // repository.rebuild-metadata, maven.purge-snapshots
	Store    *repo.Store                                                 // blob stores: verify-blobs, recalculate-size, delete-temp-files
	// Rebuilders are the hosted formats whose derived index files
	// repository.rebuild-metadata regenerates, by format (Maven uses Maven).
	Rebuilders map[string]repo.MetadataRebuilder
	Docker     DockerCollector // docker.gc; nil: not available
	Events     repo.EventSink  // task.run and cleanup events; nil records none
	Mail       Mailer          // failure e-mails (SendAsync never blocks); nil: none
	Metrics    Flusher         // pending download counts, flushed before cleanup evaluates; nil: none
	Log        *slog.Logger    // run logs go here too (and so to the log ring)
	Vuln       *vuln.Service   // vulnerability.sync and vulnerability.scan; nil: not available

	Transfer *transfer.Service // repository.export and repository.import; nil: not available

	Replication *replication.Service // repository.pull-replication; nil: not available

	// BlobReplica is this node's replica of the file blob stores
	// (cluster.replication) for blobstore.group-remove-member; nil without.
	BlobReplica BlobReplica

	// OwnerGone reports whether a token owner key no longer resolves
	// (security.purge-api-keys); nil: not available.
	OwnerGone func(ctx context.Context, owner string) (bool, error)

	// Test hooks and limits; zero values mean the defaults.
	Now           func() time.Time
	Loc           *time.Location   // schedule zone; nil is time.Local
	Ticks         <-chan time.Time // replaces the scheduler's ticker
	Interval      time.Duration    // scheduler tick
	RunTimeout    time.Duration    // per run
	MaxComponents int              // cleanup components deleted per run
	ScanBudget    int              // cleanup assets read per repository
	RebuildScan   int              // rebuild-metadata assets read

	// repository.change-blobstore: how long to wait for the rows of writes
	// begun before a move (0: 5 s), and a hook after each blob copied.
	MoveSettle    time.Duration
	AfterMoveCopy func(repo, sha string)

	// recordRun stores a run (DB.RecordTaskRun); a field so tests can fail it.
	recordRun func(ctx context.Context, id string, r meta.TaskRun, next func(meta.Task) (time.Time, bool)) error
	policySig atomic.Uint64 // bumped by PolicyChanged

	mu       sync.Mutex
	running  string // id of the task being run, "" if none
	base     context.Context
	cancel   context.CancelFunc
	started  bool
	loopDone chan struct{}           // closed when the scheduler loop has returned
	runDone  chan struct{}           // closed when the run in progress has finished; nil if none
	runCtx   context.Context         // the run in progress's context, before its timeout
	runStop  context.CancelCauseFunc // cancels runCtx with ErrStopped (StopRun)
	unlock   func()                  // releases runLock, which the run in progress holds
	// deferred holds, per task, the next run kept in memory when a
	// scheduled run could not be recorded (the stored next_run is stale):
	// the task is not due before it. The zero time: not due again.
	deferred map[string]time.Time
}

// Mailer queues an e-mail without blocking (mail.Sender).
type Mailer interface {
	SendAsync(cfg meta.SMTP, to []string, subject, body string)
}

// Flusher writes pending download counts and tells the newest pending
// download of a file (metrics.Recorder).
type Flusher interface {
	Flush(ctx context.Context) error
	PendingDownload(repo, path string) time.Time
}

// ErrStopped is the cause of a run stopped with StopRun.
var ErrStopped = errors.New("stopped on request")

// PolicyChanged tells a running cleanup, on this node or another, that a
// cleanup policy was edited, so it reads its policy again before the next
// component.
func (s *Service) PolicyChanged() {
	s.policySig.Add(1)
	s.notify("policies")
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) loc() *time.Location {
	if s.Loc != nil {
		return s.Loc
	}
	return time.Local
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.DiscardHandler)
}

// Running returns the id of the task being run, on this node or another
// live one, "" if none.
func (s *Service) Running() string {
	s.mu.Lock()
	id := s.running
	s.mu.Unlock()
	if id != "" {
		return id
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, err := s.DB.RunningTask(ctx, s.DB.NodeID())
	if err != nil {
		s.log().Warn("could not read which task another node runs", "err", logsafe.Err(err))
	}
	return id
}

// FlushWait is how long a cleanup gives the other nodes to write their
// pending download counts after asking them; a variable for tests.
var FlushWait = 2 * time.Second

// flushOthers asks the other live nodes to write their pending download
// counts (Notify "flush") and waits FlushWait, so that lastDownloadedDays
// sees their downloads too. Only with another live node.
func (s *Service) flushOthers(ctx context.Context) {
	if s.Metrics == nil {
		return
	}
	nodes, err := s.DB.Nodes(ctx)
	if err != nil {
		s.log().Warn("could not list the nodes whose download counts cleanup needs", "err", logsafe.Err(err))
		return
	}
	if !slices.ContainsFunc(nodes, func(n meta.Node) bool { return n.Alive && n.ID != s.DB.NodeID() }) || s.notify("flush") != nil {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(FlushWait):
	}
}

// flushLocal writes this node's pending download counts for a cleanup on
// another node, within its FlushWait.
func (s *Service) flushLocal() {
	ctx, cancel := context.WithTimeout(context.Background(), FlushWait)
	defer cancel()
	if err := s.Metrics.Flush(ctx); err != nil {
		s.log().Warn("could not write the pending download counts a cleanup on another node asked for", "err", logsafe.Err(err))
	}
}

// notify sends topic to every node (meta.DB.Notify), logging a failure.
func (s *Service) notify(topic string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := s.DB.Notify(ctx, topic)
	if err != nil {
		s.log().Warn("could not notify the other nodes", "topic", topic, "err", logsafe.Err(err))
	}
	return err
}

// TypeName is the English display name of a task type.
func TypeName(typ string) string {
	if d, ok := types[typ]; ok {
		return d.name
	}
	return typ
}

// ParamSpec describes one parameter of a task type for a generic form.
type ParamSpec struct {
	Name     string `json:"name"`
	Type     string `json:"type"` // string, bool, int, bytes, repository, blobStore or format
	Required bool   `json:"required,omitempty"`
	Default  any    `json:"default,omitempty"`
	Help     string `json:"help,omitempty"`
}

// Params lists the parameters of a task type, nil for an unknown type.
func Params(typ string) []ParamSpec { return types[typ].fields }

// Types lists the task types, sorted.
func Types() []string {
	out := make([]string, 0, len(types))
	for t := range types {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// NextRun returns when t runs next after now: the zero time for a manual
// schedule, a once in the past, an unparsable schedule or a disabled task.
func (s *Service) NextRun(t meta.Task, now time.Time) time.Time {
	if !t.Enabled {
		return time.Time{}
	}
	sc, err := ParseScheduleIn(t.Schedule, s.loc())
	if err != nil {
		return time.Time{}
	}
	return sc.Next(now, s.loc())
}

// Seed creates the seed tasks on the first start of a new database (see
// SeedID).
func (s *Service) Seed(ctx context.Context) error {
	seeds := []meta.Task{
		{ID: SeedID, Name: "Compact blob store", Type: TypeCompact, Schedule: seedSchedule, Params: "{}", Enabled: true},
		{ID: CleanupSeedID, Name: "Cleanup service", Type: TypeCleanup, Schedule: cleanupSeedSchedule, Params: `{"repos":[]}`, Enabled: true},
		verifySeed(),
	}
	for i := range seeds {
		seeds[i].NextRun = s.NextRun(seeds[i], s.now())
	}
	seeded, err := s.DB.SeedTask(ctx, seedFlag, seeds...)
	if err != nil {
		return fmt.Errorf("seed tasks: %w", err)
	}
	if seeded {
		for _, t := range seeds {
			s.log().Info("created the scheduled task "+t.ID, "schedule", t.Schedule)
		}
	}
	return nil
}

// verifySeed is the firewall.verify-pending task Seed and EnsureVerifyPending
// create.
func verifySeed() meta.Task {
	return meta.Task{ID: VerifySeedID, Name: "Verify pending uploads", Type: TypeFirewallVerifyPending, Schedule: verifySeedSchedule, Params: "{}", Enabled: true}
}

// EnsureVerifyPending creates the firewall.verify-pending task of the seed
// (hourly) when no task of that type exists, and reports whether it did. A
// hosted repository whose firewall verifies uploads calls it when it is
// saved: without the task, a pending upload is judged again only when a
// checksum bundle is imported.
func (s *Service) EnsureVerifyPending(ctx context.Context) (bool, error) {
	list, err := s.DB.ListTasks(ctx)
	if err != nil {
		return false, err
	}
	for _, t := range list {
		if t.Type == TypeFirewallVerifyPending {
			return false, nil
		}
	}
	t := verifySeed()
	t.NextRun = s.NextRun(t, s.now())
	switch err := s.DB.CreateTask(ctx, t); {
	case errors.Is(err, meta.ErrExists): // another node's save created it meanwhile
		return false, nil
	case err != nil:
		return false, err
	}
	s.log().Info("created the scheduled task "+t.ID, "schedule", t.Schedule)
	return true, nil
}

// Def is a task definition as the API receives it. Enabled nil means true
// on create and "unchanged" on update; Type may be omitted on update.
type Def struct {
	Name     string          `json:"name"`
	Type     string          `json:"type"`
	Schedule string          `json:"schedule"`
	Params   json.RawMessage `json:"params"`
	Enabled  *bool           `json:"enabled"`
	// NotifyEmail lists who is mailed when a run fails. Nil means none on
	// create and "unchanged" on update; an empty list clears it.
	NotifyEmail []string `json:"notifyEmail"`
	// NotifyOn is NotifyFailure (the default: failed runs are mailed) or
	// NotifySuccessFailure (finished runs too, never stopped ones); ""
	// means the default on create and "unchanged" on update.
	NotifyOn string `json:"notifyOn"`
}

// Notification conditions (Def.NotifyOn).
const (
	NotifyFailure        = "failure"
	NotifySuccessFailure = "success_failure"
)

// List returns every task, without the last logs.
func (s *Service) List(ctx context.Context) ([]meta.Task, error) { return s.DB.ListTasks(ctx) }

// Get returns one task with its last log.
func (s *Service) Get(ctx context.Context, id string) (meta.Task, error) {
	return s.DB.GetTask(ctx, id)
}

// Create validates d and stores it as a new task with a generated id.
func (s *Service) Create(ctx context.Context, d Def) (meta.Task, error) {
	t := meta.Task{Type: d.Type, Enabled: d.Enabled == nil || *d.Enabled}
	if err := s.apply(&t, d, nil); err != nil {
		return meta.Task{}, err
	}
	var b [8]byte
	rand.Read(b[:])
	t.ID = hex.EncodeToString(b[:])
	if err := s.DB.CreateTask(ctx, t); err != nil {
		return meta.Task{}, err
	}
	return s.DB.GetTask(ctx, t.ID)
}

// Update changes the name, schedule, params and enabled flag of task id.
// An omitted (empty or null) field is kept, and a value equal to the stored
// one is not validated again: a task whose once time passed, or whose
// repository was deleted, can still be renamed or disabled. The next run is
// recomputed when the schedule or the enabled flag changes. The type cannot
// change.
func (s *Service) Update(ctx context.Context, id string, d Def) (meta.Task, error) {
	t, err := s.DB.GetTask(ctx, id)
	if err != nil {
		return meta.Task{}, err
	}
	if d.Type != "" && d.Type != t.Type {
		return meta.Task{}, &repo.ValidationError{Errors: []string{"the type of a task cannot change"}}
	}
	prev := t
	if d.Enabled != nil {
		t.Enabled = *d.Enabled
	}
	if d.Name == "" {
		d.Name = prev.Name
	}
	if strings.TrimSpace(d.Schedule) == "" {
		d.Schedule = prev.Schedule
	}
	if isNull(d.Params) {
		d.Params = json.RawMessage(prev.Params)
	}
	if err := s.apply(&t, d, &prev); err != nil {
		return meta.Task{}, err
	}
	if t.Schedule == prev.Schedule && t.Enabled == prev.Enabled {
		t.NextRun = prev.NextRun
	}
	if err := s.DB.UpdateTask(ctx, t); err != nil {
		return meta.Task{}, err
	}
	if !t.NextRun.Equal(prev.NextRun) {
		s.mu.Lock()
		delete(s.deferred, id) // the stored next run is current again
		s.mu.Unlock()
	}
	return s.DB.GetTask(ctx, id)
}

func isNull(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	return len(b) == 0 || string(b) == "null"
}

// Delete removes task id and its cleanup scan cursors; a running task cannot
// be deleted.
func (s *Service) Delete(ctx context.Context, id string) error {
	if id == SeedID {
		return ErrSeedTask
	}
	if s.Running() == id {
		return &BusyError{Running: id}
	}
	if err := s.DB.DeleteTask(ctx, id); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.deferred, id)
	s.mu.Unlock()
	if err := s.DB.DeleteSettings(ctx, cursorPrefix(id)); err != nil {
		s.log().Warn("could not delete the cleanup scan cursors of a deleted task", "task", id, "err", logsafe.Err(err))
	}
	return nil
}

// apply validates d's name, schedule and params against t.Type and stores
// their canonical forms and the next run in t. With prev (an update), a
// schedule or params equal to the stored ones are not checked against the
// present (time, repositories). Problems are reported as one
// *repo.ValidationError.
func (s *Service) apply(t *meta.Task, d Def, prev *meta.Task) error {
	var errs []string
	name := strings.TrimSpace(d.Name)
	switch {
	case name == "":
		errs = append(errs, "name is required")
	case utf8.RuneCountInString(name) > maxNameLen:
		errs = append(errs, fmt.Sprintf("name must be at most %d characters", maxNameLen))
	case strings.ContainsFunc(name, unicode.IsControl):
		errs = append(errs, "name must not contain control characters")
	}
	t.Name = name

	if d.NotifyEmail != nil {
		list, nerrs := normalizeNotify(d.NotifyEmail)
		errs = append(errs, nerrs...)
		t.NotifyEmail = list
	} else if t.NotifyEmail == nil {
		t.NotifyEmail = []string{}
	}
	switch d.NotifyOn {
	case NotifyFailure, NotifySuccessFailure:
		t.NotifyOn = d.NotifyOn
	case "":
		if t.NotifyOn == "" {
			t.NotifyOn = NotifyFailure
		}
	default:
		errs = append(errs, fmt.Sprintf("notifyOn %q: use %s or %s", clipStr(d.NotifyOn, 40), NotifyFailure, NotifySuccessFailure))
	}

	now := s.now()
	sc, err := ParseScheduleIn(d.Schedule, s.loc())
	if err != nil {
		errs = append(errs, err.Error())
	} else {
		t.Schedule = sc.String()
		unchanged := prev != nil && t.Schedule == prev.Schedule
		switch {
		case unchanged:
		case sc.Kind == Once && !sc.At.After(now):
			errs = append(errs, "the once time is in the past")
		case sc.Kind == Cron && sc.Next(now, s.loc()).IsZero():
			errs = append(errs, "the cron expression has no time left before the year 2100")
		}
	}

	def, ok := types[t.Type]
	if !ok {
		errs = append(errs, fmt.Sprintf("unknown type %q: use %s", t.Type, strings.Join(Types(), ", ")))
	} else {
		if prev != nil && t.Type == TypePurge {
			d.Params = keepScope(d.Params, prev.Params)
		}
		params, perrs := def.params(s, d.Params, false)
		if len(perrs) > 0 || prev == nil || params != prev.Params {
			params, perrs = def.params(s, d.Params, true)
		}
		errs = append(errs, perrs...)
		t.Params = params
	}
	if len(errs) > 0 {
		return &repo.ValidationError{Errors: errs}
	}
	t.NextRun = s.NextRun(*t, now)
	return nil
}

// normalizeNotify trims and checks the notification addresses.
func normalizeNotify(in []string) ([]string, []string) {
	if len(in) > MaxNotifyEmail {
		return nil, []string{fmt.Sprintf("notifyEmail takes at most %d addresses", MaxNotifyEmail)}
	}
	out := make([]string, 0, len(in))
	var errs []string
	for _, a := range in {
		a = strings.TrimSpace(a)
		if _, err := mail.ParseAddress(a); err != nil || len(a) > 254 || strings.ContainsFunc(a, unicode.IsControl) {
			errs = append(errs, fmt.Sprintf("notifyEmail: %q is not a valid e-mail address", clipStr(a, 60)))
			continue
		}
		out = append(out, a)
	}
	return out, errs
}

func clipStr(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// decodeParams decodes raw (null or absent means {}) into v, refusing
// unknown fields.
func decodeParams(raw json.RawMessage, v any) error {
	if isNull(raw) {
		raw = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid params: %v", err)
	}
	if dec.More() {
		return errors.New("invalid params: trailing data")
	}
	return nil
}

func encodeParams(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
