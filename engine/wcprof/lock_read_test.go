package wcprof

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var testReader = NewLockHolder("test.read")

// readHoldSeen is a hold for reading as an RWMutex's read hold observer is
// told of it.
type readHoldSeen struct {
	kind         LockHolder
	waited, held time.Duration
}

// observeReadHolds sets mu's read hold observer for the test, and returns
// what it has been told so far.
func observeReadHolds(t *testing.T, mu *RWMutex) func() []readHoldSeen {
	var (
		seenMu sync.Mutex
		seen   []readHoldSeen
	)
	stop := mu.ObserveReadHolds(func(kind LockHolder, waited, held time.Duration) {
		seenMu.Lock()
		defer seenMu.Unlock()
		seen = append(seen, readHoldSeen{kind, waited, held})
	})
	t.Cleanup(stop)
	return func() []readHoldSeen {
		seenMu.Lock()
		defer seenMu.Unlock()
		return append([]readHoldSeen(nil), seen...)
	}
}

// A hold for reading that names its kind of work is seen as it ends, with
// its kind and how long it held the lock; a reader that names none isn't.
func TestReadHoldIsTimedByKind(t *testing.T) {
	withoutRecorder(t)
	var mu RWMutex
	seen := observeReadHolds(t, &mu)
	h := mu.RLockAs(testReader)
	time.Sleep(2 * time.Millisecond)
	h.Unlock()
	mu.RLock()
	mu.RUnlock() //nolint:staticcheck // SA2001: a reader that names no kind, which the observer must not see.
	got := seen()
	if len(got) != 1 {
		t.Fatalf("seen %+v: want one hold", got)
	}
	if got[0].kind != testReader || got[0].held < 2*time.Millisecond || got[0].waited != 0 {
		t.Fatalf("seen %+v: want a hold of at least 2ms as %s that didn't wait", got[0], testReader)
	}
}

// A reader that waited for a writer is seen with that wait, which its take
// returns too, naming the writer that let it in.
func TestReadHoldCarriesItsWait(t *testing.T) {
	withoutRecorder(t)
	var mu RWMutex
	seen := observeReadHolds(t, &mu)
	WriteLockAs(context.Background(), &mu, "test.mu", testHolder)
	got := make(chan LockWait)
	go func() {
		h, lw := ReadLockAs(context.Background(), &mu, "test.mu", testReader)
		h.Unlock()
		got <- lw
	}()
	blockedIn(t, "wcprof.ReadLockAs(")
	time.Sleep(time.Millisecond)
	mu.Unlock()
	lw := <-got
	if lw.Holder != testHolder || lw.Waited < time.Millisecond {
		t.Fatalf("wait %+v: want at least 1ms behind %s", lw, testHolder)
	}
	if s := seen(); len(s) != 1 || s[0].kind != testReader || s[0].waited != lw.Waited {
		t.Fatalf("seen %+v: want one hold as %s that waited %s", s, testReader, lw.Waited)
	}
}

// A hold given up and taken again (Again) is two holds, each seen.
func TestReadHoldTakenAgainIsTwoHolds(t *testing.T) {
	withoutRecorder(t)
	var mu RWMutex
	seen := observeReadHolds(t, &mu)
	h := mu.RLockAs(testReader)
	free := false
	h.Again(func() {
		if mu.RWMutex.TryLock() {
			free = true
			mu.RWMutex.Unlock()
		}
	})
	h.Unlock()
	if !free {
		t.Fatal("the lock was held while Again let it go")
	}
	if got := seen(); len(got) != 2 || got[0].kind != testReader || got[1].kind != testReader {
		t.Fatalf("seen %+v: want two holds as %s", got, testReader)
	}
}

// Only a hold begun while the observer was set, and ended before it was
// stopped, is seen.
func TestReadHoldOutsideTheObserverIsNotSeen(t *testing.T) {
	withoutRecorder(t)
	var mu RWMutex
	before := mu.RLockAs(testReader)
	var n atomic.Int32
	stop := mu.ObserveReadHolds(func(LockHolder, time.Duration, time.Duration) { n.Add(1) })
	before.Unlock()
	during := mu.RLockAs(testReader)
	stop()
	during.Unlock()
	if n.Load() != 0 {
		t.Fatalf("seen %d holds: want none", n.Load())
	}
}

// readHoldsOf returns the holds for reading recorded so far, by start.
func readHoldsOf(r *Recorder) []Event {
	var holds []Event
	for _, ev := range drainEvents(r) {
		if ev.Type == EventTypeReadHold {
			holds = append(holds, ev)
		}
	}
	slices.SortFunc(holds, func(a, b Event) int { return int(a.StartNS - b.StartNS) })
	return holds
}

// releaseReadHold releases h from a function of its own, so that the stack of
// the hold's release names it.
//
//go:noinline
func releaseReadHold(h *ReadHold) {
	h.Unlock()
}

// setReadHoldMin sets how long a hold for reading lasts for it to be recorded,
// for the test.
func setReadHoldMin(t *testing.T, d time.Duration) {
	t.Helper()
	prev := readHoldMin
	readHoldMin = d
	t.Cleanup(func() { readHoldMin = prev })
}

// While recording is on, a hold for reading that names its kind of work and
// lasts at least the minimum is recorded, as one event, with its kind,
// the lock's name, when it began and ended, and the stack of the code that
// released it, however it was taken. A shorter hold is not, nor is one that
// names no kind.
func TestLongReadHoldIsRecorded(t *testing.T) {
	r := withTestRecorder(t, 0)
	var mu RWMutex
	mu.Name("test.mu")

	// A hold shorter than the minimum, and one that names no kind, are not
	// recorded.
	setReadHoldMin(t, time.Hour)
	short := mu.RLockAs(testReader)
	time.Sleep(2 * time.Millisecond)
	short.Unlock()
	setReadHoldMin(t, time.Millisecond)
	mu.RLock()
	time.Sleep(2 * time.Millisecond)
	mu.RUnlock()
	if holds := readHoldsOf(r); len(holds) != 0 {
		t.Fatalf("recorded %+v: want no hold for reading", holds)
	}

	before := r.Now()
	h := mu.RLockAs(testReader)
	time.Sleep(2 * time.Millisecond)
	releaseReadHold(&h)
	taken, _ := ReadLockAs(context.Background(), &mu, "test.mu", testReader)
	time.Sleep(2 * time.Millisecond)
	taken.Unlock()
	after := r.Now()

	holds := readHoldsOf(r)
	if len(holds) != 2 {
		t.Fatalf("recorded %d holds for reading, want the two long ones: %+v", len(holds), holds)
	}
	strs := r.strings.snapshot()
	for i, ev := range holds {
		if ev.StartNS < before || ev.EndNS > after || ev.EndNS-ev.StartNS < int64(2*time.Millisecond) {
			t.Fatalf("hold %+v: want an interval of at least 2ms within [%d, %d]", ev, before, after)
		}
		if got := strs[ev.ClassID]; got != testReader.String() {
			t.Fatalf("hold %+v: kind %q, want %q", ev, got, testReader)
		}
		if got := strs[ev.IdentID]; got != "test.mu" {
			t.Fatalf("hold %+v: lock %q, want test.mu", ev, got)
		}
		if ev.ParentID != 0 || ev.OpID != 0 {
			t.Fatalf("hold %+v: a hold for reading names no op", ev)
		}
		want := []string{"engine/wcprof.releaseReadHold", "engine/wcprof.TestLongReadHoldIsRecorded"}[i]
		if stack := strs[ev.MetaID]; !strings.HasPrefix(firstFrame(stack), want) {
			t.Fatalf("hold %d: stack %q, want it to start at the code that released it, %s", i, stack, want)
		}
	}
}

// A hold for reading is recorded while engine-global recording is on, judged
// as the hold ends: not once recording is off, though the hold began while it
// was on. A hold that began with recording off was never timed, so it isn't
// recorded either when recording is on as it ends.
func TestReadHoldIsRecordedOnlyWhileRecording(t *testing.T) {
	r := withTestRecorder(t, 0)
	setReadHoldMin(t, time.Millisecond)
	var mu RWMutex

	DisableGlobal()
	off := mu.RLockAs(testReader)
	EnableGlobal()
	time.Sleep(2 * time.Millisecond)
	off.Unlock()
	if holds := readHoldsOf(r); len(holds) != 0 {
		t.Fatalf("a hold that began with recording off was recorded: %+v", holds)
	}

	ended := mu.RLockAs(testReader)
	DisableGlobal()
	time.Sleep(2 * time.Millisecond)
	ended.Unlock()
	if holds := readHoldsOf(r); len(holds) != 0 {
		t.Fatalf("a hold that ended after the recording went off was recorded: %+v", holds)
	}

	EnableGlobal()
	on := mu.RLockAs(testReader)
	time.Sleep(2 * time.Millisecond)
	on.Unlock()
	if holds := readHoldsOf(r); len(holds) != 1 {
		t.Fatalf("recorded %d holds with recording on, want 1", len(holds))
	}
}

// With no recorder a hold for reading is untimed, as it was before holds were
// recorded.
func TestReadHoldWithNoRecorderIsUntimed(t *testing.T) {
	withoutRecorder(t)
	var mu RWMutex
	h := mu.RLockAs(testReader)
	if h.held>>readHoldKindBits != 0 {
		t.Fatal("a hold with no recorder and no observer was timed")
	}
	h.Unlock()
	taken, _ := ReadLockAs(context.Background(), &mu, "test.mu", testReader)
	if taken.held>>readHoldKindBits != 0 {
		t.Fatal("a hold taken with ReadLockAs, with no recorder and no observer, was timed")
	}
	taken.Unlock()
}

// A hold that an observer sees and recording records is both: each is told of
// the same hold.
func TestObservedReadHoldIsRecordedToo(t *testing.T) {
	r := withTestRecorder(t, 0)
	setReadHoldMin(t, time.Millisecond)
	var mu RWMutex
	seen := observeReadHolds(t, &mu)
	h := mu.RLockAs(testReader)
	time.Sleep(2 * time.Millisecond)
	h.Unlock()
	got, holds := seen(), readHoldsOf(r)
	if len(got) != 1 || len(holds) != 1 {
		t.Fatalf("observer saw %+v, recorder has %+v: want one hold in each", got, holds)
	}
	if recorded := time.Duration(holds[0].EndNS - holds[0].StartNS); recorded != got[0].held {
		t.Fatalf("recorded a hold of %s, the observer saw %s", recorded, got[0].held)
	}
}

// Readers and writers contending, with recording on, in many goroutines: every
// hold that lasted a sleep of at least the minimum is recorded, whole, and
// none is recorded that lasted less. Run with -race.
func TestReadHoldRecordingUnderContention(t *testing.T) {
	const minHold = 100 * time.Microsecond
	setReadHoldMin(t, minHold)
	r := withTestRecorder(t, 0)
	var mu RWMutex
	mu.Name("test.mu")
	const readers, rounds = 16, 200
	var wg sync.WaitGroup
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range rounds {
				h := mu.RLockAs(testReader)
				time.Sleep(time.Duration(i%4) * minHold)
				h.Unlock()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range rounds / 4 {
			WriteLockAs(context.Background(), &mu, "test.mu", testHolder)
			time.Sleep(20 * time.Microsecond)
			mu.Unlock()
		}
	}()
	wg.Wait()

	// Holds of 0 minHold are timed in no particular way; the others slept for
	// as long as the minimum, so they lasted at least that.
	longest := readers * rounds * 3 / 4
	holds := readHoldsOf(r)
	if len(holds) < longest || len(holds) > readers*rounds {
		t.Fatalf("recorded %d holds, want at least the %d that slept, of %d", len(holds), longest, readers*rounds)
	}
	for _, ev := range holds {
		if ev.EndNS-ev.StartNS < int64(minHold) {
			t.Fatalf("hold %+v lasted under %s", ev, minHold)
		}
		if ev.MetaID == 0 {
			t.Fatalf("hold %+v has no stack", ev)
		}
	}
	if d := r.dropped.Load(); d != 0 {
		t.Fatalf("dropped %d events", d)
	}
}

// A reader that waited for a writer records its wait once its hold has ended
// and the lock is free, so that a recorder that is slow to take the wait in
// keeps no writer out. Here the recorder's shard for the wait is held up
// through the release of the hold: the reader takes the lock all the same, a
// writer takes it as the reader lets it go, and the wait that is recorded
// afterwards ends where the reader took the lock, not where the shard was
// freed, while the recorded hold doesn't include the stall.
func TestReadWaitIsRecordedOutsideTheHold(t *testing.T) {
	r := withTestRecorder(t, 0)
	setReadHoldMin(t, time.Millisecond)
	ctx, op := BeginOp(context.Background(), OpKindLazy, "Container.withExec", OpOpts{})
	var mu RWMutex
	mu.Name("test.mu")
	WriteLockAs(context.Background(), &mu, "test.mu", testHolder)

	acquired, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		h, _ := ReadLockAs(ctx, &mu, "test.mu", testReader)
		close(acquired)
		<-release
		h.Unlock()
	}()
	blockedIn(t, "wcprof.ReadLockAs(")

	shard := r.shardFor(op.ID())
	shard.mu.Lock()
	freed := false
	free := func() {
		if !freed {
			freed = true
			shard.mu.Unlock()
		}
	}
	defer free()
	// The writer records its hold on a shard that may be the held one, so it
	// unlocks from a goroutine of its own.
	unlocked := make(chan struct{})
	go func() {
		defer close(unlocked)
		mu.Unlock()
	}()
	select {
	case <-acquired:
	case <-time.After(10 * time.Second):
		t.Fatal("the reader did not take the lock while the shard for its wait was held up")
	}
	tookBy := r.Now()
	time.Sleep(2 * time.Millisecond)
	close(release)

	// The reader is held up in the record of its wait, after letting the lock
	// go: a writer takes the lock now.
	deadline := time.Now().Add(10 * time.Second)
	for !mu.RWMutex.TryLock() {
		if time.Now().After(deadline) {
			t.Fatal("the reader's hold was not released while the shard for its wait was held up")
		}
		time.Sleep(100 * time.Microsecond)
	}
	mu.RWMutex.Unlock()
	stalledUntil := r.Now()
	select {
	case <-done:
		t.Fatal("the reader finished while the shard for its wait was held up: the test holds nothing up")
	default:
	}
	free()
	<-done
	<-unlocked

	events := drainEvents(r)
	var wait *Event
	for i, ev := range events {
		if ev.Type == EventTypeWait && ev.ParentID == op.ID() {
			wait = &events[i]
		}
	}
	if wait == nil {
		t.Fatalf("no wait of the reader among %+v", events)
	}
	if wait.EndNS > tookBy {
		t.Fatalf("wait %+v ended after the reader took the lock, at %d", wait, tookBy)
	}
	if got := r.strings.snapshot()[wait.ClassID]; got != testHolder.String() {
		t.Fatalf("wait %+v: let in by %q, want %q", wait, got, testHolder)
	}
	holds := readHoldsOf(r)
	if len(holds) != 1 {
		t.Fatalf("recorded %d holds for reading, want 1: %+v", len(holds), holds)
	}
	if holds[0].EndNS > stalledUntil || holds[0].EndNS-holds[0].StartNS < int64(2*time.Millisecond) {
		t.Fatalf("hold %+v: want at least its 2ms, ended before the stall ended at %d", holds[0], stalledUntil)
	}
}

// A reader that finds the lock held waits, counted as waiting while it does,
// and reports the wait: with no recorder, and with one.
func TestContendedReadTakeIsOneWait(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorder bool
	}{{"no recorder", false}, {"recording", true}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.recorder {
				withTestRecorder(t, 0)
			} else {
				withoutRecorder(t)
			}
			var mu RWMutex
			WriteLockAs(context.Background(), &mu, "test.mu", testHolder)
			got := make(chan LockWait)
			go func() {
				h, lw := ReadLockAs(context.Background(), &mu, "test.mu", testReader)
				h.Unlock()
				got <- lw
			}()
			blockedIn(t, "wcprof.ReadLockAs(")
			if !mu.Waiting() {
				t.Fatal("a reader blocked on the lock isn't counted as waiting")
			}
			time.Sleep(time.Millisecond)
			mu.Unlock()
			if lw := <-got; lw.Holder != testHolder || lw.Waited < time.Millisecond {
				t.Fatalf("wait %+v: want at least 1ms behind %s", lw, testHolder)
			}
			if mu.Waiting() {
				t.Fatal("the lock still counts a waiter")
			}
		})
	}
}

// What times a hold for reading is judged as the hold begins, for each of
// the two things that time it: a read hold observer, and recording. A hold
// is seen by an observer set before it began, and recorded if recording was
// on then, whichever of them holds as it ends.
func TestReadHoldIsTimedByWhatTimedItWhenItBegan(t *testing.T) {
	r := withTestRecorder(t, 0)
	setReadHoldMin(t, time.Millisecond)
	var mu RWMutex

	// Timed by recording alone, an observer set during the hold isn't told of
	// it, though the hold is recorded.
	h := mu.RLockAs(testReader)
	observed := observeReadHolds(t, &mu)
	time.Sleep(2 * time.Millisecond)
	h.Unlock()
	if got := observed(); len(got) != 0 {
		t.Fatalf("an observer set during a hold was told of it: %+v", got)
	}
	if got := readHoldsOf(r); len(got) != 1 {
		t.Fatalf("recorded %d holds timed by recording, want 1", len(got))
	}

	// Timed by the observer alone, with recording off as the hold began, the
	// hold is seen, and not recorded though recording is on as it ends.
	DisableGlobal()
	h = mu.RLockAs(testReader)
	EnableGlobal()
	time.Sleep(2 * time.Millisecond)
	h.Unlock()
	if got := observed(); len(got) != 1 {
		t.Fatalf("an observer saw %d holds that began after it was set, want 1", len(got))
	}
	if got := readHoldsOf(r); len(got) != 1 {
		t.Fatalf("recorded %d holds, a hold that began with recording off was recorded", len(got))
	}
}

// A reader that has to find the kind of work it reads for asks whether the
// lock times its holds (TimingReads): with an observer, or with recording on,
// and not otherwise.
func TestTimingReads(t *testing.T) {
	t.Run("nothing", func(t *testing.T) {
		withoutRecorder(t)
		var mu RWMutex
		if mu.TimingReads() {
			t.Fatal("holds are timed with no recorder and no observer")
		}
	})
	t.Run("observer", func(t *testing.T) {
		withoutRecorder(t)
		var mu RWMutex
		stop := mu.ObserveReadHolds(func(LockHolder, time.Duration, time.Duration) {})
		if !mu.TimingReads() {
			t.Fatal("holds are not timed with an observer")
		}
		stop()
		if mu.TimingReads() {
			t.Fatal("holds are timed once the observer is stopped")
		}
	})
	t.Run("recording", func(t *testing.T) {
		withTestRecorder(t, 0)
		var mu RWMutex
		if !mu.TimingReads() {
			t.Fatal("holds are not timed with recording on")
		}
		DisableGlobal()
		if mu.TimingReads() {
			t.Fatal("holds are timed with recording off and no observer")
		}
	})
}

// BenchmarkReadHold measures a hold for reading, uncontended: a plain one, a
// timed one with no observer, as every engine that doesn't observe its
// holds takes it, a timed one observed, and one with recording on whose
// hold is too short to record.
func BenchmarkReadHold(b *testing.B) {
	withoutRecorderB(b)
	b.Run("plain", func(b *testing.B) {
		var mu RWMutex
		for b.Loop() {
			mu.RLock()
			mu.RUnlock() //nolint:staticcheck // SA2001: the plain hold a timed one is measured against.
		}
	})
	b.Run("timed", func(b *testing.B) {
		var mu RWMutex
		for b.Loop() {
			h := mu.RLockAs(testReader)
			h.Unlock()
		}
	})
	b.Run("observed", func(b *testing.B) {
		var mu RWMutex
		var n atomic.Int64
		defer mu.ObserveReadHolds(func(_ LockHolder, _, held time.Duration) { n.Add(int64(held)) })()
		for b.Loop() {
			h := mu.RLockAs(testReader)
			h.Unlock()
		}
	})
	b.Run("recording", func(b *testing.B) {
		prev, prevOn := global.Load(), globalOn.Load()
		global.Store(NewRecorder(0))
		globalOn.Store(true)
		b.Cleanup(func() {
			global.Store(prev)
			globalOn.Store(prevOn)
		})
		var mu RWMutex
		for b.Loop() {
			h := mu.RLockAs(testReader)
			h.Unlock()
		}
	})
}
