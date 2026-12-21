package wcprof

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// holdsOf returns the hold events recorded so far, by their own ID.
func holdsOf(r *Recorder) map[uint64]Event {
	holds := map[uint64]Event{}
	for _, ev := range drainEvents(r) {
		if ev.Type == EventTypeHold {
			holds[ev.OpID] = ev
		}
	}
	return holds
}

// firstFrame is the innermost function of a stack's description.
func firstFrame(stack string) string {
	first, _, _ := strings.Cut(stack, " < ")
	return first
}

// Every way of taking an RWMutex for writing is recorded as a hold of its
// own, whether or not its context names an op or its caller a kind of work:
// the op of its context, the kind, the lock's ident when it named one, and a
// stack that starts at the code that took the lock, not in this package.
func TestEveryWayOfTakingTheLockRecordsAHold(t *testing.T) {
	bg := context.Background()
	for name, tc := range map[string]struct {
		take  func(ctx context.Context, mu *RWMutex)
		kind  string
		ident string
		op    bool
	}{
		"Lock":            {take: func(_ context.Context, mu *RWMutex) { mu.Lock() }, kind: "other"},
		"LockSelfTimed":   {take: func(_ context.Context, mu *RWMutex) { mu.LockSelfTimed() }, kind: "other"},
		"TryLock":         {take: func(_ context.Context, mu *RWMutex) { mu.TryLock() }, kind: "other"},
		"WriteLock":       {take: func(ctx context.Context, mu *RWMutex) { WriteLock(ctx, mu, "test.mu") }, kind: "other", ident: "test.mu", op: true},
		"WriteLockAs":     {take: func(ctx context.Context, mu *RWMutex) { WriteLockAs(ctx, mu, "test.mu", testHolder) }, kind: "test.commit", ident: "test.mu", op: true},
		"WriteLockAsFrom": {take: func(ctx context.Context, mu *RWMutex) { WriteLockAsFrom(ctx, mu, "test.mu", testHolder, 0) }, kind: "test.commit", ident: "test.mu", op: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := withTestRecorder(t, 0)
			ctx, op := BeginOp(bg, OpKindLazy, "Container.withExec", OpOpts{})
			var mu RWMutex
			before := r.Now()
			tc.take(ctx, &mu)
			time.Sleep(time.Millisecond)
			mu.Unlock()
			after := r.Now()
			holds := holdsOf(r)
			if len(holds) != 1 {
				t.Fatalf("recorded %d holds, want 1: %+v", len(holds), holds)
			}
			for _, h := range holds {
				strs := r.strings.snapshot()
				if h.StartNS < before || h.EndNS > after || h.EndNS-h.StartNS < int64(time.Millisecond) {
					t.Fatalf("hold %+v: want an interval of at least 1ms within [%d, %d]", h, before, after)
				}
				if got := strs[h.ClassID]; got != tc.kind {
					t.Fatalf("hold %+v: kind %q, want %q", h, got, tc.kind)
				}
				if got := strs[h.IdentID]; got != tc.ident {
					t.Fatalf("hold %+v: lock %q, want %q", h, got, tc.ident)
				}
				if want := map[bool]uint64{true: op.ID(), false: 0}[tc.op]; h.ParentID != want {
					t.Fatalf("hold %+v: taken by op %d, want %d", h, h.ParentID, want)
				}
				stack := strs[h.MetaID]
				if !strings.HasPrefix(firstFrame(stack), "engine/wcprof.TestEveryWayOfTakingTheLockRecordsAHold.func") {
					t.Fatalf("hold %+v: stack %q doesn't start at the code that took the lock", h, stack)
				}
			}
			if hold, _ := mu.Holder(); hold != HolderUnknown {
				t.Fatalf("a released lock is held by %d, want HolderUnknown", hold)
			}
		})
	}
}

// takeOnBehalf is a helper that takes mu for its caller and leaves itself out
// of the hold's stack; it is the shape of dagql's lockGraphFor.
func takeOnBehalf(ctx context.Context, mu *RWMutex) {
	WriteLockAsFrom(ctx, mu, "test.mu", testHolder, 1)
}

// takeOnBehalfNoInline is takeOnBehalf, which the compiler can't inline into
// its caller.
//
//go:noinline
func takeOnBehalfNoInline(ctx context.Context, mu *RWMutex) {
	WriteLockAsFrom(ctx, mu, "test.mu", testHolder, 1)
}

// takeOnBehalfOfHelper takes mu for a helper's caller: it skips itself and
// the helper that called it.
//
//go:noinline
func takeOnBehalfOfHelper(ctx context.Context, mu *RWMutex) {
	WriteLockAsFrom(ctx, mu, "test.mu", testHolder, 2)
}

//go:noinline
func helperOfHelper(ctx context.Context, mu *RWMutex) {
	takeOnBehalfOfHelper(ctx, mu)
}

// A function that takes the lock on its callers' behalf names how many of its
// frames to leave out, and the stack then starts at the code that asked for
// the lock, whether or not the compiler inlined the helpers.
func TestHoldStackLeavesOutTheHelpersFrames(t *testing.T) {
	for name, take := range map[string]func(ctx context.Context, mu *RWMutex){
		"inlinable":     func(ctx context.Context, mu *RWMutex) { takeOnBehalf(ctx, mu) },
		"not inlinable": func(ctx context.Context, mu *RWMutex) { takeOnBehalfNoInline(ctx, mu) },
		"two helpers":   func(ctx context.Context, mu *RWMutex) { helperOfHelper(ctx, mu) },
	} {
		t.Run(name, func(t *testing.T) {
			r := withTestRecorder(t, 0)
			var mu RWMutex
			take(context.Background(), &mu)
			mu.Unlock()
			holds := holdsOf(r)
			if len(holds) != 1 {
				t.Fatalf("recorded %d holds, want 1", len(holds))
			}
			for _, h := range holds {
				stack := r.strings.snapshot()[h.MetaID]
				if !strings.HasPrefix(firstFrame(stack), "engine/wcprof.TestHoldStackLeavesOutTheHelpersFrames.func") {
					t.Fatalf("stack %q: want it to start at the code that asked for the lock", stack)
				}
			}
		})
	}
}

// recurse calls itself depth times, then takes mu.
//
//go:noinline
func recurse(depth int, mu *RWMutex) {
	if depth > 0 {
		recurse(depth-1, mu)
		return
	}
	mu.Lock()
}

// A stack is bounded: a hold taken deep in a call chain names the innermost
// holdFrames functions.
func TestHoldStackIsBounded(t *testing.T) {
	r := withTestRecorder(t, 0)
	var mu RWMutex
	recurse(3*holdFrames, &mu)
	mu.Unlock()
	holds := holdsOf(r)
	if len(holds) != 1 {
		t.Fatalf("recorded %d holds, want 1", len(holds))
	}
	for _, h := range holds {
		stack := r.strings.snapshot()[h.MetaID]
		if got := strings.Count(stack, " < ") + 1; got != holdFrames {
			t.Fatalf("stack %q names %d functions, want %d", stack, got, holdFrames)
		}
		if strings.Contains(stack, "runtime.") {
			t.Fatalf("stack %q names the runtime's own frames", stack)
		}
	}
}

// With no recorder a take begins no hold: nothing is kept in the lock to
// record.
func TestNoRecorderBeginsNoHold(t *testing.T) {
	withoutRecorder(t)
	ctx := context.Background()
	var mu RWMutex
	for name, take := range map[string]func(){
		"Lock":          mu.Lock,
		"LockSelfTimed": mu.LockSelfTimed,
		"TryLock":       func() { mu.TryLock() },
		"WriteLock":     func() { WriteLock(ctx, &mu, "test.mu") },
		"WriteLockAs":   func() { WriteLockAs(ctx, &mu, "test.mu", testHolder) },
	} {
		take()
		if mu.hold.r != nil {
			t.Fatalf("%s began a hold with no recorder", name)
		}
		mu.Unlock()
	}
}

// Turning engine-global recording off (DisableGlobal) keeps the recorder to be
// dumped, but takes no more holds in: a hold that began before it is still
// recorded when it ends, a take that no recorded flow makes after it records
// nothing, and a take by a flow that is still recorded records its hold, as
// its ops and waits are. A take with no context is recorded while global
// recording is on.
func TestHoldsAreRecordedOnlyWhileRecording(t *testing.T) {
	r := withTestRecorder(t, 0)
	bg := context.Background()
	var mu, began, after, flow, marked RWMutex

	// A take that began recording, and the recording turned off during it.
	WriteLockAs(bg, &began, "test.mu", testHolder)
	DisableGlobal()
	began.Unlock()
	if holds := holdsOf(r); len(holds) != 1 {
		t.Fatalf("a hold begun before the recording went off: recorded %d holds, want 1", len(holds))
	}

	// New takes that no recorded flow makes record nothing, however they take
	// the lock.
	for name, take := range map[string]func(){
		"Lock":        func() { mu.Lock() },
		"TryLock":     func() { mu.TryLock() },
		"WriteLock":   func() { WriteLock(bg, &mu, "test.mu") },
		"WriteLockAs": func() { WriteLockAs(bg, &mu, "test.mu", testHolder) },
	} {
		take()
		if mu.hold.r != nil {
			t.Fatalf("%s began a hold with recording off", name)
		}
		mu.Unlock()
	}
	WriteLockAs(bg, &after, "test.mu", testHolder)
	after.Unlock()
	if holds := holdsOf(r); len(holds) != 1 {
		t.Fatalf("takes after the recording went off: %d holds recorded, want only the earlier 1", len(holds))
	}

	// A flow that is still recorded (its context carries a recorded op, or the
	// mark of a profiled session) records its holds.
	WriteLockAs(ContextWithOpID(bg, 7), &flow, "test.mu", testHolder)
	flow.Unlock()
	WriteLockAs(ContextWithProfiling(bg), &marked, "test.mu", testHolder)
	marked.Unlock()
	if holds := holdsOf(r); len(holds) != 3 {
		t.Fatalf("holds of recorded flows: %d recorded, want 3 in all", len(holds))
	}

	// With recording on again, a take with no context is recorded.
	EnableGlobal()
	mu.Lock()
	mu.Unlock() //nolint:staticcheck // SA2001: a take with no context, recorded as a hold of its own.
	if holds := holdsOf(r); len(holds) != 4 {
		t.Fatalf("a take with no context while recording: %d recorded, want 4 in all", len(holds))
	}
}

// A take that waited has its wait recorded with its hold, once the lock is
// free, not while it holds the lock; and while it holds the lock, the lock's
// holder is its hold from the first instant, a hold whose record ends the
// wait where the hold begins.
func TestWaitIsRecordedWithItsHold(t *testing.T) {
	r := withTestRecorder(t, 0)
	waiterCtx, waiter := BeginOp(context.Background(), OpKindLazy, "Container.withExec", OpOpts{})
	var mu RWMutex
	mu.Lock()
	locked, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		WriteLockAs(waiterCtx, &mu, "test.mu", testHolder)
		close(locked)
		<-release
		mu.Unlock()
	}()
	blockedIn(t, "wcprof.WriteLockAs(")
	mu.Unlock()
	<-locked
	for _, ev := range drainEvents(r) {
		if ev.Type == EventTypeWait {
			t.Fatalf("the wait %+v was recorded while its taker holds the lock", ev)
		}
	}
	holder, since := mu.Holder()
	if holder == HolderUnknown || holder == HolderReaders || since <= 0 {
		t.Fatalf("holder %d since %d: want the waiter's own hold", holder, since)
	}
	close(release)
	<-done
	events := drainEvents(r)
	var wait *Event
	var own *Event
	for i, ev := range events {
		switch {
		case ev.Type == EventTypeWait:
			wait = &events[i]
		case ev.Type == EventTypeHold && ev.OpID == holder:
			own = &events[i]
		}
	}
	if wait == nil || own == nil {
		t.Fatalf("want the wait and the hold %d among %+v", holder, events)
	}
	if wait.ParentID != waiter.ID() || wait.EndNS != own.StartNS || own.StartNS != since {
		t.Fatalf("wait %+v and hold %+v: want the waiter's wait to end where its hold begins, at %d", wait, own, since)
	}
	if got := r.strings.snapshot()[wait.ClassID]; got != "other" {
		t.Fatalf("wait %+v: let in by %q, want the direct Lock's kind", wait, got)
	}
}

// A recorder that begins while a take waits records the wait, though it has
// no hold to record it with.
func TestWaitIsRecordedWhenTheRecorderBeganDuringIt(t *testing.T) {
	withoutRecorder(t)
	var mu RWMutex
	in := takeIntentFor(context.Background(), "test.mu", testHolder, 0)
	if in.r != nil {
		t.Fatal("a take with no recorder looked something up")
	}
	r := withTestRecorder(t, 0)
	ctx, op := BeginOp(context.Background(), OpKindLazy, "Container.withExec", OpOpts{})
	mu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		mu.writeTake(ctx, "test.mu", testHolder, in)
		mu.Unlock()
	}()
	blockedIn(t, "wcprof.(*RWMutex).writeTake(")
	mu.Unlock()
	<-done
	var waits, holds int
	for _, ev := range drainEvents(r) {
		switch ev.Type {
		case EventTypeWait:
			waits++
			if ev.ParentID != op.ID() {
				t.Fatalf("wait %+v: want the op's", ev)
			}
		case EventTypeHold:
			holds++
		}
	}
	if waits != 1 || holds != 1 {
		t.Fatalf("recorded %d waits and %d holds, want the wait, and the hold of the direct Lock that wasn't recorded by the waiter", waits, holds)
	}
}

// Writers taking turns on one lock: their holds never overlap, because each
// is stamped inside the one before it ended and after it began, so a
// recording's holds on a lock can be told apart by time; each waits behind
// some hold, which the wait names by its ID or leaves unknown, never as
// anything else; and each wait ends where the waiter's own hold begins.
func TestHoldsOfOneLockTakeTurns(t *testing.T) {
	r := withTestRecorder(t, 0)
	const workers, rounds = 8, 100
	var mu RWMutex
	var wg sync.WaitGroup
	for range workers {
		ctx, _ := BeginOp(context.Background(), OpKindLazy, "worker", OpOpts{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range rounds {
				WriteLockAs(ctx, &mu, "test.mu", testHolder)
				time.Sleep(50 * time.Microsecond)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	var holds, waits []Event
	for _, ev := range drainEvents(r) {
		switch ev.Type {
		case EventTypeHold:
			holds = append(holds, ev)
		case EventTypeWait:
			waits = append(waits, ev)
		}
	}
	if len(holds) != workers*rounds {
		t.Fatalf("recorded %d holds, want %d", len(holds), workers*rounds)
	}
	slices.SortFunc(holds, func(a, b Event) int { return int(a.StartNS - b.StartNS) })
	ids := map[uint64]Event{}
	starts := map[int64]bool{}
	for i, h := range holds {
		if i > 0 && h.StartNS < holds[i-1].EndNS {
			t.Fatalf("holds overlap: %+v and %+v", holds[i-1], h)
		}
		ids[h.OpID] = h
		starts[h.StartNS] = true
	}
	if len(waits) == 0 {
		t.Fatal("no take waited: the holds were never contended")
	}
	named := 0
	for _, w := range waits {
		if w.ResultID != HolderUnknown {
			h, ok := ids[w.ResultID]
			if !ok || h.StartNS != w.Bytes {
				t.Fatalf("wait %+v names hold %d, which is not a recorded hold taken at %d", w, w.ResultID, w.Bytes)
			}
			named++
		}
		if !starts[w.EndNS] {
			t.Fatalf("wait %+v ends where no hold begins", w)
		}
	}
	if named == 0 {
		t.Fatalf("none of %d waits named the hold that kept it out", len(waits))
	}
}

// BenchmarkHold measures a write that doesn't wait, as an engine takes the
// graph lock, with no recorder, and with one recording it: what recording the
// hold (its stack, the look-ups of its names and its records) adds.
func BenchmarkHold(b *testing.B) {
	ctx := ContextWithOpID(context.Background(), 1)
	b.Run("no recorder", func(b *testing.B) {
		withoutRecorderB(b)
		var mu RWMutex
		for b.Loop() {
			WriteLockAs(ctx, &mu, "bench.mu", testHolder)
			mu.Unlock()
		}
	})
	b.Run("recording", func(b *testing.B) {
		prev, prevOn := global.Load(), globalOn.Load()
		r := NewRecorder(0)
		global.Store(r)
		globalOn.Store(true)
		b.Cleanup(func() {
			global.Store(prev)
			globalOn.Store(prevOn)
		})
		var mu RWMutex
		for i := 0; b.Loop(); i++ {
			WriteLockAs(ctx, &mu, "bench.mu", testHolder)
			mu.Unlock()
			if i%(1<<15) == 0 {
				// Forget the events, as a periodic dump does, off the clock.
				b.StopTimer()
				_ = r.WriteDump(io.Discard, true)
				b.StartTimer()
			}
		}
	})
}
