// Package wcprof implements cheap wall-clock profiling for the engine.
//
// It records operation intervals, wait (blocked-on) intervals, and link
// events into an in-memory buffer, for offline analysis of where wall-clock
// time goes and which operation classes are bottlenecks. It is intentionally
// not OTel: events are fixed-size structs appended to sharded in-memory
// buffers, with all strings interned. The expensive work (graph
// reconstruction, counterfactual simulation) happens offline after dumping
// the buffer via the engine debug endpoint.
//
// Recording can be enabled two ways:
//
//   - Engine-global: the engine's --wcprof flag, or POSTing "on" to the
//     /debug/wcprof/enabled endpoint.
//     All work on the engine is recorded until "off" is POSTed to the same
//     endpoint.
//   - Per-session: a client connecting with ClientMetadata.Profile set (the
//     hidden --profile CLI flag). Only work attributable to that session
//     (including its nested module/SDK clients) is recorded: the session
//     server marks the session's contexts via ContextWithProfiling, and the
//     mark propagates to derived contexts.
//
// When profiling has never been enabled, all recording calls are a single
// atomic load + nil check.
package wcprof

import (
	"sync"
	"sync/atomic"
	"time"
)

// EventType discriminates the union in Event.
type EventType uint8

const (
	EventTypeInvalid EventType = iota
	// EventTypeOp is a completed operation interval.
	EventTypeOp
	// EventTypeWait is a completed wait interval: an op was blocked on
	// another op (or named resource) from Start to End.
	EventTypeWait
	// EventTypeLink is a non-blocking correlation between an op and another
	// op or an interned identifier.
	EventTypeLink
	// EventTypeSpan names the OTel span an op owns: the span the engine
	// emits for the same work.
	EventTypeSpan
	// EventTypeTally is an op's tallied calls of one class (Tally).
	EventTypeTally
	// EventTypeHold is a completed hold of an RWMutex for writing: from the
	// take to the release, naming the code that took it.
	EventTypeHold
	// EventTypeReadHold is a completed hold of an RWMutex for reading that
	// lasted at least ReadHoldRecordMin: from the take to the release, naming
	// the code that released it.
	EventTypeReadHold
)

// OpKind classifies operations.
type OpKind uint8

const (
	OpKindInvalid OpKind = iota
	// OpKindCall is one dagql GetOrInitCall invocation (per caller,
	// including cache hits and singleflight joiners).
	OpKindCall
	// OpKindCallExec is the shared execution of a call's resolver function.
	// Singleflighted callers all wait on one of these.
	OpKindCallExec
	// OpKindLazy is one run of a lazy evaluation callback for a result.
	OpKindLazy
	// OpKindExecPhase is a setup/run phase of a container exec
	// (e.g. exec.setupNetwork, exec.runContainer).
	OpKindExecPhase
	// OpKindExec is the overall run of a container by the executor.
	OpKindExec
	// OpKindServiceStart is the start (incl. health check) of a service.
	OpKindServiceStart
	// OpKindSessionPhase is a per-query session serving phase
	// (e.g. session.workspaceLoad, session.query).
	OpKindSessionPhase
	// OpKindIO is a leaf I/O operation (git fetch, image pull, filesync...).
	OpKindIO
	// OpKindInternal is engine-internal background work (gc, persistence).
	OpKindInternal
	// OpKindTask is one unit of a client's own work, reported by the client
	// (e.g. one package of a Go build); see the reporting contract in
	// engine/wcprof/contract.
	OpKindTask
	// OpKindTaskGroup is a reported parent whose child tasks run concurrently,
	// ordered only by their dependency waits and resource acquisitions.
	OpKindTaskGroup
	// OpKindResource is a reported limited resource instance (capacity and
	// admission policy), for the life of the instance.
	OpKindResource
	// OpKindAcquire is a reported acquisition of one unit of a resource, from
	// the request to the release.
	OpKindAcquire
	// OpKindRemoteCache is remote-cache work: a part's install, an export
	// and its uploads, an offer or a merge.
	OpKindRemoteCache
)

var opKindNames = map[OpKind]string{
	OpKindCall:         "call",
	OpKindCallExec:     "call_exec",
	OpKindLazy:         "lazy",
	OpKindExecPhase:    "exec_phase",
	OpKindExec:         "exec",
	OpKindServiceStart: "service_start",
	OpKindSessionPhase: "session_phase",
	OpKindIO:           "io",
	OpKindInternal:     "internal",
	OpKindTask:         "task",
	OpKindTaskGroup:    "task_group",
	OpKindResource:     "resource",
	OpKindAcquire:      "acquire",
	OpKindRemoteCache:  "remote_cache",
}

func (k OpKind) String() string {
	if s, ok := opKindNames[k]; ok {
		return s
	}
	return "invalid"
}

// WorkType is a coarse attribution of an op's self-time, used by analysis to
// separate actionable engine overhead from user workload time and external
// I/O time.
type WorkType uint8

const (
	WorkTypeEngine WorkType = iota
	// WorkTypeUser is time running user-controlled work (e.g. the container
	// process itself).
	WorkTypeUser
	// WorkTypeExternal is time bound on external systems (registry pulls,
	// git remotes, host filesync...).
	WorkTypeExternal
)

var workTypeNames = map[WorkType]string{
	WorkTypeEngine:   "engine",
	WorkTypeUser:     "user",
	WorkTypeExternal: "external",
}

func (w WorkType) String() string {
	if s, ok := workTypeNames[w]; ok {
		return s
	}
	return "invalid"
}

// Outcome describes how an op completed.
type Outcome uint8

const (
	OutcomeNone Outcome = iota
	// OutcomeHit: dagql call satisfied from cache.
	OutcomeHit
	// OutcomeExecuted: dagql call missed cache and this caller spawned the
	// execution.
	OutcomeExecuted
	// OutcomeJoined: dagql call missed cache and joined an in-flight
	// execution started by another caller.
	OutcomeJoined
	// OutcomeDoNotCache: dagql call executed inline without caching.
	OutcomeDoNotCache
	// OutcomeOK: generic success for non-call ops.
	OutcomeOK
	// OutcomeError: op failed.
	OutcomeError
	// OutcomeCanceled: op canceled.
	OutcomeCanceled
	// OutcomeRefused: op gave way to coordination (e.g. a remote-cache
	// install refused so its demand selects again); not a failure.
	OutcomeRefused
	// OutcomeSuperseded: op's work was done by another op meanwhile (e.g. a
	// part another install installed first).
	OutcomeSuperseded
)

var outcomeNames = map[Outcome]string{
	OutcomeNone:       "",
	OutcomeHit:        "hit",
	OutcomeExecuted:   "executed",
	OutcomeJoined:     "joined",
	OutcomeDoNotCache: "do_not_cache",
	OutcomeOK:         "ok",
	OutcomeError:      "error",
	OutcomeCanceled:   "canceled",
	OutcomeRefused:    "refused",
	OutcomeSuperseded: "superseded",
}

func (o Outcome) String() string {
	if s, ok := outcomeNames[o]; ok {
		return s
	}
	return "invalid"
}

// WaitReason describes why an op was blocked.
type WaitReason uint8

const (
	WaitReasonInvalid WaitReason = iota
	// WaitReasonCallExec: blocked waiting for a call's resolver execution
	// (the caller that spawned it).
	WaitReasonCallExec
	// WaitReasonSingleflight: blocked joining another caller's in-flight
	// execution of the same call.
	WaitReasonSingleflight
	// WaitReasonLazy: blocked waiting for a lazy evaluation to finish.
	WaitReasonLazy
	// WaitReasonService: blocked waiting for a service to start/be healthy.
	WaitReasonService
	// WaitReasonLock: blocked acquiring a lock (target is an interned
	// resource name, not an op).
	WaitReasonLock
	// WaitReasonExec: blocked waiting for a container exec to finish.
	WaitReasonExec
	// WaitReasonIO: blocked on external I/O.
	WaitReasonIO
	// WaitReasonDependency: a reported task waited for one of its
	// dependencies' results (zero-length when it was already done).
	WaitReasonDependency
	// WaitReasonAttach: a publication blocked on a result's dependency
	// attachment, which another publication or a merge holds open.
	WaitReasonAttach
)

var waitReasonNames = map[WaitReason]string{
	WaitReasonCallExec:     "call_exec",
	WaitReasonSingleflight: "singleflight",
	WaitReasonLazy:         "lazy",
	WaitReasonService:      "service",
	WaitReasonLock:         "lock",
	WaitReasonExec:         "exec",
	WaitReasonIO:           "io",
	WaitReasonDependency:   "dependency",
	WaitReasonAttach:       "attach",
}

func (r WaitReason) String() string {
	if s, ok := waitReasonNames[r]; ok {
		return s
	}
	return "invalid"
}

// LinkKind classifies link events.
type LinkKind uint8

const (
	LinkKindInvalid LinkKind = iota
	// LinkKindNestedClient: op (an exec) hosts a nested client whose ID is
	// the link's interned ident. Ops recorded for that client belong under
	// this exec.
	LinkKindNestedClient
	// LinkKindResult: op produced or returned the dagql result with
	// ResultID.
	LinkKindResult
	// LinkKindReusedResult: op was satisfied by reusing the dagql result
	// with ResultID (cache hit).
	LinkKindReusedResult
	// LinkKindReportedCause: the engine op (from) was caused by the reported
	// op (target), e.g. a request a reported task made.
	LinkKindReportedCause
	// LinkKindUnresolvedSpan: a reported op (from) refers to a span (the
	// ident, "<trace>/<span>") that wasn't recorded by the time of the dump.
	LinkKindUnresolvedSpan
	// LinkKindFact: the fact named by the link's ident was true of the op
	// (e.g. "hit.remote" on a call), about the dagql result with ResultID
	// when set.
	LinkKindFact
	// LinkKindPart: the dagql result with ResultID has the part named by the
	// link's ident, of Bytes bytes (the compressed size of its chain).
	LinkKindPart
)

var linkKindNames = map[LinkKind]string{
	LinkKindNestedClient:   "nested_client",
	LinkKindResult:         "result",
	LinkKindReusedResult:   "reused_result",
	LinkKindReportedCause:  "reported_cause",
	LinkKindUnresolvedSpan: "unresolved_span",
	LinkKindFact:           "fact",
	LinkKindPart:           "part",
}

func (k LinkKind) String() string {
	if s, ok := linkKindNames[k]; ok {
		return s
	}
	return "invalid"
}

// Event is one fixed-size profiling record. Field meaning varies by Type:
//
//   - Op: OpID/ParentID identify the op and its structural parent. StartNS
//     and EndNS bound the interval. ClassID/IdentID/ClientID are interned
//     strings. ResultID is the dagql shared result ID when known.
//   - Wait: ParentID is the waiting op, TargetID the awaited op (or 0 when
//     waiting on a named resource, in which case IdentID names it).
//   - Link: ParentID is the from-op, TargetID an op (optional), IdentID an
//     interned identifier (optional), ResultID a dagql result (optional).
//   - Span: OpID is the op, TargetID and ResultID the high and low halves of
//     its span's trace ID, ParentID the span ID, all big-endian.
//   - Hold: OpID is the hold's own ID, the holder a wait on the lock names.
//     ParentID is the op of the context that took the lock, 0 when it had
//     none. ClassID is the kind of work the taker named, IdentID the lock's
//     ident (0 when the take named none), MetaID the code that took it (see
//     RWMutex).
//
// Bytes is a byte count an op moved or a part link names, 0 when none.
type Event struct {
	Type     EventType
	OpKind   OpKind
	WorkType WorkType
	Outcome  Outcome
	Reason   WaitReason
	LinkKind LinkKind

	OpID     uint64
	ParentID uint64
	TargetID uint64
	ResultID uint64

	ClassID  uint32
	IdentID  uint32
	ClientID uint32
	// MetaID is an interned op-metadata string (currently the canonical
	// scalar JSON-array encoding of a user exec's scrubbed argv), 0 when none.
	MetaID uint32

	Bytes int64

	StartNS int64
	EndNS   int64
}

// defaultMaxEvents caps the events a recorder keeps in memory, at 80 bytes
// each; an engine that never records keeps none. It is sized from the
// largest recording measured, test-base's in-place fresh engine at about 4.7
// million events, with room for the ops later changes add.
const defaultMaxEvents = 12 << 20 // ~12.6M events ≈ 1GB

const numShards = 16

type shard struct {
	mu     sync.Mutex
	events []Event
	// usage holds resource readings (RecordUsage), kept apart from events
	// so the fixed-size Event carries no fields most events would leave empty.
	usage []usageRecord
	// openOps tracks begun-but-unfinished ops for dump-time visibility.
	openOps map[uint64]openOp
}

type openOp struct {
	op       OpKind
	work     WorkType
	classID  uint32
	identID  uint32
	clientID uint32
	metaID   uint32
	parentID uint64
	startNS  int64
	// handle is the op, for the tallies a dump records while it's open.
	handle *Op
}

// Recorder collects profiling events. Safe for concurrent use.
type Recorder struct {
	epoch     time.Time // monotonic anchor
	wallEpoch int64     // wall-clock unix nanos at epoch

	nextOpID atomic.Uint64
	dropped  atomic.Uint64
	maxTotal int64
	total    atomic.Int64

	strings stringTable
	// stacks are the stacks of the holds taken on RWMutexes, interned.
	stacks stackTable

	shards [numShards]shard

	// reported holds client-reported work (see reported.go).
	reported reported
}

// NewRecorder returns a recorder with the given event cap (<=0 means
// default).
func NewRecorder(maxEvents int64) *Recorder {
	if maxEvents <= 0 {
		maxEvents = defaultMaxEvents
	}
	now := time.Now()
	r := &Recorder{
		epoch:     now,
		wallEpoch: now.UnixNano(),
		maxTotal:  maxEvents,
	}
	r.strings.init()
	for i := range r.shards {
		r.shards[i].openOps = make(map[uint64]openOp)
	}
	return r
}

// Now returns the current recorder-relative timestamp in nanoseconds.
func (r *Recorder) Now() int64 {
	return int64(time.Since(r.epoch))
}

// at returns t as a recorder-relative timestamp in nanoseconds.
func (r *Recorder) at(t time.Time) int64 {
	return int64(t.Sub(r.epoch))
}

// Intern interns s and returns its table ID.
func (r *Recorder) Intern(s string) uint32 {
	return r.strings.intern(s)
}

func (r *Recorder) newOpID() uint64 {
	return r.nextOpID.Add(1)
}

func (r *Recorder) shardFor(id uint64) *shard {
	return &r.shards[id%numShards]
}

func (r *Recorder) append(sh *shard, ev Event) {
	if r.total.Add(1) > r.maxTotal {
		r.total.Add(-1)
		r.dropped.Add(1)
		return
	}
	sh.mu.Lock()
	sh.events = append(sh.events, ev)
	sh.mu.Unlock()
}

//
// enablement
//

var (
	// global is the recorder, created the first time any profiling is enabled
	// and retained from then on (so buffered events survive a disable and
	// periodic-drain dumps from one engine run always share an epoch).
	global atomic.Pointer[Recorder]
	// globalOn means record all work on the engine, regardless of whether
	// the context is marked for per-session profiling.
	globalOn atomic.Bool
)

// Active returns the recorder, or nil if profiling was never enabled. The
// recorder outlives DisableGlobal so buffered events can still be dumped;
// use GloballyEnabled/Enabled to ask whether work is being recorded.
func Active() *Recorder {
	return global.Load()
}

// recording is the recorder while engine-global recording is on, nil
// otherwise.
func recording() *Recorder {
	r := global.Load()
	if r == nil || !globalOn.Load() {
		return nil
	}
	return r
}

// GloballyEnabled reports whether engine-global recording is on.
func GloballyEnabled() bool {
	return globalOn.Load()
}

// EnableGlobal turns on recording of all work on the engine.
func EnableGlobal() {
	EnsureRecorder()
	globalOn.Store(true)
}

// DisableGlobal turns off engine-global recording. The recorder and its
// buffered events are retained for dumping, sessions that explicitly enabled
// profiling keep recording, and already-recording flows (contexts carrying a
// recorded op) run to completion.
func DisableGlobal() {
	globalOn.Store(false)
}

// EnsureRecorder creates the recorder if it does not exist yet, without
// turning on engine-global recording. Used when a session opts into
// profiling.
func EnsureRecorder() {
	if global.Load() != nil {
		return
	}
	global.CompareAndSwap(nil, NewRecorder(defaultMaxEvents))
}

//
// string interning
//

type stringTable struct {
	mu      sync.RWMutex
	byValue map[string]uint32
	values  []string
}

func (t *stringTable) init() {
	t.byValue = make(map[string]uint32)
	// ID 0 is always the empty string so 0 can mean "none".
	t.values = []string{""}
	t.byValue[""] = 0
}

func (t *stringTable) intern(s string) uint32 {
	if s == "" {
		return 0
	}
	t.mu.RLock()
	id, ok := t.byValue[s]
	t.mu.RUnlock()
	if ok {
		return id
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if id, ok := t.byValue[s]; ok {
		return id
	}
	id = uint32(len(t.values))
	t.values = append(t.values, s)
	t.byValue[s] = id
	return id
}

func (t *stringTable) snapshot() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]string, len(t.values))
	copy(out, t.values)
	return out
}
