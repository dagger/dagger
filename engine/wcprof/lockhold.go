package wcprof

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"time"
)

// While recording is on, every hold of an RWMutex for writing is recorded as
// an event of its own (EventTypeHold): when it was taken and released, the
// op of the context that took it, the kind of work it named, and the code
// that took it, as the names of the functions of its stack. A wait on the lock
// names the hold that kept it out, by the hold's ID. A take is recorded when
// work under its context would be (recorderFor); a take with no context, as
// Lock has none, is recorded while engine-global recording is on, which is
// when the work that waits for it is recorded. Once recording is turned off
// (DisableGlobal) the recorder is kept to be dumped, and it takes in no more
// holds, but for those of flows that are still being recorded.
//
// A take looks up what it records of itself before it takes the lock
// (takeIntentFor), and a release appends the records after it has let the
// lock go (holdState.emit). What remains inside the hold is a read of the
// clock at each end, the hold's ID, and the copy of the hold's state.
//
// A hold for writing that had to wait also records how long it took to get
// the lock once the lock was free (its handoff): from the release of the
// writer that kept it out, or from the last reader leaving, to the take. A
// release stamps the moment only while someone waits (RWMutex.freedAt).
//
// While engine-global recording is on, a hold for reading taken with RLockAs
// or ReadLockAs that lasts at least ReadHoldRecordMin is recorded too
// (EventTypeReadHold): its kind of work, the lock's name (RWMutex.Name), when
// it began and ended, and the code that released it. The stack of a release
// is looked up only for such a hold, once the lock is free again.

// ReadHoldRecordMin is how long a hold of an RWMutex for reading lasts for
// it to be recorded as an event of its own. Holds for reading are far more
// numerous than holds for writing, so the minimum bounds the events they add.
// On the egraph lock of a smoke run (three dumps of about 640 000 events, none
// dropped), the holds of 1µs or longer were 12% of the events, and those of
// 10µs or longer 0.3%. The holds for reading explained 7.8 to 9.4% of the time
// that waits on the lock spent outside every hold for writing with the holds
// of 1µs or longer, and 4.3 to 5.9% with those of 10µs or longer (the same
// dumps).
const ReadHoldRecordMin = time.Microsecond

// readHoldMin is ReadHoldRecordMin, which a test can change.
var readHoldMin = ReadHoldRecordMin

// SetReadHoldMinForTest sets how long a hold for reading lasts for it to be
// recorded, and returns a function restoring the previous minimum. It is not
// safe against goroutines taking holds for reading, so a test sets it before
// it starts any.
func SetReadHoldMinForTest(d time.Duration) func() {
	prev := readHoldMin
	readHoldMin = d
	return func() { readHoldMin = prev }
}

// holdFrames bounds the frames of the code that took an RWMutex that its
// hold record keeps.
const holdFrames = 8

// holdStack is the program counters of the frames that took an RWMutex,
// innermost first, 0 after the last.
type holdStack [holdFrames]uintptr

// stackTable interns the stacks holds were taken from. The same code takes
// the lock again and again, so the names of a stack's functions are looked
// up once, the first time it is seen.
type stackTable struct {
	mu  sync.RWMutex
	ids map[holdStack]uint32
}

// intern is the recorder's string ID of the stack's description, a string
// of the stack's function names, innermost first, such as
// "dagql.(*Cache).publishResult < dagql.(*Cache).GetOrInitCall".
func (t *stackTable) intern(r *Recorder, pcs holdStack) uint32 {
	t.mu.RLock()
	id, ok := t.ids[pcs]
	t.mu.RUnlock()
	if ok {
		return id
	}
	id = r.Intern(describeStack(pcs))
	t.mu.Lock()
	if t.ids == nil {
		t.ids = make(map[holdStack]uint32)
	}
	t.ids[pcs] = id
	t.mu.Unlock()
	return id
}

// modulePrefix is the import path every function of the engine starts with,
// which a stack's description leaves out.
const modulePrefix = "github.com/dagger/dagger/"

// describeStack names the functions of a stack, innermost first, separated
// by " < ", leaving out the runtime's own frames (runtime.goexit).
func describeStack(pcs holdStack) string {
	n := 0
	for n < len(pcs) && pcs[n] != 0 {
		n++
	}
	if n == 0 {
		return ""
	}
	var b strings.Builder
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if f.Function != "" && !strings.HasPrefix(f.Function, "runtime.") {
			if b.Len() > 0 {
				b.WriteString(" < ")
			}
			b.WriteString(strings.TrimPrefix(f.Function, modulePrefix))
		}
		if !more {
			return b.String()
		}
	}
}

// takeIntent is what a take of an RWMutex for writing knows about itself
// before it takes the lock: nothing, when the take isn't recorded.
type takeIntent struct {
	r *Recorder
	// taker is the op of the context that takes the lock, 0 for none.
	taker uint64
	// stack, ident and class are the interned description of the code that
	// takes the lock, the lock's ident and the kind of work taken as.
	stack, ident, class uint32
}

// recorderForTake is the recorder a take of an RWMutex for writing records
// its hold in, nil when the take isn't recorded. A take with a context is
// recorded as work under that context is; a take with none (ctx nil) is
// recorded while engine-global recording is on, because that is what records
// the work that waits behind it.
func recorderForTake(ctx context.Context) *Recorder {
	if ctx != nil {
		return recorderFor(ctx)
	}
	return recording()
}

// takeIntentFor looks up, while the take is recorded (recorderForTake), what
// it records of itself: its stack, from the caller of the function that calls
// takeIntentFor (the exported function that takes the lock) up, leaving out
// skip more frames above it; its ident and kind of work, interned; and the
// op of ctx. When the take isn't recorded it looks nothing up, and ctx may be
// nil. It must be called by the exported function that takes the lock, as its
// first step, so that the stack starts at that function's caller.
//
// It is only the load of the recorder for an engine that never recorded,
// which the compiler inlines into the take; the rest is recordedTakeIntent.
func takeIntentFor(ctx context.Context, ident string, kind LockHolder, skip int) takeIntent {
	if global.Load() == nil {
		return takeIntent{}
	}
	return recordedTakeIntent(ctx, ident, kind, skip)
}

// recordedTakeIntent is takeIntentFor for an engine that has a recorder.
func recordedTakeIntent(ctx context.Context, ident string, kind LockHolder, skip int) takeIntent {
	r := recorderForTake(ctx)
	if r == nil {
		return takeIntent{}
	}
	var pcs holdStack
	// 0 is Callers, 1 recordedTakeIntent, 2 takeIntentFor, 3 the exported
	// function that takes the lock, 4 its caller.
	runtime.Callers(skip+4, pcs[:])
	in := takeIntent{
		r:     r,
		stack: r.stacks.intern(r, pcs),
		ident: r.Intern(ident),
		class: r.Intern(kind.String()),
	}
	if ctx != nil {
		in.taker = CurrentOpID(ctx)
	}
	return in
}

// holdState is the record of the hold of an RWMutex for writing its holder
// has begun, kept in the lock for the holder to end (RWMutex.Unlock). Only
// the holder reads or writes it. r is nil when nothing records the hold.
type holdState struct {
	r *Recorder
	// id is the hold's ID, which a wait names as the holder that kept it out.
	id    uint64
	taker uint64
	// startNS is when the holder took the lock, endNS when it released it,
	// by r.
	startNS, endNS      int64
	stack, ident, class uint32
	// wait, when the take had to wait and the context recorded it, is the
	// take's wait, recorded once the hold ends so that nothing is interned
	// or appended while the lock is held. waitHolder is the kind of the
	// writer that let the wait in, and the wait ended as the hold began.
	wait       *Wait
	waitHolder LockHolder
	// handoff is how long the take took to get the lock once it was free, in
	// nanoseconds, when the take waited and the lock's release was stamped
	// (RWMutex.freedAt), 0 otherwise.
	handoff int64
}

// begin starts the hold record of a take of m for writing that has just
// succeeded, and makes the hold m's holder, before the take does anything
// else, so that a waiter that looks for the holder now names the hold. w is
// the take's wait record, if it had one, and lw the wait. The op the take
// names as its holder is the observer's (ObserveMarks).
func (m *RWMutex) begin(in takeIntent, w *Wait, lw LockWait) {
	if in.r == nil {
		// A recorder that began while the take waited records nothing of the
		// hold, but the wait still is one.
		if w != nil {
			w.holderKind = w.r.Intern(lw.Holder.String())
			w.End()
		}
		return
	}
	now := in.r.Now()
	id := in.r.newOpID()
	m.set(id, now)
	m.hold = holdState{
		r:          in.r,
		id:         id,
		taker:      in.taker,
		startNS:    now,
		stack:      in.stack,
		ident:      in.ident,
		class:      in.class,
		wait:       w,
		waitHolder: lw.Holder,
		handoff:    m.handoffAt(now, w, lw),
	}
	taker := in.taker
	if taker == 0 {
		taker = HolderUnknown
	}
	m.observed(taker)
}

// handoffAt is how long a take that has just got m for writing, at now, took
// to get it once it was free: from the moment m was last stamped as free
// (freedAt), when that was while the take waited. 0 when the take didn't wait
// or no stamp lies in its wait: the release that freed m began before the
// take waited, or didn't see it wait. w is the take's wait record, if it has
// one; lw is what it waited.
func (m *RWMutex) handoffAt(now int64, w *Wait, lw LockWait) int64 {
	if lw.Waited <= 0 {
		return 0
	}
	began := now - int64(lw.Waited)
	if w != nil {
		began = w.startNS
	}
	freed := m.freedAt.Load()
	if freed <= 0 || freed < began || freed > now {
		return 0
	}
	// A take is never handed the lock in no time: 1 ns says a hand-off was
	// seen.
	return max(now-freed, 1)
}

// emit records the hold, and the wait that began it, once the lock is free.
func (h *holdState) emit() {
	r := h.r
	if w := h.wait; w != nil {
		w.holderKind = r.Intern(h.waitHolder.String())
		w.endAtNS(h.startNS)
	}
	r.append(r.shardFor(h.id), Event{
		Type:     EventTypeHold,
		OpID:     h.id,
		ParentID: h.taker,
		ClassID:  h.class,
		IdentID:  h.ident,
		MetaID:   h.stack,
		Bytes:    h.handoff,
		StartNS:  h.startNS,
		EndNS:    h.endNS,
	})
}

// recordReadHold records a hold of m for reading that has just ended, at
// endNS by r, after held: its kind of work, m's name, and the stack of the
// code that released it. The caller has let m go, and checked that the hold
// is long enough and that recording is on (r).
func (m *RWMutex) recordReadHold(r *Recorder, kind LockHolder, endNS int64, held time.Duration) {
	var pcs holdStack
	// 0 is Callers, 1 recordReadHold, 2 unlockTimed, 3 Unlock, 4 the code
	// that released the hold.
	runtime.Callers(4, pcs[:])
	r.append(r.shardFor(uint64(endNS)), Event{
		Type:    EventTypeReadHold,
		ClassID: r.Intern(kind.String()),
		IdentID: r.Intern(m.name),
		MetaID:  r.stacks.intern(r, pcs),
		StartNS: endNS - int64(held),
		EndNS:   endNS,
	})
}
