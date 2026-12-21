package wcprof

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"
)

type opCtxKey struct{}

type profCtxKey struct{}

// currentOp is ctx's current op: its ID, and the op itself when it was begun
// in ctx (BeginOp) rather than handed over by ID (ContextWithOpID).
type currentOp struct {
	id uint64
	op *Op
}

// CurrentOpID returns the profiling op ID carried by ctx, or 0.
func CurrentOpID(ctx context.Context) uint64 {
	cur, _ := ctx.Value(opCtxKey{}).(*currentOp)
	if cur == nil {
		return 0
	}
	return cur.id
}

// currentOpHandle returns ctx's current op when it was begun in ctx, or nil.
func currentOpHandle(ctx context.Context) *Op {
	cur, _ := ctx.Value(opCtxKey{}).(*currentOp)
	if cur == nil {
		return nil
	}
	return cur.op
}

// ContextWithOpID returns a context carrying the given op ID as the current
// op. Useful when handing work to a goroutine that should be attributed to an
// existing op.
func ContextWithOpID(ctx context.Context, opID uint64) context.Context {
	if opID == 0 {
		return ctx
	}
	return context.WithValue(ctx, opCtxKey{}, &currentOp{id: opID})
}

// ContextWithProfiling marks ctx (and any context derived from it) for
// recording even when engine-global recording is off. The session server
// applies this to contexts of sessions that opted into profiling.
func ContextWithProfiling(ctx context.Context) context.Context {
	return context.WithValue(ctx, profCtxKey{}, true)
}

type requestArrivalKey struct{}

// ContextWithRequestArrival marks a request's ctx with when the engine
// received it, so the op for serving it can start there and show the routing
// before it (RequestArrival).
func ContextWithRequestArrival(ctx context.Context, t time.Time) context.Context {
	return context.WithValue(ctx, requestArrivalKey{}, t)
}

// RequestArrival is when the engine received ctx's request
// (ContextWithRequestArrival), or the zero time.
func RequestArrival(ctx context.Context) time.Time {
	t, _ := ctx.Value(requestArrivalKey{}).(time.Time)
	return t
}

// Enabled reports whether work running under ctx should be recorded. Call
// sites use it to skip computing op metadata (class/ident strings) when
// profiling is off. When profiling has never been enabled this is a single
// atomic load + nil check.
func Enabled(ctx context.Context) bool {
	return recorderFor(ctx) != nil
}

// recorderFor returns the recorder if work under ctx should be recorded:
// either engine-global recording is on, or ctx belongs to a profiled flow
// (it carries a recorded op as its current op, or a per-session profiling
// mark from ContextWithProfiling).
func recorderFor(ctx context.Context) *Recorder {
	r := global.Load()
	if r == nil {
		return nil
	}
	if globalOn.Load() {
		return r
	}
	if CurrentOpID(ctx) != 0 {
		return r
	}
	if on, _ := ctx.Value(profCtxKey{}).(bool); on {
		return r
	}
	return nil
}

// Op is a handle for an in-progress operation. A nil *Op is valid and all
// methods are no-ops, so call sites do not need to check whether profiling is
// enabled.
type Op struct {
	r           *Recorder
	id          uint64
	parentID    uint64
	kind        OpKind
	work        WorkType
	classID     uint32
	identID     uint32
	clientID    uint32
	metaID      uint32
	bytes       int64
	startNS     int64
	outcomeHint Outcome
	// tallies are its tallied calls (BeginTally), allocated on the first.
	tallies atomic.Pointer[opTallies]
}

// OpOpts carries optional per-op metadata.
type OpOpts struct {
	// Ident is an instance identity for the op (e.g. recipe digest, exec ID).
	Ident string
	// ClientID is the dagger client this op serves, when known.
	ClientID string
	// WorkType attributes the op's self time.
	WorkType WorkType
	// Argv is the user command for a container-exec op (already scrubbed and
	// bounded by the caller). The recorder marshals it to the canonical scalar
	// JSON-array string and interns it as the op's MetaID, so offline analysis
	// can rank the exec by its real command. Empty for non-exec ops.
	Argv []string
	// Bytes is a byte count the op moved (e.g. downloaded or uploaded), when
	// known at Begin time; see Op.SetBytes.
	Bytes int64
	// ResultID is the dagql shared result the op is about, for RecordOp and
	// RecordOpAt (a begun op takes it at End).
	ResultID uint64
	// Start, when set, is when the op began, for an op whose work began
	// before BeginOp (e.g. at its OTel span's start); zero is now.
	Start time.Time
}

// internArgv marshals argv to the canonical scalar JSON-array string and interns
// it, returning the interned string id (0 when empty or on a marshal error —
// never a partial or panicking emit). The OTel source marshals the SAME scrubbed
// slice the same way (engine/engineutil/otelprof.go), so both sources carry a
// byte-identical encoding and reconstruct an identical argv (cross-source parity).
func (r *Recorder) internArgv(argv []string) uint32 {
	if len(argv) == 0 {
		return 0
	}
	b, err := json.Marshal(argv)
	if err != nil {
		return 0
	}
	return r.Intern(string(b))
}

// BeginOp starts recording an operation. It returns a derived context that
// carries the new op as the current op (so nested ops and waits parent to
// it), and a handle to end it. When profiling is disabled it returns ctx
// unchanged and a nil handle.
func BeginOp(ctx context.Context, kind OpKind, class string, opts OpOpts) (context.Context, *Op) {
	r := recorderFor(ctx)
	if r == nil {
		return ctx, nil
	}
	startNS := r.Now()
	if !opts.Start.IsZero() {
		startNS = int64(opts.Start.Sub(r.epoch))
	}
	op := &Op{
		r:        r,
		id:       r.newOpID(),
		parentID: CurrentOpID(ctx),
		kind:     kind,
		work:     opts.WorkType,
		classID:  r.Intern(class),
		identID:  r.Intern(opts.Ident),
		clientID: r.Intern(opts.ClientID),
		metaID:   r.internArgv(opts.Argv),
		bytes:    opts.Bytes,
		startNS:  startNS,
	}
	sh := r.shardFor(op.id)
	sh.mu.Lock()
	sh.openOps[op.id] = openOp{
		op:       kind,
		work:     opts.WorkType,
		classID:  op.classID,
		identID:  op.identID,
		clientID: op.clientID,
		metaID:   op.metaID,
		parentID: op.parentID,
		startNS:  op.startNS,
		handle:   op,
	}
	sh.mu.Unlock()
	return context.WithValue(ctx, opCtxKey{}, &currentOp{id: op.id, op: op}), op
}

// StartTime is when the op began, or the zero time for a nil handle.
func (op *Op) StartTime() time.Time {
	if op == nil {
		return time.Time{}
	}
	return op.r.epoch.Add(time.Duration(op.startNS))
}

// ID returns the op's ID, or 0 for a nil handle.
func (op *Op) ID() uint64 {
	if op == nil {
		return 0
	}
	return op.id
}

// SetIdent updates the op's instance identity (useful when it only becomes
// known after the op began, e.g. a recipe digest derived mid-call). Must be
// called from the goroutine that owns the op, before End.
func (op *Op) SetIdent(ident string) {
	if op == nil {
		return
	}
	op.identID = op.r.Intern(ident)
}

// SetBytes sets the byte count the op moved. Must be called from the
// goroutine that owns the op, before End.
func (op *Op) SetBytes(n int64) {
	if op == nil {
		return
	}
	op.bytes = n
}

// outcomeHint carries an outcome decided mid-op (e.g. joined vs executed),
// read back by the code that ends the op.
func (op *Op) SetOutcomeHint(outcome Outcome) {
	if op == nil {
		return
	}
	op.outcomeHint = outcome
}

// OutcomeHint returns the hint set by SetOutcomeHint, or OutcomeNone.
func (op *Op) OutcomeHint() Outcome {
	if op == nil {
		return OutcomeNone
	}
	return op.outcomeHint
}

// End records the op's completion.
func (op *Op) End(outcome Outcome) {
	op.EndWithResult(outcome, 0)
}

// EndErr records completion with OutcomeOK or OutcomeError based on err.
func (op *Op) EndErr(err error) {
	if err != nil {
		op.End(OutcomeError)
		return
	}
	op.End(OutcomeOK)
}

// EndWithResult records the op's completion, associating it with a dagql
// shared result ID when non-zero.
func (op *Op) EndWithResult(outcome Outcome, resultID uint64) {
	if op == nil {
		return
	}
	op.endAt(outcome, resultID, op.r.Now())
}

// EndAt is EndWithResult at end, stamped with time.Now, when a measurement
// point already stamped the op's end.
func (op *Op) EndAt(outcome Outcome, resultID uint64, end time.Time) {
	if op == nil {
		return
	}
	op.endAt(outcome, resultID, op.r.at(end))
}

func (op *Op) endAt(outcome Outcome, resultID uint64, endNS int64) {
	sh := op.r.shardFor(op.id)
	sh.mu.Lock()
	delete(sh.openOps, op.id)
	sh.mu.Unlock()
	op.r.append(sh, Event{
		Type:     EventTypeOp,
		OpKind:   op.kind,
		WorkType: op.work,
		Outcome:  outcome,
		OpID:     op.id,
		ParentID: op.parentID,
		ResultID: resultID,
		ClassID:  op.classID,
		IdentID:  op.identID,
		ClientID: op.clientID,
		MetaID:   op.metaID,
		Bytes:    op.bytes,
		StartNS:  op.startNS,
		EndNS:    endNS,
	})
	for _, ev := range op.tallyEvents(endNS, true) {
		op.r.append(sh, ev)
	}
}

// Wait is a handle for an in-progress wait interval. A nil *Wait is valid
// and End is a no-op.
type Wait struct {
	r        *Recorder
	waiterID uint64
	targetID uint64
	identID  uint32
	reason   WaitReason
	startNS  int64
	// holderID and holderSinceNS are a lock's holder when the wait began,
	// and when it took the lock (see RWMutex); 0 when not known. holderKind
	// is the interned kind of the writer that let the wait in (LockWait), 0
	// when not known.
	holderID      uint64
	holderSinceNS int64
	holderKind    uint32
	// readEndNS and readHolder are a reader's wait that ended while the
	// reader holds the lock: when it took the lock by the recorder's clock,
	// and the kind of the writer that let it in. The hold's Unlock records
	// the wait (endRead).
	readEndNS  int64
	readHolder LockHolder
}

// BeginWait starts recording that the current op (from ctx) is blocked on
// targetOpID for the given reason. Returns nil when profiling is disabled.
func BeginWait(ctx context.Context, targetOpID uint64, reason WaitReason) *Wait {
	return beginWait(ctx, targetOpID, "", reason)
}

// BeginWaitIdent is BeginWait for waits on a named resource (e.g. a lock)
// rather than another op.
func BeginWaitIdent(ctx context.Context, ident string, reason WaitReason) *Wait {
	return beginWait(ctx, 0, ident, reason)
}

func beginWait(ctx context.Context, targetOpID uint64, ident string, reason WaitReason) *Wait {
	r := recorderFor(ctx)
	if r == nil {
		return nil
	}
	return &Wait{
		r:        r,
		waiterID: CurrentOpID(ctx),
		targetID: targetOpID,
		identID:  r.Intern(ident),
		reason:   reason,
		startNS:  r.Now(),
	}
}

// Lock acquires mu. When mu is held by someone else and work under ctx is
// being recorded, the time spent blocked is recorded as a lock wait of the
// current op on the resource named ident; otherwise it is mu.Lock with a
// TryLock in front. Use it for engine-internal mutexes held across slow work,
// whose waits would otherwise show up as the waiter's own time.
//
// An acquisition that doesn't block is a TryLock and a branch, which is what
// sync.Mutex.Lock's own fast path is, and allocates nothing. The part that
// blocks is a function of its own so that the fast path stays short.
func Lock(ctx context.Context, mu *sync.Mutex, ident string) {
	if mu.TryLock() {
		return
	}
	lockBlocked(ctx, mu, ident)
}

// lockBlocked takes mu, which is held by someone else, and records the wait
// when work under ctx is recorded.
func lockBlocked(ctx context.Context, mu *sync.Mutex, ident string) {
	w := BeginWaitIdent(ctx, ident, WaitReasonLock)
	mu.Lock()
	w.End()
}

// ReadLock acquires mu for reading, recording a blocked acquisition as Lock
// does. On an RWMutex the wait names the lock's holder, as ReadLockWaited's
// does.
func ReadLock(ctx context.Context, mu RWLocker, ident string) {
	if mu.TryRLock() {
		return
	}
	if m, tracked := mu.(*RWMutex); tracked {
		m.waitFor(ctx, ident)
		return
	}
	w := BeginWaitIdent(ctx, ident, WaitReasonLock)
	mu.RLock()
	w.End()
}

// WriteLock acquires mu for writing, recording a blocked acquisition as Lock
// does. On an RWMutex the wait names the lock's holder, the hold is recorded
// (see RWMutex), and it names no kind of work (WriteLockAs).
func WriteLock(ctx context.Context, mu RWLocker, ident string) {
	m, tracked := mu.(*RWMutex)
	if !tracked {
		if mu.TryLock() {
			return
		}
		w := BeginWaitIdent(ctx, ident, WaitReasonLock)
		mu.Lock()
		w.End()
		return
	}
	m.writeTake(ctx, ident, 0, takeIntentFor(ctx, ident, 0, 0))
}

// ReadLockWaited acquires m for reading, and returns how long it waited and
// the kind of the writer that let it in (LockWait), whether or not anything
// records: an acquisition that doesn't wait costs what TryRLock does. While
// work under ctx is recorded, a blocked acquisition is a lock wait on ident,
// as Lock records one, naming m's holder when it began and that kind. The wait
// is recorded as m is taken, so that the recording is work of the hold that
// follows, which ReadLockAs avoids.
func ReadLockWaited(ctx context.Context, m *RWMutex, ident string) LockWait {
	if m.TryRLock() {
		return LockWait{}
	}
	return m.waitFor(ctx, ident)
}

// ReadLockAs acquires m for reading as kind of work, and returns the hold,
// whose Unlock releases m, tells m's read hold observer of it
// (ObserveReadHolds), and records it while recording is on, when it lasted
// long (ReadHoldRecordMin); and what ReadLockWaited returns: it waits as
// ReadLockWaited does, except that the wait is recorded when the hold ends
// and m is free, so that nothing is interned or appended while m is held.
func ReadLockAs(ctx context.Context, m *RWMutex, ident string, kind LockHolder) (ReadHold, LockWait) {
	// As RLockAs: nothing times the hold while no recorder has been active
	// and m has no observer. One try either way: a take that failed it waits,
	// and a take that waited reports it.
	if global.Load() == nil && m.readHolds.Load() == nil {
		if m.RWMutex.TryRLock() {
			return ReadHold{m: m, held: uint64(kind)}, LockWait{}
		}
		return m.waitedRead(ctx, ident, kind, 0)
	}
	flags := m.readHoldFlags()
	if m.TryRLock() {
		return m.readHold(kind, 0, flags, nil), LockWait{}
	}
	return m.waitedRead(ctx, ident, kind, flags)
}

// waitedRead takes m for reading once a try to take it at once failed, as
// ReadLockAs does: the wait, while work under ctx is recorded, is a lock wait
// of ctx's op on ident, naming m's holder when it began and the kind of the
// writer that let it in, as ReadLockWaited records one. It ends at the
// instant m is taken, but is recorded by the hold's Unlock (Wait.endRead).
func (m *RWMutex) waitedRead(ctx context.Context, ident string, kind LockHolder, flags uint64) (ReadHold, LockWait) {
	w := beginLockWait(ctx, m, ident)
	lw := m.wait(true)
	if w != nil {
		w.readEndNS, w.readHolder = w.r.Now(), lw.Holder
	}
	return m.readHold(kind, lw.Waited, flags, w), lw
}

type lockHolderKey struct{}

// WithLockHolder returns ctx naming kind as the kind of work its holds of a
// lock are for (LockHolderOf), so that a caller can tell the code it calls
// what it reads for: the reads of a dagql cache's lock under ctx name kind,
// in place of the cache's own kind of work.
func WithLockHolder(ctx context.Context, kind LockHolder) context.Context {
	return context.WithValue(ctx, lockHolderKey{}, kind)
}

// LockHolderOf is the kind of work ctx names (WithLockHolder), and whether
// it names one.
func LockHolderOf(ctx context.Context) (LockHolder, bool) {
	kind, ok := ctx.Value(lockHolderKey{}).(LockHolder)
	return kind, ok
}

// WriteLockAs acquires m for writing as kind of work, so that a waiter it
// keeps out can tell what it waited behind, and returns how long it waited
// and the kind of the writer that let it in, as ReadLockWaited does. While
// work under ctx is recorded, the hold is recorded as an event naming the op
// of ctx, the kind, and the code that took the lock (see RWMutex).
func WriteLockAs(ctx context.Context, m *RWMutex, ident string, kind LockHolder) LockWait {
	return m.writeTake(ctx, ident, kind, takeIntentFor(ctx, ident, kind, 0))
}

// WriteLockAsFrom is WriteLockAs for a function that takes the lock on
// behalf of its callers: the hold's stack leaves out the skip frames above
// WriteLockAsFrom's caller, the helper itself and its own helpers, so that
// it starts at the code that asked for the lock.
func WriteLockAsFrom(ctx context.Context, m *RWMutex, ident string, kind LockHolder, skip int) LockWait {
	return m.writeTake(ctx, ident, kind, takeIntentFor(ctx, ident, kind, skip))
}

// writeTake takes m for writing for WriteLock and WriteLockAs, as kind of
// work, which in began (takeIntentFor): when it has to wait, the wait is
// recorded, if ctx records it, along with the hold. The wait names m's
// holder when it began and the kind of the writer that let it in.
func (m *RWMutex) writeTake(ctx context.Context, ident string, kind LockHolder, in takeIntent) LockWait {
	var (
		lw LockWait
		w  *Wait
	)
	if !m.RWMutex.TryLock() {
		w = beginLockWait(ctx, m, ident)
		lw = m.wait(false)
	}
	m.kind = kind
	if in.r != nil || w != nil {
		m.begin(in, w, lw)
	}
	m.took(lw.Waited)
	return lw
}

// beginLockWait begins a lock wait on m, with its holder.
func beginLockWait(ctx context.Context, m *RWMutex, ident string) *Wait {
	w := BeginWaitIdent(ctx, ident, WaitReasonLock)
	if w != nil {
		w.holderID, w.holderSinceNS = m.holderAt()
	}
	return w
}

// SetTarget updates the awaited op (useful when the target becomes known
// only after the wait began).
func (w *Wait) SetTarget(targetOpID uint64) {
	if w == nil {
		return
	}
	w.targetID = targetOpID
}

// End records the wait interval.
func (w *Wait) End() {
	if w == nil {
		return
	}
	w.endAtNS(w.r.Now())
}

// EndAt records the wait interval as ending at end, for a wait that went on
// as another, which the caller records from end (RecordWaitOn). An end before
// the wait began records nothing.
func (w *Wait) EndAt(end time.Time) {
	if w == nil {
		return
	}
	if endNS := w.r.at(end); endNS > w.startNS {
		w.endAtNS(endNS)
	}
}

// endRead records the wait of a reader that took the lock at w.readEndNS,
// once the lock is free: interning the writer's kind and appending the wait
// are work the reader's hold would otherwise include.
func (w *Wait) endRead() {
	w.holderKind = w.r.Intern(w.readHolder.String())
	w.endAtNS(w.readEndNS)
}

// endAtNS records the wait interval ending at endNS, by the recorder.
func (w *Wait) endAtNS(endNS int64) {
	sh := w.r.shardFor(w.waiterID)
	// A wait has no result or bytes: they carry its lock's holder and when
	// the holder took it (see toDumpEvent).
	w.r.append(sh, Event{
		Type:     EventTypeWait,
		Reason:   w.reason,
		ParentID: w.waiterID,
		TargetID: w.targetID,
		ClassID:  w.holderKind,
		IdentID:  w.identID,
		ResultID: w.holderID,
		Bytes:    w.holderSinceNS,
		StartNS:  w.startNS,
		EndNS:    endNS,
	})
}

// NowNS returns the current recorder-relative timestamp, or 0 when profiling
// is disabled.
func NowNS() int64 {
	r := Active()
	if r == nil {
		return 0
	}
	return r.Now()
}

// TimeNS returns t as a recorder-relative timestamp, like NowNS, for an op
// whose boundaries another library timed. 0 when profiling is disabled.
func TimeNS(t time.Time) int64 {
	r := Active()
	if r == nil {
		return 0
	}
	return int64(t.Sub(r.epoch))
}

// RecordOp records an already-completed op interval with explicit
// timestamps (from NowNS). Useful when an op's boundaries are observed from
// callbacks where holding an *Op handle would race. Returns the op ID, or 0
// when profiling is disabled.
func RecordOp(ctx context.Context, kind OpKind, class string, opts OpOpts, startNS, endNS int64, outcome Outcome) uint64 {
	r := recorderFor(ctx)
	if r == nil {
		return 0
	}
	return r.recordOp(ctx, kind, class, opts, startNS, endNS, outcome)
}

// RecordOpAt is RecordOp for an interval stamped with time.Now, so a
// measurement point that already keeps time.Time stamps (for logs or span
// attributes) can feed the profile too. A zero start records nothing.
func RecordOpAt(ctx context.Context, kind OpKind, class string, opts OpOpts, start, end time.Time, outcome Outcome) uint64 {
	r := recorderFor(ctx)
	if r == nil || start.IsZero() {
		return 0
	}
	return r.recordOp(ctx, kind, class, opts, r.at(start), r.at(end), outcome)
}

func (r *Recorder) recordOp(ctx context.Context, kind OpKind, class string, opts OpOpts, startNS, endNS int64, outcome Outcome) uint64 {
	id := r.newOpID()
	sh := r.shardFor(id)
	r.append(sh, Event{
		Type:     EventTypeOp,
		OpKind:   kind,
		WorkType: opts.WorkType,
		Outcome:  outcome,
		OpID:     id,
		ParentID: CurrentOpID(ctx),
		ClassID:  r.Intern(class),
		IdentID:  r.Intern(opts.Ident),
		ClientID: r.Intern(opts.ClientID),
		MetaID:   r.internArgv(opts.Argv),
		ResultID: opts.ResultID,
		Bytes:    opts.Bytes,
		StartNS:  startNS,
		EndNS:    endNS,
	})
	return id
}

// SetSpan records the OTel span the op owns, the span the engine emits for
// the same work, so offline analysis can join the op to the span's
// attributes. A zero trace or span ID records nothing.
func (op *Op) SetSpan(traceID [16]byte, spanID [8]byte) {
	if op == nil {
		return
	}
	op.r.recordSpan(op.id, traceID, spanID)
}

// RecordSpan is SetSpan for an op recorded by ID (RecordOp).
func RecordSpan(ctx context.Context, opID uint64, traceID [16]byte, spanID [8]byte) {
	r := recorderFor(ctx)
	if r == nil || opID == 0 {
		return
	}
	r.recordSpan(opID, traceID, spanID)
}

func (r *Recorder) recordSpan(opID uint64, traceID [16]byte, spanID [8]byte) {
	if traceID == ([16]byte{}) || spanID == ([8]byte{}) {
		return
	}
	now := r.Now()
	r.append(r.shardFor(opID), Event{
		Type:     EventTypeSpan,
		OpID:     opID,
		TargetID: binary.BigEndian.Uint64(traceID[:8]),
		ResultID: binary.BigEndian.Uint64(traceID[8:]),
		ParentID: binary.BigEndian.Uint64(spanID[:]),
		StartNS:  now,
		EndNS:    now,
	})
}

// RecordWaitOn records that the current op (from ctx) was blocked on the op
// targetOpID, for the reason, from start to end. A zero start, or an end that
// is not after it, records nothing.
func RecordWaitOn(ctx context.Context, targetOpID uint64, reason WaitReason, start, end time.Time) {
	r := recorderFor(ctx)
	if r == nil || start.IsZero() || !end.After(start) {
		return
	}
	waiterID := CurrentOpID(ctx)
	r.append(r.shardFor(waiterID), Event{
		Type:     EventTypeWait,
		Reason:   reason,
		ParentID: waiterID,
		TargetID: targetOpID,
		StartNS:  r.at(start),
		EndNS:    r.at(end),
	})
}

// RecordWaitAt records that the current op (from ctx) was blocked on the
// resource named ident from start to end, stamped with time.Now. A zero
// start records nothing.
func RecordWaitAt(ctx context.Context, ident string, reason WaitReason, start, end time.Time) {
	r := recorderFor(ctx)
	if r == nil || start.IsZero() {
		return
	}
	waiterID := CurrentOpID(ctx)
	r.append(r.shardFor(waiterID), Event{
		Type:     EventTypeWait,
		Reason:   reason,
		ParentID: waiterID,
		IdentID:  r.Intern(ident),
		StartNS:  r.at(start),
		EndNS:    r.at(end),
	})
}

// Link records a non-blocking correlation from fromOpID (0 means the current
// op in ctx) to an op, an interned ident, and/or a dagql result ID.
func Link(ctx context.Context, kind LinkKind, fromOpID, targetOpID uint64, ident string, resultID uint64) {
	link(ctx, kind, fromOpID, targetOpID, ident, resultID, 0)
}

// Fact records that fact was true of the op fromOpID (0 means the current op
// in ctx), about the dagql result resultID when non-zero.
func Fact(ctx context.Context, fromOpID uint64, fact string, resultID uint64) {
	link(ctx, LinkKindFact, fromOpID, 0, fact, resultID, 0)
}

// Part records, from the op fromOpID (0 means the current op in ctx), that
// the dagql result resultID has the part named part, of size bytes.
func Part(ctx context.Context, fromOpID uint64, part string, resultID uint64, size int64) {
	link(ctx, LinkKindPart, fromOpID, 0, part, resultID, size)
}

func link(ctx context.Context, kind LinkKind, fromOpID, targetOpID uint64, ident string, resultID uint64, size int64) {
	r := recorderFor(ctx)
	if r == nil {
		return
	}
	if fromOpID == 0 {
		fromOpID = CurrentOpID(ctx)
	}
	sh := r.shardFor(fromOpID)
	now := r.Now()
	r.append(sh, Event{
		Type:     EventTypeLink,
		LinkKind: kind,
		ParentID: fromOpID,
		TargetID: targetOpID,
		IdentID:  r.Intern(ident),
		ResultID: resultID,
		Bytes:    size,
		StartNS:  now,
		EndNS:    now,
	})
}
