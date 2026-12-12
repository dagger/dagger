package archive

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dagger/dagger/engine/slog"
	"go.opentelemetry.io/otel/trace"
)

const ManifestVersion = 5

const (
	DefaultTTL   = 7 * 24 * time.Hour
	DefaultQuota = int64(10 << 30)
)

type State string

const (
	StateActive      State = "active"
	StateFinalizing  State = "finalizing"
	StateClosed      State = "closed"
	StateInterrupted State = "interrupted"
	StateIncomplete  State = "incomplete"
)

// Unsealed reports whether an archive's session ended without a verified
// seal: the engine stopped before finalizing it, or finalization failed.
func (s State) Unsealed() bool {
	return s == StateInterrupted || s == StateIncomplete
}

type HighWater struct {
	Spans   int64 `json:"spans"`
	Logs    int64 `json:"logs"`
	Metrics int64 `json:"metrics"`
}

type Bootstrap struct {
	File    string `json:"file"`
	Records int64  `json:"records"`
}

// Manifest describes one archive. An archive is identified by its trace ID
// alone: the first session to register a trace owns its archive, except that
// an ended telemetry-only archive yields to an agent session, or to a plain
// session that started earlier (see RegisterTelemetryOnly), and an ended
// archive yields to a later session of the same CLI (see RegisterContinuable).
type Manifest struct {
	Version      int    `json:"version"`
	TraceID      string `json:"traceID"`
	MainClientID string `json:"mainClientID"`
	// TelemetryOnly marks the archive of a session that recorded no agent
	// state: it retains the session's telemetry for display, its bootstrap
	// has an empty roster, and it is never offered for agent restore.
	TelemetryOnly bool       `json:"telemetryOnly,omitempty"`
	State         State      `json:"state"`
	Title         string     `json:"title,omitempty"`
	StartedAt     time.Time  `json:"startedAt"`
	ClosedAt      *time.Time `json:"closedAt,omitempty"`
	ExpiresAt     time.Time  `json:"expiresAt"`
	SealAt        *time.Time `json:"sealAt,omitempty"`
	SizeBytes     int64      `json:"sizeBytes"`
	Bootstrap     Bootstrap  `json:"bootstrap,omitempty"`
	HighWater     HighWater  `json:"highWater"`
	Failure       string     `json:"failure,omitempty"`

	// ContinuationHash is the hex SHA-256 of the archive continuation token
	// the registering session's main client presented, if any. A later
	// session presenting the same token may continue the archive once it has
	// ended (see RegisterContinuable). It is persisted so continuation
	// survives an engine restart; the engine's archive API leaves it out.
	ContinuationHash string `json:"continuationHash,omitempty"`

	// Segments counts the sessions that registered the archive into its
	// store: a session that continues the archive into its store (see
	// RegisterContinuable) appends a segment. A continuing session that
	// never registers (it recorded no agent state) leaves its rows in the
	// store, past the sealed cut, uncounted; the next segment's cut covers
	// them. Zero, as in manifests written before segments were counted,
	// means one.
	Segments int `json:"segments,omitempty"`
}

// SegmentCount is how many sessions recorded into the archive's store.
func (manifest Manifest) SegmentCount() int {
	return max(manifest.Segments, 1)
}

// ErrContinuationStoreMismatch refuses a continuation of an archive by a
// session that records into another store than the archive's (see
// RegisterContinuable).
var ErrContinuationStoreMismatch = errors.New("a continuation must record into the archive's own store")

type FailureKind string

const (
	FailureNotFound FailureKind = "not_found"
	FailureState    FailureKind = "state"
	FailureCorrupt  FailureKind = "corrupt"
	FailureIO       FailureKind = "io"
)

type Failure struct {
	Kind  FailureKind `json:"kind"`
	State State       `json:"state,omitempty"`
	Err   error       `json:"-"`
}

func (e *Failure) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("archive %s: %v", e.Kind, e.Err)
	}
	if e.State != "" {
		return fmt.Sprintf("archive is %s", e.State)
	}
	return "archive " + string(e.Kind)
}
func (e *Failure) Unwrap() error { return e.Err }

type Config struct {
	Root        string
	TTL         time.Duration
	QuotaBytes  int64
	Now         func() time.Time
	RemoveStore func(string) (bool, error)
	// StoreSize reports the on-disk size of a main client's telemetry store.
	// It sizes archives that end unsealed, so they count toward the quota.
	StoreSize func(clientID string) (int64, error)
}

type Manager struct {
	root        string
	ttl         time.Duration
	quota       int64
	now         func() time.Time
	removeStore func(string) (bool, error)
	storeSize   func(string) (int64, error)

	// writeMu serializes manifest writers. mu guards the index; updates to
	// an existing archive hold it only to swap the index, never across their
	// disk syncs, so lookups do not stall behind a slow disk. A registration
	// holds it across its first write. The index changes only under both.
	writeMu sync.Mutex
	mu      sync.RWMutex
	entries map[string]*Manifest
	corrupt map[string]error
	// changed is closed and replaced whenever the index changes, under mu,
	// waking AwaitContinuable.
	changed chan struct{}
}

func NewManager(cfg Config) (*Manager, error) {
	if cfg.Root == "" {
		return nil, errors.New("archive root is required")
	}
	if cfg.TTL == 0 {
		cfg.TTL = DefaultTTL
	}
	if cfg.TTL < 0 {
		return nil, errors.New("archive TTL must be positive")
	}
	if cfg.QuotaBytes == 0 {
		cfg.QuotaBytes = DefaultQuota
	}
	if cfg.QuotaBytes < 0 {
		return nil, errors.New("archive quota must be positive")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if err := os.MkdirAll(cfg.Root, 0o700); err != nil {
		return nil, fmt.Errorf("create archive directory: %w", err)
	}
	m := &Manager{
		root: cfg.Root, ttl: cfg.TTL, quota: cfg.QuotaBytes, now: cfg.Now,
		removeStore: cfg.RemoveStore, storeSize: cfg.StoreSize,
		entries: map[string]*Manifest{}, corrupt: map[string]error{},
		changed: make(chan struct{}),
	}
	if err := m.load(); err != nil {
		return nil, err
	}
	return m, nil
}

// findLocked requires mu or writeMu.
func (m *Manager) findLocked(traceID string) (*Manifest, error) {
	if manifest, ok := m.entries[traceID]; ok {
		return manifest, nil
	}
	if err := m.corrupt[traceID]; err != nil {
		return nil, &Failure{Kind: FailureCorrupt, Err: err}
	}
	return nil, &Failure{Kind: FailureNotFound}
}

// load indexes the manifests under root. One bad manifest never fails the
// load: an unreadable or invalid one is indexed as corrupt, and one whose
// interrupted state cannot be persisted is still served as interrupted (the
// next startup retries the rewrite). Only an unreadable root fails.
func (m *Manager) load() error {
	files, err := os.ReadDir(m.root)
	if err != nil {
		return err
	}
	for _, file := range files {
		if file.IsDir() || filepath.Ext(file.Name()) != ".json" {
			continue
		}
		path := filepath.Join(m.root, file.Name())
		traceID := strings.TrimSuffix(file.Name(), filepath.Ext(file.Name()))
		manifest, err := readManifest(path, traceID)
		if err != nil {
			slog.Warn("skipping corrupt telemetry archive", "traceID", traceID, "err", err)
			m.corrupt[traceID] = err
			continue
		}
		if manifest.State == StateActive || manifest.State == StateFinalizing {
			manifest.State = StateInterrupted
			manifest.Failure = "engine stopped before graceful archive finalization"
			m.recordStoreSize(&manifest)
			if err := m.writeManifest(manifest); err != nil {
				slog.Warn("persist interrupted telemetry archive", "traceID", traceID, "err", err)
			}
		} else if manifest.State.Unsealed() && manifest.SizeBytes == 0 {
			// Unsealed before sizes were recorded; size it for quota accounting.
			m.recordStoreSize(&manifest)
		}
		m.entries[traceID] = &manifest
	}
	return nil
}

func readManifest(path, traceID string) (Manifest, error) {
	name := filepath.Base(path)
	data, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("read archive manifest %s: %w", name, err)
	}
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return Manifest{}, fmt.Errorf("decode archive manifest %s: %w", name, err)
	}
	if manifest.TraceID != traceID {
		return Manifest{}, errors.New("archive manifest filename and trace ID differ")
	}
	if err := validateManifest(manifest); err != nil {
		return Manifest{}, fmt.Errorf("invalid archive manifest %s: %w", name, err)
	}
	return manifest, nil
}

// recordStoreSize sizes an unsealed archive's store so it counts toward the
// quota. Sizing is best effort: on failure the previous size is kept.
func (m *Manager) recordStoreSize(manifest *Manifest) {
	if m.storeSize == nil {
		return
	}
	if size, err := m.storeSize(manifest.MainClientID); err == nil && size >= 0 {
		manifest.SizeBytes = size
	}
}

func validateManifest(manifest Manifest) error {
	if manifest.Version != ManifestVersion {
		return fmt.Errorf("unsupported version %d", manifest.Version)
	}
	if _, err := trace.TraceIDFromHex(manifest.TraceID); err != nil {
		return fmt.Errorf("trace ID: %w", err)
	}
	if manifest.MainClientID == "" {
		return errors.New("missing main client ID")
	}
	if filepath.Base(manifest.MainClientID) != manifest.MainClientID || manifest.MainClientID == "." || manifest.MainClientID == ".." {
		return errors.New("invalid archive store identity")
	}
	if manifest.Bootstrap.File != "" && manifest.Bootstrap.File != manifest.TraceID+".bootstrap" {
		return errors.New("invalid bootstrap filename")
	}
	if manifest.HighWater.Spans < 0 || manifest.HighWater.Logs < 0 || manifest.HighWater.Metrics < 0 || manifest.SizeBytes < 0 || manifest.Segments < 0 {
		return errors.New("invalid archive bounds")
	}
	switch manifest.State {
	case StateActive, StateFinalizing, StateClosed, StateInterrupted, StateIncomplete:
	default:
		return fmt.Errorf("unknown state %q", manifest.State)
	}
	if manifest.State == StateClosed && (manifest.ClosedAt == nil || manifest.SealAt == nil || manifest.Bootstrap.File == "") {
		return errors.New("closed archive is missing its finalized cut")
	}
	return nil
}

// Register creates the active archive for an agent session's trace. The first
// session to register a trace owns its archive; a later registration for the
// same trace (e.g. a nested session that inherited TRACEPARENT) fails. The one
// exception is an ended telemetry-only archive: agent state outranks a plain
// session's telemetry, so an agent session sharing its trace takes it over.
func (m *Manager) Register(traceID, mainClientID string) (Manifest, error) {
	return m.register(traceID, mainClientID, registration{})
}

// RegisterContinuable is Register for a session whose main client presented
// an archive continuation token; continuationHash is the token's hex SHA-256,
// recorded in the manifest. A process like `dagger agent` closes its engine
// session while idle and later opens a new one under the same trace, so a
// later registration presenting the same hash continues the trace's archive
// once its session has ended (closed, interrupted or incomplete), keeping its
// start time and title, since it is the same user session.
//
// storeID is the store the registering session's main client records into
// (Manifest.MainClientID). A session that found the archive to continue when
// it connected (see AwaitContinuable) records into the archive's own store,
// after the earlier sessions' rows: the archive then keeps its store and
// gains a segment, so every reader of the store sees every session. A
// continuation into another store (a session that fell back to a fresh store
// when it connected) is refused with ErrContinuationStoreMismatch: taking the
// archive over would leave its store, and every earlier session's telemetry,
// to store GC.
//
// An archive whose session is still active or finalizing is never continued.
// A nested session that inherited the trace has no token, or another one, so
// it is refused as by Register. An empty continuationHash is Register.
func (m *Manager) RegisterContinuable(traceID, storeID, continuationHash string) (Manifest, error) {
	return m.register(traceID, storeID, registration{continuationHash: continuationHash})
}

// AwaitContinuable returns the archive a session whose main client presented
// continuationHash for traceID would continue (see RegisterContinuable),
// waiting while its session is still active or finalizing: the CLI closes a
// session and connects the next one without waiting for the engine to seal
// the first. ok is false when there is no archive to continue: none for the
// trace, a telemetry-only one, or one registered with another token or none.
// A context that ends first returns its error.
func (m *Manager) AwaitContinuable(ctx context.Context, traceID, continuationHash string) (_ Manifest, ok bool, _ error) {
	if continuationHash == "" {
		return Manifest{}, false, nil
	}
	probe := Manifest{TraceID: traceID, ContinuationHash: continuationHash}
	for {
		m.mu.RLock()
		existing, exists := m.entries[traceID]
		var current Manifest
		if exists {
			current = *existing
		}
		changed := m.changed
		m.mu.RUnlock()
		if !exists || !continues(current, probe) {
			return Manifest{}, false, nil
		}
		if current.State == StateClosed || current.State.Unsealed() {
			return current, true, nil
		}
		select {
		case <-ctx.Done():
			return Manifest{}, false, fmt.Errorf("archive for trace %s is still %s: %w", traceID, current.State, context.Cause(ctx))
		case <-changed:
		}
	}
}

// notifyLocked wakes AwaitContinuable. It requires mu held for writing.
func (m *Manager) notifyLocked() {
	close(m.changed)
	m.changed = make(chan struct{})
}

// RegisterTelemetryOnly creates the active archive for a session that recorded
// no agent state, retaining its telemetry by trace ID. Sessions sharing a
// trace (a nested dagger-in-dagger session inherits its parent's) each hold
// only their own telemetry, so the earliest-started, outermost one keeps the
// trace: it supersedes an ended telemetry-only archive of a session that
// started after it. It never displaces any other archive.
func (m *Manager) RegisterTelemetryOnly(traceID, mainClientID string, startedAt time.Time) (Manifest, error) {
	return m.register(traceID, mainClientID, registration{telemetryOnly: true, startedAt: startedAt})
}

// registration holds what distinguishes the Register variants.
type registration struct {
	telemetryOnly    bool
	startedAt        time.Time
	continuationHash string
}

func (m *Manager) register(traceID, mainClientID string, reg registration) (Manifest, error) {
	if _, err := trace.TraceIDFromHex(traceID); err != nil {
		return Manifest{}, fmt.Errorf("invalid canonical trace ID: %w", err)
	}
	if mainClientID == "" {
		return Manifest{}, errors.New("main client ID is required")
	}
	now := m.now().UTC()
	startedAt := reg.startedAt
	if startedAt.IsZero() {
		startedAt = now
	}
	manifest := Manifest{
		Version: ManifestVersion, TraceID: traceID, MainClientID: mainClientID,
		TelemetryOnly: reg.telemetryOnly, ContinuationHash: reg.continuationHash,
		State: StateActive, StartedAt: startedAt.UTC(), ExpiresAt: now.Add(m.ttl),
	}
	if err := validateManifest(manifest); err != nil {
		return Manifest{}, err
	}
	// Every session that inherits the trace registers it from its telemetry
	// export, so a later registration fails without waiting on updates.
	m.mu.RLock()
	_, _, err := m.registrableLocked(manifest)
	m.mu.RUnlock()
	if err != nil {
		return Manifest{}, err
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	superseded, continued, err := m.registrableLocked(manifest)
	if err != nil {
		return Manifest{}, err
	}
	if continued {
		// The same user session, reconnected: it started when the archive
		// did, and keeps the title it was given.
		manifest.StartedAt = superseded.StartedAt
		manifest.Title = superseded.Title
		if superseded.MainClientID == manifest.MainClientID {
			// Recorded into the archive's own store: one more segment.
			manifest.Segments = superseded.SegmentCount() + 1
		}
	}
	// Unlike updates, the first write holds mu: a lookup racing a new
	// archive waits to find it rather than missing it.
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.writeManifest(manifest); err != nil {
		return Manifest{}, err
	}
	m.notifyLocked()
	if superseded != nil {
		// A superseded store other than the new archive's is no longer
		// kept, so store GC collects it. The sealed bootstrap of the earlier
		// cut goes either way: the archive seals anew when this session ends.
		if superseded.Bootstrap.File != "" {
			if err := os.Remove(filepath.Join(m.root, superseded.Bootstrap.File)); err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Warn("remove superseded archive bootstrap", "traceID", traceID, "err", err)
			}
		}
		*superseded = manifest
		return manifest, nil
	}
	m.entries[traceID] = &manifest
	return manifest, nil
}

// registrableLocked requires mu or writeMu. It returns the ended archive the
// registration would supersede, if any: a telemetry-only one, or one the
// registration continues (continued), presenting the same continuation hash.
func (m *Manager) registrableLocked(next Manifest) (superseded *Manifest, continued bool, _ error) {
	if existing, exists := m.entries[next.TraceID]; exists {
		ended := existing.State == StateClosed || existing.State.Unsealed()
		if ended && existing.TelemetryOnly && (!next.TelemetryOnly || next.StartedAt.Before(existing.StartedAt)) {
			return existing, false, nil
		}
		if ended && continues(*existing, next) {
			if existing.MainClientID != next.MainClientID {
				// Taking the archive over with another store would leave
				// its own store, with every earlier session's telemetry,
				// to store GC.
				return nil, false, fmt.Errorf("archive for trace %s records into store %s, not %s: %w",
					next.TraceID, existing.MainClientID, next.MainClientID, ErrContinuationStoreMismatch)
			}
			return existing, true, nil
		}
		// The state says why: a continuation that arrives while its
		// predecessor is still finalizing is refused as active or finalizing.
		return nil, false, fmt.Errorf("archive for trace %s is already registered: %w", next.TraceID, &Failure{Kind: FailureState, State: existing.State})
	}
	if err := m.corrupt[next.TraceID]; err != nil {
		return nil, false, &Failure{Kind: FailureCorrupt, Err: err}
	}
	return nil, false, nil
}

// continues reports whether next is a later session of the CLI that
// registered existing: both agent archives, registered with the same
// non-empty continuation hash.
func continues(existing, next Manifest) bool {
	if existing.TelemetryOnly || next.TelemetryOnly || existing.ContinuationHash == "" || next.ContinuationHash == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(existing.ContinuationHash), []byte(next.ContinuationHash)) == 1
}

func (m *Manager) BeginFinalizing(traceID string) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	current, err := m.mutable(traceID, StateActive)
	if err != nil {
		return err
	}
	next := *current
	next.State = StateFinalizing
	if err := m.writeManifest(next); err != nil {
		return err
	}
	m.publish(current, next)
	return nil
}

// FinalizeInput is the sealed cut. The caller built and verified the
// bootstrap for exactly this cut.
type FinalizeInput struct {
	HighWater        HighWater
	SealAt           time.Time
	StoreSizeBytes   int64
	BootstrapBytes   []byte
	BootstrapRecords int64
}

func (m *Manager) Finalize(traceID string, in FinalizeInput) (Manifest, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	ent, err := m.mutable(traceID, StateFinalizing)
	if err != nil {
		return Manifest{}, err
	}
	now := m.now().UTC()
	sealAt := in.SealAt.UTC()
	if sealAt.IsZero() {
		sealAt = now
	}
	sidecar := traceID + ".bootstrap"
	if err := atomicWrite(filepath.Join(m.root, sidecar), in.BootstrapBytes, 0o600); err != nil {
		return Manifest{}, fmt.Errorf("write archive bootstrap: %w", err)
	}
	next := *ent
	next.State = StateClosed
	next.ClosedAt = &now
	next.ExpiresAt = now.Add(m.ttl)
	next.SealAt = &sealAt
	next.HighWater = in.HighWater
	next.Bootstrap = Bootstrap{File: sidecar, Records: in.BootstrapRecords}
	next.SizeBytes = in.StoreSizeBytes + int64(len(in.BootstrapBytes))
	next.Failure = ""
	if err := m.writeManifest(next); err != nil {
		next.State = StateIncomplete
		next.Failure = err.Error()
		_ = m.writeManifest(next)
		m.publish(ent, next)
		return Manifest{}, err
	}
	m.publish(ent, next)
	return next, nil
}

func (m *Manager) MarkIncomplete(traceID string, cause error) error {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	ent, err := m.findLocked(traceID)
	if err != nil {
		return err
	}
	next := *ent
	next.State = StateIncomplete
	if cause != nil {
		next.Failure = cause.Error()
	}
	m.recordStoreSize(&next)
	err = m.writeManifest(next)
	m.publish(ent, next)
	return err
}

// SetTitle records the session title the main client published into an active
// archive's trace. It is persisted immediately, so an archive recovered after
// an engine crash keeps it, and the sealed manifest inherits it. The title is
// sanitized first; an unchanged or empty title writes nothing.
func (m *Manager) SetTitle(traceID, title string) error {
	title = SanitizeTitle(title)
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	ent, err := m.mutable(traceID, StateActive)
	if err != nil {
		return err
	}
	if title == "" || title == ent.Title {
		return nil
	}
	next := *ent
	next.Title = title
	if err := m.writeManifest(next); err != nil {
		return err
	}
	m.publish(ent, next)
	return nil
}

// MaxTitleRunes bounds an archive title. Titles come from trace records any
// session producer can emit, and listings print them to a terminal.
const MaxTitleRunes = 120

// SanitizeTitle reduces a trace-derived title to one bounded, printable line:
// control and format characters (including bidi overrides) are dropped or
// turned into spaces, whitespace runs collapse, and long titles are cut with an
// ellipsis.
func SanitizeTitle(title string) string {
	// Bound the work before normalizing; the rune cut below is authoritative.
	truncated := false
	if limit := MaxTitleRunes * utf8.UTFMax; len(title) > limit {
		title, truncated = title[:limit], true
	}
	title = strings.ToValidUTF8(title, "")
	title = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r), unicode.IsControl(r):
			return ' '
		case unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, title)
	title = strings.Join(strings.Fields(title), " ")
	runes := []rune(title)
	if len(runes) > MaxTitleRunes {
		truncated = true
	}
	if !truncated || title == "" {
		return title
	}
	if len(runes) > MaxTitleRunes-1 {
		runes = runes[:MaxTitleRunes-1]
	}
	return strings.TrimSpace(string(runes)) + "…"
}

// publish swaps a written manifest into the index. Callers hold writeMu.
func (m *Manager) publish(ent *Manifest, next Manifest) {
	m.mu.Lock()
	defer m.mu.Unlock()
	*ent = next
	m.notifyLocked()
}

func (m *Manager) mutable(traceID string, want State) (*Manifest, error) {
	ent, err := m.findLocked(traceID)
	if err != nil {
		return nil, err
	}
	if ent.State != want {
		return nil, &Failure{Kind: FailureState, State: ent.State}
	}
	return ent, nil
}

// BootstrapPath is where a sealed archive's agent bootstrap is stored.
func (m *Manager) BootstrapPath(traceID string) string {
	return filepath.Join(m.root, traceID+".bootstrap")
}

type Page struct {
	Archives []Manifest `json:"archives"`
	Next     string     `json:"next,omitempty"`
}

// List pages through agent archives, the sessions `dagger agent -r` can
// resume. Telemetry-only archives are left out: they have no agent state.
func (m *Manager) List(after, excludeTraceID string, limit int) Page {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	m.mu.RLock()
	all := make([]Manifest, 0, len(m.entries))
	for traceID, ent := range m.entries {
		if traceID != excludeTraceID && traceID > after && !ent.TelemetryOnly {
			manifest := *ent
			if manifest.Title == "" {
				manifest.Title = "Agent session " + manifest.StartedAt.Format(time.RFC3339)
			}
			all = append(all, manifest)
		}
	}
	m.mu.RUnlock()
	sort.Slice(all, func(i, j int) bool { return all[i].TraceID < all[j].TraceID })
	page := Page{Archives: all}
	if len(page.Archives) > limit {
		page.Archives = page.Archives[:limit]
		page.Next = page.Archives[len(page.Archives)-1].TraceID
	}
	return page
}

func (m *Manager) Manifest(traceID string) (Manifest, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ent, err := m.findLocked(traceID)
	if err != nil {
		return Manifest{}, err
	}
	return *ent, nil
}

func (m *Manager) KeepSet() map[string]bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	keep := make(map[string]bool, len(m.entries))
	for _, ent := range m.entries {
		keep[ent.MainClientID] = true
	}
	return keep
}

// GC deletes expired archives, then the oldest ended archives (closed or
// unsealed) until the retained ones fit the quota, telemetry-only archives
// before agent archives. The last ended archive in that order is kept even
// when it alone exceeds the quota; overage reports by how much. An archive
// whose store is still open is left in place and retried by the next GC.
func (m *Manager) GC() (overage int64, err error) {
	now := m.now()
	var doomed, ended []Manifest
	m.mu.RLock()
	for _, ent := range m.entries {
		switch {
		case ent.State != StateClosed && !ent.State.Unsealed():
			// Active or finalizing: owned by a live session.
		case !ent.ExpiresAt.After(now):
			doomed = append(doomed, *ent)
		default:
			ended = append(ended, *ent)
		}
	}
	m.mu.RUnlock()
	// Telemetry-only archives are evicted first, so retaining every
	// session's telemetry never costs an agent archive its place.
	sort.Slice(ended, func(i, j int) bool {
		if ended[i].TelemetryOnly != ended[j].TelemetryOnly {
			return ended[i].TelemetryOnly
		}
		ei, ej := ended[i].endedAt(), ended[j].endedAt()
		if !ei.Equal(ej) {
			return ei.Before(ej)
		}
		return ended[i].TraceID < ended[j].TraceID
	})
	var retained int64
	for _, manifest := range ended {
		retained += manifest.SizeBytes
	}
	for _, manifest := range ended[:max(len(ended)-1, 0)] {
		if retained <= m.quota {
			break
		}
		doomed = append(doomed, manifest)
		retained -= manifest.SizeBytes
	}
	if retained > m.quota {
		overage = retained - m.quota
	}
	for _, manifest := range doomed {
		err = errors.Join(err, m.delete(manifest))
	}
	return overage, err
}

// endedAt orders archives for quota eviction. An unsealed archive has no close
// time, so it ages from when its session started.
func (manifest Manifest) endedAt() time.Time {
	if manifest.ClosedAt != nil {
		return *manifest.ClosedAt
	}
	return manifest.StartedAt
}

func (m *Manager) delete(manifest Manifest) error {
	if m.removeStore != nil {
		removed, err := m.removeStore(manifest.MainClientID)
		if err != nil || !removed {
			return err
		}
	}
	var result error
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	if current, ok := m.entries[manifest.TraceID]; !ok || current.MainClientID != manifest.MainClientID || !current.StartedAt.Equal(manifest.StartedAt) ||
		current.SegmentCount() != manifest.SegmentCount() || current.State != manifest.State {
		// Superseded or continued by an agent session since GC chose it:
		// the files are the new owner's now. (A session continuing the
		// archive into its store holds the store open from when it
		// connects, so removeStore spared that.)
		return nil
	}
	if manifest.Bootstrap.File != "" {
		if err := os.Remove(filepath.Join(m.root, manifest.Bootstrap.File)); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	result = errors.Join(result, removeAndSync(filepath.Join(m.root, manifest.TraceID+".json")))
	if result == nil {
		m.mu.Lock()
		delete(m.entries, manifest.TraceID)
		m.notifyLocked()
		m.mu.Unlock()
	}
	return result
}

func (m *Manager) writeManifest(manifest Manifest) error {
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(m.root, manifest.TraceID+".json"), data, 0o600)
}

func atomicWrite(path string, data []byte, mode os.FileMode) (rerr error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if rerr != nil {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func removeAndSync(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
