package wcprof

import (
	"context"
	"runtime"
	"strings"
	"sync"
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
	if r := global.Load(); r != nil && globalOn.Load() {
		return r
	}
	return nil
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
	}
	taker := in.taker
	if taker == 0 {
		taker = HolderUnknown
	}
	m.observed(taker)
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
		StartNS:  h.startNS,
		EndNS:    h.endNS,
	})
}
