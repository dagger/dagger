package dagql

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/slog"
)

// What a run reads of its world.
//
// The key of a call names its inputs, and a result is reused wherever the key is
// met again. That holds only while the resolver reads nothing else. It can read
// more: the commit a Git branch is at, a file of the client's host, the workspace
// its caller bound. Those are the world of the call (executionScope), and what
// the resolver reads of it is noted on the facts of its run
// (runFacts.observe), by kind (worldReads).
//
// A read is noted where it is made, on the run whose resolver makes it: by the
// call of a field that says it reads the world (ReadMetadata.World), and by the
// engine's own reads that no field says (MarkExternalRead). It then goes up, from
// each run to the run that made the call, since a result that comes from another
// is good only as far as that one is. It stops where the call speaks for itself:
// at one whose field says what it is to its caller, which may be nothing, and at
// one with a TTL, whose author said how long its result stands.
//
// A read is one of the world only for a call whose key doesn't fix it. A call
// that isn't keyed to its session says, by that, that its inputs decide what it
// returns, so a file read from a workspace that holds its own content is no read
// of the world, and one read from a workspace on a host is.

// worldReads are the kinds of what a run read of its world, as bits.
type worldReads uint32

const (
	// readExternal is a read of what is outside the engine and can change at any
	// time, as a Git branch does.
	readExternal worldReads = 1 << iota
	// readBinding is a read of the workspace that the run's context binds, or its
	// client is at: what the run is given beside its inputs. The work that binds a
	// workspace covers it (WithWorkspaceBound).
	readBinding
	// readHost goes with a read of a client of the session, such as of a file on its
	// host, which the session itself can change: an export writes there.
	readHost
	// readUnverifiable goes with a read that no later call can make again to
	// compare what it returned.
	readUnverifiable
	// readPerCall is a read that has another answer for each call that makes it, as
	// the time does.
	readPerCall
	// readStandsAlone is that no other call may be answered with the result
	// (DeclineReuse), or with one that it was made from.
	readStandsAlone
	// readLock is a read of the lock of the workspace that the run's client is at,
	// which says what a lookup returns, or doesn't yet (MarkWorkspaceLockRead). A plan
	// compares it by a step of its own (ReadStepWorkspaceLock).
	readLock
)

var worldReadNames = []string{"external", "binding", "host", "unverifiable", "per-call", "stands-alone", "lock"}

func (r worldReads) String() string {
	var names []string
	for i, name := range worldReadNames {
		if r&(1<<i) != 0 {
			names = append(names, name)
		}
	}
	return strings.Join(names, ",")
}

// WorldRole is what a field says that a call of it tells the run which makes the
// call, of the world outside that run's key. It says something only of a call that
// is keyed to its session, or not cached: any other call's inputs decide what it
// returns, and what its resolver reads beside them is the caller's to know, as it
// is under WorldInherited.
type WorldRole uint8

const (
	// WorldUndeclared is a field that says nothing. A call of it is taken for one
	// of a WorldUnverifiable field, the safe reading. A test of the core schema
	// keeps core's fields from being it.
	WorldUndeclared WorldRole = iota
	// WorldNeutral is a field whose call tells its caller nothing, whatever its
	// resolver reads: it hands authority on or routes a request, as a secret, a
	// socket and a registry login do, it changes something for its own sake, as a
	// publish does, or it only reads its receiver. That the workspace's lock pins what
	// it looks up is told all the same.
	WorldNeutral
	// WorldInherited is a field whose call reads what the calls its resolver makes
	// read, and nothing else, as one that runs module functions does.
	WorldInherited
	// WorldExternal is a field that reads what is outside the engine, with no side
	// effect, so that a later call can make the read again and compare.
	WorldExternal
	// WorldUnverifiable is a field that reads what is outside the engine and can't
	// be compared: it has another answer each time, or only its caller's own
	// client can read it.
	WorldUnverifiable
	// WorldByPolicy is a field whose author said how often it runs, and not what it
	// reads, as a module function's does with a cache policy. A call of it is taken
	// for one of a WorldUnverifiable field, and reads what the calls its resolver
	// makes read as well.
	WorldByPolicy
)

// worldRole is the role of the field: the one it declares, or the one that what
// it declares of its caller's commit implies.
func (m ReadMetadata) worldRole() WorldRole {
	switch {
	case m.World != WorldUndeclared:
		return m.World
	case m.CallIdentity, m.StaticImplementationField:
		return WorldNeutral
	case m.PinCaller, m.ClientEffect, m.HandleIdentity:
		return WorldInherited
	case m.AmbientHandle, m.PassthroughHandle:
		// a handle to what can change: it is read through what it returns
		return WorldExternal
	default:
		return WorldUndeclared
	}
}

// DeclaresWorld reports whether the field says what a call of it tells its caller
// of the world (WorldRole).
func (m ReadMetadata) DeclaresWorld() bool {
	return m.worldRole() != WorldUndeclared
}

// worldReads is what a call of the field reads of the world by what the field
// says, whatever its resolver goes on to read. The request is as the field's hooks
// left it.
func (spec *FieldSpec) worldReads(req *CallRequest) worldReads {
	if req.TTL > 0 || !req.DoNotCache && !req.SessionBound() {
		return 0
	}
	var reads worldReads
	switch spec.ReadMetadata.worldRole() {
	case WorldNeutral, WorldInherited:
		return 0
	case WorldExternal:
		if spec.ReadMetadata.AmbientHandle {
			// The handle is the one the context gives, whichever call asks for it.
			return readBinding
		}
		reads = readExternal
		if req.DoNotCache {
			// Only a call with a key of its own is made again as a step.
			reads |= readUnverifiable
		}
	default:
		reads = readExternal | readUnverifiable
		if req.DoNotCache {
			reads |= readPerCall
		}
	}
	if req.keyedToClient() {
		reads |= readHost
	}
	if spec.keyedPerCall(req) {
		reads |= readUnverifiable | readPerCall
	}
	return reads
}

// keyedToClient reports whether the request has a key of its client's
// (PerClientInput): it reads what that client has.
func (req *CallRequest) keyedToClient() bool {
	return slices.ContainsFunc(req.ImplicitInputs, func(input *ResultCallArg) bool {
		return input != nil && (input.Name == PerClientInput.Name || strings.HasPrefix(input.Name, requestedCacheInputPrefix))
	})
}

// keyedPerCall reports whether the request, as the field's hooks left it, has a
// key that no other call has.
func (spec *FieldSpec) keyedPerCall(req *CallRequest) bool {
	if slices.ContainsFunc(req.ImplicitInputs, func(input *ResultCallArg) bool {
		return input != nil && input.Name == PerCallInput.Name
	}) {
		return true
	}
	return slices.ContainsFunc(spec.ReevaluateArgs(), func(name string) bool {
		arg := req.Arg(name)
		return arg != nil && arg.Value != nil && arg.Value.Kind == ResultCallLiteralKindBool && arg.Value.BoolValue
	})
}

// worldNotes is where the work under a context notes what it reads of the world:
// the run it is work of. The zero value notes nothing, as for work that is no
// run's (WithoutReadState).
type worldNotes struct {
	run *runFacts
	// call is set for the work of a call that a function makes itself, beside a run
	// of its own: its planning, and its resolver when it is not cached. What that
	// work reads is in the plan of the function if the call is a step of it, which
	// is known when the call ends (GetOrInitCall), so it is kept there until then.
	call *readMarks
	// given is what the work reads that is no read of the run's, as the run gave it to
	// the work or its key names it: the workspace that is bound (WithWorkspaceBound),
	// or the workspace's lock (WithWorkspaceLockKeyed).
	given worldReads
	// spokenFor is whether the work is that of a call which isn't cached and whose
	// field speaks for it: of what it does, only the use of a result that stands
	// alone is the run's, and the read of the workspace's lock.
	spokenFor bool
	// leftOut is what of the work's reads the run says is nothing to its result
	// (WithoutWorldReads, WithRepeatableReads, WithKeyedReads, WithFreshReads).
	leftOut worldReads
}

// ofRun is what of the reads of the work are the run's: none that the run gave the
// work. A run that leaves out what its work reads said so of what the work returns.
// So a call that failed is noted as if nothing was left out: the run can have come to
// its result for that. A read that is made again with the run's own call is, failed or
// not.
func (n worldNotes) ofRun(reads worldReads, failed bool) worldReads {
	reads &^= n.given
	if n.spokenFor {
		reads &= readStandsAlone | readLock
	}
	if failed && n.leftOut&readExternal != 0 {
		return reads
	}
	return reads &^ n.leftOut
}

// observe notes on the run that the work under ctx reads what the reads say, or is
// about to: by itself, or by a call of the field that by names, which then failed or
// didn't.
func (n worldNotes) observe(ctx context.Context, reads worldReads, failed bool, by string) {
	reads &^= n.given
	if n.run == nil || reads == 0 {
		return
	}
	if reads&readExternal != 0 {
		n.run.externalReads.Add(1)
	}
	if reads&readBinding != 0 {
		n.run.bindingReads.Add(1)
	}
	if reads&readLock != 0 {
		n.run.lockReads.Add(1)
	}
	if first := n.run.observe(n.ofRun(reads, failed)); first != 0 {
		slog.Debug("a run read its world", "caller", CallerRecipe(ctx), "by", by, "reads", first.String())
	}
}

// expireBy notes that a call gave the work a result, or a failure, that stands until
// the Unix time at (0: for good). The run's result stands no longer than what it was
// made from, unless that says nothing of it (ofRun).
func (n worldNotes) expireBy(at int64, failed bool) {
	if n.run == nil || n.spokenFor || !failed && n.leftOut&readExternal != 0 {
		return
	}
	n.run.callsExpireAt.lower(at)
}

// count is how many reads of the world the run has made so far.
func (n worldNotes) count() worldReadCount {
	if n.run == nil {
		return worldReadCount{}
	}
	return n.run.worldReadCount()
}

// worldReadCount is how many reads of the world a run has made, those that it left
// out included. What a run failed for can be any of them. The count tells which
// work of the run read something, where the kinds that the run has read can't: it
// may have read the same kind before. Work that the run does at the same time counts
// as well, which is the safe reading.
type worldReadCount struct {
	external, binding, lock uint32
}

// since is the kinds of what was read after before was counted.
func (n worldReadCount) since(before worldReadCount) (reads worldReads) {
	if n.external != before.external {
		reads |= readExternal
	}
	if n.binding != before.binding {
		reads |= readBinding
	}
	if n.lock != before.lock {
		reads |= readLock
	}
	return reads
}

// setWorldReads says on req, a call of the field made under ctx, what it reads of the
// world by itself, or that it reads back the work of the run that makes it.
func (spec *FieldSpec) setWorldReads(ctx context.Context, req *CallRequest) {
	if req.ownWork = spec.OwnWork != nil && spec.OwnWork(ctx); !req.ownWork {
		req.worldReads = spec.worldReads(req)
	}
}

// markWorldRead notes what the work under ctx reads itself, and not by a call.
func markWorldRead(ctx context.Context, reads worldReads) {
	st := readStateFrom(ctx)
	st.world.observe(ctx, reads, false, "")
	st.unplanned(reads, false, "")
}

// unplanned notes that the work read what the reads say, and that no step of a plan
// is a call that reads it again, unless the work is that of a step itself. The
// function whose work it is has no record then: a plan would answer another call
// without the read. It can have one if that is of the workspace's lock, which the plan
// has a step for (recordRead). call is the call that read it, if one did, and failed is
// whether it did that.
func (st readState) unplanned(reads worldReads, failed bool, call string) {
	reads = st.world.ofRun(reads, failed) &^ (readStandsAlone | readLock)
	switch {
	case st.world.run == nil || reads == 0:
	case st.world.call != nil:
		st.world.call.world.Or(uint32(reads))
	case st.collector != nil && !st.collector.commitOnly:
		st.collector.pin(ReadUnrecordedWorldRead, "a read of the world that no step makes again: "+reads.String(), call)
	}
}

// speaksForWorld is whether the call's field says itself what the call is to its
// caller, whatever its resolver read. That a result stands alone is not the
// field's to say, nor that a lock pins what the call looked up.
func (req *CallRequest) speaksForWorld() bool {
	switch req.ReadMetadata.worldRole() {
	case WorldNeutral:
		return true
	case WorldByPolicy:
		return false
	default:
		return req.worldReads != 0
	}
}

// worldReadsOf is what a call that ended tells the run that made it, beside what
// its field said when it was made (CallRequest.worldReads): what its own run read,
// or the run of the session whose result it was answered with (sessionReads),
// unless the call speaks for that, and whether its result stands alone
// (DeclineReuse).
//
// Nothing speaks for a failure: it is no result, so no TTL keeps it, and the field
// or the run that left a read out said so of what it returns. For the run that
// catches it, the failure of a call that read the world is an answer that nothing
// compares. A call that reads back the run's own work tells it nothing either way
// (Field.ReadsOwnWork).
func (cr *callReads) worldReadsOf(req *CallRequest, failed bool) worldReads {
	reads := cr.world
	switch {
	case req.ownWork:
		reads &= readStandsAlone
	case failed:
		// What the field says is noted again: a run that leaves it out of what a
		// result tells it does not leave it out of what a failure does.
		reads |= cr.failedAfter | req.worldReads
		if reads&(readExternal|readBinding|readLock) != 0 {
			reads |= readUnverifiable
		}
	case req.TTL > 0:
		reads &= readStandsAlone
	case req.speaksForWorld():
		reads &= readStandsAlone | readLock
	}
	return reads
}

// expiresAtFor is when the outcome of a call that ended stops standing for the run
// that made it (0: never). What a WorldNeutral field returns is decided by its
// inputs, and what a run did itself is there as long as the run is.
func (cr *callReads) expiresAtFor(req *CallRequest, failed bool) int64 {
	if req.ownWork || !failed && req.ReadMetadata.worldRole() == WorldNeutral {
		return 0
	}
	return cr.expiresAtUnix
}

// runReads are what a run read of its world, and of the lock of its workspace, which is
// a part of that.
type runReads struct {
	world worldReads
	lock  commitReads
}

// sessionReads are what the runs of the calls keyed to one session read of the
// world. A later call of the session that the result of such a run answers did the
// same reads, and tells its caller so (callReads.worldReadsOf).
//
// They are not kept on the result. It can be an entry that calls of other keys
// return as well, in this session and others, and that read nothing.
type sessionReads struct {
	mu      sync.Mutex
	dropped bool
	// byKey are the reads by the key of the call. byEntry are those of all the runs
	// that returned an entry, for a call whose own key never ran in the session and
	// that the entry answers for the inputs it takes.
	byKey   map[digest.Digest]runReads
	byEntry map[sharedResultID]runReads
}

// keep notes the reads of the run of the key's call, which returned res. That there
// are none is noted too, since another call that returns res can have some. That the
// result of one call stands alone is nothing to the others.
func (s *sessionReads) keep(key digest.Digest, res *sharedResult, reads runReads) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dropped {
		return
	}
	if s.byKey == nil {
		s.byKey = make(map[digest.Digest]runReads)
		s.byEntry = make(map[sharedResultID]runReads)
	}
	s.byKey[key] = reads
	if ofEntry := reads.world &^ readStandsAlone; ofEntry != 0 {
		had := s.byEntry[res.id]
		s.byEntry[res.id] = runReads{world: had.world | ofEntry, lock: had.lock.and(reads.lock)}
	}
}

// of is what a call of the session with the key, which res answers, read.
func (s *sessionReads) of(key digest.Digest, res *sharedResult) runReads {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reads, ran := s.byKey[key]; ran {
		return reads
	}
	return s.byEntry[res.id]
}

// drop ends the session's.
func (s *sessionReads) drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropped, s.byKey, s.byEntry = true, nil, nil
}

// MarkExternalRead notes that the work under ctx reads what is outside the
// engine and can change while the call's key stays the same. The engine calls it
// where it makes such a read, so that a call whose field doesn't say so is known
// for what it did.
//
// It must be called with the context of the resolver that makes the read, and
// does nothing for work that is no resolver's.
func MarkExternalRead(ctx context.Context) {
	markWorldRead(ctx, readExternal)
}

// MarkHostRead is MarkExternalRead for a read of what a client of the session has, as
// a file on its host.
func MarkHostRead(ctx context.Context) {
	markWorldRead(ctx, readExternal|readHost)
}

// MarkUnverifiableRead is MarkExternalRead for a read that no later call can make
// again to compare, as one that needs what only this caller has.
func MarkUnverifiableRead(ctx context.Context) {
	markWorldRead(ctx, readExternal|readUnverifiable)
}

// MarkLiveRead is MarkExternalRead for a read whose caller asked for what is there
// now, which no earlier answer stands in for, not even one of its session.
func MarkLiveRead(ctx context.Context) {
	markWorldRead(ctx, readExternal|readUnverifiable|readPerCall)
}

// MarkBindingRead notes that the work under ctx read the workspace that the
// context binds, or that its client is at, which the call's key doesn't name. It
// is a read of the commit the caller runs at as well (MarkAmbientRevision).
func MarkBindingRead(ctx context.Context) {
	MarkAmbientRevision(ctx)
	markWorldRead(ctx, readBinding)
}

// WithWorkspaceBound is ctx for work that is given its workspace by the resolver
// that runs under ctx, if bound: the resolver knows it from what it read itself,
// so what the work reads of the binding is no read of the resolver's world. With
// bound false, the work finds the workspace it would find without the resolver.
func WithWorkspaceBound(ctx context.Context, bound bool) context.Context {
	return withWorldReadsGiven(ctx, readBinding, bound)
}

// WithWorkspaceLockKeyed is ctx for work of a run whose key names the lock of the
// workspace, so that what the lock pins is no read of the run's.
func WithWorkspaceLockKeyed(ctx context.Context) context.Context {
	return withWorldReadsGiven(ctx, readLock, true)
}

func withWorldReadsGiven(ctx context.Context, reads worldReads, given bool) context.Context {
	st := readStateFrom(ctx)
	if st.world.run == nil || (st.world.given&reads != 0) == given {
		return ctx
	}
	st.world.given ^= reads
	return withReadState(ctx, st)
}

// WithRepeatableReads is ctx for work whose reads the run makes for the call it is
// of, as a workspace reads the host that it is on: a later call can't make one of
// them again by itself, but it reads the same by making the run's call again. That
// holds for a read that fails and that the run makes do without: the run's call
// finds it out again.
func WithRepeatableReads(ctx context.Context) context.Context {
	return withReadsLeftOut(ctx, readUnverifiable)
}

// WithKeyedReads is WithRepeatableReads for work that finds what goes into the key of a
// call, as the files that a function is given by default. Each call is planned for itself,
// so even what is read once more for each is read again by a later call. For the run that
// makes the call, it is a read of the host like any other of its session.
func WithKeyedReads(ctx context.Context) context.Context {
	return withReadsLeftOut(ctx, readUnverifiable|readPerCall)
}

// WithFreshReads is ctx for work that asks what the host has now (MarkLiveRead) only so
// that nothing the session read before stands in for it, as the load of a module's source
// does. The run that the work is of has read the host then, like any run that reads it:
// a later call that has its key and its world needn't read it once more.
func WithFreshReads(ctx context.Context) context.Context {
	return withReadsLeftOut(ctx, readPerCall)
}

// WithoutWorldReads is ctx for work of a run whose reads of the world say nothing
// of the run's result: they decide only whether the run may go on, as listing a
// remote does to check access to it, or the run's key names what they return. A call
// among them that fails says something all the same, and so does a result that
// stands alone.
// So do the reads of the commit that a plan is made of, which WithoutReadState
// leaves out.
func WithoutWorldReads(ctx context.Context) context.Context {
	return withReadsLeftOut(ctx, ^readStandsAlone)
}

func withReadsLeftOut(ctx context.Context, reads worldReads) context.Context {
	st := readStateFrom(ctx)
	if st.world.run == nil || st.world.leftOut&reads == reads {
		return ctx
	}
	st.world.leftOut |= reads
	return withReadState(ctx, st)
}
