package dagql

import (
	"context"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

// CacheOutcome is what the cache decided for one call. The values are the
// telemetryattrs.CacheOutcome* wire tokens.
type CacheOutcome string

const (
	CacheOutcomeHit      CacheOutcome = telemetryattrs.CacheOutcomeHit
	CacheOutcomeExecuted CacheOutcome = telemetryattrs.CacheOutcomeExecuted
	CacheOutcomeJoined   CacheOutcome = telemetryattrs.CacheOutcomeJoined
	CacheOutcomeUncached CacheOutcome = telemetryattrs.CacheOutcomeUncached
)

// CacheHitRoute is how a cache hit was found. The values are the
// telemetryattrs.CacheHitRoute* wire tokens.
type CacheHitRoute string

const (
	CacheHitRouteRecipe     CacheHitRoute = telemetryattrs.CacheHitRouteRecipe
	CacheHitRouteDigest     CacheHitRoute = telemetryattrs.CacheHitRouteDigest
	CacheHitRouteStructural CacheHitRoute = telemetryattrs.CacheHitRouteStructural
	CacheHitRouteReadRecord CacheHitRoute = telemetryattrs.CacheHitRouteReadRecord
	CacheHitRouteScope      CacheHitRoute = telemetryattrs.CacheHitRouteScope
)

// CacheDecision is the per-invocation cache-evidence carrier: a plain record of
// the decision facts for one GetOrInitCall invocation, filled by dagql along
// the existing control flow and consumed by core.AroundFunc's completion
// callback, which maps it onto the caller's already-existing span as the
// dagger.io/cache.* attribute vocabulary (engine/telemetryattrs).
//
// Ownership: core allocates it onto CallRequest.CacheEvidence exactly when the
// call's span records and the call is not ProfileSkip-classified; dagql only
// ever fills a non-nil carrier (nil means "record nothing" and costs nothing).
// Every write happens on the invoking goroutine with values already in hand —
// the carrier adds no locking and never alters any cache decision. Population
// is best-effort: a fact whose derivation fails is dropped, never failing the
// call.
type CacheDecision struct {
	// Outcome is the call's cache outcome. Empty means the invocation never
	// reached a decision (e.g. it errored during validation or identity
	// derivation); nothing is stamped then.
	Outcome CacheOutcome

	// HitRoute is how the hit was found. Set only for Outcome == CacheOutcomeHit.
	HitRoute CacheHitRoute

	// HitFoundOnly records that only a digest that only finds results reached
	// the entry, so the hit taught the cache nothing of the call
	// (Cache.foundOnlyLocked). The remote cache takes none of the call either.
	// Meaningful only for hits.
	HitFoundOnly bool

	// HitRemote records that the value the lookup chose was installed by a
	// Cloud merge (the entry is imported), and HitMergedAtUnixNano when that
	// merge committed, 0 when unknown (after a restart). Meaningful only for
	// hits.
	HitRemote           bool
	HitMergedAtUnixNano int64
	// HitMergedRoute is the route of that merge (MergeRoute), and HitMerge
	// the service's number for it or HitMergedFile its set file; unknown,
	// as HitMergedAtUnixNano, after a restart. HitFirstUse records that the
	// record's payload was still left for its first use as the lookup chose
	// it, so that the hit's decode prepares it, unless a use that raced it
	// did first. Meaningful only for hits.
	HitMergedRoute MergeRoute
	HitMerge       uint64
	HitMergedFile  string
	HitFirstUse    bool

	// ReadPlansChecked and ReadStepsChecked are, for a call of a module
	// function that missed by its own key, how many plans of what the function
	// read at other commits were made again before the function ran or a
	// record answered the call (HitRoute CacheHitRouteReadRecord), and how
	// many steps those made: what a check that fails costs. They, and the
	// facts below up to ReadUnrecordedCall, are the work of the caller that did
	// it, and a caller that joined the call reports none of them. One that compared
	// what the call read with its own (Cache.takeByReads) reports that check.
	ReadPlansChecked int
	ReadStepsChecked int
	// ReadStepsByManifest is how many of those steps were answered by their
	// manifest digest alone (call.ExtraDigestLabelManifest): the cache held no
	// result of the step, and the class of its digest was the answer a record
	// had. A trace tells such a hit from one that was made again on a result.
	ReadStepsByManifest int

	// ReadPlansEvicted is, for a call of a module function whose record was
	// indexed, how many plans the bound on a base's plans for one set of inputs
	// (maxReadPlansPerInputs) evicted for it: the plans it displaced, and its
	// own when the others were used after it. A plan kept for other inputs is
	// never one of them.
	ReadPlansEvicted int

	// ReadUnrecorded is, for a call of a module function that ran, why what
	// it read was not recorded, as one of the fixed codes ReadUnrecorded...:
	// no call of the function at another commit can be answered from this one.
	// ReadUnrecordedCall is the call that ended the function's chance of such a
	// record (Type.field), when a call it made did. Both are "" when one
	// was kept, and for a call that failed. The same call can be answered from this one
	// all the same, where ReuseRecorded says so.
	ReadUnrecorded     string
	ReadUnrecordedCall string

	// CallReads is, for a call that returned the entry of another call, what a later
	// call finds the entry by: what binds the call to it for
	// a time (bindCallLocked), and the records of what the module function it called read,
	// which the call made or was answered by, encoded as dagger.io/cache.call.reads carries
	// them (encodeCallReads), for the remote cache to send with the entry. When they
	// are larger than the attribute may be the last ones are left out, and
	// CallReadsOmittedBytes says what they all compressed to. A caller that joined
	// the call reports it as the caller that ran it does: of identical calls
	// in a session only one has a span, and it may be the one that joined.
	CallReads             string
	CallReadsOmittedBytes int

	// ReuseRecorded is, for a call whose key doesn't say all that its result was made of,
	// or that stands for a shorter time than the entry it returned (CallReport.ReuseDeclined),
	// whether a later call can be answered with the entry all the same: by the record that
	// the entry carries, or that CallReads is. Stamped as dagger.io/cache.reuse_recorded.
	ReuseRecorded bool

	// LookupAtUnixNano is the time the lookup chose its candidates, under
	// egraphMu; 0 when no lookup ran.
	LookupAtUnixNano int64

	// HitLoadedAtUnixNano is when the hit's value was loaded: its payload,
	// and those of the results it references, decoded where they weren't yet
	// (ensurePersistedHitValueLoaded). HitServedAtUnixNano is when the cache
	// handed the hit back, its retention edge and the session's record of it
	// done. With LookupAtUnixNano and the span's start and end they split a
	// hit's own time into its lookup, its load, its serving and the span's
	// end. 0 when not reached. Meaningful only for hits.
	HitLoadedAtUnixNano int64
	HitServedAtUnixNano int64

	// hitLoad gathers what the hit's own work after its lookup waited for,
	// and what its load decoded (HitLoad), from the lookup's choice of the
	// hit on; nil for a call that didn't hit.
	hitLoad *hitLoad

	// MissIncompatibleCandidates records that the lookup's post-expiry
	// candidate set was non-empty but no candidate satisfied this session's
	// resource requirements. Meaningful only for misses (Outcome executed).
	MissIncompatibleCandidates bool

	// MissUnavailableParts records that the lookup passed by a candidate
	// because a part of its value that a demand found no source for is still
	// incomplete, or because the candidate awaits the files of a run
	// (Cache.awaitingFiles): the call runs again to make them. Meaningful only
	// for misses (Outcome executed).
	MissUnavailableParts bool

	// MissSawExpired records that TTL expiry eliminated at least one
	// otherwise-matching result during candidate accumulation. Meaningful only
	// for misses (Outcome executed).
	MissSawExpired bool

	// MissUnknownInputIndex is the index into StructuralInputs of the first
	// input digest that had no equivalence class at lookup time (making the
	// structural lookup impossible), or -1 when every input was known.
	// Meaningful only for misses (Outcome executed).
	MissUnknownInputIndex int

	// MissProducerReleased and MissRequirementsGrew record a serve-time miss:
	// the lookup chose a hit, and serving it failed because its producing
	// session was released before its attachment, or because its
	// session-resource requirements grew past this session's after the
	// choice. Meaningful only for misses (Outcome executed).
	MissProducerReleased bool
	MissRequirementsGrew bool

	// MissExpiredRemote records that a candidate expiry eliminated (see
	// MissSawExpired) was a value a Cloud merge installed, and
	// MissIncompatibleRemote that a session-incompatible candidate (see
	// MissIncompatibleCandidates) was. Meaningful only for misses (Outcome
	// executed). A serve-time miss keeps HitRemote for the hit it chose.
	MissExpiredRemote      bool
	MissIncompatibleRemote bool

	// MissFreshInputs are the indices into StructuralInputs of the inputs
	// whose equivalence class was the input of no term at lookup time, so no
	// term could match: the inputs new to the cache. Recorded when the
	// structural lookup was possible (every input known). Meaningful only for
	// misses (Outcome executed).
	MissFreshInputs []int

	// MissRemoteLookup is what the miss did about asking the remote cache
	// service for the call's value, a value of
	// telemetryattrs.CacheMissRemoteLookupAttr, or "" when it asked nothing: no
	// connection serves lookups, or no other engine can have the call
	// (Cache.noteRemoteMiss). Meaningful only for misses (Outcome executed).
	MissRemoteLookup string

	// Adopted records that the publication this call executed or joined
	// adopted its recipe's live current entry in place of the call's new
	// value; AdoptedRemote that the entry's value came from a Cloud merge,
	// and AdoptedMergedAtUnixNano when that merge committed (0 when unknown).
	Adopted                 bool
	AdoptedRemote           bool
	AdoptedMergedAtUnixNano int64
	// AdoptedMergedRoute is the route of that merge (MergeRoute).
	AdoptedMergedRoute MergeRoute

	// unreported is the cache's list of the entries that took another's run
	// and that no row has named (TakeRunAdoptions).
	unreported *unreportedAdoptions

	// SelfDigest is the engine-derived structural self digest of the call.
	// Empty for CacheOutcomeUncached, whose path skips identity derivation.
	SelfDigest digest.Digest

	// CallKey is the call's K: the call hashed with each input's V. Empty where
	// it is the recipe digest of the call, as for a call over no run, and for
	// CacheOutcomeUncached.
	CallKey digest.Digest

	// StructuralInputs is the exact ordered structural-input digest list used
	// for the equivalence lookup (receiver, reference-valued arguments in
	// order, digest witnesses, module). Nil for CacheOutcomeUncached.
	StructuralInputs []digest.Digest

	// OtherSessionsMatch reports that a session other than the call's own, on
	// this engine or another, can match the call (!onlyItsSessionMatches), and
	// ExtraDigests are the extra digests of the call's request that another
	// cache is told of (transferExtras), nil if it has none. The remote cache
	// keeps such a call on the entry it returned. Both are unset for
	// CacheOutcomeUncached.
	OtherSessionsMatch bool
	ExtraDigests       []call.ExtraDigest

	// PairingDigest is the self digest derived with implicit inputs excluded —
	// the cross-run pairing anchor. Empty for CacheOutcomeUncached.
	PairingDigest digest.Digest

	// Caller is the recipe digest of the nearest enclosing cached call, the
	// call this one was made while running (CallerRecipe): empty for a call
	// at its session's top, and for CacheOutcomeUncached.
	Caller digest.Digest

	// Persisted records that this call kept its result past its session: its
	// request is persistable and neither the call nor the value declined to
	// persist (DeclinePersistence), so the publication it executed or joined
	// adds a retention edge, or its hit does. It is the call's own, apart from
	// the edge its result's entry holds from any source (ResultState).
	Persisted bool

	// pendingEdge is the retention edge the publication this call executed or
	// joined adds to its result, set when the call is persistable. The last of
	// the publication's waiters creates it, possibly after this call's span
	// has ended.
	pendingEdge *pendingRetention

	// cache is the cache that decided, for ResultState.
	cache *Cache
}

// CacheResultState is the state of a cache entry in its cache, as a span
// reports it when it ends.
type CacheResultState struct {
	// Deps are the result numbers of the entry's dependencies, sorted.
	Deps []uint64
	// Retained reports a retention edge, or one the call's publication adds,
	// expiring at RetentionExpiresAtUnix (0: never).
	Retained               bool
	RetentionExpiresAtUnix int64
	// ExpiresAtUnix is the entry's own expiry (0: none).
	ExpiresAtUnix int64
	// Parts are the part addresses of the entry's complete parts, sorted.
	Parts []string
	// PartSizes are the raw sizes of Parts, index-aligned, on an engine with
	// the remote cache (completePartKeysAndSizes); nil elsewhere, and when a
	// size could not be read.
	PartSizes []int64
	// Replacements counts the replacements of the entry's value in place;
	// the state above describes the current value.
	Replacements uint64
	// Name is what the entry is called outside this engine.
	Name RowName
}

// RowName is what a row says an entry is called (cache_unbound.go). Its Value
// is "" where the entry's V is the recipe digest of its call, or where the entry
// is unbound.
type RowName struct {
	protocol.EntryName
	// UnboundCall is the O of an unbound entry, or "" where that is the recipe
	// digest of its call, or where the O couldn't be derived.
	UnboundCall digest.Digest
}

// ResultState reads res's state in the cache that decided this call, with the
// retention edge its publication adds while that is still to be created. It
// never waits on the cache's work, and reports false for a result the cache
// does not hold.
func (ev *CacheDecision) ResultState(ctx context.Context, res AnyResult) (CacheResultState, bool) {
	if ev == nil || ev.cache == nil || res == nil {
		return CacheResultState{}, false
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return CacheResultState{}, false
	}
	if ev.hitLoad != nil {
		// A hit's wait for the read is its own work's too (HitLoad).
		ctx = withGraphLockWaits(ctx, &ev.hitLoad.graph)
	}
	return ev.cache.resultState(ctx, shared, ev.pendingEdge)
}

// HitLoad is what a hit's own work after its lookup did, as its span reports
// it: how many entries its load decoded, its own value if it wasn't decoded
// yet and the results its payload references that weren't either, and what
// its work waited for, to the span's end, by kind: "graph.<writer>" for the
// cache's graph lock, by the kind of writer whose release let each wait in,
// named as LookupLockWaits names them; "decode" for another caller's decode
// of an entry the hit loads; and "attach" for an entry's dependency
// attachment. Waits is nil when it waited for nothing.
type HitLoad struct {
	Decoded int64
	Waits   map[string]time.Duration
}

// HitLoad is what the hit's own work after its lookup did so far; zero for
// a call that didn't hit.
func (ev *CacheDecision) HitLoad() HitLoad {
	if ev == nil || ev.hitLoad == nil {
		return HitLoad{}
	}
	return HitLoad{Decoded: ev.hitLoad.decoded.Load(), Waits: ev.hitLoad.waits()}
}

// TakeRunAdoptions takes the entries that took another's run, and the steps
// renamed above them, that no row has named yet, for the call's row to name
// (cache_run_adoption.go), res being the call's result. Only what writes the
// row calls it. The Cloud reads a row only where it names an entry
// (dagger.io/cache.result.id), so the row of a call that failed, or whose
// result is in no cache, takes none.
func (ev *CacheDecision) TakeRunAdoptions(res AnyResult) []Adoption {
	if ev == nil || ev.unreported == nil {
		return nil
	}
	if _, ok := CacheResultNumber(res); !ok {
		return nil
	}
	return ev.unreported.take()
}

// NewCacheDecision returns an empty carrier with its index sentinel set.
func NewCacheDecision() *CacheDecision {
	return &CacheDecision{MissUnknownInputIndex: -1}
}

// CacheResultNumber returns the engine-local result number of a cache-backed
// result: the number its cache names it by, dagger.io/cache.result.id on its
// spans.
func CacheResultNumber(res AnyResult) (uint64, bool) {
	if res == nil {
		return 0, false
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return 0, false
	}
	return uint64(shared.id), true
}
