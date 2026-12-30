package dagql

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
)

// What a module function's calls read, recorded as the function runs.
//
// A call of a field that declares a ReadPlanHook (ReadMetadata.PlanHook) runs
// with a ReadCollector in the context of its function. The collector sees
// each call the function makes directly: those made under the function's own
// context, and not those a cached call makes for its own result, which
// stands for them (as StandForCalls does). When each of these calls returns,
// whether the cache answered it, it joined a call that was running, or it ran
// (the exit of GetOrInitCall), the collector keeps what a later call of the
// function at another commit needs of it.
//
// A call that is not cached runs its resolver in the function's work, so the
// calls the resolver makes are the function's too. But they were made from the
// resolver's context, which can differ from the function's (a resolver can
// bind another workspace before it selects), so a plan could not make them
// again from the function's. They are not steps. Such a call that the
// collector would keep, that dispatches module functions, or that reads the
// commit from outside its inputs pins the function, and one
// that does not leaves nothing (pin-only collecting, readState.pinOnly). The
// resolver of a cached call is shared work, which no function's reads
// include.
//
// The values that carry the commit the function runs at are tainted. They are
// the inputs the hook names (ReadPlanCall.Slots) and the handles the function
// reads through them. The collector names each where a plan takes it from
// when made again (ReadStepRef): a slot, or the result of an earlier step. A
// plan is the calls that take a tainted value, or run a module function, in
// order. Each such call is one of two kinds, by what its field declares
// (ReadMetadata.PassthroughHandle):
//
//   - A handle derivation returns a result that carries the commit still. The
//     plan reads through it, and keeps no answer.
//   - A frontier read returns what the plan compares: the class a call at
//     another commit must return for the record to be served there.
//
// A call that takes nothing tainted and is not a module function's call reads
// nothing of the commit: it is not kept.
//
// What cannot be made again pins the function to its commit: it is still cached, and no
// call at another commit is answered from it. Its own key answers a call at that commit,
// unless it read the world outside the key: then it has a record of that alone, which
// answers no other call than the same one (ReadCollector.narrowed), or none, if no step
// makes that read again. A function is pinned by:
//
//   - a call of a field that runs module functions in its resolver
//     (ReadMetadata.PinCaller);
//   - a call that read the commit from outside its inputs
//     (MarkAmbientRevision), which its step doesn't cover (ReadMetadata.readsCovered);
//   - a call that takes a tainted value or runs a module function and is not
//     cached under its own key, is made by a resolver that is not cached,
//     fails, selects an item of a list, takes a tainted value inside a list
//     or an object or a sensitive argument, has no entry for its result, or
//     returns one result that another read returned too, or two answers
//     when made twice;
//   - a call that fails to be planned;
//   - a result that is tainted, or that the hook says holds a tainted value
//     (ReadPlanHook.Returned).
//
// No operation keeps an eqClassID across a hold of the graph lock, as a
// collection can free a class and give its number to another. The collector
// keeps results and digests while the function runs, and the hold that
// indexes the record takes the classes (finishReadRecord).

// ReadPlanHook is what a field that runs a module function declares
// (ReadMetadata.PlanHook) to take part in the read index. Its methods keep no
// state of a call: one hook serves every call of the field.
type ReadPlanHook interface {
	// Prepare is asked of each call of the field that runs, with its request
	// as the field's hooks left it. It returns what fixes the call's own
	// implementation, the values that carry its commit, and its other inputs,
	// or nil for a call that can leave no record. An error leaves no record
	// either: it fails nothing, and the call runs as it would without the hook.
	Prepare(ctx context.Context, req *CallRequest) (*ReadPlanCall, error)

	// Returned is asked when the function returned res, how a call of the
	// function at another commit is given a value for it: as it is, or rebuilt
	// (Rebind). It cannot be given at all when res holds a value that carries
	// the commit, as an object does that stores the workspace it was given:
	// holdsCommit reports whether a result is one, and place the place the plan
	// has for a result, if it has one. An error leaves no record, and fails
	// nothing.
	Returned(ctx context.Context, res AnyResult, holdsCommit func(AnyResult) bool, place func(AnyResult) (ReadStepRef, bool)) (ReadReturn, error)

	// Rebind is asked of a call at another commit that a record answers, when
	// the record's return was to be rebuilt (ReadReturn.Rebind): it returns the
	// value the call is given for target, the value the record holds, made again
	// from the places of the call being answered, which at gives for each of
	// the return's Refs. The value is the call's own, a result of its call, or target
	// itself if the call has the same in all those places.
	Rebind(ctx context.Context, call *ReadPlanCall, ret ReadReturn, target AnyResult, at func(ReadStepRef) (AnyResult, error)) (AnyResult, error)
}

// ReadReturn is what a hook says of the value a function returned.
//
// The JSON tags, and those of ReadStepRef (readStepRefJSON), are the form a
// term's return is saved in (encodeReadReturn).
type ReadReturn struct {
	// Reusable is whether a call of the function at another commit can be given
	// a value for it. It is not when the value holds one that carries the commit
	// and the plan has no place for it.
	Reusable bool `json:"reusable,omitempty"`
	// Rebind is whether the call is given a value that the hook makes
	// (ReadPlanHook.Rebind) from the record's, and not the record's own: the
	// value holds the module it was made by, and results the plan makes
	// again at each commit.
	Rebind bool `json:"rebind,omitempty"`
	// Refs are the places of the plan that the rebuilt value takes results
	// from. A plan keeps the steps they name.
	Refs []ReadStepRef `json:"refs,omitempty"`
	// Binding is the hook's own account of where in the value each of Refs
	// goes, as bytes the cache reads no further than its length. The cache
	// keeps it with the record and gives it back to Rebind.
	Binding []byte `json:"binding,omitempty"`
}

// bytes estimates the memory the return takes in the cache.
func (r ReadReturn) bytes() int64 {
	n := int64(len(r.Binding))
	for _, ref := range r.Refs {
		n += cacheMetadataReadRefEstimatedBytes + readLiteralBytes(ref.Lit)
	}
	return n
}

// ReadPlanCall is what a ReadPlanHook says of one call.
type ReadPlanCall struct {
	// BaseSelfDigest fixes the function's own implementation, whatever
	// commit it runs at: the key under which a base keeps its plans.
	BaseSelfDigest digest.Digest
	// Slots are the call's inputs that carry the commit, in the order a plan
	// names them (ReadRefSlot). Each is a result of the cache.
	Slots []AnyResult
	// NonRevInputs are the call's other inputs, in the order a plan names
	// them (ReadRefInput), which a record is keyed by as well as by what was
	// read.
	NonRevInputs []ReadPlanInput
	// OnlyWorld is whether the call reads no commit, so that its own key answers every
	// call that it could, unless the function read the world outside it. A call that
	// didn't leaves no record.
	OnlyWorld bool

	// Server is the server of the module the call runs at its commit, which
	// the steps of a plan are made again on, when a call at this commit is
	// answered by the record of another (serveFromReads). It is asked for
	// each step, with the context of the plan being made again (Context),
	// because a step that changes what the client is served (ClientEffect)
	// changes the schema the steps after it are made on. A call with none is
	// recorded but not answered.
	Server func(context.Context) (*Server, error)
	// Context, when set, is ctx for the steps made again, as the module of
	// the call at this commit sees it as it runs. It is applied for each plan
	// that is made again, so that what a plan's steps change is not what the
	// next plan starts from.
	Context func(context.Context) context.Context
	// Client, when set, opens the client that the steps which run for a plan are made
	// by (ReadMetadata.Repeatable): one that is given what the function's own client
	// was, and nothing that the client which calls the function could lend. as gives
	// the context of a step the client, and done closes it. The client is opened once
	// for all the plans of the call, at the first such step.
	Client func(context.Context) (as func(context.Context) (context.Context, error), done func() error, err error)
	// WorkspaceLockIdentity, when set, says which workspace lock applies to the
	// client the function runs in at its commit, as a string that is the same
	// for two commits that read the same lock: the answer of the step that
	// reads all of it (ReadStepWorkspaceLock). It is asked of the call that read the
	// lock as the function runs, and of a plan made again at another commit,
	// and fails where no plan can tell the lock apart. A call with none leaves no
	// record when it reads the lock.
	WorkspaceLockIdentity func(context.Context) (string, error)
	// WorkspaceLockPin, set with WorkspaceLockIdentity, says what that lock pins for the
	// lookup with the name (MarkWorkspaceLookup), if it does: the answer of the step of the
	// lookup where a plan is made again, which makes no lookup itself.
	WorkspaceLockPin func(ctx context.Context, name string) (pin string, pinned bool, err error)
}

// ReadPlanInput is one of a call's inputs that does not carry the commit. A
// call at another commit is answered only by a record whose inputs were the
// same.
type ReadPlanInput struct {
	// Result is the input when it is a result of the cache, as an object is.
	// A plan takes it from where a call is given it (ReadRefInput), as it
	// takes a slot, since the recipe of an input a function read from the
	// commit names that commit. The record is keyed by the input's answer
	// (readAnswer), what it is and not how it was made, unless Digest says that.
	Result AnyResult
	// Digest is what keys the record. An input that has no Result is a value, which
	// a plan takes as a literal, as the caller wrote it.
	Digest digest.Digest
}

// readState is what a context carries of the reads a function records: the
// collector of the calls made directly under it, and the marks of the work
// of the call that runs under it. Both change at the same places, so a
// context carries them together, and a call looks for them once.
type readState struct {
	collector *ReadCollector
	// pinOnly is whether the collector only decides: the calls made under the
	// context are the function's but are no steps (a call that is not cached
	// runs its resolver under it).
	pinOnly bool
	marks   *readMarks
	// replaying is whether the context is that of the steps of a plan made
	// again (serveFromReads). A step that is a module function's call is one
	// of the plan, asked for from the cache alone, and not a function run by a
	// resolver that the call above it would have to stand for.
	replaying bool
	// world is where the work under the context notes what it reads of the world
	// outside its call's key. Unlike the rest, it is there for every run, whether
	// or not a function records what it reads.
	world worldNotes
}

type readStateKey struct{}

func readStateFrom(ctx context.Context) readState {
	st, _ := ctx.Value(readStateKey{}).(readState)
	return st
}

func withReadState(ctx context.Context, st readState) context.Context {
	return context.WithValue(ctx, readStateKey{}, st)
}

// ContextWithReadCollector is ctx with rc collecting the calls made directly
// under it. A client the function's call runs carries it to the calls that
// client makes.
func ContextWithReadCollector(ctx context.Context, rc *ReadCollector) context.Context {
	return withReadState(ctx, readState{collector: rc, world: readStateFrom(ctx).world})
}

// CurrentReadCollector is the collector of the calls made directly under ctx,
// or nil.
func CurrentReadCollector(ctx context.Context) *ReadCollector {
	return readStateFrom(ctx).collector
}

// WithoutReadState is ctx for work that is no read of the function above it:
// what a hook selects to plan a call, what a call's publication does, and the
// engine's own bookkeeping of a call, such as the analytics and telemetry that
// ask which module a call runs in. The collector and the marks the work would
// set are left behind, and so is a replay's flag, since the work is not a step
// of a plan.
func WithoutReadState(ctx context.Context) context.Context {
	if readStateFrom(ctx) == (readState{}) {
		return ctx
	}
	return withReadState(ctx, readState{})
}

// readMarks are what the work of a call read of the commit its caller runs
// at that no step of a plan expresses. They are set atomically, by work that may
// hold the graph lock for reading.
type readMarks struct {
	bits atomic.Uint32
	// lookups are what the work looked up that the workspace's lock can pin
	// (commitReads.lookups).
	lookups atomic.Pointer[map[string]lockLookup]
	// lockOnly is for the work of a call whose key names what it reads of the commit,
	// but for the workspace's lock: only what it read of that counts (add), and that a
	// lookup found two things. It is set before the work begins.
	lockOnly bool
	// noted is the answer the resolver of a ClientEffect call reported
	// (NoteReadAnswer).
	noted atomic.Pointer[string]
	// world is what the work of a call that a function makes itself read of the
	// world beside a run of its own (worldNotes.call).
	world atomic.Uint32
}

const (
	// readMarkAmbientRevision is set by a read of the commit the caller runs
	// at from outside the call's inputs (MarkAmbientRevision), and by a call
	// whose field dispatches module functions in its resolver (PinCaller).
	readMarkAmbientRevision uint32 = 1 << iota
	// readMarkUncheckable is set by a read of what no plan can check
	// (MarkUncheckableRead). No declaration of a field covers it.
	readMarkUncheckable
	// readMarkWorkspaceLock is set by a read of all of the workspace lock that applies
	// to the client the function runs in (MarkWorkspaceLockRead). A plan checks
	// it by a step of its own (ReadStepWorkspaceLock), which a declaration of
	// a field does not cover either, so a call that carries it keeps the step.
	readMarkWorkspaceLock
)

// The bits of sharedResult.atomicBits. A read mark is the bit that its
// readMark constant is, and the others are above them.
const (
	// entryReadMarksMask is the bits that are the entry's read marks.
	entryReadMarksMask = readMarkAmbientRevision | readMarkUncheckable
	// entryRecipeRunLogged is set once the entry's value, a record from another
	// engine with no download address for any part, has been logged as run
	// again (logRecordRunForWantOfOffers).
	entryRecipeRunLogged uint32 = 1 << 31
)

// entryBits is what the resolver of the run read of the commit that the result of a
// call keyed to its session keeps, for the calls of the session that it answers
// (readMarksOf). A result that other sessions are answered with keeps none: the key
// of its call must name what it reads of the commit. What the resolver read of the
// workspace's lock is the session's (sessionReads), as the entry can be one that a
// session with another lock is answered with too.
func (f *runFacts) entryBits(req *CallRequest) uint32 {
	if !req.ResultCall.SessionBound() {
		return 0
	}
	return f.marks.load().bits & entryReadMarksMask
}

func (m *readMarks) load() (reads commitReads) {
	if m == nil {
		return reads
	}
	reads.bits = m.bits.Load()
	if lookups := m.lookups.Load(); lookups != nil {
		reads.lookups = *lookups
	}
	return reads
}

// worldReads is what the work of the call read of the world.
func (m *readMarks) worldReads() worldReads {
	if m == nil {
		return 0
	}
	return worldReads(m.world.Load())
}

func (m *readMarks) add(reads commitReads) {
	if m == nil {
		return
	}
	if m.lockOnly {
		reads.bits &= readMarkWorkspaceLock
	}
	for len(reads.lookups) != 0 {
		had := m.lookups.Load()
		all := commitReads{lookups: reads.lookups}
		if had != nil {
			all = commitReads{lookups: *had}.and(all)
		}
		if m.lookups.CompareAndSwap(had, &all.lookups) {
			reads.bits |= all.bits
			break
		}
	}
	if reads.bits != 0 {
		m.bits.Or(reads.bits)
	}
}

// noteAnswer keeps the answer a resolver reported. An empty answer is none.
func (m *readMarks) noteAnswer(answer string) {
	if m == nil || answer == "" {
		return
	}
	m.noted.Store(&answer)
}

// answer is what the resolver reported, or "" when it reported none.
func (m *readMarks) answer() string {
	if m == nil {
		return ""
	}
	if answer := m.noted.Load(); answer != nil {
		return *answer
	}
	return ""
}

// MarkAmbientRevision notes that the work under ctx read the commit the
// function above it runs at, from outside the call's inputs, as a resolver
// does that reads where the module is served from. The function has no
// record. It does nothing under a cached call's work, whose key must already
// hold whatever it reads of the commit, so it is for the planning of a call
// (its hooks) and for the resolver of one that is not cached, or is keyed to
// its session.
func MarkAmbientRevision(ctx context.Context) {
	readStateFrom(ctx).marks.add(commitReads{bits: readMarkAmbientRevision})
}

// MarkUncheckableRead notes that the work under ctx read what a plan made
// again at another commit cannot check, as a file of the host does, which
// changes between calls whatever the commit is. The function has no record.
// Unlike MarkAmbientRevision, no declaration of a field covers it: a field
// that is a handle to the commit (ReadMetadata.AmbientHandle) can still
// resolve to a value that is no commit.
func MarkUncheckableRead(ctx context.Context) {
	readStateFrom(ctx).marks.add(commitReads{bits: readMarkUncheckable})
}

// NoteReadAnswer reports what the call of a ClientEffect field did, as the
// string a plan compares: a call at another commit is answered by the plan only
// where the replayed call reports the same. It is for the resolver of such a
// field, and does nothing where no function records the call or no plan is
// made again (WantsReadAnswer).
func NoteReadAnswer(ctx context.Context, answer string) {
	readStateFrom(ctx).marks.noteAnswer(answer)
}

// WantsReadAnswer is whether the answer a resolver would report
// (NoteReadAnswer) is used: a function records the call, or a plan is made
// again with it. A resolver that must work to tell what it did skips that work
// when nothing wants it.
func WantsReadAnswer(ctx context.Context) bool {
	marks := readStateFrom(ctx).marks
	return marks != nil && !marks.lockOnly
}

// planningReadMarks is ctx for the planning of a call (its hooks and
// implicit inputs) and the marks that planning sets, which belong to that
// call. It makes none while no function is collecting: planning that runs
// inside the resolver of a call that is not cached, or is keyed to its
// session, marks that call's own marks.
//
// What planning selects is the cache's own work and no read of the function
// that makes the call, so the collector is left behind: a call the hooks make
// is no step of the function's plan. What it read of the commit reaches the
// marks (passMarksUp), which the call's own record of reads takes. What it read of
// the world is the caller's: the inputs that planning settles on are in the key of
// the call, and nothing of the caller's says that they would be settled on again.
func planningReadMarks(ctx context.Context) (context.Context, *readMarks) {
	st := readStateFrom(ctx)
	if st.collector == nil {
		return ctx, nil
	}
	marks := &readMarks{}
	world := st.world
	world.call = marks
	return withReadState(ctx, readState{marks: marks, world: world}), marks
}

// callReads is what one invocation of GetOrInitCall learns of what the call it
// makes read of the commit, and gives its caller when the call returns, an
// error included. It belongs to the invocation, since the request does not:
// calls made together can share a request, which the cache neither copies nor
// locks, so the cache writes no read state into it.
type callReads struct {
	// marks are what the call's work read when it is not cached: those of its
	// request, which its planning set, or made for its resolver when the
	// request has none and a function is collecting (uncachedReadContext).
	// Nil until then.
	marks *readMarks
	// resolver is what the resolver of a call keyed to its session read,
	// which its result carries (cachedReadContext), or what that of another cached
	// call read of the workspace's lock. The call that ran the
	// resolver and every call that joined it get it.
	resolver commitReads
	// reuseDeclined is whether the resolver of the call declined reuse of its
	// result (DeclineReuse, KeepToCaller), which the call that ran it learns whatever it
	// returned. A call that joined the call never ran it: if it is released, it
	// makes the call itself, into the same callReads.
	reuseDeclined bool
	// world is what the run of the call read of its world, which every call that
	// took its outcome learns. What the resolver of a call that is not cached
	// reads is noted on the run above it as it is read.
	world worldReads
	// told is what the call told the run that made it of the world, by itself, by its
	// planning and by its run (readState.unplanned).
	told worldReads
	// began is when the call was made, on the clock of the collector that sees it
	// (ReadCollector.tick).
	began int64
	// failedAfter is the kinds of what the call's run read of its world before it
	// failed, or the call's resolver when it is not cached, with what they left out.
	failedAfter worldReads
	// scoped is whether the result the call was given is good in its scope only
	// (CallRequest.keptToScope), whichever run made it.
	scoped bool
	// bound is whether the call is only bound to the result, an entry that stands
	// longer than what the call does (Cache.bindCallLocked).
	bound bool
	// answeredBy is the entry whose value the call was given, where a record answered its
	// run. The result it was given can be another entry with that value, as for a null.
	answeredBy *sharedResult
	// expiresAtUnix is when the result the call was given expires for it, or when
	// what its run computed over does, for one that failed (0: never).
	expiresAtUnix int64
	// overMixed is whether the run of the call computed over a mixed run
	// (cache_mixed_run.go), which every call that took its outcome learns.
	overMixed bool
}

// callMarks are what the call's planning, and its resolver when it is not
// cached, read: the marks its work made, or else those of its request.
func (cr *callReads) callMarks(req *CallRequest) *readMarks {
	if cr.marks != nil {
		return cr.marks
	}
	return req.readMarks
}

// readOfCommit is what the call tells its caller, which made it under ctx, of what it read
// of the commit: by its planning, and by its resolver.
//
// What a module's function looked up in the workspace's lock is with the function's own
// collector. Its caller is told that it read the lock, and takes that for all of the lock
// unless the call is a step that a plan makes again.
func (cr *callReads) readOfCommit(ctx context.Context, req *CallRequest) commitReads {
	reads := cr.callMarks(req).load().and(cr.resolver)
	if cr.told&readLock != 0 && (req.ReadMetadata.PlanHook != nil || !reads.ofLock()) {
		reads.bits |= readMarkWorkspaceLock
	}
	if readStateFrom(ctx).world.given&readLock != 0 {
		// The key of the caller's run names the lock.
		reads = reads.without(readMarkWorkspaceLock)
	}
	return reads
}

// uncachedReadContext is ctx for the resolver of a call that is not cached.
// It runs whenever the call above it does, so the marks it sets are the call's
// own: those of its request, or when it has none and a function is collecting,
// marks made here that cr keeps for the caller. The calls it makes are no steps
// of the function: the collector, if the function has one, only decides what
// they leave of it (readState.pinOnly).
//
// A ClientEffect call that the function makes itself is a step, and what its
// resolver reads is what the step covers, so the collector is left behind:
// the calls the resolver makes take no part in the function's plan, and none of
// them pins it as a call of an uncached resolver does. What they read of the
// commit reaches the marks of the call, as it does for planning.
//
// What the resolver reads of the world is noted on the run above the call, as the
// call's own reads are, unless the field speaks for it.
func uncachedReadContext(ctx context.Context, req *CallRequest, cr *callReads) context.Context {
	st := readStateFrom(ctx)
	world := st.world
	if world.run != nil && req.speaksForWorld() {
		world.spokenFor = true
	}
	switch {
	case st.collector != nil:
		cr.marks = req.readMarks
		if cr.marks == nil {
			cr.marks = &readMarks{}
		}
		world.call = cr.marks
		if req.ReadMetadata.ClientEffect && !st.pinOnly {
			return withReadState(ctx, readState{marks: cr.marks, world: world})
		}
		return withReadState(ctx, readState{collector: st.collector, pinOnly: true, marks: cr.marks, world: world})
	case req.readMarks != nil:
		return withReadState(ctx, readState{marks: req.readMarks, world: world})
	case world != st.world:
		st.world = world
		return withReadState(ctx, st)
	default:
		// Nothing is collecting, or the call is inside a resolver that
		// notes its own marks, which this call's become.
		return ctx
	}
}

// cachedReadContext is ctx for the work of a cached call, which is no
// function's reads: the calls it makes are not recorded. A call keyed to its
// session is made again in every session, so a later one cannot tell from its
// key what it read: its marks are noted on the facts of its run and kept on its
// result (runFacts.entryBits). Any other call's key must already name
// whatever it reads of the commit, so no mark counts, but for what it reads of the
// workspace's lock, which its key doesn't name either.
//
// What the work reads of the world is the run's, whatever the call is keyed to.
func cachedReadContext(ctx context.Context, req *CallRequest, run *runFacts) context.Context {
	run.marks.lockOnly = !req.ResultCall.SessionBound()
	return withReadState(ctx, readState{marks: &run.marks, world: worldNotes{run: run}})
}

// passMarksUp is what a call made inside the resolver of a call keyed to its
// session tells that resolver of what it read of the commit: its planning's
// and its own resolver's marks, those its result carries when the call is
// keyed to its session, and that it returns a handle to the commit or runs
// module functions, or a field that does. The resolver's call is the one the
// function's collector sees, and the declarations of the field of a call it
// makes are no cover for what that call read: a call that is a step of a plan
// made again has marks of its own (planReplay.step).
func (c *Cache) passMarksUp(ctx context.Context, caller *readMarks, req *CallRequest, res AnyResult, cr *callReads) {
	if req == nil || req.ResultCall == nil || caller.lockOnly && cr.told&readLock == 0 {
		return
	}
	reads := cr.readOfCommit(ctx, req)
	if res != nil && req.ResultCall.SessionBound() {
		if shared := res.cacheSharedResult(); shared != nil && shared.id != 0 {
			reads = reads.and(c.readMarksOf(ctx, shared))
		}
	}
	if cr.reuseDeclined {
		// What a plan made again at another commit cannot check: no call is
		// answered with the call's result, which the resolver's result may come
		// from.
		reads.bits |= readMarkUncheckable
	}
	meta := req.ReadMetadata
	if meta.PinCaller || meta.AmbientHandle || meta.ClientEffect || (meta.PlanHook != nil && !readStateFrom(ctx).replaying) {
		reads.bits |= readMarkAmbientRevision
	}
	caller.add(reads)
}

// recordedReadStep is a step of the collector's plan so far.
type recordedReadStep struct {
	step ReadStep
	// base is the digest of the step whatever its place in the plan, so that
	// the order of the steps is the same for the same reads whatever order
	// the calls returned in (orderLocked).
	base string
	// through is whether the step takes what one of these hands on of the world, and handsOn
	// whether the step itself does: it returned a handle, or read the world, and the plan
	// compares nothing, or only a part, of what it returned.
	through, handsOn bool
	// canFail is whether the call can fail where the plan is made again though it
	// didn't here: one that runs a module function, or one of a field that reads what
	// the owner of its receiver has (ReadMetadata.ReadsOwner), as the Git state of a
	// workspace that may be in no repository. A plan keeps it whether or not a later
	// step or the return takes its result: that it returned is something the function
	// can have looked at.
	canFail bool
	// effect is whether the step changes what the function's client is served
	// (ReadMetadata.ClientEffect), which a plan makes again before the steps
	// whose calls had not returned when its call was made (orderLocked).
	effect bool
	// world is whether the step read the world, and began and ended when its call
	// was made and had returned, on the collector's clock (tick). A plan makes a step
	// that asks after those that had ended when it began (orderLocked). The step that
	// reads the workspace lock has no time, and comes before them.
	world        bool
	began, ended int64
	// asks is whether the step can read the world where a plan makes it again, whatever it
	// read here: one that did, one that canFail or has an effect, or one of a field that a
	// plan calls as a client of its own (ReadMetadata.readsWorldAgain).
	asks bool
	// ofLock is whether the step says what the workspace's lock pins: one that reads the
	// lock, or one of a call that did, which makes the lookups of the call again.
	ofLock bool
	// result is the result the call returned, if it has an entry, and answer
	// the digest of the class a frontier step must return.
	result sharedResultID
	answer string
	// unpinned is what a step that reads the workspace's lock answers, instead of answer,
	// where the lock doesn't pin the lookup, if it didn't for the function either.
	unpinned string
}

// ReadCollector collects what the calls a module function makes directly
// read. It is safe for use by the function's concurrent calls.
type ReadCollector struct {
	field string
	hook  ReadPlanHook
	// key is what a record of the function is kept by that can answer a call at another
	// commit, and sameKey what one is that answers the same call alone (narrowed).
	key, sameKey readKey
	// request is the recipe digest of the call the collector is for, which a
	// report of its record names.
	request digest.Digest
	// call is what the hook said of the call: the slots and inputs a plan is
	// made again from.
	call *ReadPlanCall
	// commitOnly is whether the collector is only for what is read of the commit, and
	// not for what is read of the world: how long the result of a call with a TTL stands
	// is its author's word, and a StaticReadCheck asks nothing of the world.
	commitOnly bool
	// clock counts the starts and ends of the calls it sees (tick).
	clock atomic.Int64

	mu     sync.Mutex
	closed bool
	// pinned is why the function's call can leave no record of any kind, or "", with its
	// fixed code (ReadUnrecorded...) and the call of the read that ended its
	// chance of one, if one did.
	pinned     string
	pinnedCode string
	pinnedCall string
	// narrowed is why no record of the function can answer a call at another commit, if it
	// did something with its own that no plan makes again. The key of the call says what its
	// commit is, so a record of what it read of the world still answers the same call.
	narrowed readUnrecorded
	// refs name the results that carry the commit: the call's slots, and what
	// a handle derivation returned.
	refs map[sharedResultID]ReadStepRef
	// outputs are the steps that returned each result a frontier read
	// returned. Such a result carries nothing of the commit, as its answer
	// is what the plan checks, but a later kept call that takes it takes the
	// result of that step at the commit the plan is made again for.
	outputs map[sharedResultID]uint16
	// inputs are the call's inputs that are results, by their place in a plan
	// (ReadRefInput). Such a result carries nothing of the commit.
	inputs map[sharedResultID]uint16
	// reached are the results a call that takes a result the plan has a place
	// for, or one in reached, returned without a place of its own: the call
	// is one the plan does not make, and the result is made from the commit
	// or from a read. Whatever frame the cache holds for such a result, a plan
	// that took its recipe would make the call again at the commit it was
	// recorded at, so a function that passes one on has no record (a derivation
	// that the cache answered returns the entry of an earlier call, whose frame
	// names the results of that call and not of this one).
	reached map[sharedResultID]struct{}
	// recipes are the recipes a plan holds for results taken as literals,
	// and clean the results whose recipes name no result that has a place in
	// the plan: kept so that a result is looked at once.
	recipes map[sharedResultID]*ResultCallRef
	clean   map[sharedResultID]struct{}
	steps   []recordedReadStep
	// keys are the steps' digests, so that a call made twice is one step.
	keys map[string]int
	// lookups is told of each step that reads the workspace's lock, if callers of other
	// scopes can wait on the run (ongoingCall.compareLocks).
	lookups *runLookups
}

// readKey is what the records of a call are kept by: the digest that they have in common,
// and the answers of the inputs that each is for.
type readKey struct {
	base   digest.Digest
	inputs []string
}

// sameCallKey keeps the records that answer a call alone: by what the cache looks the call
// itself up by.
func sameCallKey(identity requestIdentity) readKey {
	key := readKey{base: hashutil.HashStrings("ReadRecordOfSameCall", identity.self.String())}
	for _, input := range identity.inputs {
		key.inputs = append(key.inputs, input.String())
	}
	return key
}

// newReadCollector is the collector of a call whose slots are the results of
// the cache slots, and whose other inputs are nonRev, the answers of them
// all, and inputs, the results of those that are results of the cache (0 for
// one that is not), both in the order of ReadPlanCall.NonRevInputs.
//
// It is nil when two slots are one result: what the function reads through the
// second is recorded as read through the first, and the record would answer a
// call that has two results of the commit by what the first read. It is nil
// for an input that is also a slot as well, since the collector does not tell
// the two apart. Inputs are compared by what they are, so two of them may be
// one result.
func newReadCollector(req *CallRequest, request digest.Digest, call *ReadPlanCall, slots, inputs []sharedResultID, nonRev []string) *ReadCollector {
	rc := &ReadCollector{
		field:   req.Field,
		hook:    req.ReadMetadata.PlanHook,
		key:     readKey{base: call.BaseSelfDigest, inputs: nonRev},
		request: request,
		call:    call,
		refs:    make(map[sharedResultID]ReadStepRef, len(slots)),
		outputs: make(map[sharedResultID]uint16),
		inputs:  make(map[sharedResultID]uint16, len(inputs)),
		reached: make(map[sharedResultID]struct{}),
		recipes: make(map[sharedResultID]*ResultCallRef),
		clean:   make(map[sharedResultID]struct{}),
		keys:    make(map[string]int),
	}
	for i, id := range slots {
		if _, ok := rc.refs[id]; ok {
			slog.Debug("a module function's call leaves no read record: two of its slots are one result", "field", req.Field)
			return nil
		}
		rc.refs[id] = ReadStepRef{Kind: ReadRefSlot, Index: uint16(i)}
	}
	for i, id := range inputs {
		if id == 0 {
			continue
		}
		if _, ok := rc.refs[id]; ok {
			slog.Debug("a module function's call leaves no read record: one of its inputs is a slot", "field", req.Field)
			return nil
		}
		if _, ok := rc.inputs[id]; !ok {
			rc.inputs[id] = uint16(i)
		}
	}
	return rc
}

// tick is the next time on the collector's clock, which tells of two calls that the
// function made whether one had returned when the other was made.
func (rc *ReadCollector) tick() int64 { return rc.clock.Add(1) }

// pinLocked ends the function's chance of a record, for the reason, the first
// of those given. code is the reason as a fixed code (ReadUnrecorded...), and
// call the call that ended the chance (Type.field), or "" when no call did.
func (rc *ReadCollector) pinLocked(code, reason, call string) {
	if rc.pinned != "" {
		return
	}
	if first := rc.narrowed; first.code != "" {
		slog.Debug("a module function's call leaves no read record of the same call either", "field", rc.field, "reason", reason, "call", call)
		reason, code, call = first.detail, first.code, first.call
	}
	rc.pinned, rc.pinnedCode, rc.pinnedCall = reason, code, call
}

// narrowLocked ends the function's chance of a record that answers a call at another commit,
// for the reason, the first of those given (narrowed). For what is only a record of what was
// read of the commit, that is its chance of any.
func (rc *ReadCollector) narrowLocked(code, reason, call string) {
	switch {
	case rc.commitOnly:
		rc.pinLocked(code, reason, call)
	case rc.pinned == "" && rc.narrowed.code == "":
		rc.narrowed = readUnrecorded{code: code, call: call, detail: reason, sameCall: true}
	}
}

func (rc *ReadCollector) narrow(code, reason, call string) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.narrowLocked(code, reason, call)
}

func (rc *ReadCollector) pin(code, reason, call string) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.pinLocked(code, reason, call)
}

// end ends the function's chance of a record, and is why it has none: what ended it
// first.
func (rc *ReadCollector) end(code, reason string) readUnrecorded {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.pinLocked(code, reason, "")
	return rc.unrecordedLocked()
}

// unrecordedLocked is why the function has no record of any kind (pinLocked).
func (rc *ReadCollector) unrecordedLocked() readUnrecorded {
	return readUnrecorded{code: rc.pinnedCode, call: rc.pinnedCall, detail: rc.pinned}
}

// resultCallRefID is the number of the result a reference names, or 0 for a
// reference that names none.
func resultCallRefID(ref *ResultCallRef) sharedResultID {
	if ref == nil {
		return 0
	}
	if ref.shared != nil {
		return ref.shared.id
	}
	return sharedResultID(ref.ResultID)
}

// resultCallRefIDs are the numbers a plan may hold the result a reference
// names by, in the order they are looked for: the number its ID named, when the
// cache resolved that to another (ResultCallRef.named), which is the number a
// function was given and passes back, and the number of the result it names.
// Either is 0 when there is none.
func resultCallRefIDs(ref *ResultCallRef) [2]sharedResultID {
	if ref == nil {
		return [2]sharedResultID{}
	}
	return [2]sharedResultID{ref.named, resultCallRefID(ref)}
}

// ResultOfRef is the result of the cache that a reference of a call request
// names, such as its receiver or an argument, loaded for the session of ctx
// on srv. A hook uses it to give the inputs of a call that are results
// (ReadPlanCall). It is the result of the reference itself, and never one
// standing in for its number: the collector finds a slot by the number the
// call's reference resolved to (nameAs), and a second load can differ.
func ResultOfRef(ctx context.Context, srv *Server, ref *ResultCallRef) (AnyResult, error) {
	id := resultCallRefID(ref)
	if id == 0 {
		return nil, errors.New("the reference names no result of the cache")
	}
	cache, err := EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if srv != nil {
		// IDs are evaluated against the real schema, as Server.Load does.
		srv = srv.Canonical()
	}
	sessionID := clientMetadata.SessionID
	op, err := cache.beginSessionOperation(sessionID)
	if err != nil {
		return nil, fmt.Errorf("load result %d: %w", id, err)
	}
	lookup, loadErr := cache.sharedResultByResultID(ctx, sessionID, id, sharedResultLookupExactForSession)
	var res AnyResult
	if loadErr == nil {
		res, loadErr = cache.loadSelectedResultByResultID(ctx, sessionID, srv, uint64(id), lookup)
	}
	if op.finish(loadErr == nil && res != nil) {
		return nil, fmt.Errorf("load result %d: %w: %q", id, ErrCacheSessionReleased, sessionID)
	}
	return res, loadErr
}

func (rc *ReadCollector) refTaintedLocked(ref *ResultCallRef) bool {
	for _, id := range resultCallRefIDs(ref) {
		if _, tainted := rc.refs[id]; tainted && id != 0 {
			return true
		}
	}
	return false
}

// literalPlacedLocked reports whether the literal refers anywhere inside it
// to a result that has a place of its own in the plan: a tainted one, the
// result of a frontier read, or an input of the call.
func (rc *ReadCollector) literalPlacedLocked(lit *ResultCallLiteral) bool {
	return literalRefers(lit, func(ref *ResultCallRef) bool {
		_, _, placed := rc.placeLocked(ref)
		return placed
	})
}

// literalRefers reports whether refers holds for a result reference anywhere
// inside the literal.
func literalRefers(lit *ResultCallLiteral, refers func(*ResultCallRef) bool) bool {
	if lit == nil {
		return false
	}
	if lit.Kind == ResultCallLiteralKindResultRef {
		return refers(lit.ResultRef)
	}
	for _, item := range lit.ListItems {
		if literalRefers(item, refers) {
			return true
		}
	}
	for _, field := range lit.ObjectFields {
		if field != nil && literalRefers(field.Value, refers) {
			return true
		}
	}
	return false
}

// refHandedOnLocked reports whether the reference names what a step hands on of the world,
// which no plan compares (recordedReadStep.handsOn).
func (rc *ReadCollector) refHandedOnLocked(ref *ResultCallRef) bool {
	for _, id := range resultCallRefIDs(ref) {
		if place, tainted := rc.refs[id]; tainted && id != 0 && place.Kind == ReadRefStep && rc.steps[place.Index].handsOn {
			return true
		}
	}
	return false
}

// takes reports whether refers holds for a result that the call is given: as its receiver,
// the module of its field, an argument as the caller wrote it or as the field's hooks left
// it, or an implicit input.
func (req *CallRequest) takes(refers func(*ResultCallRef) bool) bool {
	inArgs := func(args []*ResultCallArg) bool {
		return slices.ContainsFunc(args, func(arg *ResultCallArg) bool {
			return arg != nil && literalRefers(arg.Value, refers)
		})
	}
	return refers(req.Receiver) ||
		(req.Module != nil && refers(req.Module.ResultRef)) ||
		inArgs(req.AuthoredArgs) ||
		inArgs(req.Args) ||
		inArgs(req.ImplicitInputs)
}

// ofPlanLocked reports whether the reference names a result that has a place in
// the plan, or was made from one by a call the plan does not make.
func (rc *ReadCollector) ofPlanLocked(ref *ResultCallRef) bool {
	if _, _, ok := rc.placeLocked(ref); ok {
		return true
	}
	for _, id := range resultCallRefIDs(ref) {
		if _, reached := rc.reached[id]; reached && id != 0 {
			return true
		}
	}
	return false
}

// placeLocked is where a plan takes the result a reference names from, if the
// result has a place: the call's input that carries the commit, or the step
// that returned it, when it is tainted; the step of the frontier read that
// returned it; or the call's input that is a result. tainted is whether the
// result carries the commit.
func (rc *ReadCollector) placeLocked(ref *ResultCallRef) (place ReadStepRef, tainted, ok bool) {
	for _, id := range resultCallRefIDs(ref) {
		if id == 0 {
			continue
		}
		if place, ok := rc.refs[id]; ok {
			return place, true, true
		}
		if at, ok := rc.outputs[id]; ok {
			return ReadStepRef{Kind: ReadRefStep, Index: at}, false, true
		}
		if at, ok := rc.inputs[id]; ok {
			return ReadStepRef{Kind: ReadRefInput, Index: at}, false, true
		}
	}
	return ReadStepRef{}, false, false
}

// stepFacts are what the step of a call says of whether it can be made
// again.
type stepFacts struct {
	// expressible is whether every result the call takes has a place, or is
	// a literal: none is inside a list or an object, where a place would
	// have to be.
	expressible bool
	// sensitive is whether an argument is, or holds a credential (literalSensitive).
	sensitive bool
	// tainted and placed are whether a result that carries the commit, or
	// any that has a place in the plan, is taken by a place of its own: the
	// commit a call that is not a module function's is made again at comes
	// only from such a place, and not from literals that were recorded at
	// another. (A module function's call is made on the server of the commit,
	// whose own hooks supply the rest.)
	tainted, placed bool
}

// literalSensitive reports whether any field of an object inside the literal
// is sensitive, or the literal has a URL with a credential in it, which no argument
// says of itself.
func literalSensitive(lit *ResultCallLiteral) bool {
	if lit == nil {
		return false
	}
	if lit.Kind == ResultCallLiteralKindString && urlHasCredential(lit.StringValue) {
		return true
	}
	for _, item := range lit.ListItems {
		if literalSensitive(item) {
			return true
		}
	}
	for _, field := range lit.ObjectFields {
		if field != nil && (field.IsSensitive || literalSensitive(field.Value)) {
			return true
		}
	}
	return false
}

// urlHasCredential reports whether a string is a URL that has a password, or a user of
// anything but SSH, which can be a token.
func urlHasCredential(s string) bool {
	if !strings.Contains(s, "://") || !strings.Contains(s, "@") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.User == nil {
		return false
	}
	_, password := u.User.Password()
	return password || u.Scheme != "ssh"
}

// stepLocked is the step that makes the call again. A result is taken from
// where the plan has it (placeLocked). Any other is a literal, which the
// caller makes standalone (standaloneStep).
func (rc *ReadCollector) stepLocked(req *CallRequest) (ReadStep, stepFacts) {
	step := ReadStep{Kind: ReadStepCall, Field: req.Field, View: req.View, Nth: req.Nth}
	facts := stepFacts{expressible: true}
	if req.Receiver == nil {
		step.Receiver = ReadStepRef{Kind: ReadRefRoot}
	} else if place, tainted, ok := rc.placeLocked(req.Receiver); ok {
		step.Receiver = place
		facts.tainted, facts.placed = facts.tainted || tainted, true
	} else {
		step.Receiver = ReadStepRef{Kind: ReadRefLiteral, Lit: &ResultCallLiteral{
			Kind:      ResultCallLiteralKindResultRef,
			ResultRef: req.Receiver.cloneWith(newResultCallCloneMemo()),
		}}
	}
	for _, arg := range req.AuthoredArgs {
		if arg == nil {
			continue
		}
		facts.sensitive = facts.sensitive || arg.IsSensitive || literalSensitive(arg.Value)
		value := ReadStepRef{Kind: ReadRefLiteral, Lit: arg.Value.cloneWith(newResultCallCloneMemo())}
		switch {
		case arg.Value != nil && arg.Value.Kind == ResultCallLiteralKindResultRef:
			if place, tainted, ok := rc.placeLocked(arg.Value.ResultRef); ok {
				value = place
				facts.tainted, facts.placed = facts.tainted || tainted, true
			}
		case rc.literalPlacedLocked(arg.Value):
			facts.expressible = false
		}
		step.Args = append(step.Args, ReadStepArg{Name: arg.Name, Value: value})
	}
	return step, facts
}

// standaloneStep makes every result the step's literals refer to a recipe of
// its own, which holds no entry of the cache: a plan that held an entry
// would keep its value in memory after the cache evicted it, and could not
// make it again in a session that came later, or on another engine.
func (c *Cache) standaloneStep(ctx context.Context, rc *ReadCollector, step *ReadStep) error {
	if err := c.standaloneRef(ctx, rc, step.Receiver); err != nil {
		return fmt.Errorf("receiver: %w", err)
	}
	for _, arg := range step.Args {
		if err := c.standaloneRef(ctx, rc, arg.Value); err != nil {
			return fmt.Errorf("argument %q: %w", arg.Name, err)
		}
	}
	return nil
}

func (c *Cache) standaloneRef(ctx context.Context, rc *ReadCollector, ref ReadStepRef) error {
	if ref.Kind != ReadRefLiteral {
		return nil
	}
	return c.standaloneLiteral(ctx, rc, ref.Lit)
}

func (c *Cache) standaloneLiteral(ctx context.Context, rc *ReadCollector, lit *ResultCallLiteral) error {
	if lit == nil {
		return nil
	}
	if lit.Kind == ResultCallLiteralKindResultRef {
		ref, err := c.standaloneReadRef(ctx, rc, lit.ResultRef)
		if err != nil {
			return err
		}
		lit.ResultRef = ref
	}
	for _, item := range lit.ListItems {
		if err := c.standaloneLiteral(ctx, rc, item); err != nil {
			return err
		}
	}
	for _, field := range lit.ObjectFields {
		if field != nil {
			if err := c.standaloneLiteral(ctx, rc, field.Value); err != nil {
				return err
			}
		}
	}
	return nil
}

// maxReadRecipeCalls is the most calls the recipe of one result a plan holds
// may have, and the most a look at what a recipe names takes: four times the
// steps of a plan, a recipe that makes a value with that many calls being
// more than a function that passes it on gets back by keeping it.
const maxReadRecipeCalls = 4 * maxStepsPerPlan

// errReachesPlaced is the error of a recipe that names a result that has a
// place in the plan: the value was made from a result of the commit, or of a
// read, by calls the plan does not make, and a plan that took its recipe would
// make the call again with the result of the commit it was recorded at.
var errReachesPlaced = errors.New("it was made from a result the plan has a place for, by calls the plan does not make")

// standaloneReadRef is the recipe of the result ref names, with every result
// it refers to in turn made a recipe: no entry of the cache, and no number of
// one. A recipe that names a result that has a place in the plan has no
// standalone form (errReachesPlaced).
func (c *Cache) standaloneReadRef(ctx context.Context, rc *ReadCollector, ref *ResultCallRef) (*ResultCallRef, error) {
	if err := ref.Validate(); err != nil {
		return nil, err
	}
	id := resultCallRefID(ref)
	if id != 0 {
		rc.mu.Lock()
		kept := rc.recipes[id]
		reached := false
		for _, named := range resultCallRefIDs(ref) {
			_, ok := rc.reached[named]
			reached = reached || (ok && named != 0)
		}
		rc.mu.Unlock()
		if reached {
			return nil, errReachesPlaced
		}
		if kept != nil {
			return kept, nil
		}
	}
	frame := ref.Call
	if frame == nil {
		frame = ref.loadSharedCall()
	}
	if frame == nil {
		frame = c.resultCallByResultID(sharedResultID(ref.ResultID))
	}
	if frame == nil {
		return nil, fmt.Errorf("result %d has no call", ref.ResultID)
	}
	if err := c.checkReachesNoPlace(rc, frame); err != nil {
		return nil, err
	}
	recipe, err := frame.recipeIDAlone(ctx, c)
	if err != nil {
		return nil, err
	}
	memo := recipeCallMemo{}
	out, err := resultCallRefFromIDInput(ctx, recipe, memo)
	switch {
	case err != nil:
		return nil, err
	case out == nil:
		return nil, errors.New("its recipe is empty")
	case len(memo) > maxReadRecipeCalls:
		return nil, fmt.Errorf("its recipe has %d calls, more than %d", len(memo), maxReadRecipeCalls)
	}
	if id != 0 {
		rc.mu.Lock()
		rc.recipes[id] = out
		rc.mu.Unlock()
	}
	return out, nil
}

// checkReachesNoPlace returns errReachesPlaced if the recipe of frame names a
// result that has a place in the plan, or was made from one (reached), and an
// error if it cannot be told: a call that has no frame, or more calls than may
// be looked at. A result found to name none is remembered, since what a result
// was made from does not change, and no result that is placed later is one it
// was made from: a result is placed, or reached, only when the call that
// returned it exits, before any call that takes it is made.
func (c *Cache) checkReachesNoPlace(rc *ReadCollector, frame *ResultCall) error { //nolint:gocyclo // a walk by three closures that call one another and share what they have seen
	var (
		seenFrames  = map[*ResultCall]struct{}{}
		seenResults = map[sharedResultID]struct{}{}
		looked      int
	)
	var (
		visitFrame func(*ResultCall) error
		visitRef   func(*ResultCallRef) error
		visitLit   func(*ResultCallLiteral) error
	)
	visitRef = func(ref *ResultCallRef) error {
		if ref == nil {
			return nil
		}
		id := resultCallRefID(ref)
		if id == 0 {
			return visitFrame(ref.Call)
		}
		rc.mu.Lock()
		placed := rc.ofPlanIDLocked(id) || (ref.named != 0 && rc.ofPlanIDLocked(ref.named))
		_, clean := rc.clean[id]
		rc.mu.Unlock()
		switch {
		case placed:
			return errReachesPlaced
		case clean:
			return nil
		}
		if _, seen := seenResults[id]; seen {
			return nil
		}
		seenResults[id] = struct{}{}
		frame := ref.loadSharedCall()
		if frame == nil {
			frame = c.resultCallByResultID(id)
		}
		if frame == nil {
			return fmt.Errorf("result %d has no call", id)
		}
		if err := visitFrame(frame); err != nil {
			return err
		}
		rc.mu.Lock()
		rc.clean[id] = struct{}{}
		rc.mu.Unlock()
		return nil
	}
	visitLit = func(lit *ResultCallLiteral) error {
		if lit == nil {
			return nil
		}
		if lit.Kind == ResultCallLiteralKindResultRef {
			if err := visitRef(lit.ResultRef); err != nil {
				return err
			}
		}
		for _, item := range lit.ListItems {
			if err := visitLit(item); err != nil {
				return err
			}
		}
		for _, field := range lit.ObjectFields {
			if field != nil {
				if err := visitLit(field.Value); err != nil {
					return err
				}
			}
		}
		return nil
	}
	visitFrame = func(frame *ResultCall) error {
		if frame == nil {
			return nil
		}
		if _, seen := seenFrames[frame]; seen {
			return nil
		}
		seenFrames[frame] = struct{}{}
		if looked++; looked > maxReadRecipeCalls {
			return fmt.Errorf("its recipe has more than %d calls", maxReadRecipeCalls)
		}
		if frame.Kind == ResultCallKindSynthetic {
			// A recipe cannot say a call that is not a field's.
			return fmt.Errorf("its recipe has a call of %q, which is not a field", frame.SyntheticOp)
		}
		if err := visitRef(frame.Receiver); err != nil {
			return err
		}
		if frame.Module != nil {
			if err := visitRef(frame.Module.ResultRef); err != nil {
				return err
			}
		}
		for _, args := range [][]*ResultCallArg{frame.Args, frame.ImplicitInputs} {
			for _, arg := range args {
				if arg == nil {
					continue
				}
				if arg.IsSensitive || literalSensitive(arg.Value) {
					// The recipe would hold the value in the clear.
					return fmt.Errorf("its recipe has a sensitive argument %q", arg.Name)
				}
				if err := visitLit(arg.Value); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return visitFrame(frame)
}

// ofPlanIDLocked reports whether the result has a place in the plan, or was
// made from a result that has one by a call the plan does not make.
func (rc *ReadCollector) ofPlanIDLocked(id sharedResultID) bool {
	_, tainted := rc.refs[id]
	_, output := rc.outputs[id]
	_, input := rc.inputs[id]
	_, reached := rc.reached[id]
	return tainted || output || input || reached
}

// planFailed is what a call that failed to be planned tells the function that
// made it. The call never reached the cache, so the collector did not see it,
// and nothing says what it would have read: no record of the function answers a call at
// another commit. If its planning, which began at the count before, read the world, the
// failure is an answer that nothing compares, as that of a call that ran is
// (callReads.worldReadsOf), and the function has no record at all. Nor has it where the
// call can have been given what a step hands on of the world.
func planFailed(ctx context.Context, call string, before worldReadCount) {
	world, rc := readStateFrom(ctx).world, CurrentReadCollector(ctx)
	reads := world.count().since(before)
	if reads != 0 {
		world.observe(ctx, reads|readUnverifiable, true, call)
	}
	switch code, reason := ReadUnrecordedPlanFailed, "a call failed to be planned"; {
	case rc == nil:
	case reads != 0 || rc.handsOn():
		rc.pin(code, reason, call)
	default:
		rc.narrow(code, reason, call)
	}
}

// readMarksOf is what a call keyed to its session left on its result.
func (c *Cache) readMarksOf(ctx context.Context, shared *sharedResult) commitReads {
	read := c.readLockGraphGathered(ctx, workPublication)
	defer read.Unlock()
	return commitReads{bits: shared.atomicBits.Load() & entryReadMarksMask}
}

// readRefDigest is the digest a plan takes a result a literal refers to by.
func (c *Cache) readRefDigest(ref *ResultCallRef) (digest.Digest, error) {
	return recipeDigestForResultCallRef(c, ref, map[sharedResultID]struct{}{})
}

var errReadAnswerHoldsResult = errors.New("the value holds a result")

// readResultsAgree is whether two entries are of one class of the graph, which
// the cache holds as interchangeable. Two calls of one step that ran together each made an entry
// of their own, which the graph has joined by the time the second returned.
func (c *Cache) readResultsAgree(a, b sharedResultID) bool {
	if a == 0 || b == 0 {
		return false
	}
	read := c.readGraphAs(workOther)
	defer read.Unlock()
	class := c.classOfEntryLocked(a)
	return class != 0 && class == c.classOfEntryLocked(b)
}

// readNullAnswer is the answer of a call that returns no value.
var readNullAnswer = digest.FromString("dagger.read-null").String()

// readAnswer is the digest of the class a result stands for as the answer of a
// read. An object stands for the class its entry is in, named by the entry's
// V, as a term of the cache names an input: two runs of one call have one
// recipe digest and two values. A content digest or a manifest digest of the
// class is the same class, whichever of them a record names it by. A value
// stands for what it is, as a class that every call that returns it joins. A
// value that is neither has no answer: an error.
func (c *Cache) readAnswer(ctx context.Context, res AnyResult) (string, error) {
	if res == nil {
		return readNullAnswer, nil
	}
	val, ok := res.DerefValue()
	if !ok || val.Unwrap() == nil {
		// a result that holds no value is a null, whatever type it would have
		// had, as a null of a nullable is
		return readNullAnswer, nil
	}
	if shared := val.cacheSharedResult(); shared != nil && shared.isObject {
		if shared.id == 0 {
			return "", errors.New("the object has no entry")
		}
		if value := shared.storedValue(); value != "" {
			return value.String(), nil
		}
		// its V is its recipe digest
		dig, err := recipeDigestForCachedResult(c, shared.id, map[sharedResultID]struct{}{})
		if err != nil {
			return "", err
		}
		return dig.String(), nil
	}
	lit, err := readAnswerLiteral(ctx, val.Unwrap())
	if err != nil {
		return "", err
	}
	h := hashutil.NewHasher().WithString("ReadAnswer")
	if typ := val.Type(); typ != nil {
		h = h.WithString(typ.String())
	}
	next, err := appendResultCallLiteralBytes(lit, h, func(*ResultCallRef) (digest.Digest, error) {
		return "", errReadAnswerHoldsResult
	})
	if err != nil {
		h.Close()
		return "", err
	}
	return next.DigestAndClose(), nil
}

// readAnswerLiteral is the literal a value is compared as: a scalar is its
// own, and a list is the literals of its elements. A value that is neither,
// as a list of objects is, has none.
func readAnswerLiteral(ctx context.Context, val Typed) (*ResultCallLiteral, error) {
	switch val := val.(type) {
	case nil:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindNull}, nil
	case Input:
		return resultCallLiteralFromInput(ctx, val)
	case Enumerable:
		items := make([]*ResultCallLiteral, 0, val.Len())
		for i := 1; i <= val.Len(); i++ {
			elem, err := val.Nth(i)
			if err != nil {
				return nil, err
			}
			item, err := readAnswerLiteral(ctx, elem)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		return &ResultCallLiteral{Kind: ResultCallLiteralKindList, ListItems: items}, nil
	}
	return nil, fmt.Errorf("a %T is not a value that can be compared", val)
}

// maxCollectedSteps is the most calls a collector keeps while a function
// runs, before the steps nothing needs are pruned. A plan of more than
// maxStepsPerPlan after that is not kept either.
const maxCollectedSteps = 8 * maxStepsPerPlan

// namesRecipe is whether a call that hands a handle through took, or returned,
// an ID that names a recipe and not a handle. The recipe of a result of the
// commit names the commit it was made at, which a plan cannot make again, so a
// function that holds one has no record. A call that took one has a reference
// that names no result (ResultCallRef.Call: the ID inlines its calls).
func namesRecipe(req *CallRequest, res AnyResult) bool {
	namesNone := func(ref *ResultCallRef) bool { return resultCallRefID(ref) == 0 }
	for _, args := range [][]*ResultCallArg{req.AuthoredArgs, req.Args} {
		if slices.ContainsFunc(args, func(arg *ResultCallArg) bool {
			return arg != nil && literalRefers(arg.Value, namesNone)
		}) {
			return true
		}
	}
	if res != nil {
		if id, ok := res.Unwrap().(AnyID); ok {
			if callID, err := id.ID(); err == nil && !callID.IsHandle() {
				return true
			}
		}
	}
	return false
}

// recordRead is what the collector keeps of a call made directly under it,
// when it returns res, or callErr (the exit of GetOrInitCall). With pinOnly the
// call is made by a resolver that is not cached, and is no step: it is only
// decided whether it leaves the function a record.
//
// A call is a step of one of four kinds. A call of a field that changes what the
// client is served (ReadMetadata.ClientEffect) is a step with the answer its
// resolver reported. A call that runs a module function
// or takes a result that carries the commit is a handle derivation, when its
// field declares it, or a frontier read, with an answer. Another call that
// takes a result that has a place in the plan, such as one a frontier read
// returned or an input of the call, derives a value from it: a step with no
// answer, since a cached call of its own key returns the same for the same
// result, and the plan checks the result it takes. The value it returns has a
// place of its own in the plan. A derivation that cannot be made again leaves
// no step and pins nothing: a later call that takes its result finds it has
// no place, and its recipe reaches one that has (errReachesPlaced).
//
// A call that read the world outside the function's key is a frontier read as well,
// whatever it takes, if a plan may make it again (ReadMetadata.Repeatable, or
// PlannedReads for what its planning read).
//
// A call that takes the commit, or reads it, and that no plan can make again leaves the
// function no record that answers a call at another commit (narrowed). One that read the
// world as well, or took what a step hands on of it, leaves it none at all.
//
// It reports whether a plan reads again what the call read of the world, by making the call
// again as a step. Another step, as a derivation, is answered by the cache where the
// call was made already, whatever has changed that the first read.
func (c *Cache) recordRead(ctx context.Context, rc *ReadCollector, req *CallRequest, res AnyResult, callErr error, pinOnly bool, cr *callReads) (planned bool) { //nolint:gocyclo // one decision list for the kinds of a call a plan can hold; splitting it hides the order the cases are tried in
	if req == nil || req.ResultCall == nil {
		return false
	}
	module := req.ReadMetadata.PlanHook != nil
	effect := req.ReadMetadata.ClientEffect
	var shared *sharedResult
	if res != nil {
		shared = res.cacheSharedResult()
	}
	hasEntry := shared != nil && shared.id != 0

	meta := req.ReadMetadata
	rc.mu.Lock()
	if rc.closed || rc.pinned != "" {
		rc.mu.Unlock()
		return false
	}
	takesTainted := req.takes(rc.refTaintedLocked)
	// What a field declares covers a call of it that the function makes itself
	// and that returned. It does not cover one that a resolver makes which is
	// not cached: that call is no step, and what it reads is the reads of the
	// call above it.
	direct := !pinOnly && callErr == nil
	repeats := meta.Repeatable || meta.PlannedReads && cr.world&^readLock == 0 && req.manifest() != ""
	observes := direct && repeats && cr.told&^readLock != 0 && !rc.commitOnly
	// A call that hands a handle through, or says what the call's own key
	// fixes, is no step, whatever it takes.
	identity := direct && (meta.HandleIdentity || meta.CallIdentity)
	// A field the implementation fixes is read from a handle as a value
	// derived from it: the plan makes the call again at the other commit, and
	// checks nothing of what it returns.
	static := direct && meta.StaticImplementationField && !module && takesTainted
	readsCommit := !identity && (module || effect || observes || meta.AmbientHandle || (takesTainted && !static))
	derives := !identity && !readsCommit && !pinOnly && req.takes(rc.ofPlanLocked)
	// A handle to the commit is made again where the function's client is bound, and reads
	// nothing else again.
	again := module || effect || observes || (meta.AmbientHandle && cr.told&^(readBinding|readLock) == 0) ||
		(direct && meta.ReadsOwner && takesTainted)
	kept := readsCommit || derives
	// A handle goes to the steps that take it, and the plan doesn't compare it.
	handle := readsCommit && hasEntry && (meta.PassthroughHandle || meta.AmbientHandle)
	takesHandedOn := req.takes(rc.refHandedOnLocked)
	var (
		step  ReadStep
		facts stepFacts
	)
	if kept && !pinOnly {
		step, facts = rc.stepLocked(req)
	}
	rc.mu.Unlock()
	// The commit a call that is not a module function's is made again at comes
	// from a result it takes by a place, and a derivation takes one.
	expressible := facts.expressible && (module || effect || observes || meta.AmbientHandle || (derives && facts.placed) || (!derives && facts.tainted))

	sessionBound := req.ResultCall.SessionBound()
	reads := cr.readOfCommit(ctx, req)
	if hasEntry && sessionBound {
		// What a call keyed to its session read is on its result, so that a
		// call it answers in its session reads it too.
		reads = reads.and(c.readMarksOf(ctx, shared))
	}
	if direct && meta.readsCovered(readsCommit && !handle) && (static || !meta.StaticImplementationField) {
		reads = reads.without(readMarkAmbientRevision)
	}
	// The step makes the read again, and with it what the lock pins there: a lookup
	// compares its answer, and a function is answered by a record of its own.
	stepOfLock := (observes || module && direct) && reads.ofLock()
	if stepOfLock {
		reads = reads.without(readMarkWorkspaceLock)
	}
	marks := reads.without(readMarkWorkspaceLock).bits
	// Whether the function's own key fixes neither what the call read nor what it was given,
	// and no step says it but the one of the call.
	ofWorld := effect || cr.reuseDeclined || cr.told&^readLock != 0 || takesHandedOn || stepOfLock
	// refuse is for a call that no plan makes again.
	refuse := func(code, reason string) {
		rc.mu.Lock()
		defer rc.mu.Unlock()
		if ofWorld {
			rc.pinLocked(code, reason, readCallName(req))
			return
		}
		rc.narrowLocked(code, reason, readCallName(req))
		rc.reachLocked(shared)
	}

	reason, code := "", ""
	switch {
	case req.ReadMetadata.PinCaller:
		code, reason = ReadUnrecordedPinCaller, "a field that runs module functions in its resolver was called"
	case marks&readMarkUncheckable != 0:
		code, reason = ReadUnrecordedUncheckableRead, "a call read what no plan made again at another commit can check"
	case marks&readMarkAmbientRevision != 0:
		code, reason = ReadUnrecordedAmbientRevision, "a call read the commit it runs at from outside its inputs"
	case meta.HandleIdentity && namesRecipe(req, res):
		code, reason = ReadUnrecordedRecipeID, "a call took or returned an ID that names a recipe, and not a handle"
	case cr.reuseDeclined:
		// Whether or not the call is a step of the plan: a record answers a call
		// at another commit with what the function returned, and that value can
		// come from the result of a call that no call may be answered with. The
		// exemptions for a call keyed to its session (a call that takes nothing
		// of the commit, a derivation, a handle) don't hold for it. wait gave
		// cr the mark of the call.
		code, reason = ReadUnrecordedReuseDeclined, "a call declined reuse of its result"
	case !kept:
	case pinOnly:
		code, reason = ReadUnrecordedResolverNotCached, "a call that takes the commit, or runs a module function, is made by a resolver that is not cached"
	case derives && (req.DoNotCache || (sessionBound && !meta.Repeatable) || callErr != nil || req.ListItem || !expressible || facts.sensitive || !hasEntry || !shared.isObject):
		// Only an object is taken by a later call as a result of the plan: any
		// other value is a literal there.
		rc.reach(shared)
		return false
	case (req.DoNotCache && !effect) || (sessionBound && (module || (!meta.AmbientHandle && !effect && !meta.Repeatable && !meta.ReadsOwner))):
		// A handle to the commit that is keyed to its session still is a step:
		// a plan makes the call again at the other commit, in the session it
		// is called in. A module function is not made again by a plan, but
		// asked for from the cache alone, so one keyed to its session could
		// be answered only where it already ran in that session.
		code, reason = ReadUnrecordedNotCachedUnderOwnKey, "a call that takes the commit, or runs a module function, is not cached under its own key"
	case callErr != nil:
		code, reason = ReadUnrecordedCallFailed, "a call that takes the commit, or runs a module function, failed"
	case req.ListItem:
		code, reason = ReadUnrecordedListItem, "a call that takes the commit selects an item of a list"
	case !expressible:
		code, reason = ReadUnrecordedStepNotExpressible, "a call takes the commit where its step cannot say so: inside a list or an object, or by an input of its hooks"
	case facts.sensitive:
		code, reason = ReadUnrecordedSensitiveArgument, "an argument is sensitive, which a plan cannot keep"
	case res != nil && !hasEntry && !effect:
		code, reason = ReadUnrecordedNoEntry, "a call that takes the commit returned a result with no entry"
	}
	if reason != "" {
		refuse(code, reason)
	}
	// What a call read of the workspace lock is steps of the plan, whatever else the call is:
	// the function's key doesn't say which lock its client has.
	if reads.ofLock() {
		rc.noteLockReads(ctx, readCallName(req), reads)
	}
	if reason != "" {
		return false
	}
	if !kept {
		if identity && meta.HandleIdentity && hasEntry && shared.isObject {
			rc.handThrough(req, shared)
		}
		return false
	}

	if err := c.standaloneStep(ctx, rc, &step); err != nil {
		if derives {
			rc.reach(shared)
			return false
		}
		refuse(ReadUnrecordedUnrecipeableInput, fmt.Sprintf("a call takes a result that cannot be kept as a recipe: %v", err))
		return false
	}
	var scratch int64
	h, err := hashReadStep(hashutil.NewHasher().WithString("ReadStep"), step, maxCollectedSteps, false, c.readRefDigest, &scratch)
	if err != nil {
		h.Close()
		if !derives {
			refuse(ReadUnrecordedUnkeyableStep, fmt.Sprintf("a call's step cannot be keyed: %v", err))
		} else {
			rc.reach(shared)
		}
		return false
	}
	base := h.DigestAndClose()
	// A call made twice is one step, which takes the same results: the key
	// names them.
	key := hashutil.NewHasher().WithString("ReadStepKey").WithString(base)
	for _, at := range readStepRefs(step) {
		key = key.WithUint64(uint64(at))
	}
	stepKey := key.DigestAndClose()

	var answer string
	switch {
	case effect:
		// What the call did is what its resolver says, and a call whose
		// resolver said nothing has no answer a plan can compare.
		if answer = cr.callMarks(req).answer(); answer == "" {
			refuse(ReadUnrecordedUnkeepableAnswer, "a call that changes what the client is served reported no answer")
			return false
		}
		step.Frontier = true
	case !handle && !derives:
		if part, ok := meta.readAnswer(res); ok {
			answer, handle = part, hasEntry
		} else if answer, err = c.readAnswer(ctx, res); err != nil {
			refuse(ReadUnrecordedUnkeepableAnswer, fmt.Sprintf("the answer of a read cannot be kept: %v", err))
			return false
		}
		step.Frontier = true
	}
	var result sharedResultID
	if hasEntry {
		result = shared.id
	}

	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.closed || rc.pinned != "" {
		return false
	}
	if at, seen := rc.keys[stepKey]; seen {
		prev := rc.steps[at]
		differs := func() {
			rc.pinLocked(ReadUnrecordedReadDiffersWhenRepeated, "a read returned differently when made twice", readCallName(req))
		}
		switch {
		case prev.step.Frontier != step.Frontier:
			differs()
			return false
		case prev.result == result:
			if prev.answer != answer {
				differs()
				return false
			}
			return again
		}
		// The call was made twice and returned two entries: calls made together,
		// each with a recipe of its own, as a read through two handles of one
		// class is, run twice on a cold cache, and the cache keeps an entry for
		// each. The step is the same when the entries are of one class, which
		// the cache holds as interchangeable. A frontier read agrees when its
		// answers are equal, and a read that returned an object, or a call that
		// derives or hands one through, agrees when the entries of the two are
		// one class in the graph: the answer of an object is the V of its
		// entry, and two entries of a class can have two. A value that was
		// read differently is two reads, whatever the graph says of the entries
		// (two calls with one step key take results of one class, so their
		// entries are of one whatever they returned), and so is an effect whose
		// answers differ. The graph is read without the collector's lock; a step
		// is only added to the collector, and a key is written once, so the step
		// is the same when the lock is taken again.
		agree := step.Frontier && prev.answer == answer
		if !agree && !effect && prev.result != 0 && result != 0 && (!step.Frontier || shared.isObject) {
			rc.mu.Unlock()
			agree = c.readResultsAgree(prev.result, result)
			rc.mu.Lock()
			if rc.closed || rc.pinned != "" {
				return false
			}
		}
		if !agree {
			differs()
			return false
		}
		if result == 0 {
			return again
		}
		// The result takes the place of the step, as the first took it: a call
		// that takes either takes it from the step.
		here := ReadStepRef{Kind: ReadRefStep, Index: uint16(at)}
		place, taken := rc.refs[result]
		_, output := rc.outputs[result]
		switch {
		case handle:
			if taken && place == here {
				// The cache returned an entry of the step again: the same call made
				// again hits by its own recipe, and a call through another handle of
				// the class hits by the lowest entry of the class, which need not be
				// the one that was recorded first. It has the step's place already.
				return again
			}
			if taken || output {
				rc.pinLocked(ReadUnrecordedTwoReadsOneResult, "two reads returned one result", readCallName(req))
				return again
			}
			rc.refs[result] = here
		case taken:
			rc.pinLocked(ReadUnrecordedTwoReadsOneResult, "two reads returned one result", readCallName(req))
		default:
			if _, input := rc.inputs[result]; derives && (output || input) {
				// the plan has a place for it already
				return again
			}
			if !output {
				rc.outputs[result] = uint16(at)
			}
		}
		return again
	}
	if len(rc.steps) >= maxCollectedSteps {
		// A derivation that is not kept leaves the plan as it would be without
		// it, unless a later call takes its result, which then has no place.
		if !derives {
			rc.pinLocked(ReadUnrecordedPlanTooLarge, ErrReadPlanTooLarge.Error(), readCallName(req))
		} else {
			rc.reachLocked(shared)
		}
		return false
	}
	if result != 0 {
		_, taken := rc.refs[result]
		_, output := rc.outputs[result]
		_, input := rc.inputs[result]
		switch {
		case taken || (handle && output):
			// A result that carries the commit has one place in the plan. One
			// a frontier read returned may be returned by another: both answers
			// are checked, and they are the same class.
			rc.pinLocked(ReadUnrecordedTwoReadsOneResult, "two reads returned one result", readCallName(req))
			return false
		case derives && (output || input):
			// The plan has a place for it already, and a call that takes it
			// takes it from there.
			return false
		}
	}
	at := len(rc.steps)
	rc.keys[stepKey] = at
	world := cr.told&^readLock != 0
	through := slices.ContainsFunc(readStepRefs(step), func(at uint16) bool { return rc.steps[at].handsOn })
	canFail := module || meta.ReadsOwner && !derives
	rc.steps = append(rc.steps, recordedReadStep{
		step: step, base: base,
		canFail: canFail,
		effect:  effect,
		world:   world, began: cr.began, ended: rc.tick(),
		asks:    world || canFail || effect || meta.readsWorldAgain(step.Frontier, takesTainted || meta.AmbientHandle),
		ofLock:  stepOfLock,
		through: through, handsOn: handle && (world || through),
		result: result, answer: answer,
	})
	switch {
	case result == 0:
	case handle:
		rc.refs[result] = ReadStepRef{Kind: ReadRefStep, Index: uint16(at)}
	default:
		if _, seen := rc.outputs[result]; !seen {
			rc.outputs[result] = uint16(at)
		}
	}
	return again
}

// readStanding is what the plan holds a result as: the place of a result that
// carries the commit, the step that returned it as the result of a frontier
// read, its place as an input of the call, and whether a call the plan does not
// make returned it from a result of the plan (reached).
type readStanding struct {
	tainted  bool
	place    ReadStepRef
	output   bool
	outputAt uint16
	input    bool
	inputAt  uint16
	reached  bool
}

func (st readStanding) held() bool { return st.tainted || st.output || st.input || st.reached }

func (rc *ReadCollector) standingLocked(id sharedResultID) (st readStanding) {
	if id == 0 {
		return st
	}
	st.place, st.tainted = rc.refs[id]
	st.outputAt, st.output = rc.outputs[id]
	st.inputAt, st.input = rc.inputs[id]
	_, st.reached = rc.reached[id]
	return st
}

func (rc *ReadCollector) setStandingLocked(id sharedResultID, st readStanding) {
	if st.tainted {
		rc.refs[id] = st.place
	}
	if st.output {
		rc.outputs[id] = st.outputAt
	}
	if st.input {
		rc.inputs[id] = st.inputAt
	}
	if st.reached {
		rc.reached[id] = struct{}{}
	}
}

// handThrough gives the result a call that hands a handle through returned the
// standing of the result its ID named. A function loads a result from an ID it
// was given, and where that one can't be served is handed one that stands in
// for it (canonicalEquivalentSharedResultLocked): what it reads through that
// result is a read through the one it named. A result the plan holds in
// another way already is two things, and the function has no record.
func (rc *ReadCollector) handThrough(req *CallRequest, to *sharedResult) {
	var from readStanding
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.closed || rc.pinned != "" {
		return
	}
	conflict := false
	for _, args := range [][]*ResultCallArg{req.AuthoredArgs, req.Args} {
		for _, arg := range args {
			if arg == nil {
				continue
			}
			literalRefers(arg.Value, func(ref *ResultCallRef) bool {
				for _, id := range resultCallRefIDs(ref) {
					if id == 0 {
						continue
					}
					st := rc.standingLocked(id)
					switch {
					case !st.held():
					case from.held() && st != from:
						conflict = true
					default:
						from = st
					}
				}
				return false
			})
		}
	}
	if conflict {
		rc.pinLocked(ReadUnrecordedHandedThroughAmbiguously, "a call handed a result through that the plan holds in two ways", readCallName(req))
		return
	}
	if !from.held() {
		return
	}
	switch existing := rc.standingLocked(to.id); {
	case !existing.held():
		rc.setStandingLocked(to.id, from)
	case existing != from:
		rc.pinLocked(ReadUnrecordedHandedThroughAmbiguously, "a call handed a result through that the plan holds in another way", readCallName(req))
	}
}

// reach remembers that a call the plan does not make returned the result, from
// a result of the plan (reached). A result with no entry is named by the frame
// of its own call, which checkReachesNoPlace walks.
func (rc *ReadCollector) reach(shared *sharedResult) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.reachLocked(shared)
}

func (rc *ReadCollector) reachLocked(shared *sharedResult) {
	if shared == nil || shared.id == 0 || rc.closed || rc.pinned != "" {
		return
	}
	if !rc.ofPlanIDLocked(shared.id) {
		rc.reached[shared.id] = struct{}{}
	}
}

// holdsCommit reports whether a result is one that carries the commit.
func (rc *ReadCollector) holdsCommit(res AnyResult) bool {
	if res == nil {
		return false
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return false
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	_, tainted := rc.refs[shared.id]
	return tainted
}

// readStepRefs are the steps a step takes the results of, the receiver's
// first.
func readStepRefs(step ReadStep) []uint16 {
	var at []uint16
	if step.Receiver.Kind == ReadRefStep {
		at = append(at, step.Receiver.Index)
	}
	for _, arg := range step.Args {
		if arg.Value.Kind == ReadRefStep {
			at = append(at, arg.Value.Index)
		}
	}
	return at
}

// finish ends collecting, and returns what the function read. A function that
// returned a tainted result, or one its hook says cannot be given to a call at
// another commit, has no record that answers one: that call would be answered with a value of
// this one. A step that only derived a handle that no later step goes through
// is not kept (keptLocked), and the steps are put in an order that depends on what
// they are (orderLocked). unrecorded is why there is no record, or none but one that answers
// the same call (readUnrecorded.sameCall), or the zero value.
//
// records are the answers of each record that the function has of the steps: what they
// returned and, unless the workspace's lock pinned all that the function looked up, what
// they return where the lock pins no more of it than it did for the function.
func (rc *ReadCollector) finish(returned sharedResultID, ret ReadReturn) (steps []ReadStep, records [][]string, _ ReadReturn, unrecorded readUnrecorded) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.closed = true
	if _, tainted := rc.refs[returned]; tainted {
		ret.Reusable = false
		rc.narrowLocked(ReadUnrecordedReturnedCommitValue, "the function returned a value of the commit", "")
	}
	if !ret.Reusable {
		rc.narrowLocked(ReadUnrecordedReturnedHoldsCommit, "the function returned a value that holds one of the commit", "")
	}
	switch handedOn := rc.handsOnLocked(); {
	case rc.narrowed.code == "":
	case !handedOn:
		// The plan compares all that the function had which the key of the call doesn't fix.
		ret = ReadReturn{Reusable: true}
	case !ret.Reusable:
		// What it returned can be, or hold, what a step hands on of the world.
		rc.pinLocked(rc.narrowed.code, rc.narrowed.detail, rc.narrowed.call)
	}
	for _, ref := range ret.Refs {
		if ref.Kind == ReadRefStep && int(ref.Index) >= len(rc.steps) {
			rc.pinLocked(ReadUnrecordedHookCannotReturn, "the hook named a step the plan does not have", "")
			break
		}
	}
	if rc.pinned != "" {
		return nil, nil, ReadReturn{}, rc.unrecordedLocked()
	}

	var answers, unpinned []string
	order, depth := rc.orderLocked(rc.keptLocked(ret))
	unrecorded = rc.narrowed
	if unrecorded.sameCall && len(order) == 0 {
		// The key of the call says all that its result was made of.
		unrecorded.sameCall = false
		return nil, nil, ReadReturn{}, unrecorded
	}
	moved := make([]uint16, len(rc.steps))
	for place, i := range order {
		moved[i] = uint16(place)
	}
	for place, i := range order {
		recorded := rc.steps[i]
		step := recorded.step
		if place > 0 {
			// A step that serves modules is made by itself: the schema of the others changes
			// with it.
			previous := order[place-1]
			step.WithPrevious = depth[previous] == depth[i] && !recorded.effect && !rc.steps[previous].effect
		}
		step.Args = slices.Clone(step.Args)
		if step.Receiver.Kind == ReadRefStep {
			step.Receiver.Index = moved[step.Receiver.Index]
		}
		for a := range step.Args {
			if step.Args[a].Value.Kind == ReadRefStep {
				step.Args[a].Value.Index = moved[step.Args[a].Value.Index]
			}
		}
		steps = append(steps, step)
		if step.Frontier {
			if recorded.unpinned != "" && unpinned == nil {
				unpinned = append(make([]string, 0, len(order)), answers...)
			}
			answers = append(answers, recorded.answer)
			if unpinned != nil {
				unpinned = append(unpinned, cmp.Or(recorded.unpinned, recorded.answer))
			}
		}
	}
	if len(ret.Refs) > 0 {
		ret.Refs = slices.Clone(ret.Refs)
		for i, ref := range ret.Refs {
			if ref.Kind == ReadRefStep {
				ret.Refs[i].Index = moved[ref.Index]
			}
		}
	}
	records = [][]string{answers}
	if unpinned != nil {
		records = append(records, unpinned)
	}
	return steps, records, ret, unrecorded
}

// handsOn reports whether a step hands on what it read of the world to the calls that take
// its result, or to the function's own, and the plan doesn't compare it.
func (rc *ReadCollector) handsOn() bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.handsOnLocked()
}

func (rc *ReadCollector) handsOnLocked() bool {
	return slices.ContainsFunc(rc.steps, func(step recordedReadStep) bool { return step.handsOn })
}

// keptLocked reports which steps the record keeps: those that say what the function read,
// and those that they, or the value it returned, take a result from. What it read of the
// commit is nothing to a record that answers the same call alone (narrowed).
func (rc *ReadCollector) keptLocked(ret ReadReturn) []bool {
	needed := make([]bool, len(rc.steps))
	for _, ref := range ret.Refs {
		if ref.Kind == ReadRefStep {
			needed[ref.Index] = true
		}
	}
	for i := len(rc.steps) - 1; i >= 0; i-- {
		recorded := rc.steps[i]
		// That a read of the world came back is an answer too, where the plan keeps no
		// other, as for a handle to a workspace's repository. Not where the plan is only of
		// what was read of the commit: that has such a step for a step that takes its result.
		says := recorded.step.Frontier || recorded.canFail || (recorded.world && !rc.commitOnly)
		if rc.narrowed.code != "" {
			says = says && (recorded.world || recorded.ofLock || recorded.through || recorded.effect)
		}
		needed[i] = needed[i] || says
		if !needed[i] {
			continue
		}
		for _, at := range readStepRefs(recorded.step) {
			needed[at] = true
		}
	}
	return needed
}

// orderLocked is the order the record has the kept steps in. It depends on what the steps
// are and not on the order the calls returned in, which a function that makes its calls
// together does not keep: first the steps that take no result of a step, then those that
// take only those, each depth by the digests of the steps (canonical order), so that the
// same reads are one plan.
//
// A step that can read the world where it is made again (asks) comes after those that had
// read it, or whose answer the plan compares, when its call was made, though it takes no
// result of theirs: the function can have made the call for what they returned, as it
// fetches a URL that has the version in it that it read, or looks up a remote for one commit
// only. A plan that has another answer there needn't ask the remote. That the step read
// nothing of the world here says nothing of the next time: a call of a function can be
// answered by any plan that the function has, and another plan of it can ask a remote, as a
// checkout can have one that this one doesn't.
//
// Every step whose call had not returned when one was made that changes what the client is
// served comes after that one, since a call of what it served says nothing of it.
//
// depth is that of each step, by its place in the collector. Of two steps of one depth
// that ask, neither call was made after the other had returned, so a plan can make them at
// once (ReadStep.WithPrevious).
func (rc *ReadCollector) orderLocked(needed []bool) (order, depth []int) {
	// Each step's digest and depth are found after those of the steps that it comes
	// after: one that serves comes before what returned after it was made, and any other
	// after what had returned by then.
	order = make([]int, 0, len(rc.steps))
	for i := range rc.steps {
		if needed[i] {
			order = append(order, i)
		}
	}
	placed := func(i int) int64 {
		if rc.steps[i].effect {
			return rc.steps[i].began
		}
		return rc.steps[i].ended
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(placed(a), placed(b)) })
	canonical := make([]string, len(rc.steps))
	depth = make([]int, len(rc.steps))
	after := func(i, at int) {
		if depth[at]+1 > depth[i] {
			depth[i] = depth[at] + 1
		}
	}
	var effects []int
	for n, i := range order {
		recorded := rc.steps[i]
		h := hashutil.NewHasher().WithString("ReadStepOrder").WithString(recorded.base)
		if recorded.step.Frontier {
			h = h.WithByte(1)
		} else {
			h = h.WithByte(0)
		}
		for _, at := range readStepRefs(recorded.step) {
			h = h.WithString(canonical[at])
			after(i, int(at))
		}
		if recorded.asks {
			for _, at := range order[:n] {
				before := rc.steps[at]
				if (before.world || before.canFail || before.step.Frontier) && before.ended < recorded.began {
					after(i, at)
				}
			}
		}
		if recorded.effect {
			effects = append(effects, i)
		} else {
			for _, at := range effects {
				after(i, at)
			}
		}
		canonical[i] = h.DigestAndClose()
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Or(cmp.Compare(depth[a], depth[b]), cmp.Compare(canonical[a], canonical[b]))
	})
	return order, depth
}

// placeOf is the place the plan has for a result, as a hook that makes a value
// from results names it (ReadPlanHook.Returned): the call's slot, or the step
// that returned it, or its input. A result that carries the commit has one only
// if the plan makes it again.
func (rc *ReadCollector) placeOf(res AnyResult) (ReadStepRef, bool) {
	if res == nil {
		return ReadStepRef{}, false
	}
	ref := &ResultCallRef{}
	if shared := res.cacheSharedResult(); shared != nil {
		ref.ResultID = uint64(shared.id)
	}
	if id, err := res.ID(); err == nil && id != nil && id.IsHandle() {
		if named := id.EngineResultID(); named != ref.ResultID {
			ref.named = sharedResultID(named)
		}
	}
	if resultCallRefID(ref) == 0 && ref.named == 0 {
		return ReadStepRef{}, false
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	place, _, ok := rc.placeLocked(ref)
	return place, ok
}

// StaticReadCheck tells, once work that makes calls has run, whether it read of
// the commit it runs at no more than a module's implementation fixes and the
// workspace's lock. It is for work that no function's record covers, whose
// result other calls are given although no key names what it read, as the
// runtime container of a module's entrypoint is (WithStaticReadCheck).
type StaticReadCheck struct {
	rc *ReadCollector
}

// WithStaticReadCheck is ctx with a collector of the calls made directly under
// it, which the check reads afterwards (OnlyStaticAndWorkspaceLock). The
// collector has no input that carries the commit: what it collects is what
// the work reads through the handles it selects, as a function's does.
//
// The lock is told apart by one answer for every workspace. The check asks
// only whether the lock was read. Which lock it was is for the function that is
// given the result to say.
func WithStaticReadCheck(ctx context.Context, field string) (context.Context, *StaticReadCheck) {
	call := &ReadPlanCall{
		BaseSelfDigest:        digest.FromString(field),
		WorkspaceLockIdentity: func(context.Context) (string, error) { return "workspace-lock", nil },
		WorkspaceLockPin:      func(context.Context, string) (string, bool, error) { return "", false, nil },
	}
	rc := newReadCollector(&CallRequest{ResultCall: &ResultCall{Field: field}}, "", call, nil, nil, nil)
	rc.commitOnly = true
	return ContextWithReadCollector(ctx, rc), &StaticReadCheck{rc: rc}
}

// OnlyStaticAndWorkspaceLock ends the check, which cannot be asked again, and
// reports whether the work whose result is res read nothing but the fields a
// module's implementation fixes (ReadMetadata.StaticImplementationField) and
// the workspace's lock. It reports false when the work read what a plan would
// check at another commit, or what no plan can, or when its result carries the
// commit. A plan keeps the steps that return an answer, run a module function
// or are needed by one, so a derivation from a static field that nothing reads
// an answer of is no read.
func (c *StaticReadCheck) OnlyStaticAndWorkspaceLock(res AnyResult) bool {
	var returned sharedResultID
	if res != nil {
		if shared := res.cacheSharedResult(); shared != nil {
			returned = shared.id
		}
	}
	steps, _, _, unrecorded := c.rc.finish(returned, ReadReturn{Reusable: true})
	if unrecorded.code != "" {
		slog.Debug("a read of the commit that no plan can check ends the static read check",
			"field", c.rc.field, "code", unrecorded.code, "call", unrecorded.call, "detail", unrecorded.detail)
		return false
	}
	for _, step := range steps {
		if step.Kind != ReadStepWorkspaceLock {
			slog.Debug("a read of the commit beyond the implementation and the workspace lock ends the static read check",
				"field", c.rc.field, "step", step.Field)
			return false
		}
	}
	return true
}

// beginReadRecord asks the field's hook about a call that is about to run,
// and returns the collector for the function it runs, or nil, with why, for a
// call that can leave no record. Nothing here fails the call.
func (c *Cache) beginReadRecord(ctx context.Context, req *CallRequest, request digest.Digest, identity requestIdentity) (*ReadCollector, readUnrecorded) {
	// What the hook selects to answer is the cache's planning of this call,
	// not a read of the function above it.
	call, err := req.ReadMetadata.PlanHook.Prepare(WithoutReadState(ctx), req)
	if err != nil {
		slog.Warn("a module function's call leaves no read record: its hook failed", "field", req.Field, "err", err)
		return nil, readUnrecorded{code: ReadUnrecordedHookFailed}
	}
	if call == nil || call.BaseSelfDigest == "" || call.OnlyWorld && req.TTL > 0 {
		return nil, readUnrecorded{code: ReadUnrecordedHookDeclined}
	}
	notKeyable := func() (*ReadCollector, readUnrecorded) {
		return nil, readUnrecorded{code: ReadUnrecordedInputsNotKeyable}
	}
	resultID := func(res AnyResult) sharedResultID {
		if res == nil {
			return 0
		}
		if shared := res.cacheSharedResult(); shared != nil {
			return shared.id
		}
		return 0
	}
	slots := make([]sharedResultID, 0, len(call.Slots))
	for _, slot := range call.Slots {
		id := resultID(slot)
		if id == 0 {
			slog.Warn("a module function's call leaves no read record: one of its inputs has no entry", "field", req.Field)
			return notKeyable()
		}
		slots = append(slots, id)
	}
	inputs := make([]sharedResultID, len(call.NonRevInputs))
	nonRev := make([]string, len(call.NonRevInputs))
	for i, input := range call.NonRevInputs {
		inputs[i] = resultID(input.Result)
		switch {
		case input.Digest != "":
			nonRev[i] = input.Digest.String()
		case inputs[i] != 0:
			answer, err := c.readAnswer(ctx, input.Result)
			if err != nil {
				slog.Warn("a module function's call leaves no read record: one of its inputs has no answer", "field", req.Field, "err", err)
				return notKeyable()
			}
			nonRev[i] = answer
		default:
			slog.Warn("a module function's call leaves no read record: one of its inputs is neither a result nor a digest", "field", req.Field)
			return notKeyable()
		}
	}
	rc := newReadCollector(req, request, call, slots, inputs, nonRev)
	if rc == nil {
		return notKeyable()
	}
	rc.sameKey = sameCallKey(identity)
	rc.commitOnly = req.TTL > 0
	// The function was given each reference of its call by an ID, which names
	// a number that may differ from the one the reference resolved to, and a
	// slot is found by either.
	for _, ref := range callRefs(req) {
		if ref.named != 0 && !rc.nameAs(ref.named, resultCallRefID(ref)) {
			slog.Debug("a module function's call leaves no read record: a number its inputs were named by is another input's", "field", req.Field)
			return notKeyable()
		}
	}
	return rc, readUnrecorded{}
}

// callRefs are the references of a call's inputs: its receiver, the module of
// its field, and the results its arguments and implicit inputs refer to.
func callRefs(req *CallRequest) []*ResultCallRef {
	var refs []*ResultCallRef
	add := func(ref *ResultCallRef) bool {
		if ref != nil {
			refs = append(refs, ref)
		}
		return false
	}
	add(req.Receiver)
	if req.Module != nil {
		add(req.Module.ResultRef)
	}
	for _, args := range [][]*ResultCallArg{req.AuthoredArgs, req.Args, req.ImplicitInputs} {
		for _, arg := range args {
			if arg != nil {
				literalRefers(arg.Value, add)
			}
		}
	}
	return refs
}

// nameAs makes the number an ID named stand for the slot that the result it
// resolved to is. It reports false when the number is another slot's, or an
// input's, already, which the collector cannot tell from this one. An input
// needs no number of its own: it is found by the number of the result it
// resolved to, and the record is keyed by its answer, so missing it costs a
// recipe in a plan, and never a wrong answer.
func (rc *ReadCollector) nameAs(named, resolved sharedResultID) bool {
	if named == 0 || named == resolved {
		return true
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	place, ok := rc.refs[resolved]
	if !ok {
		return true
	}
	if prev, taken := rc.refs[named]; taken && prev != place {
		return false
	}
	if _, taken := rc.inputs[named]; taken {
		return false
	}
	rc.refs[named] = place
	return true
}

// finishReadWork is what the publication of a call's result does of what it
// read, once the result is indexed: it indexes the record of the function it ran, or the
// one that answered it (serveFromReads), and notes on oc why the call has no
// record when it has none, or the records to report with the call when the
// call returned the entry of another call (readReports). It fails nothing.
func (c *Cache) finishReadWork(ctx context.Context, oc *ongoingCall) {
	if oc.res == nil {
		return
	}
	rc := oc.readCollector
	switch {
	case rc == nil:
	case oc.overMixed:
		// What the function computed over a mixed run is its session's own,
		// which no call of another session is given.
		slog.Debug("a module function's call leaves no read record: it computed over a mixed run", "field", rc.field)
		oc.readUnrecorded = readUnrecorded{code: ReadUnrecordedBoundToSession}
	case oc.adopted:
		// The function that ran lost the race for the entry, which holds
		// another run's value: what this one read says nothing of that value.
		// The records the entry has stay.
		oc.readUnrecorded = readUnrecorded{code: ReadUnrecordedAdopted}
	case oc.readServed != nil:
		served := oc.readServed
		oc.readUnrecorded, oc.readReports, oc.readPlansEvicted = c.indexReadRecord(ctx, rc, served.key, oc.res, served.plan, [][]string{served.answers}, served.ret, oc.madeEntry, oc.expiresAtUnix)
	case rc.call.OnlyWorld && oc.facts.worldReads() == 0:
		// The call's own key says all that the result was made of.
		oc.readUnrecorded = readUnrecorded{code: ReadUnrecordedHookDeclined}
	case oc.facts.alone.Load():
		// A record answers a call at another commit with its target, a result
		// that no call may reuse when the function declined reuse of it. The
		// mark is the call's, and not the target's: a result the cache already
		// held, which the call returned, is not marked, and is the target.
		// It is so by itself, or by a call it made, which the collector named.
		slog.Debug("a module function's call leaves no read record: its call declined reuse", "field", rc.field)
		oc.readUnrecorded = rc.end(ReadUnrecordedReuseDeclined, "the function's call declined reuse")
	default:
		oc.readUnrecorded, oc.readReports, oc.readPlansEvicted = c.finishReadRecord(ctx, rc, oc.res, oc.madeEntry, oc.expiresAtUnix)
	}
}

// hasReadRecord reports whether the cache keeps a record of what the function that the call
// ran read, or of what the call was answered by, which can answer a later call: any that
// reads the same, or the same call alone.
func (oc *ongoingCall) hasReadRecord() bool {
	return oc.readCollector != nil && (oc.readUnrecorded.code == "" || oc.readUnrecorded.sameCall)
}

// noteReadOutcome says on ev what a shared call came to of the reads of its
// function. It is every waiter's that has a span, whichever session it is of,
// since the waiter that ran the call may have none: the record the call made or
// was answered by, and whether a record answered it. Of identical calls in a
// session only one has a span, and it may be the one that joined. It reads what
// the run set before it woke its waiters.
func (c *Cache) noteReadOutcome(ev *CacheDecision, oc *ongoingCall) {
	// What binds the call to the entry goes first: it answers the call whatever changed
	// that its function read.
	reports := oc.readReports
	if oc.bindingReport != nil {
		reports = append([]*callReadReport{oc.bindingReport}, reports...)
	}
	c.noteReadReports(ev, reports...)
	if oc.hasReadRecord() && len(oc.readReports) == 0 {
		// The entry has the record of the call.
		ev.ReuseRecorded = ev.ReuseRecorded || oc.scoped || oc.bound
	}
	if oc.readHit {
		// The call was answered by a record of another commit's, and nothing
		// ran for it: a hit, found by what it read, on an entry that came from
		// where its target did.
		ev.Outcome = CacheOutcomeHit
		ev.HitRoute = CacheHitRouteReadRecord
		ev.setHitOrigin(oc.readServed.origin)
	}
}

// noteReadReports says on ev the records that the call reports with the entry it returned,
// the most useful first, and that they answer a later call if it reports any.
func (c *Cache) noteReadReports(ev *CacheDecision, reports ...*callReadReport) {
	if len(reports) == 0 {
		return
	}
	ev.CallReads, ev.CallReadsOmittedBytes = c.encodeCallReads(reports)
	ev.ReuseRecorded = ev.CallReads != ""
}

// finishReadRecord indexes the record of the function that returned target:
// as the term of the target, what the function read and the answers it got. It
// says why there is none when there is none, and returns the record to report
// with the call when the call returned the entry of another call
// (indexReadRecord), and how many plans the bound evicted to index it. made is
// whether the call made the value of target. The record answers calls until
// expiresAtUnix (0: for good). A function that looked up what its workspace's lock doesn't
// pin has two of them (ReadCollector.finish).
func (c *Cache) finishReadRecord(ctx context.Context, rc *ReadCollector, target *sharedResult, made bool, expiresAtUnix int64) (readUnrecorded, []*callReadReport, int) {
	if target.boundSession != "" {
		// A value bound to its session is that session's own outcome, which no
		// call of another session is given.
		slog.Debug("a module function's call leaves no read record: its result is bound to its session", "field", rc.field)
		return readUnrecorded{code: ReadUnrecordedBoundToSession}, nil, 0
	}
	ret, err := rc.hook.Returned(ctx, Result[Typed]{shared: target}, rc.holdsCommit, rc.placeOf)
	if err != nil {
		slog.Warn("a module function's call leaves no read record for another commit: its hook failed", "field", rc.field, "err", err)
		rc.narrow(ReadUnrecordedHookCannotReturn, "the hook cannot say whether the returned value can be given again", "")
		ret = ReadReturn{}
	}
	if deref, ok := (Result[Typed]{shared: target}).DerefValue(); ok && rc.holdsCommit(deref) {
		// The function returned a nullable result that holds one that carries
		// the commit: its own result stands for it.
		ret = ReadReturn{}
	}
	steps, records, ret, narrowed := rc.finish(target.id, ret)
	key := rc.key
	if narrowed.code != "" {
		slog.Debug("a module function's call leaves no read record", "field", rc.field, "reason", narrowed.detail, "but for the same call", narrowed.sameCall)
		if !narrowed.sameCall {
			return narrowed, nil, 0
		}
		key = rc.sameKey
	}
	plan, err := NewReadPlan(steps, c.readRefDigest)
	if err != nil {
		slog.Debug("a module function's call leaves no read record: its plan cannot be made", "field", rc.field, "err", err)
		code := ReadUnrecordedPlanUnmakeable
		if errors.Is(err, ErrReadPlanTooLarge) {
			code = ReadUnrecordedPlanTooLarge
		}
		return readUnrecorded{code: code}, nil, 0
	}
	unrecorded, reports, evicted := c.indexReadRecord(ctx, rc, key, target, plan, records, ret, made, expiresAtUnix)
	if unrecorded.code == "" {
		unrecorded = narrowed
	}
	return unrecorded, reports, evicted
}

// indexReadRecord indexes target as the result of a call of the collector's
// function that read by plan and got the answers of each of records, a digest for each
// frontier step. key is that of the calls it can answer. The classes are taken in the hold of the graph lock that indexes them.
// It says why there is no record when the cache kept none. A call that
// returned the entry of another call has records the entry doesn't carry: they
// are the call's, and are returned copied (callReadReport), to be reported with
// the call. A call whose record is the entry's own (it made the entry, or
// another commit's call did, which this call's record equals) reports none, and
// so does one whose request is the entry's recipe (encodeCallReads). It says
// how many plans the base's bound evicted for the records, which the call
// reports: a plan the call's displaced, or the call's own when the
// bound would not keep it. The records answer calls until expiresAtUnix (0: for
// good).
func (c *Cache) indexReadRecord(ctx context.Context, rc *ReadCollector, key readKey, target *sharedResult, plan *ReadPlan, records [][]string, ret ReadReturn, made bool, expiresAtUnix int64) (_ readUnrecorded, reports []*callReadReport, evicted int) {
	c.lockGraphFor(ctx, workPublication)
	defer c.egraphMu.Unlock()
	if c.resultsByID[target.id] != target {
		return readUnrecorded{code: ReadUnrecordedNotKept}, nil, 0
	}
	pin := c.pinDigestsLocked(ctx, slices.Concat(key.inputs, slices.Concat(records...)))
	defer c.unpinLocked(pin)
	classes := c.graph.Pinned(pin, nil)
	nonRev, answers := classes[:len(key.inputs)], classes[len(key.inputs):]
	var madeFor uint64
	if made {
		madeFor = hashOfCall(rc.request)
	}
	kept := false
	for _, record := range records {
		term, displaced, err := c.indexReadRecordLocked(ReadRecord{
			BaseSelfDigest:   key.base,
			Plan:             plan,
			NonRevInputEqIDs: nonRev,
			AnswerEqIDs:      answers[:len(record)],
			Return:           ret,
			OwnCall:          made,
			ExpiresAtUnix:    expiresAtUnix,
			madeFor:          madeFor,
		}, target, time.Now().UnixNano())
		answers, evicted = answers[len(record):], evicted+displaced
		if err != nil {
			slog.Warn("a module function's call leaves no read record: its record was refused", "field", rc.field, "err", err)
			return readUnrecorded{code: ReadUnrecordedRecordRefused}, nil, evicted
		}
		if term == nil {
			continue
		}
		kept = true
		if !term.ownCall {
			reports = append(reports, &callReadReport{
				read:    c.captureReadTermLocked(term, c.clockNow().Unix()),
				request: rc.request,
				entry:   target.loadResultCall(),
			})
		}
	}
	if !kept {
		return readUnrecorded{code: ReadUnrecordedNotKept}, nil, evicted
	}
	return readUnrecorded{}, reports, evicted
}
