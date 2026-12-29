package wcprof

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// Holders a recorded wait on an RWMutex can name in place of an op.
const (
	// HolderUnknown: the lock's holder isn't known: it was released, no
	// taker has recorded itself as the holder yet, or the holder changed as
	// it was read. A hold for writing that has recorded itself is named by
	// the ID of its hold record.
	HolderUnknown uint64 = math.MaxUint64
	// HolderReaders: the lock was held for reading.
	HolderReaders uint64 = math.MaxUint64 - 1
)

// RWMutex is a sync.RWMutex that remembers who holds it while a recorder
// is active, so that a wait on it recorded by WriteLock or ReadLock names
// its holder: the hold that took it for writing, however it took it, or
// HolderReaders when it was held for reading. Each hold for writing is
// recorded as an event of its own when it ends (EventTypeHold): when it
// began and ended, the op of the context that took the lock, the kind of
// work it named, and the code that took it as the function names of its
// stack (see lockhold.go). A taker makes itself the holder as soon as it
// has the lock. Releasing it makes the holder unknown before the lock is
// free, so a waiter that reads it before the next taker has made itself the
// holder reads HolderUnknown, never the holder that released it; so does a
// waiter on a lock no taker has made itself the holder of yet, and one whose
// read overlaps a change of holder. Readers are counted while a recorder is
// active, so the lock stays held by HolderReaders until the last of them
// leaves.
//
// Whether or not anything records, a writer can name the kind of work it
// is (WriteLockAs, LockHolder), and a waited acquisition (ReadLockWaited,
// WriteLockAs) returns how long it waited and the kind of the writer that
// let it in (LockWait).
type RWMutex struct {
	sync.RWMutex
	holder atomic.Uint64
	since  atomic.Int64
	// seq counts changes of holder: odd while one is written (holderAt).
	seq atomic.Uint64
	// readers counts the readers holding m that took it while a recorder
	// was active: each counts itself once it holds m, and uncounts itself
	// before it releases m, so a positive count means a counted reader
	// holds m and no writer can. A reader that took m before any recorder
	// was active isn't counted, and its leaving can make the holder
	// unknown while counted readers still hold m: unknown, never wrong.
	readers atomic.Int64
	// observe, when set, sees the op each exclusive acquisition takes m as,
	// and the kind of work it named (ObserveMarks).
	observe atomic.Pointer[func(holder uint64, kind LockHolder)]
	// kind is the kind of work its writer named (WriteLockAs), 0 when it
	// named none. Only the writer that holds m reads or writes it: it is
	// set after the writer takes m, and read and cleared as it releases m.
	kind LockHolder
	// waiting counts the acquisitions waiting for m now, however they took
	// it: through waitFor or writeTake, or Lock or RLock once a try to take
	// m at once failed (Waiting). A writer records its release (released)
	// only while one waits, so a release that keeps no one waiting adds a
	// plain load of it and no write.
	waiting atomic.Int32
	// released counts the releases of m by writers that someone waited
	// for, in its bits above the low 8, and holds in the low 8 the kind of
	// the last of them. Only the writer that holds m writes it: a waiter
	// that reads it before and after its wait tells from the count whether
	// a writer let it in, and from the kind which.
	released atomic.Uint64
	// hold is the record of the hold of m for writing now begun, when the
	// take is recorded (begin). Only the writer that holds m reads or writes
	// it.
	hold holdState
	// holds, when set, sees each hold of m for writing as it ends
	// (ObserveHolds). heldAt is when the writer that holds m took it, by
	// holdClock, and waited how long it waited to: set as it takes m while
	// holds is set, and 0 otherwise, so that a release with no observer
	// reads one field of its own. Only the writer that holds m reads or
	// writes them.
	holds  atomic.Pointer[func(kind LockHolder, waited, held time.Duration)]
	heldAt int64
	waited time.Duration
	// readHolds, when set, sees each hold of m for reading taken with
	// RLockAs or ReadLockAs as it ends (ObserveReadHolds).
	readHolds atomic.Pointer[func(kind LockHolder, waited, held time.Duration)]
	// freedAt is when m last became free for an acquisition that waited, by
	// the global recorder's clock: the release of a writer, or the last reader
	// leaving, while any acquisition waited for m. A take that waited tells
	// from it how long it took to get m once it was free (handoff). It is
	// written only while one waits, so a release that keeps no one waiting
	// adds a plain load of waiting.
	freedAt atomic.Int64
	// name is the ident m's holds for reading are recorded under, set once
	// (Name).
	name string
}

// Name sets the ident the recorded holds of m for reading are named by
// (EventTypeReadHold), as the ident of a take names its holds for writing.
// Call it before m is shared.
func (m *RWMutex) Name(ident string) {
	m.name = ident
}

// LockHolder names the kind of work holding an RWMutex for writing, as
// WriteLockAs gives it, so that a waiter can tell what it waited behind
// (LockWait), or for reading, as RLockAs and ReadLockAs give it, so that its
// hold can be timed by kind (ObserveReadHolds). A package registers its kinds
// with NewLockHolder. The zero LockHolder is a holder that named no kind.
type LockHolder uint8

// LockHolders bounds the LockHolder values, LockHolderReaders included, so
// that a counter by kind is a small fixed array: every LockHolder is below
// it.
const LockHolders = 32

// LockHolderReaders is the holder of a waited acquisition that no writer
// let in: it waited only for readers to leave.
const LockHolderReaders LockHolder = LockHolders - 1

// lockHolderNames are the registered kinds' names, by LockHolder. They're
// written only while packages initialize, before any lock is taken.
var (
	lockHolderNames     = [LockHolders]string{0: "other", LockHolderReaders: "readers"}
	lockHolderNameCount = 1
)

// NewLockHolder registers a kind of work that holds an RWMutex, named
// name. Call it from a package-level var, so it runs while
// packages initialize: there are at most LockHolders-2.
func NewLockHolder(name string) LockHolder {
	if lockHolderNameCount == int(LockHolderReaders) {
		panic("wcprof: too many lock holder kinds")
	}
	h := LockHolder(lockHolderNameCount)
	lockHolderNames[h] = name
	lockHolderNameCount++
	return h
}

// String is the kind's name: its registered name, "other" for a writer
// that named none, or "readers".
func (h LockHolder) String() string {
	if int(h) < len(lockHolderNames) && lockHolderNames[h] != "" {
		return lockHolderNames[h]
	}
	return "other"
}

// LockWait is an acquisition of an RWMutex that had to wait, as
// ReadLockWaited and WriteLockAs return it: how long it waited, and the
// kind of the writer whose release let it in.
//
// A reader waits only for a writer: the one that held the lock, or the one
// waiting for it that the reader queued behind, whose release lets it in.
// A writer can wait for readers too, and one that no writer's release let
// in is LockHolderReaders. A writer records its release only while someone
// waits, so a wait that began as a writer was releasing the lock, in the
// few instructions between its look at the waiting count and its unlock,
// may see no release: a reader then names no kind ("other", never
// "readers"), and a writer LockHolderReaders. When writers took turns ahead
// of a waiting writer, the last of them is named. The zero LockWait is an
// acquisition that didn't wait.
type LockWait struct {
	Waited time.Duration
	Holder LockHolder
}

// Lock locks m for writing, naming no kind of work. While it has to wait, it
// counts itself as waiting (Waiting).
func (m *RWMutex) Lock() {
	in := takeIntentFor(nil, "", 0, 0) //nolint:staticcheck // SA1012: a take with no context, which recorderForTake records while engine-global recording is on.
	m.took(m.lock(in))
}

// LockSelfTimed locks m for writing, as Lock does, for a holder that times
// its own hold: m's hold observer (ObserveHolds) doesn't see it.
func (m *RWMutex) LockSelfTimed() {
	in := takeIntentFor(nil, "", 0, 0) //nolint:staticcheck // SA1012: a take with no context, which recorderForTake records while engine-global recording is on.
	m.lock(in)
}

// lock locks m for writing, begins its hold (begin), and returns how long it
// waited.
func (m *RWMutex) lock(in takeIntent) time.Duration {
	var waited time.Duration
	if !m.RWMutex.TryLock() {
		m.waiting.Add(1)
		start := time.Now()
		m.RWMutex.Lock()
		waited = time.Since(start)
		m.waiting.Add(-1)
	}
	if in.r != nil {
		m.begin(in, nil, LockWait{Waited: waited})
	}
	return waited
}

// TryLock tries to lock m for writing, naming no kind of work.
func (m *RWMutex) TryLock() bool {
	in := takeIntentFor(nil, "", 0, 0) //nolint:staticcheck // SA1012: a take with no context, which recorderForTake records while engine-global recording is on.
	if !m.RWMutex.TryLock() {
		return false
	}
	if in.r != nil {
		m.begin(in, nil, LockWait{})
	}
	m.took(0)
	return true
}

// ObserveHolds calls f with each hold of m for writing as it ends, until
// the returned stop is called: the kind of work its writer named
// (WriteLockAs), 0 for none, how long the writer waited to take m, and how
// long it held m. A hold taken before f was set, or ended after stop, isn't
// seen, nor is one taken with LockSelfTimed. f runs in the releasing
// goroutine while m is still held, so it must not take m, and should cost
// little: it delays every waiter. One f at a time: a later call replaces an
// earlier one.
func (m *RWMutex) ObserveHolds(f func(kind LockHolder, waited, held time.Duration)) (stop func()) {
	m.holds.Store(&f)
	return func() { m.holds.CompareAndSwap(&f, nil) }
}

// holdClock is the start of the clock holds are timed by (heldAt).
var holdClock = time.Now()

// took notes, for m's hold observer if it has one, when the writer that
// now holds m took it and how long it waited to (heldAt).
func (m *RWMutex) took(waited time.Duration) {
	if m.holds.Load() == nil {
		return
	}
	m.heldAt = int64(time.Since(holdClock)) + 1
	m.waited = waited
}

// endHold tells m's hold observer, if it still has one, of the hold its
// writer is ending (took).
func (m *RWMutex) endHold() {
	held := time.Duration(int64(time.Since(holdClock)) + 1 - m.heldAt)
	m.heldAt = 0
	if f := m.holds.Load(); f != nil {
		(*f)(m.kind, m.waited, held)
	}
}

// ObserveReadHolds calls f with each hold of m for reading taken with
// RLockAs or ReadLockAs, as it ends, until the returned stop is called: the
// kind of work its reader named, how long the reader waited to take m, and
// how long it held m. A hold taken before f was set isn't seen, nor is one
// taken with RLock, TryRLock or ReadLock. f runs in the releasing goroutine
// once it has let m go, and may run in many at once. One f at a time: a
// later call replaces an earlier one.
func (m *RWMutex) ObserveReadHolds(f func(kind LockHolder, waited, held time.Duration)) (stop func()) {
	m.readHolds.Store(&f)
	return func() { m.readHolds.CompareAndSwap(&f, nil) }
}

// TimingReads reports whether a hold of m for reading that begins now is
// timed: m has a read hold observer (ObserveReadHolds), or recording is on,
// which records the holds that last long (ReadHoldRecordMin). A reader whose
// kind of work costs something to find finds it only then.
func (m *RWMutex) TimingReads() bool {
	return m.readHoldFlags() != 0
}

// ReadHold is a hold of an RWMutex for reading that names the kind of work
// it reads for, as RLockAs and ReadLockAs take it. Unlock ends it, and tells
// m's read hold observer (ObserveReadHolds), if m had one as the hold began,
// of its kind, its take's wait and its length, and records it, if recording
// was on as the hold began and it lasted long (ReadHoldRecordMin). With
// neither it reads no clock but to time a take that had to wait. It is four
// words, so that taking and ending one costs little more than RLock and
// RUnlock.
type ReadHold struct {
	m *RWMutex
	// held is the kind of work in its low readHoldKindBits, then the flags
	// that say why the hold is timed (readHoldObserved, readHoldRecorded),
	// and above them when the hold began, by holdClock, plus one; the start is
	// 0 when nothing times the hold.
	held uint64
	// waited is how long the take waited.
	waited time.Duration
	// wait is the take's wait, when it waited and the context recorded it,
	// ended once the hold ends and m is free, so that nothing is interned or
	// appended while m is held.
	wait *Wait
}

const (
	// readHoldKindBits are the bits of a ReadHold's held that hold its kind:
	// every LockHolder is below LockHolders.
	readHoldKindBits = 5
	// readHoldObserved is set when m had a read hold observer as the hold
	// began, and readHoldRecorded when recording was on. A hold that begins
	// before either is not seen by it, however it is let go.
	readHoldObserved = 1 << readHoldKindBits
	readHoldRecorded = 1 << (readHoldKindBits + 1)
	// readHoldStartShift is where the hold's start is in held.
	readHoldStartShift = readHoldKindBits + 2
)

var _ [1]struct{} = [LockHolders >> readHoldKindBits]struct{}{}

// RLockAs locks m for reading as kind of work, as RLock does, and returns
// the hold.
func (m *RWMutex) RLockAs(kind LockHolder) ReadHold {
	// Nothing times the hold while no recorder has been active and m has no
	// observer, and the plain take that remains reads only the recorder, as
	// the count of readers does (markReaders).
	if global.Load() == nil && m.readHolds.Load() == nil && m.RWMutex.TryRLock() {
		return ReadHold{m: m, held: uint64(kind)}
	}
	return m.rlockAs(kind)
}

// rlockAs is RLockAs once a recorder has been active, or m has a read hold
// observer, or a try to take m at once failed.
func (m *RWMutex) rlockAs(kind LockHolder) ReadHold {
	flags := m.readHoldFlags()
	if m.TryRLock() {
		return m.readHold(kind, 0, flags, nil)
	}
	return m.readHold(kind, m.wait(true).Waited, flags, nil)
}

// readHoldFlags are the reasons a hold of m for reading that begins now is
// timed: m has a read hold observer (readHoldObserved), or recording is on,
// which records the holds that last long (readHoldRecorded). None: it isn't.
func (m *RWMutex) readHoldFlags() uint64 {
	var flags uint64
	if m.readHolds.Load() != nil {
		flags |= readHoldObserved
	}
	if recording() != nil {
		flags |= readHoldRecorded
	}
	return flags
}

// readHold is the hold of m for reading its caller has just taken, as kind
// of work, after waiting waited, timed when flags says so (readHoldFlags)
// or wait, the take's wait that its end records, isn't nil. The caller
// looks for the flags before it takes m, not after, where on some machines
// the look would wait for the take's own write to m to be seen.
func (m *RWMutex) readHold(kind LockHolder, waited time.Duration, flags uint64, wait *Wait) ReadHold {
	h := ReadHold{m: m, held: uint64(kind) | flags, waited: waited, wait: wait}
	if flags != 0 || wait != nil {
		h.held |= uint64(time.Since(holdClock)+1) << readHoldStartShift
	}
	return h
}

// Unlock ends the hold, unlocking m for reading.
func (h *ReadHold) Unlock() {
	if h.held>>readHoldStartShift != 0 {
		h.unlockTimed()
		return
	}
	h.m.RUnlock()
}

// unlockTimed is Unlock for a hold that was timed: m's read hold observer
// sees it if it had one as the hold began, and recording records it if it
// was on then and the hold lasted at least ReadHoldRecordMin
// (recordReadHold). The records are made once m is free: the take's wait
// ends, and the hold is recorded.
func (h *ReadHold) unlockTimed() {
	held := time.Since(holdClock) + 1 - time.Duration(h.held>>readHoldStartShift)
	var (
		r     *Recorder
		endNS int64
	)
	if h.held&readHoldRecorded != 0 && held >= readHoldMin {
		if r = recording(); r != nil {
			endNS = r.Now()
		}
	}
	h.m.RUnlock()
	if h.held&readHoldObserved != 0 {
		if f := h.m.readHolds.Load(); f != nil {
			(*f)(h.kind(), h.waited, held)
		}
	}
	if w := h.wait; w != nil {
		h.wait = nil
		w.endRead()
	}
	if r != nil {
		h.m.recordReadHold(r, h.kind(), endNS, held)
	}
}

// kind is the kind of work the hold names.
func (h *ReadHold) kind() LockHolder {
	return LockHolder(h.held & (1<<readHoldKindBits - 1))
}

// Again ends the hold and takes m for reading again, as the same kind of
// work, running between, unless nil, while m is let go. The hold taken again
// is a hold of its own.
func (h *ReadHold) Again(between func()) {
	m, kind := h.m, h.kind()
	h.Unlock()
	if between != nil {
		between()
	}
	*h = m.RLockAs(kind)
}

// Unlock unlocks m for writing. While someone waits for m, it records for
// them that a writer of its kind released m (released), and it tells m's
// hold observer of the hold (ObserveHolds). It clears the kind for the
// next writer. A hold that is recorded (begin) is appended to the recorder
// once m is free.
func (m *RWMutex) Unlock() {
	waiting := m.waiting.Load() != 0
	if waiting {
		m.recordRelease()
	}
	if m.heldAt != 0 {
		m.endHold()
	}
	m.kind = 0
	if m.hold.r != nil {
		m.unlockRecorded(waiting)
		return
	}
	if waiting {
		m.noteFree()
	}
	m.release()
	m.RWMutex.Unlock()
}

// unlockRecorded unlocks m, whose holder began a hold record (begin), and
// records the hold. m is free as the hold ends, which a waiter that it keeps
// out takes as the moment it could have taken m (freedAt).
func (m *RWMutex) unlockRecorded(waiting bool) {
	h := m.hold
	h.endNS = h.r.Now()
	m.hold.r = nil
	if waiting {
		m.freedAt.Store(h.endNS)
	}
	m.release()
	m.RWMutex.Unlock()
	h.emit()
}

// noteFree notes, as m is about to become free for an acquisition that
// waits, when it did (freedAt), when a recorder has been active.
func (m *RWMutex) noteFree() {
	if r := global.Load(); r != nil {
		m.freedAt.Store(r.Now())
	}
}

// recordRelease records, for a waiter, that a writer of m's kind released m.
// The writer that holds m calls it as it unlocks.
func (m *RWMutex) recordRelease() {
	m.released.Store((m.released.Load()>>8+1)<<8 | uint64(m.kind))
}

// waitFor takes m for reading, once a try to take it at once failed, and
// returns how long it waited and the kind of the writer that let it in. While
// work under ctx is recorded, the wait is a lock wait of ctx's op on the
// resource ident, naming m's holder when the wait began and that kind. A
// writer's wait is recorded with its hold (writeTake).
func (m *RWMutex) waitFor(ctx context.Context, ident string) LockWait {
	w := beginLockWait(ctx, m, ident)
	lw := m.wait(true)
	if w != nil {
		w.holderKind = w.r.Intern(lw.Holder.String())
	}
	w.End()
	return lw
}

// wait takes m, for reading when read is set and for writing otherwise, once
// a try to take it at once failed, recording nothing.
func (m *RWMutex) wait(read bool) LockWait {
	m.waiting.Add(1)
	before := m.released.Load()
	start := time.Now()
	if read {
		m.RWMutex.RLock()
		m.markReaders()
	} else {
		m.RWMutex.Lock()
	}
	lw := LockWait{Waited: time.Since(start)}
	after := m.released.Load()
	m.waiting.Add(-1)
	switch {
	case after>>8 != before>>8:
		lw.Holder = LockHolder(after & 0xff)
	case read:
		// A writer kept the reader out, as it released the lock: which
		// one isn't known (LockWait).
		lw.Holder = 0
	default:
		lw.Holder = LockHolderReaders
	}
	return lw
}

// RLock locks m for reading. While it has to wait, it counts itself as
// waiting (Waiting).
func (m *RWMutex) RLock() {
	if !m.RWMutex.TryRLock() {
		m.waiting.Add(1)
		m.RWMutex.RLock()
		m.waiting.Add(-1)
	}
	m.markReaders()
}

// Waiting reports whether any acquisition of m is waiting for it now, for
// reading or for writing, however it takes m. A holder of m for writing
// asks it between two of its writes, to let m go only when someone waits
// (dagql's RemoteWrites).
func (m *RWMutex) Waiting() bool {
	return m.waiting.Load() != 0
}

// TryRLock tries to lock m for reading.
func (m *RWMutex) TryRLock() bool {
	if !m.RWMutex.TryRLock() {
		return false
	}
	m.markReaders()
	return true
}

// RUnlock unlocks m for reading. The last reader leaving makes the holder
// unknown.
func (m *RWMutex) RUnlock() {
	if global.Load() != nil {
		m.readerLeaving()
	}
	m.RWMutex.RUnlock()
}

// readerLeaving uncounts a reader about to release m, and makes the holder
// unknown when it was the last, noting for an acquisition that waits that m
// is free of readers (freedAt). A count below zero, from a reader that took
// m before any recorder was active, starts again from zero. A reader that
// counts itself just as the last one leaves, seeing the holder still the
// readers, holds m as unknown until the next reader marks it: unknown,
// never wrong.
func (m *RWMutex) readerLeaving() {
	n := m.readers.Add(-1)
	if n > 0 {
		return
	}
	if n < 0 {
		m.readers.CompareAndSwap(n, 0)
	}
	if m.waiting.Load() != 0 {
		m.noteFree()
	}
	if m.holder.Load() == HolderReaders {
		m.set(HolderUnknown, 0)
	}
}

// ObserveMarks calls f, in the acquiring goroutine, with the op each
// exclusive acquisition of m takes it as while the acquisition is recorded
// (HolderUnknown when the acquisition's context names none), and the kind of
// work it named (WriteLockAs), until the returned stop is called; for tests,
// which can tell from f's caller which code took m and whether it named its
// op and its kind.
func (m *RWMutex) ObserveMarks(f func(holder uint64, kind LockHolder)) (stop func()) {
	m.observe.Store(&f)
	return func() { m.observe.Store(nil) }
}

func (m *RWMutex) observed(holder uint64) {
	if f := m.observe.Load(); f != nil {
		(*f)(holder, m.kind)
	}
}

// set changes m's holder and its time, seq odd while it does (holderAt).
// Only one holder sets them at a time, but readers: they set only
// HolderReaders or HolderUnknown with no time, so two at once can't mix
// another holder's time in.
func (m *RWMutex) set(holder uint64, since int64) {
	m.seq.Add(1)
	m.holder.Store(holder)
	m.since.Store(since)
	m.seq.Add(1)
}

// markReaders counts a reader that holds m, and records m as held for
// reading, writing the holder only when it changes, so that readers don't
// contend on it. Readers have no time: one reader's would count the idle
// time before a later one as held.
func (m *RWMutex) markReaders() {
	if global.Load() == nil {
		return
	}
	m.readers.Add(1)
	if m.holder.Load() == HolderReaders {
		return
	}
	m.set(HolderReaders, 0)
}

// release makes m's holder unknown, before m is unlocked.
func (m *RWMutex) release() {
	if global.Load() == nil {
		return
	}
	m.set(HolderUnknown, 0)
}

// Holder is m's holder and when it took m, as a wait on m begun now would
// record them: HolderUnknown with no time when the holder isn't known.
func (m *RWMutex) Holder() (uint64, int64) {
	return m.holderAt()
}

// holderAt reads m's holder and when it took m: HolderUnknown with no time
// when no taker has recorded itself as the holder yet, or when the holder
// changed while it read, even to another and back.
func (m *RWMutex) holderAt() (uint64, int64) {
	return m.holderAtWith(nil)
}

// holderAtWith is holderAt, running between, when set, after it has read
// the holder and its time; for tests.
func (m *RWMutex) holderAtWith(between func()) (uint64, int64) {
	seq := m.seq.Load()
	if seq%2 == 1 {
		return HolderUnknown, 0
	}
	h, since := m.holder.Load(), m.since.Load()
	if between != nil {
		between()
	}
	// 0 means that no taker has recorded itself as the holder yet, which is
	// a holder that isn't known: no hold has the ID 0.
	if m.seq.Load() != seq || h == 0 {
		return HolderUnknown, 0
	}
	return h, since
}

// RWLocker is a read-write lock: a sync.RWMutex, or an RWMutex.
type RWLocker interface {
	Lock()
	TryLock() bool
	RLock()
	TryRLock() bool
}
