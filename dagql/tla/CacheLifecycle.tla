-------------------------- MODULE CacheLifecycle --------------------------
(***************************************************************************)
(* A TLA+ model of the dagql cache's result lifecycle and concurrency      *)
(* kernel, as implemented in dagql/cache.go and its sibling files.         *)
(*                                                                         *)
(* WHAT THIS MODELS                                                        *)
(* One GetOrInitCall from lookup to return, and everything that can        *)
(* interleave with it:                                                     *)
(*   - cache lookup, hit and miss                                          *)
(*   - in-flight call deduplication (the Cache.ongoingCalls singleflight)      *)
(*   - result publication (initCompletedResult, both branches)             *)
(*   - ownership counting and the release cascade                          *)
(*   - the dependency-attachment barrier on the read path                  *)
(*   - session release and persisted-edge pruning                          *)
(*   - lazy evaluation (Cache.Evaluate; the ModelLazy constant)            *)
(*   - persisted decode, import, flush, restart (ModelPersistence)         *)
(*   - calls issued from inside a call executor, which the server's drain  *)
(*     neither counts nor rejects (ModelNestedCalls)                       *)
(*   - one current entry per recipe: publication adopts the recipe's live  *)
(*     entry (D1); an expired entry is replaced in place when nothing      *)
(*     uses it, and retired otherwise (D9, AllowExpire); a live merge of   *)
(*     a bundle targets the recipe's current entry (ModelMerge)            *)
(*   - per-session operation accounting: admission against the release     *)
(*     tombstone, late refusal at the return boundary, deferred release    *)
(*     cleanup by the last exiting operation, lazy callback attempt        *)
(*     tokens, and shutdown quiescence (Cache.Close)                       *)
(*                                                                         *)
(* Configurations select scenarios: which machinery is active and which    *)
(* external events and failures can happen. They never select alternative  *)
(* implementations.                                                        *)
(*                                                                         *)
(* GRANULARITY                                                             *)
(* One atomic model action represents one Go critical section or one       *)
(* lock-free atomic transition. Races live between those actions.          *)
(*                                                                         *)
(* egraphMu is a read-write lock. A section held for writing excludes      *)
(* every other section, so it is one action. Three kinds of section hold   *)
(* it only for reading: the lookup of a miss or a plain recipe-digest hit  *)
(* with its session claim (LookupHit), session result tracking             *)
(* (WaiterClaim) and ID loads (FnInnerLoadClaim). Read sections can        *)
(* overlap each other, so modeling each as one action is sound only        *)
(* because they commute: each writes nothing but its own invocation, a     *)
(* session edge recorded under sessionMu, and an atomic increment of one   *)
(* result's ownership count, and no read section reads what another       *)
(* writes in a way that changes its outcome. Any interleaving of           *)
(* overlapping read sections therefore equals some serial order of them.  *)
(* Release cleanup, collection, publication and prune hold the write lock  *)
(* and cannot overlap them. Release marking and its sessionMu snapshot do  *)
(* not take egraphMu and can interleave with a read section; the claim's   *)
(* tombstone check under sessionMu orders the claim against them, as it    *)
(* did before (ReleaseSessionMark, ReleaseSessionSnapshot). A section that *)
(* must change the e-graph (a hit that teaches an identity)                *)
(* leaves the read lock having changed nothing and repeats the lookup      *)
(* under the write lock; that first pass is a stutter step.                *)
(*                                                                         *)
(* The commutation argument is checked, not only assumed: with            *)
(* SharedSections = "split" the two read sections with work on both sides *)
(* of their sessionMu nesting - the lookup hit and the ID-load claim -     *)
(* are a selection step and a claim step, open read sections exclude      *)
(* write-locked steps (WriteLockAvailable), and everything else            *)
(* interleaves (shared_claims; shared_claims_stale_edge is the mutation   *)
(* that proves the overlap is observable). The waiter claim has nothing   *)
(* between taking the read lock and its sessionMu section, so it stays one *)
(* action. Two read-section writes are outside the model: the last-used    *)
(* stamp (per-result payloadMu; it only orders pruning) and share         *)
(* notifications, which read sections never open (only the write-locked   *)
(* teaching fallback does).                                                *)
(*                                                                         *)
(* ABSTRACTIONS                                                            *)
(*   - Equivalence is a static partition of call identities (ClassOf).     *)
(*     The e-graph's runtime class merging (the Teach* helpers) is not     *)
(*     yet modeled; modeling it means making ClassOf mutable state. Take   *)
(*     it up when an effort changes equivalence teaching. A merge that     *)
(*     teaches a call record onto the entry it returned                    *)
(*     (teachCallIdentityLocked) adds a class member and nothing else: a   *)
(*     configuration that puts both calls in one class checks the          *)
(*     lifecycle of the resulting cross-call lookup candidate, not the     *)
(*     teaching itself (README, "Call records"; recipe_merge_taught).      *)
(*   - Lookup may miss even when a candidate exists. This over-            *)
(*     approximates candidate selection (the lowest-ID pick, TTL,          *)
(*     e-graph routing) even though session-resource filtering is now      *)
(*     modeled, and it exercises the engine's accepted                     *)
(*     duplicate-execution window (getOrInitCallInner, cache.go:4511).     *)
(*   - MODEL AXIOM, assumed and never verified here: results the cache     *)
(*     considers equivalent are interchangeable.                           *)
(*   - Session-resource validation IS modeled (the Handles constant):      *)
(*     each result carries handle (mirrors sessionResourceHandle)          *)
(*     and required (the STORED requiredSessionResources set,              *)
(*     maintained where the code maintains it: publication and             *)
(*     attachment recomputes, the import's dependency-first recompute,     *)
(*     and the late retention edge's ancestor cascade); each session       *)
(*     carries a bound handle set; the lookup filter is required           *)
(*     subset-of bound. Serve paths re-validate a selected hit by the      *)
(*     result's requirement generation, modeled as the selection-time      *)
(*     stored-set capture selRequired (see ReadBarrierOk).                 *)
(*     TrueRequired, DataRequired, RequiredExact, ReturnedResourcesBound   *)
(*     and                                                                 *)
(*     ReturnedHitSatisfied encode intent - see the PROPERTIES header      *)
(*     for their contract provenance.                                      *)
(*   - Expiry is one flag per entry that Expire sets (AllowExpire): time   *)
(*     passing, with no clock. An expired entry is never a lookup          *)
(*     candidate; which entry is a call's current one ignores expiry.      *)
(*     The model's call identity stands for the recipe digest.             *)
(*   - Not yet modeled, each for a stated reason and none forbidden:       *)
(*     DoNotCache (a candidate-selection refinement folded into the        *)
(*     lookup-miss over-approximation above; model it when an effort       *)
(*     changes its behavior); the arbitrary-value cache                    *)
(*     (acquireSessionArbitraryLocked - the same atomic                    *)
(*     record-and-count claim as the modeled result claim, under callsMu   *)
(*     with sessionMu nested; it follows the same operation-accounting     *)
(*     and deferred-release contract; Go tests carry its coverage).        *)
(*   - Not yet modeled: the lock-time registration guards in the e-graph   *)
(*     mutation helpers (TeachCallEquivalentToResult, TeachContentDigest,  *)
(*     AddExplicitDependency, WithSessionResourceHandle). Numeric result   *)
(*     IDs are engine-lifetime unique, so those guards only refuse         *)
(*     mutations for already-collected results; Go tests carry them.       *)
(*   - Part sources (ModelOffers): a row's parts can have a download       *)
(*     address (an offer), from a merge or later. A row is evaluated       *)
(*     natively (its recipe through the lazy path) or managed (part        *)
(*     acquisition: install an offer, or re-run when nothing has one).     *)
(*     Acquisition is one atomic decision per demanded part; the gate's    *)
(*     internal exclusion between acquisition writers is not modeled. A    *)
(*     download's failure (a re-run instead) and a tip decoding its       *)
(*     parents at arming are not modeled either.                           *)
(*   - Every modeled cache operation has session metadata. The             *)
(*     implementation also uses a cache-wide operation count when metadata *)
(*     is absent; shutdown treats both counts identically.                 *)
(*   - ReleaseSession can fire while cache operations are active. The      *)
(*     server drain controls only whether handler-origin calls are still   *)
(*     admitted to release; executor-nested calls remain outside it. Cache *)
(*     operation accounting covers both origins.                           *)
(*                                                                         *)
(* PROPERTY-ONLY STATE                                                     *)
(* Some definitions and record fields exist only so that properties can    *)
(* judge a state; no action guard reads them. Each encodes a documented    *)
(* contract rather than code:                                              *)
(*   - DerivedOwn, the ownership recount (OwnershipExact)                  *)
(*   - the invocation ret* flags, return-time evidence (ReturnedLive,      *)
(*     ReturnedOwned, NoHalfAttachedRead, NoDirtySnapshotResultServed)     *)
(*   - lookupBarrierAtSelection and refusedEpoch                           *)
(*     (NoErroredLookupSelection, RefusedOnlyAfterRelease)                 *)
(*   - res.dirtyAtSnapshot and the flushed-row verdicts dirty and ownClean *)
(*     (NoDirtySnapshotResultServed, FlushCleanCapture)                    *)
(*   - evals foreignCancel (NoStaleCancelError)                            *)
(*   - partComputed, openDemand, successfulOpens, badCompute, badOpen,     *)
(*     and badReopen                                                       *)
(*     record body-success and opening evidence; they control no action.  *)
(*   - flushed observed, fresh, sweptParts, and closureRequired record    *)
(*     capture evidence independently of the proposed saved parts.        *)
(*   - evals sweep and sweepFinal, the sweep's origin and its entry-time   *)
(*     finality observation (SweepStartsFinal and reachability probes)     *)
(*   - the invocation ownCancel flag, set only by the actions that model   *)
(*     that invocation's own ctx.Done arm (CancelOnlyOwn)                  *)
(*   - TrueRequired and DataRequired, the transitive session-resource      *)
(*     recounts, and the invocation retResourcesBound and retHitSatisfied  *)
(*     flags                                                               *)
(*     (RequiredExact, ReturnedResourcesBound, ReturnedHitSatisfied);      *)
(*     their                                                               *)
(*     contract is in the DerivedOwn-adjacent block and session_resources  *)
(*     .md. res.handle, res.required, res.lateDeps, each session's bound   *)
(*     handle set, and the invocation selRequired capture are real state   *)
(*     the lookup filter and serve re-validation read, not property-only.  *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    \* --- scope of one checking run ---------------------------------------
    Sessions,           \* opaque session IDs, e.g. {s1, s2}
    Calls,              \* opaque call identities (recipe digests)
    ClassOf,            \* lookup table: which equivalence class each call
                        \* is in; results of same-class calls are
                        \* interchangeable for cache hits
    MaxInvocations,     \* how many GetOrInitCalls may be issued in total
    MaxResults,         \* bound on allocated sharedResult records
    Handles,            \* session-resource handles a run may involve, a set
                        \* of opaque values (mirrors SessionResourceHandle).
                        \* With Handles = {} the machinery is inert:
                        \* BindResource never fires, every result's handle
                        \* stays "none" and required stays {}, the lookup
                        \* filter is vacuous, and each resource-check field is
                        \* constant, so a configuration's distinct-state
                        \* count is unchanged by it. Handles = {h1} costs
                        \* roughly six to ten times the states; enable it
                        \* wherever the budget allows.

    \* --- external events -------------------------------------------------
    AllowRelease,       \* enable session release; off in configs that
                        \* isolate a question from release races
    DrainOnRelease,     \* model the server's handler drain. TRUE delays
                        \* release until handler-origin calls are terminal;
                        \* FALSE allows release without that courtesy.
                        \* Executor-nested calls are outside the drain in
                        \* either case. The cache's own operation count is
                        \* load-bearing for safety in both cases.
    AllowPruneCut,      \* enable the PruneCut action; off in configs that
                        \* isolate a question from prune races
    AllowExpire,        \* enable Expire: an entry's value passes its TTL.
                        \* Off: nothing expires, and the replacement and
                        \* retirement actions are never enabled.
    ModelMerge,         \* enable MergeLive: a bundle merged into the live
                        \* cache outside any session (Cache.MergeValues)

    \* --- scenario scoping (run budget) -----------------------------------
    \* These narrow which external events a configuration explores, in the
    \* existing style: configurations select scenarios, never
    \* implementations. Defaults (ReleaseSessions = Sessions,
    \* PersistableIntent = TRUE) preserve every configuration's previous
    \* state space exactly.
    ReleaseSessions,    \* which sessions may release. A configuration whose
                        \* question involves only one session's release can
                        \* restrict it here instead of paying for every
                        \* session's release interleavings. WARNING: a
                        \* proper subset breaks session interchangeability,
                        \* so such a configuration must not declare
                        \* session symmetry (use SymmCalls, not Symm).
    PersistableIntent,  \* whether Spawn may choose persistable requests.
                        \* FALSE removes the persisted-edge machinery from
                        \* scenarios where it plays no role.

    \* --- optional machinery -----------------------------------------------
    \* These scope a configuration to the machinery its question needs.
    \* Turning one off removes those actions from the state space entirely,
    \* which keeps configurations that ask unrelated questions small.
    ModelLazy,          \* lazy evaluation (Cache.Evaluate): evaluators can
                        \* spawn and the lazy actions can fire.
    MaxEvals,           \* how many Cache.Evaluate callers may be issued
    \* --- per-part evaluation (stage 2) ------------------------------------
    \* A result's deferred work is split into evaluation groups; every part
    \* maps to exactly one group and an attempt is per (result, group).
    \* Existing configurations use the singleton shape (WholeGroups /
    \* WholeParts / WholePartGroupOf below), which re-encodes the previous
    \* per-result lazy state one-to-one: same behaviors, same state counts.
    LazyGroups,         \* evaluation-group identifiers for the run
    LazyParts,          \* part identifiers evaluators may demand
    PartGroupOf,        \* the static part -> group table for the run. In the
                        \* code the mapping is per-operation and resolved from
                        \* settled metadata; a configuration fixes one shape,
                        \* sufficient because the invariants are per-group /
                        \* per-part and shape-independent.
    GroupNeeds,         \* acyclic prerequisite relation over LazyGroups: an
                        \* evaluator may lead or join group g only once group
                        \* h of the same result is complete, for every
                        \* <<g, h>> in the relation. Models the resolution
                        \* phase settling metadata before the requested group
                        \* is entered; the ordering lives before the attempt,
                        \* not inside any body.
    ModelContainerPartPersistence, \* preserve consumed parts and defer saved opens
    SharedSections,     \* how the egraphMu read sections are modeled:
                        \* "atomic" - each is one action, sound by the
                        \* commutation argument in GRANULARITY (every
                        \* configuration that predates the split);
                        \* "split" - the lookup hit and the ID-load claim
                        \* are each a selection step and a claim step, with
                        \* other read sections and lock-free steps free to
                        \* run between them and write-locked steps excluded
                        \* until the claim; "split_stale_edge" - "split"
                        \* with a deliberate bug, the session edge read at
                        \* selection instead of under sessionMu at the
                        \* claim, which must break OwnershipExact
    ModelPartDelegation, \* enable parent demands and final copy sweeps; a body
                        \* spawns an internal evaluator for a part of a
                        \* dependency (delegation bodies evaluating the
                        \* parent's part, as real container bodies do).
    ModelPersistence,   \* persistence: imported starting graphs, undecoded
                        \* payloads, the decode arm of the read barrier, and
                        \* one flush+restart cycle. Off: the model starts
                        \* empty, never flushes, never restarts.
    ImportInit,         \* the model may START from a small imported graph
                        \* instead of an empty cache - results retained by
                        \* persisted and dependency edges, no session edges,
                        \* payloads possibly still encoded ("envelope") -
                        \* the result-level shape importPersistedState
                        \* reconstructs after a clean restart.
    ModelNestedCalls,   \* calls issued from inside a detached call executor.
                        \* They carry the same session ID and may reach the
                        \* cache after the handler drain has completed. New
                        \* operations are refused after the cache tombstone;
                        \* operations admitted earlier keep release deferred.
    ModelLateDeps,      \* explicit dependency edges added to results that
                        \* are already published (Cache.AddExplicitDependency;
                        \* the one caller today attaches generated module
                        \* types to a published module container,
                        \* core/sdk/module_typedefs.go). Off in
                        \* configurations that ask no late-dependency
                        \* question.
    \* --- failure and cancellation injection --------------------------------
    \* Each enables one nondeterministic event the environment can inject.
    \* Configurations keep injections off unless their question needs them,
    \* so that a violation always points at the mechanism under test.
    FnCanFail,          \* the executed fn may return an error
    AttachCanFail,      \* attachDependencyResults may fail
    LeaseCanFail,       \* withOperationLease may fail. Its error branch
                        \* discharges the local cancel and returns without
                        \* publishing shared state.
    AbandonKeepsLeases, \* mutation: a run that publishes nothing, because
                        \* its fn failed or no waiter is left, never
                        \* releases its shared leases (FnComplete's error
                        \* arms, FnWindDown)
    \* --- shared runs --------------------------------------------------------
    ModelSharedRuns,    \* a call that misses, and finds no run of its own
                        \* session to join, may join a run of ANOTHER session
                        \* that is the same call or one in its class: a
                        \* FOREIGN waiter (cache_shared_runs.go). Off: only
                        \* a run of the call's own session is ever joined and
                        \* every action about foreign waiters is disabled.
    BoundHandle,        \* the handle the first session's runs may bind
                        \* their result to their session with
                        \* (BindToSession, boundSessionHandle), a member of
                        \* Handles, or "none" for no binding. Only that
                        \* session ever holds it (BindResource never gives
                        \* it away).
    SharedMutation,     \* "none", or one deliberate break of the shared-run
                        \* rules, which its configuration must see violate
                        \* the property named there:
                        \*   "noAttachHold"        the producer's release
                        \*       fails an attachment with a foreign waiter
                        \*       waiting (ReleaseRefusalNeverFailsSharedRun)
                        \*   "decideUnderProducer" the decision claims for
                        \*       the producer's session, not the waiter's
                        \*       (ReturnedOwned)
                        \*   "takesFailure"        a foreign waiter returns
                        \*       the run's failure (ForeignFailureIsOwn)
                        \*   "joinUnchecked"       a join ignores the
                        \*       handles the run's result requires
                        \*       (ForeignWaitersHoldRequired)
                        \*   "bindKeepsWaiters"    binding does not exclude
                        \*       the foreign waiters (NoForeignWaiterOnBoundRun)
                        \*   "decideIgnoresHandles" the decision skips the
                        \*       session-resource filter (ReturnedHitSatisfied)
                        \*   "servedNoPersist"     a foreign waiter served
                        \*       through its decision does not apply its own
                        \*       persistence request
                        \*       (ForeignPersistIntentDurable)
                        \*   "joinsAfterClosing"   a call joins a run whose
                        \*       producer's session is closing
                        \*       (NoJoinOnClosingRun)
    ModelClosing,       \* a session CLOSES before its release is marked
                        \* (BeginClosing, daggerSession.beginClosing): its
                        \* module runtime stops at once, so the fn of a run
                        \* of the session may fail (FnComplete), and a call
                        \* of another session no longer joins the session's
                        \* runs (JoinForeign). Work that can finish goes on.
                        \* Off: no session closes, and a release is marked
                        \* without it, as before the closing was modeled.
    ReaderCanCancel,    \* a caller's context may cancel while it waits at
                        \* the read barrier (ensurePersistedHitValueLoaded's
                        \* ctx.Done arms, cache_persistence_import.go:595,
                        \* :603). Go's select picks nondeterministically
                        \* even when the barrier is already closed, so a
                        \* canceled caller can fail on a healthy result.
                        \* Also enables the persisted-decode arms: a parked
                        \* decode joiner's own ctx.Done (DecodeJoinCancel)
                        \* and the decode leader's own context, which the
                        \* decode itself runs on (DecodeLeadCancel).
    LazyCanFail,        \* the lazy callback may fail. Failure must leave
                        \* the result retryable (lazyEvalComplete is set
                        \* only on success, evaluateOne, cache.go:3682, 3787).
    DecodeCanFail       \* decoding a persisted payload may fail. Failure
                        \* must leave the entry retryable: the decode wait
                        \* channel is cleared at finish, so the next
                        \* demand leads a fresh attempt
                        \* (finishPersistDecode in ensurePersistedHitValueLoaded,
                        \* cache_persistence_import.go:648-655). Two
                        \* failure sites: DecodeResult itself (payload
                        \* stays encoded, retried on the next demand) and
                        \* the lease sync after the decoded value was
                        \* installed (payload decoded, error latched,
                        \* persistSyncPending set so the next demand
                        \* retries just the sync; see DecodeLeadFinish).

\* Config sanity check, evaluated once at startup: the ClassOf table must
\* assign a class to every call and to nothing else.
ASSUME /\ DOMAIN ClassOf = Calls
       /\ Calls # {}
       /\ ReleaseSessions \subseteq Sessions
       /\ PersistableIntent \in BOOLEAN
       /\ ModelSharedRuns \in BOOLEAN
       /\ BoundHandle \in Handles \cup {"none"}
       /\ SharedMutation \in {"none", "noAttachHold", "decideUnderProducer",
                              "takesFailure", "joinUnchecked", "bindKeepsWaiters",
                              "decideIgnoresHandles", "servedNoPersist",
                              "joinsAfterClosing"}
       /\ ModelClosing \in BOOLEAN
       /\ AllowExpire \in BOOLEAN
       /\ ModelMerge \in BOOLEAN

\* Part/group table sanity: every part maps to a group of the run, and the
\* prerequisite relation stays inside the group set. GroupNeeds must be
\* acyclic (GroupNeedClosure recurses over it); 1- and 2-cycles are refused
\* here, longer cycles are a configuration-authoring rule.
ASSUME /\ LazyGroups # {}
       /\ LazyParts # {}
       /\ "none" \notin LazyGroups  \* reserved by eval fromGroup bookkeeping
       /\ DOMAIN PartGroupOf = LazyParts
       /\ \A p \in LazyParts : PartGroupOf[p] \in LazyGroups
       /\ GroupNeeds \subseteq LazyGroups \X LazyGroups
       /\ \A g, h \in LazyGroups :
            <<g, h>> \in GroupNeeds =>
                g # h /\ <<h, g>> \notin GroupNeeds

\* Convenience value for configs: every call in one equivalence class.
OneClass == [c \in Calls |-> "k1"]

\* Convenience values for configs: the scenario-scoping defaults.
AllSessions == Sessions
PersistableChoices == IF PersistableIntent THEN BOOLEAN ELSE {FALSE}
\* Whether a call's resolver may decline to persist its result
\* (dagql.DeclinePersistence, as File.contents does over its limit). The
\* default {FALSE} keeps every configuration that doesn't override it at its
\* previous state space; a configuration about declined persistence
\* overrides it with BothDeclineChoices.
PersistDeclineChoices == {FALSE}
BothDeclineChoices == BOOLEAN
\* The guards that keep a declined value unpersisted, and Flush's saving of
\* the mark. Each mutation configuration overrides one with GuardOff to show
\* DeclinedNeverPersisted catches its loss: PersistHit's (a later
\* persistable hit), PubUnregister's (a call that adopted a declined value),
\* PubReplaceInPlace's (a declined value taking over a retention edge), and
\* Flush's (the mark lost across a restart).
PersistHitGuard == TRUE
AdoptHandoffGuard == TRUE
DeclinedRetireGuard == TRUE
FlushKeepsDecline == TRUE
GuardOff == FALSE
\* Part sources. ModelOffers is a scenario switch: off, no row ever has
\* an offer, is managed or is a shell, and every configuration that doesn't
\* turn it on keeps its state space. A configuration turns it on with
\* ModelOffers <- OffersOn. The guards below keep part writers apart; each
\* mutation configuration overrides one with GuardOff:
\*   - AcquireRunningGuard: a demand keeps a row native while one of its
\*     groups has a native body running (usesPartAcquisition's
\*     LazyEvaluationRunning check, dagql/cache_part_demand.go);
\*   - TryAcquireGuard: acquisition doesn't take a part whose group has a
\*     native attempt in flight (the gate's TryAcquire, GateExecutionStarted);
\*   - ManagedStickyGuard: a managed row stays managed until its value is
\*     replaced (gate.managed);
\*   - ShellPredicateGuard: a row goes managed only for an offer or because
\*     it is a shell, not because it is imported (the armed-decode predicate; without
\*     it, usesPartAcquisition's old row.imported test).
ModelOffers == FALSE
OffersOn == TRUE
AcquireRunningGuard == TRUE
TryAcquireGuard == TRUE
ManagedStickyGuard == TRUE
ShellPredicateGuard == TRUE
(***************************************************************************)
(* Mixed runs: a result keeping the result it takes parts from             *)
(* (cache_row_holds.go, adoptRunsLocked), and a published result closing   *)
(* to new sessions once its parts come of more than one run                *)
(* (closeMixedLocked). ModelMixedRuns is a scenario switch: off, no result *)
(* keeps another or is closed, and every configuration that doesn't turn   *)
(* it on keeps its state space. A configuration turns it on with           *)
(* ModelMixedRuns <- MixedRunsOn. MixedClosing <- GuardOff leaves out      *)
(* CloseMixed, for a configuration about keeps alone, and MixedKeeping <-  *)
(* GuardOff leaves out TakeRun, for one about closing alone.               *)
(* Each guard is one rule of the code, which a mutation configuration      *)
(* overrides with GuardOff:                                                *)
(*   - KeepCircleGuard: a result takes no run from one that owns it        *)
(*     (mayKeepLocked);                                                    *)
(*   - GiveWayGuard: a keep that closes a circle of owners is released     *)
(*     when an ordinary dependency does (giveWayLocked);                   *)
(*   - KeeperReleaseGuard: a collected result releases what it keeps       *)
(*     (dropRowHoldsLocked);                                               *)
(*   - CloseAboveGuard: a closing closes everything computed from the      *)
(*     result too (closeMixedLocked's walk up depParents);                 *)
(*   - MayRetainGuard: a result that requires a mixed handle gets no       *)
(*     retention edge (mayRetainLocked);                                   *)
(*   - RestartClosedGuard: a closed result that was saved is still closed  *)
(*     after a restart (savedBoundSession);                                *)
(*   - ClaimHandleGuard: a waiter's or an attachment's claim gives its     *)
(*     session the mixed handles the result requires (giveMixedHandles).   *)
(***************************************************************************)
ModelMixedRuns == FALSE
MixedRunsOn == TRUE
MixedClosing == TRUE
MixedKeeping == TRUE
KeepCircleGuard == TRUE
GiveWayGuard == TRUE
KeeperReleaseGuard == TRUE
CloseAboveGuard == TRUE
MayRetainGuard == TRUE
RestartClosedGuard == TRUE
ClaimHandleGuard == TRUE
\* The mixed handle of result r (mixedHandle, "dagql.mixed:<id>"), which a
\* closed result requires. It is no resource a session can bind:
\* BindResource and a result's own handle draw from Handles.
MixedHandle(r) == <<"mixed", r>>
MixedHandles ==
    IF ModelMixedRuns THEN {MixedHandle(r) : r \in 1..MaxResults} ELSE {}
\* Mixed runs are modeled without lazy evaluation, merges or offers.
ASSUME ModelMixedRuns => ~ModelLazy /\ ~ModelMerge /\ ~ModelOffers
DistinctClasses == [c \in Calls |-> c]
\* Two calls in one class and a third in another, for a configuration where a
\* result takes a run from one like it and a third depends on them.
PairAndOne ==
    LET odd == CHOOSE c \in Calls : TRUE
    IN [c \in Calls |-> IF c = odd THEN "k2" ELSE "k1"]
EquivalenceClasses == {ClassOf[c] : c \in Calls}

\* Singleton part/group shape for configurations that ask no per-part
\* question: one group filling one part, no prerequisites. This is the
\* one-to-one re-encoding of the previous per-result lazy state.
WholeGroups == {"g1"}
WholeParts == {"p1"}
WholePartGroupOf == [p \in WholeParts |-> "g1"]
NoGroupNeeds == {}

\* The refined-container shape (stage 2): a cheap metadata group and the
\* exec's joint output group filling the rootfs and exec-meta parts.
ContainerGroups == {"gMeta", "gOut"}
ContainerParts == {"pMeta", "pFS", "pXMeta"}
ContainerPartGroupOf ==
    [p \in ContainerParts |-> IF p = "pMeta" THEN "gMeta" ELSE "gOut"]
ContainerGroupNeeds == {<<"gOut", "gMeta">>}

\* The container shape with one part per group: for configurations whose
\* question does not need two parts sharing a group (the delegation
\* scenario), where the third part only multiplies the space.
ContainerPartsTwo == {"pMeta", "pFS"}
ContainerPartsTwoGroupOf ==
    [p \in ContainerPartsTwo |-> IF p = "pMeta" THEN "gMeta" ELSE "gOut"]

\* A metadata mutation with one snapshot copy. As in containerDelegationGroup,
\* a delegation group's key equals the part key. Producer groups never match.
CopyGroups == {"gMeta", "pFS"}
CopyPartGroupOf ==
    [p \in ContainerPartsTwo |-> IF p = "pMeta" THEN "gMeta" ELSE p]
CopyGroupNeeds == {<<"pFS", "gMeta">>}
DelegationParts == {p \in LazyParts : PartGroupOf[p] = p}

\* The optional container persistence shape adds local opening groups. They
\* are reserved, inactive groups on fresh results. The direct metadata key
\* represents a caller's scan lifetime, never a cache attempt or a producer.
OpenGroup(p) == "open:" \o p
DirectMetadataGroup == "directMetadata"
OriginalGroups == {PartGroupOf[p] : p \in LazyParts}
StoredGroups == {OpenGroup(p) : p \in LazyParts \ {"pMeta"}}
RestoreGroups == ContainerGroups \cup StoredGroups \cup {DirectMetadataGroup}
RestoreCopyGroups == {"gMeta"} \cup (LazyParts \ {"pMeta"}) \cup StoredGroups \cup {DirectMetadataGroup}
RestoreCopyPartGroupOf == [p \in LazyParts |-> IF p = "pMeta" THEN "gMeta" ELSE p]
RestoreGroupNeeds == {<<g, "gMeta">> : g \in LazyGroups \ {"gMeta", DirectMetadataGroup}}
GroupParts(g) == {p \in LazyParts : PartGroupOf[p] = g}
MappedGroup(rec, p) ==
    IF ModelContainerPartPersistence /\ p # "pMeta" /\ p \in rec.savedParts
    THEN OpenGroup(p) ELSE PartGroupOf[p]
OpeningParts(rec, g) ==
    IF ModelContainerPartPersistence
    THEN {p \in rec.savedParts \ {"pMeta"} : OpenGroup(p) = g} ELSE {}
IsCopyCandidate(rec, p) == MappedGroup(rec, p) = p
StartsLazyBody(rec, g) == rec.lazyCb[g] = "armed"
IsStoredOpen(rec, g) ==
    ModelContainerPartPersistence /\ g \in {OpenGroup(p) : p \in rec.savedParts \ {"pMeta"}}

\* Independent semantic evidence: partComputed changes only at original body
\* success. The encoder instead reads saved descriptors and GroupConsumed.
\* Envelope-only rows have no live object and carry their original records.
LiveComputed(rec) ==
    IF rec.payload = "envelope" THEN rec.savedParts
    ELSE {p \in LazyParts : p \in rec.savedParts \/ rec.lazyConsumed[PartGroupOf[p]]}
CapturedParts(rec) ==
    IF ~ModelContainerPartPersistence THEN {}
    ELSE IF "pMeta" \notin LiveComputed(rec) THEN {}
    ELSE LiveComputed(rec)

\* Legal imported completion is uniform within an original joint group.
\* Only rootfs and exec metadata can be absent. An absence is a completed
\* value, so it is seeded and never needs an opening callback.
LegalSavedParts ==
    {ps \in SUBSET LazyParts :
        /\ ps = {} \/ "pMeta" \in ps
        /\ \A g \in OriginalGroups : GroupParts(g) \subseteq ps \/ GroupParts(g) \cap ps = {}}

InstallContainerParts(rec) ==
    IF ~ModelContainerPartPersistence THEN rec
    ELSE LET consumed == [g \in LazyGroups |->
                  IF g \in OriginalGroups THEN GroupParts(g) \subseteq rec.savedParts
                  ELSE IF IsStoredOpen(rec, g)
                       THEN \E p \in rec.absentParts : OpenGroup(p) = g
                       ELSE TRUE]
         IN [rec EXCEPT !.lazyConsumed = consumed,
                        !.lazyCb = [g \in LazyGroups |-> IF consumed[g] THEN "none" ELSE "armed"]]

\* Reflexive-transitive closure of GroupNeeds from one group: the set of
\* groups an evaluator for a part of that group may legitimately touch (the
\* group itself plus its prerequisites, recursively). Well-founded because
\* GroupNeeds is acyclic.
RECURSIVE GroupNeedClosure(_)
GroupNeedClosure(g) ==
    {g} \cup UNION {GroupNeedClosure(h) :
                        h \in {h \in LazyGroups : <<g, h>> \in GroupNeeds}}

\* Every prerequisite of group g is complete on result record rec - the
\* lead/join guard that enforces resolution-phase ordering.
GroupNeedsMet(rec, g) ==
    \A h \in LazyGroups : <<g, h>> \in GroupNeeds => rec.lazyComplete[h]

\* PART SOURCES (ModelOffers). Whether a demand on rec goes through part
\* acquisition (usesPartAcquisition): the row is managed already, or it has
\* an offer or is a shell (a row with no recipe) and none of its groups has
\* a native body running - then this demand makes it managed. Without
\* ShellPredicateGuard (the old predicate), an imported row counts too.
\* A native body is running for one of the row's groups: the gate's group is
\* LazyEvaluationRunning from RunNative until the body returns, when it
\* becomes Evaluated, before the bookkeeping.
NativeBodyRunning(rec) ==
    \E g \in LazyGroups : rec.lazyPhase[g] \in {"running", "sweeping"}
\* A native run holds group g in the part gate: an attempt is in flight
\* (Running), or its body wrote the group's parts (Evaluated). nativeWrote is
\* the gate's record of a native run's write set.
NativeGroupTaken(rec, g) ==
    \/ rec.lazyPhase[g] # "idle"
    \/ GroupParts(g) \cap rec.nativeWrote # {}
UsesAcquisition(rec) ==
    \/ rec.managed
    \/ /\ \/ rec.offers # {}
          \/ rec.shell
          \/ ~ShellPredicateGuard /\ rec.imported
       /\ ~(AcquireRunningGuard /\ NativeBodyRunning(rec))

\* Sessions are interchangeable with each other, and so are calls: the spec
\* never treats any one specially. Declaring that symmetry (SYMMETRY Symm
\* in a cfg) lets TLC skip states that differ only by renaming them.
\* Safety configs only: TLC's symmetry reduction can give wrong answers
\* for liveness properties.
Symm == Permutations(Sessions) \cup Permutations(Calls)

\* Call-only symmetry, for configurations that break session
\* interchangeability (ReleaseSessions a proper subset of Sessions).
SymmCalls == Permutations(Calls)

\* PairAndOne's two calls of one class are interchangeable. No permutation
\* moves the third, which CHOOSE picks, as it does DeadHusk's call.
SymmPair == Permutations({c \in Calls : PairAndOne[c] = "k1"})

VARIABLES
    invocations,        \* one record per issued GetOrInitCall; its phase
                        \* field says where it is between critical sections
    res,                \* one record per allocated sharedResult, indexed
                        \* by sharedResultID; IDs are never reused
                        \* (Cache.nextSharedResultID is monotonic for the
                        \* engine lifetime, surviving even a full e-graph
                        \* reset in maybeResetEgraphLocked)
    ongoingCalls,       \* one record per ongoingCall struct ever created.
                        \* Records stay here even after leaving the index,
                        \* because waiters still reference them - exactly
                        \* like Go, where the struct outlives its map entry
    ongoingCallIndex,   \* which ongoingCall is CURRENTLY registered for
                        \* each (call, session) key, or 0 for none. This is
                        \* the mirror of the Cache.ongoingCalls map. The
                        \* key includes the session because the default
                        \* concurrency key is the session ID
                        \* (preselect, dagql/objects.go:607)
    sessionEdges,       \* session->result pairs RECORDED in the session's
                        \* map (Cache.sessionResultIDsBySession)
    countedEdges,       \* the session edges whose ownership units are still
                        \* present. Claims add both sets atomically. The sets
                        \* differ only while release has removed records and
                        \* has not yet removed their snapshotted units.
    sessionRelease,     \* per-session lifecycle. active counts admitted
                        \* cache operations. phase is live, marking,
                        \* deferred, collecting, deleting, or released.
                        \* snap is the release plan's result-edge snapshot;
                        \* exitingLazy is 1 when one or more callback tokens
                        \* are between done close and goroutine exit.
    evals,              \* one record per issued Cache.Evaluate caller
                        \* (empty unless ModelLazy)
    epoch,              \* 1 before the modeled restart, 2 after. One
                        \* graceful-shutdown/restart cycle per run.
    flushed             \* shutdown state and, once complete, the snapshot:
                        \* closing refuses admission; rows contains one
                        \* record per result captured by persistence.

vars == <<invocations, res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
          sessionRelease, evals, epoch, flushed>>


\* The currently-allocated ID ranges (sequences are 1-indexed).
ResultIds == 1..Len(res)
EvalIds   == 1..Len(evals)
InvocationIds    == 1..Len(invocations)
OngoingCallIds     == 1..Len(ongoingCalls)

\* SharedSections # "atomic": an open egraphMu read section is a selection
\* step whose claim step has not run yet. A step that holds egraphMu for
\* writing cannot start while one is open (WriteLockAvailable); lock-free
\* steps and other read sections can.
OpenReadSections ==
    {i \in InvocationIds : invocations[i].phase = "lookupClaim"}
OpenLoadReadSections ==
    {o \in OngoingCallIds : ongoingCalls[o].acqSel # 0}
WriteLockAvailable ==
    \/ SharedSections = "atomic"
    \/ OpenReadSections = {} /\ OpenLoadReadSections = {}

\* Optional external-call scopes reserve room for the post-restart reader.
\* The default is the existing global bound and changes no prior scenario.
InvocationLimit == MaxInvocations
OneCallBeforeRestart == IF epoch = 1 THEN 1 ELSE MaxInvocations
TwoCallsBeforeRestart == IF epoch = 1 THEN 2 ELSE MaxInvocations

\* containerParentPartFinal reads the op before its part mapping. An op
\* with every body consumed represents the nil-pointer case. Otherwise a
\* refined parent must have consumed metadata before PartGroupOf is read.
\* Object consumption is sufficient even while cache bookkeeping is owed:
\* the ordinary parent demand below joins or retries that bookkeeping.
ParentMetadataFinal(parent) ==
    /\ ~ModelContainerPartPersistence \/ res[parent].payload = "decoded"
    /\ \/ \A h \in LazyGroups : res[parent].lazyConsumed[h]
       \/ IF "gMeta" \in LazyGroups
          THEN res[parent].lazyConsumed["gMeta"] ELSE FALSE

ParentPartFinal(parent, p) ==
    IF ModelContainerPartPersistence /\ res[parent].payload # "decoded" THEN FALSE
    ELSE IF \A h \in LazyGroups : res[parent].lazyConsumed[h]
    THEN TRUE
    ELSE IF ParentMetadataFinal(parent)
         THEN res[parent].lazyConsumed[MappedGroup(res[parent], p)]
         ELSE FALSE

\* Callback completion first latches an outcome and retires the published
\* attempt under lazyMu. Closing that attempt's done channel is the following
\* lock-free region. Existing waiters retain the attempt-local outcome while a
\* new attempt may already be current on the result.
EvalLatchedPhases == {"latchedDone", "latchedFail", "latchedCancel"}
EvalWakePhases == {"wakeDone", "wakeFail", "wakeCancel"}
EvalPendingPhases == {"demand", "waiting"} \cup EvalLatchedPhases \cup EvalWakePhases
EvalExitPhases == {"returnDone", "returnFailed", "returnAbandoned", "returnRefused"}
EvalTerminalPhases == {"done", "failedCallback", "abandoned", "refused"}
EvalPhaseDomain == EvalPendingPhases \cup EvalExitPhases \cup EvalTerminalPhases

\* phase values in which an invocation has finished, one way or another.
TerminalPhases == {"done", "failed", "canceled", "refused"}
InvocationExitPhases == {"returning", "failing", "canceling", "refusing"}

(***************************************************************************)
(* Recounting ownership from scratch.                                      *)
(*                                                                         *)
(* The Go code maintains sharedResult.incomingOwnershipCount               *)
(* incrementally, with ++/-- scattered across many paths. The model        *)
(* mirrors that counter as res[r].own. The four operators below instead    *)
(* RECOUNT the edges of each kind directly from the state. The             *)
(* OwnershipExact invariant demands counter = recount in every reachable   *)
(* state, so any missed or doubled increment anywhere shows up             *)
(* immediately, with a trace.                                              *)
(***************************************************************************)

\* How many sessions currently hold a counted ownership edge on result r.
SessEdgeCount(r) ==
    Cardinality({s \in Sessions : <<s, r>> \in countedEdges})

\* How many registered results list r as a dependency (live parents
\* retaining r).
DepParentCount(r) ==
    Cardinality({p \in ResultIds : res[p].registered /\ r \in res[p].deps})

\* How many in-flight publications currently pin r with a handoff hold.
HoldCount(r) ==
    Cardinality({o \in OngoingCallIds : ongoingCalls[o].hold /\ ongoingCalls[o].resId = r})

\* How many publications currently pin r with the temporary attachment hold
\* of a run whose producer's session was released.
AttachHoldCount(r) ==
    Cardinality({o \in OngoingCallIds : r \in ongoingCalls[o].attachHeld})

\* 1 if r has a persisted edge, else 0.
PersistedCount(r) == IF res[r].persisted THEN 1 ELSE 0

\* How many registered results keep r for their run (partGate.keeps).
KeeperCount(r) ==
    Cardinality({p \in ResultIds : res[p].registered /\ r \in res[p].keeps})

\* Every ownership edge pointing at r, recounted from scratch.
DerivedOwn(r) ==
    SessEdgeCount(r) + DepParentCount(r)
      + HoldCount(r) + AttachHoldCount(r) + PersistedCount(r) + KeeperCount(r)

(***************************************************************************)
(* Recomputing session-resource requirements from scratch.                 *)
(*                                                                         *)
(* res[r].required is the STORED requiredSessionResources set, maintained  *)
(* incrementally by recomputeRequiredSessionResourcesLocked one level deep *)
(* off each dep's own stored set, with the late retention edge's ancestor  *)
(* cascade re-running it up depParents until the sets stop changing.       *)
(* TrueRequired instead RECOUNTS the true transitive requirement: the own  *)
(* handle of every handle leaf reachable from r through dependency edges   *)
(* of any kind, r included. RequiredExact demands stored = TrueRequired    *)
(* in every reachable state, the same relationship OwnershipExact has to   *)
(* DerivedOwn.                                                             *)
(*                                                                         *)
(* TrueRequired is intent-encoding, used only in properties. Its           *)
(* contract: the field comment calls requiredSessionResources "the         *)
(* flattened transitive set" (cache.go, the sharedResult field block near  *)
(* "sessionResourceHandle is set when this result is itself"), and         *)
(* internal-docs/session_resources.md says the cache "recomputes           *)
(* transitive requiredSessionResources by unioning dependency              *)
(* requirements" so that a container depending on a secret propagates the  *)
(* handle transitively.                                                    *)
(*                                                                         *)
(* DataRequired is the harm-facing recount used by the retResourcesBound   *)
(* ghost: it                                                               *)
(* follows only data edges (deps minus lateDeps), because a retention      *)
(* edge keeps its dep alive without the parent's payload depending on it.  *)
(* See the ReturnedResourcesBound comment for the split between the harm   *)
(* property                                                                *)
(* and the conservative stored-set properties.                             *)
(***************************************************************************)

\* All results reachable from r in the result function rf by following
\* dependency edges, r included. Parameterized over rf so the late-dep
\* cascade can evaluate it against an updated function inside one action.
DepClosureIn(rf, r) ==
    LET RECURSIVE Cl(_, _)
        Cl(frontier, seen) ==
            LET next == UNION {rf[p].deps : p \in frontier} \ seen
            IN IF next = {} THEN seen ELSE Cl(next, seen \cup next)
    IN Cl({r}, {r})

DepClosureFrom(r) == DepClosureIn(res, r)

\* The true transitive requirement of r in rf: every handle leaf's own
\* handle in r's dependency closure, over every edge kind. This is what the
\* STORED set must equal (RequiredExact), because the code's recompute
\* unions over all of sharedResult.deps.
TrueRequiredIn(rf, r) ==
    LET below == DepClosureIn(rf, r)
    IN {rf[x].handle : x \in {y \in below : rf[y].handle # "none"}}
         \cup {MixedHandle(x) : x \in {y \in below : rf[y].closed}}

TrueRequired(r) == TrueRequiredIn(res, r)

\* The closure over DATA edges only: structural deps recorded at
\* publication and embedded children recorded by the attachment hook, but
\* not explicit retention edges (res[r].lateDeps, the AddDepLate edges).
\* A retention edge keeps its dep alive; the parent's payload was computed
\* without it, so the dep's handles are not needed to produce or refresh
\* the parent. ReturnedResourcesBound judges harm over this closure; the stored set
\* and the lookup filter stay conservative over every edge kind.
DataDepClosureIn(rf, r) ==
    LET RECURSIVE Cl(_, _)
        Cl(frontier, seen) ==
            LET next == UNION {rf[p].deps \ rf[p].lateDeps : p \in frontier}
                          \ seen
            IN IF next = {} THEN seen ELSE Cl(next, seen \cup next)
    IN Cl({r}, {r})

DataRequired(r) ==
    {res[x].handle :
        x \in {y \in DataDepClosureIn(res, r) : res[y].handle # "none"}}

\* All registered results whose semantic call is in equivalence class k.
LiveInClass(k) ==
    {r \in ResultIds : res[r].registered /\ ClassOf[res[r].call] = k}

\* Lookup and canonical selection exclude an entry after dependency
\* attachment closes with an error. An open barrier remains eligible because
\* a reader may wait for its eventual outcome. An expired entry is never a
\* candidate (servableCandidateLocked, cache_egraph.go).
LookupEligibleInClass(k) ==
    {r \in LiveInClass(k) : res[r].barrier # "closedErr" /\ ~res[r].expired}

(***************************************************************************)
(* ONE CURRENT ENTRY PER RECIPE (D1, D9).                                  *)
(*                                                                         *)
(* The recipe index (egraph.Graph.Current) names each call's current       *)
(* entry: a registered entry of the call that the index names (indexed)    *)
(* and whose attachment has not failed. A failed publication               *)
(* leaves the index in the critical section that drops its handoff hold    *)
(* (PubAttachFailDropHold), before its barrier closes, so an entry whose   *)
(* publication is closing on an error is not current either. Which entry  *)
(* is current ignores expiry: an expired current entry is replaced or     *)
(* retired when a new value of its call arrives.                          *)
(***************************************************************************)
FailingPublication(r) ==
    \E o \in OngoingCallIds :
        /\ ongoingCalls[o].resId = r
        /\ ongoingCalls[o].pubState = "attachFailClosing"

CurrentIn(rf, c) ==
    {r \in DOMAIN rf :
        /\ rf[r].registered
        /\ rf[r].call = c
        /\ rf[r].indexed
        /\ rf[r].barrier # "closedErr"
        /\ ~FailingPublication(r)}

Current(c) == CurrentIn(res, c)

\* "Nothing uses" an entry (D9, as refined for the implementation): no
\* session records it, no other entry depends on it (decoded or not), and
\* no task holds it. The task holds are the handoff hold of a publication,
\* any lazy attempt, sweep or callback token on the entry, a running
\* persisted decode, and any evaluator still demanding one of its parts.
\* NoReplaceUnderUser judges replacements against this definition.
InUse(r) ==
    \/ \E s \in Sessions : <<s, r>> \in sessionEdges
    \/ \E p \in ResultIds :
         res[p].registered /\ r \in res[p].deps \cup res[p].keeps
    \/ HoldCount(r) > 0
    \/ \E g \in LazyGroups :
         \/ res[r].lazyPhase[g] # "idle"
         \/ res[r].lazyWaiters[g] > 0
         \/ res[r].lazyRunning[g] > 0
         \/ res[r].lazyTokenSession[g] # 0
         \/ res[r].lazySweepOwner[g] # "none"
    \/ res[r].decodePhase = "running"
    \/ \E e \in EvalIds :
         /\ evals[e].target = r
         /\ evals[e].phase \notin EvalTerminalPhases

\* What publication and merge actually check, under egraphMu
\* (resultInUseLocked): the entry is owned by more than its retention edge,
\* or a session still records it. Every other use holds an ownership unit:
\* a dependent's edge, a handoff hold, or the session of the caller whose
\* lazy attempt, decode or evaluation works on the entry. NoReplaceUnderUser
\* checks that this is enough.
UsedByOwnership(r) ==
    \/ \E s \in Sessions : <<s, r>> \in sessionEdges
    \/ res[r].own # PersistedCount(r)

\* r is pinned for session s: s claimed r directly (a counted session
\* edge), or r is reachable through the dependency edges of a result s
\* claimed, which retain r for as long as that claim's edge lives. This
\* is the model of the claim-at-acquisition invariant: every production
\* acquisition path claims the result it hands out, so anything a
\* resolver legitimately holds is pinned and cannot be collected by
\* another session's release.
PinnedForSession(s, r) ==
    \/ <<s, r>> \in countedEdges
    \/ \E p \in ResultIds :
         /\ <<s, p>> \in countedEdges
         /\ r \in DepClosureIn(res, p)

\* "The caller got a result it can actually keep": the session's atomic edge
\* claim is still counted when the result returns.
ProtectedReturn(s, r) ==
    /\ r # 0
    /\ <<s, r>> \in countedEdges

\* Decrement an admitted operation. When this is the last operation after a
\* release plan was published, cleanup becomes irrevocably assigned to this
\* operation before its goroutine returns.
FinishSessionOperation(sr, s) ==
    LET old == sr[s]
        remaining == old.active - 1
        nextPhase == IF remaining = 0 /\ old.phase = "deferred"
                     THEN "collecting" ELSE old.phase
    IN [sr EXCEPT ![s] = [old EXCEPT !.active = remaining,
                                      !.phase = nextPhase]]

\* What a run that publishes nothing leaves of its shared leases: it releases
\* the operation lease and the client shared-work lease it took at its start
\* (releaseSharedWorkLeases). Session teardown waits for those leases without
\* a deadline, so an orphaned one wedges the session; the AbandonKeepsLeases
\* mutation reproduces that.
RunLeaseAfterAbandon(o) == ongoingCalls[o].sharedLease /\ AbandonKeepsLeases

\* What run o requires of a session that joins it: what the results its
\* resolver borrowed session resources through require (requiredByRunLocked).
\* The call's own input results are abstracted away: no call has inputs here.
RunRequired(o) == UNION {res[r].required : r \in ongoingCalls[o].borrowed}

\* The foreign waiters still waiting on run o, those the run has not begun to
\* decide for, and those in the middle of its decision.
ForeignWaiting(o) ==
    {w \in InvocationIds :
        /\ invocations[w].foreign /\ invocations[w].fwRun = o
        /\ invocations[w].phase = "waiting"}
UndecidedForeign(o) ==
    {w \in ForeignWaiting(o) : invocations[w].fwState = "waiting"}
DecidingForeign(o) ==
    {w \in InvocationIds :
        /\ invocations[w].fwRun = o
        /\ invocations[w].fwState \in {"deciding", "claimed"}}

\* The decisions the run still has to make before it can set published: a
\* publication that failed decides for nobody (decideForeignWaiters runs
\* only for a clean publication).
PendingDecisions(o) ==
    DecidingForeign(o) \cup
      (IF ongoingCalls[o].pubState = "done" THEN UndecidedForeign(o) ELSE {})

\* Whether the last of the run's waiters leaving now retires the run and
\* cancels its fn: only while the run is not publishing (wait's
\* !completed branch).
LeaveRetires(o) ==
    /\ ongoingCalls[o].waiters = 1
    /\ ongoingCalls[o].pubState \in {"none", "skipped"}

\* Run o after one of its waiters leaves while the run goes on.
RunAfterLeave(o) ==
    [ongoingCalls[o] EXCEPT
        !.waiters = @ - 1,
        !.fnState = IF LeaveRetires(o) /\ @ = "running" THEN "canceled" ELSE @,
        !.inIndex = @ /\ ~LeaveRetires(o)]

\* The invocation runs its call itself, after it left a run: the call enters
\* the cache again with ownRun set (getOrInitCallTakingOver). A session that
\* was released meanwhile has nothing left to run it for.
FwOwnRun(inv, live) ==
    IF live
    THEN [inv EXCEPT !.phase = "lookup", !.oc = 0, !.path = "none", !.resId = 0,
                     !.foreign = FALSE, !.fwState = "none", !.fwDecision = "none",
                     !.fwHit = 0, !.fwServed = FALSE, !.ownRun = TRUE,
                     !.selRequired = {}]
    ELSE [inv EXCEPT !.phase = "refusing", !.oc = 0, !.path = "none", !.resId = 0,
                     !.foreign = FALSE, !.fwState = "none", !.fwDecision = "none",
                     !.fwHit = 0, !.fwServed = FALSE, !.ownRun = TRUE,
                     !.refusedEpoch = epoch]

\* Scenario scoping for shared runs with three calls (a configuration names it
\* as a CONSTRAINT, as the declined-persistence scenarios do; states outside it
\* are not explored): the first call is of one recipe in the first session, the
\* second is of the other recipe, in the same class, in the first session too,
\* and the third is of the second's recipe from the other session. So the
\* second call can become a run, the first can publish an entry before it
\* decides for a foreign waiter, and the third can wait for the second's run
\* as a foreign waiter. It leaves out every other assignment of sessions and
\* recipes to the three calls. The choices are CHOOSE-based, so a
\* configuration that names it declares no session or call symmetry.
SharedFirstSession == CHOOSE s \in Sessions : TRUE
SharedOtherSession == CHOOSE s \in Sessions : s # SharedFirstSession
SharedFirstSessionSet == {SharedFirstSession}
SharedFirstCall == CHOOSE c \in Calls : TRUE
SharedOtherCall == CHOOSE c \in Calls : c # SharedFirstCall
SharedThreeScenario ==
    \A i \in InvocationIds :
        /\ invocations[i].sess =
             IF i = 3 THEN SharedOtherSession ELSE SharedFirstSession
        /\ invocations[i].call =
             IF i = 1 THEN SharedOtherCall ELSE SharedFirstCall

\* The first call is never canceled, and it has finished before the second
\* starts (a CONSTRAINT, alone or as part of a scenario).
FirstCallFinishesAlone ==
    /\ Len(invocations) >= 1 => ~invocations[1].ownCancel
    /\ Len(invocations) >= 2 => invocations[1].phase \in TerminalPhases

\* The mixed_closing_above scenario (CONSTRAINT): the first call finishes
\* alone, and the later ones are of the other call. It names no session or
\* call, so both symmetries stay.
ClosingAboveScenario ==
    /\ FirstCallFinishesAlone
    /\ \A i \in InvocationIds :
         i >= 2 => invocations[i].call # invocations[1].call

\* A call starts only once every earlier one has finished, and only the last
\* may be canceled (CONSTRAINT). What it gives up: two calls in flight at
\* once, so two results still attaching, or two whose callers haven't claimed
\* them yet, are never reached together. The last call still passes through
\* each such state.
CallsDontOverlap ==
    \A i \in 1..(Len(invocations) - 1) :
        /\ invocations[i].phase \in TerminalPhases
        /\ ~invocations[i].ownCancel

\* The mixed_keeps_circle scenario (CONSTRAINT), with PairAndOne: calls that
\* don't overlap, the first two in one session and the rest in the other. The
\* first makes R, of the odd call; the second and third make S and U, of the
\* class that the two other calls share. The last only holds R and U, so it is
\* of the odd call too. It declares no session symmetry, since CHOOSE picks
\* the first session.
KeepsCircleScenario ==
    /\ CallsDontOverlap
    /\ LET first == CHOOSE s \in Sessions : TRUE
       IN \A i \in InvocationIds :
            /\ (invocations[i].sess = first) = (i <= 2)
            /\ ClassOf[invocations[i].call] =
                 IF i \in {2, 3} THEN "k1" ELSE "k2"

\* The mixed_keeps_expiry scenario (CONSTRAINT), with PairAndOne: calls that
\* don't overlap, all of the class of two, the first two in one session and
\* the last in the other. It declares no session symmetry, since CHOOSE picks
\* the first session.
KeepsExpiryScenario ==
    /\ CallsDontOverlap
    /\ \A i \in InvocationIds :
         /\ (invocations[i].sess = SharedFirstSession) = (i <= 2)
         /\ ClassOf[invocations[i].call] = "k1"

\* The same three calls with the first call finishing alone
\* (CONSTRAINT): the first call's entry is published, its
\* session holds it and its run is over when the second call and its foreign
\* waiter begin, so a configuration about the second call's run (the
\* attachment of an earlier result, a result it borrows) does not pay for the
\* first call's own interleavings. A first call that left early would leave its
\* run going beside the others, which multiplies the states by thousands: a
\* first configuration without this form did not finish in 25 minutes.
SharedEarlierScenario ==
    /\ SharedThreeScenario
    /\ FirstCallFinishesAlone

\* The two-call form for the liveness configuration (CONSTRAINT): the first
\* call is in the first session and the second in the other, so the second
\* can wait for the first's run as a foreign waiter, or run itself.
SharedTwoScenario ==
    \A i \in InvocationIds :
        invocations[i].sess = IF i = 1 THEN SharedFirstSession ELSE SharedOtherSession

\* The session whose runs bind their results to it (BoundHandle): the first
\* session, which the shared-run configurations name s1. The scenario needs no
\* session symmetry.
BindingSession == CHOOSE s \in Sessions : TRUE

\* The index after run o leaves it (retireOngoingCallLocked): the entry of its
\* (call, session) goes only while o is still the one it names.
IndexWithout(o) ==
    IF ongoingCalls[o].inIndex
    THEN [ongoingCallIndex EXCEPT
            ![<<ongoingCalls[o].call, ongoingCalls[o].sess>>] = 0]
    ELSE ongoingCallIndex


(***************************************************************************)
(* The release cascade: collect every registered result whose count is     *)
(* zero, drop its dependency edges, decrement the dependencies, repeat.    *)
(*                                                                         *)
(* Mirrors collectUnownedResultsLocked (cache.go:1360-1406), which runs    *)
(* inside the same egraphMu critical section as whatever decrement         *)
(* triggered it. released=TRUE conservatively means cleanup hooks are now  *)
(* eligible to have run; Go invokes them just after dropping egraphMu.     *)
(* Making the result dead at collection is the earlier, dangerous side of  *)
(* that small interval for every returned-live safety check.               *)
(***************************************************************************)
RECURSIVE Cascade(_)
Cascade(rf) ==
    LET dead == {r \in DOMAIN rf : rf[r].registered /\ rf[r].own = 0}
    IN IF dead = {} THEN rf
       ELSE Cascade(
         [r \in DOMAIN rf |->
            IF r \in dead
            THEN [rf[r] EXCEPT !.registered = FALSE,
                               !.released = TRUE,
                               !.deps = {},
                               !.lateDeps = {},
                               !.keeps = {},
                               \* nothing reads the rest of its mixed-run
                               \* state either
                               !.run = "none",
                               !.closed = FALSE,
                               !.dropEdge = FALSE,
                               !.closedTruth = FALSE,
                               !.required = @ \ MixedHandles]
            \* a dependency and a keep of one result are two units
            ELSE [rf[r] EXCEPT !.own = @ -
                    (Cardinality({p \in dead : r \in rf[p].deps})
                       + (IF KeeperReleaseGuard
                          THEN Cardinality({p \in dead : r \in rf[p].keeps})
                          ELSE 0))]])

\* Drop one ownership edge from r, then run the cascade.
DecAndCascade(rf, r) == Cascade([rf EXCEPT ![r].own = @ - 1])

\* Whether owned is from, or from owns it through dependencies and keeps
\* (ownsLocked).
OwnsIn(rf, from, owned) ==
    LET RECURSIVE Cl(_, _)
        Cl(frontier, seen) ==
            LET next == UNION {rf[p].deps \cup rf[p].keeps : p \in frontier}
                          \ seen
            IN IF next = {} THEN seen ELSE Cl(next, seen \cup next)
    IN owned \in Cl({from}, {from})

\* Release, one at a time, the keeps of the results in below whose source
\* owns r, each judged on what the earlier releases left, as
\* giveWayLocked's walk does.
RECURSIVE DropKeeps(_, _, _)
DropKeeps(rf, r, below) ==
    LET circle == {e \in below \X DOMAIN rf :
                     e[2] \in rf[e[1]].keeps /\ OwnsIn(rf, e[2], r)}
    IN IF circle = {} THEN rf
       ELSE LET e == CHOOSE x \in circle : TRUE
            IN DropKeeps([rf EXCEPT ![e[1]].keeps = @ \ {e[2]},
                                    ![e[2]].own = @ - 1], r, below)

\* giveWayLocked: r has just come to depend on deps. A keep that makes one
\* of them, or something it depends on, own r back is released, and what
\* that leaves unowned is collected in the same step. It returns early when
\* there is no keep at all, or no result owns r: then no circle runs through
\* r.
GiveWay(rf, r, deps) ==
    IF \/ ~GiveWayGuard
       \/ \A p \in DOMAIN rf : rf[p].keeps = {}
       \/ ~\E p \in DOMAIN rf :
             rf[p].registered /\ r \in rf[p].deps \cup rf[p].keeps
    THEN rf
    ELSE LET below == UNION {DepClosureIn(rf, d) : d \in deps} \ {r}
             dropped == DropKeeps(rf, r, below)
         IN IF dropped = rf THEN rf ELSE Cascade(dropped)

\* mayRetainLocked: a result that requires a mixed handle gets no retention
\* edge.
MayRetain(r) == ~MayRetainGuard \/ res[r].required \cap MixedHandles = {}

\* The handles after a claim that stands for trackSessionResult, a waiter's
\* or an attachment's: the session is given every mixed handle that the
\* claimed result requires (giveMixedHandles). No claim that follows a
\* lookup or a load by ID gives any: those check the handles first.
ClaimedHandles(s, r) ==
    [sessionRelease EXCEPT ![s].handles =
        @ \cup (IF ClaimHandleGuard
                THEN res[r].required \cap MixedHandles ELSE {})]

---------------------------------------------------------------------------
\* The empty cache: no results, no calls in flight, nothing owned.
(***************************************************************************)
(* IMPORTED INITIAL STATES. After a clean restart,                         *)
(* importPersistedState (cache_persistence_import.go:15) rebuilds the      *)
(* retained graph: results whose ownership comes entirely from persisted   *)
(* edges and dependency edges - no session edges, no holds - with some     *)
(* payloads decoded eagerly and others left as encoded envelopes for the   *)
(* read barrier to decode on first use. The model can start from any       *)
(* such graph of up to two results: every result must be retained          *)
(* (persisted itself, or the dependency of a retained result), deps point  *)
(* only at earlier record slots, and ownership counts are computed from    *)
(* the edges exactly as import's increments do.                            *)
(***************************************************************************)

ImportedResult(c, persistedFlag, depsSet, ownVal, payloadVal, dirtyAtSnapshotFlag,
               handleVal, requiredVal, savedVal, absentVal, observedVal) ==
    LET rec == [call |-> c, registered |-> TRUE, released |-> FALSE,
     own |-> ownVal, deps |-> depsSet,
     \* The persistence schema records deps with no kind distinction, so a
     \* pre-restart retention edge comes back as an ordinary dep: imported
     \* rows start with no lateDeps marking, which makes DataRequired
     \* conservative (larger) for them.
     lateDeps |-> {},
     persisted |-> persistedFlag, barrier |-> "none",
     \* a merged or initial imported value isn't declined; Restart restores
     \* a saved row's mark, and its truth, over these
     declined |-> FALSE, declinedTruth |-> FALSE,
     \* mixed runs (ModelMixedRuns); Restart restores a saved row's run and
     \* closing over these
     keeps |-> {}, closed |-> FALSE, dropEdge |-> FALSE, run |-> "none",
     closedTruth |-> FALSE,
     \* part sources (ModelOffers): none until a merge or an offer brings one
     offers |-> {}, managed |-> FALSE, shell |-> FALSE, cloudRow |-> FALSE,
     acquired |-> {}, nativeWrote |-> {},
     decodeArm |-> TRUE, armedWithOffer |-> FALSE,
     attachErrRefusal |-> FALSE,
     payload |-> payloadVal, decodePhase |-> "idle", decodeErr |-> "none",
     decodeGen |-> 0, persistSyncPending |-> FALSE,
     dirtyAtSnapshot |-> dirtyAtSnapshotFlag,
     imported |-> TRUE,
     \* D1/D9 state; restored rows override it (WithIndexState)
     expired |-> FALSE, indexed |-> TRUE, replacements |-> 0,
     \* session-resource validation: handle mirrors sessionResourceHandle set by
     \* the import row (env.SessionResourceHandle), required is the STORED set
     \* from the import's dependency-first recompute.
     handle |-> handleVal, required |-> requiredVal,
     savedParts |-> savedVal, partComputed |-> observedVal, absentParts |-> absentVal,
     openDemand |-> {}, badCompute |-> FALSE, badOpen |-> FALSE, badReopen |-> FALSE,
     successfulOpens |-> {},
     directVisited |-> FALSE,
     lazyCb |-> [g \in LazyGroups |-> "none"],
     lazyConsumed |-> [g \in LazyGroups |-> TRUE],
     lazySweepOwner |-> [g \in LazyGroups |-> "none"],
     lazySweepEval |-> [g \in LazyGroups |-> 0],
     lazyComplete |-> [g \in LazyGroups |-> FALSE],
     lazyPhase |-> [g \in LazyGroups |-> "idle"],
     lazyCancel |-> [g \in LazyGroups |-> FALSE],
     lazySyncPending |-> [g \in LazyGroups |-> FALSE],
     lazyWaiters |-> [g \in LazyGroups |-> 0],
     lazyRunning |-> [g \in LazyGroups |-> 0],
     lazyTokenSession |-> [g \in LazyGroups |-> 0]]
    IN IF payloadVal = "decoded" THEN InstallContainerParts(rec) ELSE rec

\* A collected result's ID is never reused, so after a restart the slots of
\* results that were not in the snapshot stay as dead husks - present in
\* the sequence, invisible to every action (nothing matches an unregistered
\* result). This keeps IDs stable across the restart, as the Go import does.
DeadHusk ==
    [call |-> CHOOSE c \in Calls : TRUE, registered |-> FALSE,
     released |-> TRUE, own |-> 0, deps |-> {}, lateDeps |-> {},
     persisted |-> FALSE, declined |-> FALSE, declinedTruth |-> FALSE,
     keeps |-> {}, closed |-> FALSE, dropEdge |-> FALSE, run |-> "none",
     closedTruth |-> FALSE,
     offers |-> {}, managed |-> FALSE, shell |-> FALSE, cloudRow |-> FALSE,
     acquired |-> {}, nativeWrote |-> {},
     decodeArm |-> TRUE, armedWithOffer |-> FALSE,
     barrier |-> "none",
     attachErrRefusal |-> FALSE,
     payload |-> "decoded", decodePhase |-> "idle", decodeErr |-> "none",
     decodeGen |-> 0, persistSyncPending |-> FALSE,
     dirtyAtSnapshot |-> FALSE,
     imported |-> TRUE,
     expired |-> FALSE, indexed |-> FALSE, replacements |-> 0,
     handle |-> "none", required |-> {},
     savedParts |-> {}, partComputed |-> {}, absentParts |-> {},
     openDemand |-> {}, badCompute |-> FALSE, badOpen |-> FALSE, badReopen |-> FALSE,
     successfulOpens |-> {},
     directVisited |-> FALSE,
     lazyCb |-> [g \in LazyGroups |-> "none"],
     lazyConsumed |-> [g \in LazyGroups |-> TRUE],
     lazySweepOwner |-> [g \in LazyGroups |-> "none"],
     lazySweepEval |-> [g \in LazyGroups |-> 0],
     lazyComplete |-> [g \in LazyGroups |-> FALSE],
     lazyPhase |-> [g \in LazyGroups |-> "idle"],
     lazyCancel |-> [g \in LazyGroups |-> FALSE],
     lazySyncPending |-> [g \in LazyGroups |-> FALSE],
     lazyWaiters |-> [g \in LazyGroups |-> 0],
     lazyRunning |-> [g \in LazyGroups |-> 0],
     lazyTokenSession |-> [g \in LazyGroups |-> 0]]

\* A restored row keeps its expiry, whether the recipe index named it, and
\* its replacement count (results.expires_at_unix, indexed, replacements).
WithIndexState(rec, expiredVal, indexedVal, replacementsVal) ==
    [rec EXCEPT !.expired = expiredVal, !.indexed = indexedVal,
                !.replacements = replacementsVal]

\* The candidate import rows for position pos: any call, persisted or not,
\* at most one dependency and only on an earlier row, payload decoded or
\* still an envelope, and an own handle drawn from Handles or none. The own
\* handle mirrors the row's env.SessionResourceHandle. A row's indexed
\* choice applies under AllowExpire only (ImportIndexed).
ImportRowChoices(pos) ==
    [call : Calls, persisted : BOOLEAN,
     deps : {{}} \cup {{d} : d \in 1..(pos-1)},
     payload : {"decoded", "envelope"},
     handle : {"none"} \cup Handles,
     saved : IF ModelContainerPartPersistence THEN LegalSavedParts ELSE {{}},
     absent : IF ModelContainerPartPersistence THEN SUBSET (LazyParts \cap {"pFS", "pXMeta"}) ELSE {{}},
     expired : IF AllowExpire THEN BOOLEAN ELSE {FALSE},
     indexed : IF AllowExpire THEN BOOLEAN ELSE {TRUE}]

\* Focus the two-result opening/sweep question on a completed parent and
\* a child with one saved sibling and one pending copy. The empty initial
\* graph remains available, so fresh publication, sweep, and capture are
\* still explored. This scopes input rows, not transitions or completion.
ContainerSweepImportRows(pos) ==
    [call : Calls, persisted : {TRUE},
     deps : IF pos = 1 THEN {{}} ELSE {{1}},
     payload : {"decoded"}, handle : {"none"},
     saved : IF pos = 1 THEN {LazyParts} ELSE {{"pMeta", "pXMeta"}},
     absent : {{}}, expired : {FALSE}, indexed : {TRUE}]

\* Focus the retirement-across-restart question on one dependency entry,
\* unretained and possibly expired, and a retained dependent of another
\* call that depends on it. Payloads are decoded: whether an encoded
\* dependent counts as a use is recipe_expiry_deps's question. This scopes
\* input rows, not transitions: expiry, retirement, publication, flush and
\* restart all happen in the run.
DependentImportRows(pos) ==
    [call : Calls, persisted : {pos = 2},
     deps : IF pos = 1 THEN {{}} ELSE {{1}},
     payload : {"decoded"}, handle : {"none"},
     saved : {{}}, absent : {{}},
     expired : IF pos = 1 THEN BOOLEAN ELSE {FALSE}, indexed : {TRUE}]

\* Focus the filter question on one restored current entry that carries a
\* session-resource handle: a session that has not bound it cannot adopt
\* the entry, and registers its own value beside it, not indexed. One row
\* only; publication, flush and restart happen in the run.
RequirementImportRows(pos) ==
    IF pos # 1 THEN {}
    ELSE [call : Calls, persisted : {TRUE}, deps : {{}},
          payload : {"decoded"}, handle : Handles,
          saved : {{}}, absent : {{}}, expired : {FALSE}, indexed : {TRUE}]

\* Own-handle contribution of a row: {handle} unless the row has none.
OwnHandleReq(h) == IF h = "none" THEN {} ELSE {h}

\* The stored required set each row ends the import with. The import's
\* recompute walks dependencies first (importPersistedState's memoized DFS
\* over c.resultsByID), so every row reads its deps' FINAL stored sets and
\* the result is the transitive requirement, independent of map iteration
\* order. The decode installs (eager import decode and the hit path in
\* ensurePersistedHitValueLoaded) leave the session-resource fields alone.
\* The recursion is well-founded because the import graph is acyclic.
ImportRequiredFinal(D, handleOf, depsOf) ==
    LET RECURSIVE reqOf(_)
        reqOf(x) == OwnHandleReq(handleOf[x])
                      \cup UNION {reqOf(d) : d \in depsOf[x]}
    IN [x \in D |-> reqOf(x)]

\* Whether row x of a saved store is its call's current (indexed) entry. A
\* D1 engine saves one indexed entry per recipe and any number of unindexed
\* ones: dependencies, entries the session filter kept out of the index, and
\* retired entries. Under AllowExpire the row sets choose the flag. Without
\* it, each call's first row is indexed and its later rows are not: exactly
\* the import space of the model before the recipe index, with no index
\* dimension added. That leaves out stores whose current entry is a later
\* row of its call, or that have none; the recipe_* configurations' focused
\* rows and recipe_expiry_deps cover those.
ImportIndexed(g, x) ==
    IF AllowExpire THEN g[x].indexed
    ELSE \A y \in 1..(x-1) : g[y].call # g[x].call

\* Every row must be retained: a persisted root, or a dependency of some
\* row. (A flushed store contains only the retained graph.)
ImportGraphRetained(g) ==
    /\ \A x \in 1..Len(g) :
         /\ g[x].absent \subseteq g[x].saved
         /\ ModelContainerPartPersistence =>
              \A d \in g[x].deps, p \in DelegationParts :
                   p \in g[x].saved => p \in g[d].saved
    /\ \A x \in 1..Len(g) :
        g[x].persisted \/ \E y \in 1..Len(g) : x \in g[y].deps
    \* A saved store holds at most one indexed (current) entry per call.
    /\ \A x, y \in 1..Len(g) :
        (x # y /\ g[x].call = g[y].call)
            => ~(ImportIndexed(g, x) /\ ImportIndexed(g, y))

ImportOwn(g, x) ==
    (IF g[x].persisted THEN 1 ELSE 0)
      + Cardinality({y \in 1..Len(g) : x \in g[y].deps})

ImportGraphState(g) ==
    LET n        == Len(g)
        handleOf == [x \in 1..n |-> g[x].handle]
        depsOf   == [x \in 1..n |-> g[x].deps]
        required == ImportRequiredFinal(1..n, handleOf, depsOf)
    IN [x \in 1..n |->
        WithIndexState(
            ImportedResult(g[x].call, g[x].persisted, g[x].deps,
                           ImportOwn(g, x), g[x].payload, FALSE,
                           g[x].handle, required[x], g[x].saved, g[x].absent, g[x].saved),
            g[x].expired, ImportIndexed(g, x), 0)]

InitialResStates ==
    IF ModelPersistence /\ ImportInit
    THEN {ImportGraphState(g) :
             g \in {h \in {<<>>}
                        \cup {<<a>> : a \in ImportRowChoices(1)}
                        \cup {<<a, b>> : a \in ImportRowChoices(1),
                                         b \in ImportRowChoices(2)} :
                    /\ ImportGraphRetained(h)
                    /\ ~ModelContainerPartPersistence \/ Len(h) <= MaxResults}}
    ELSE {<<>>}

RegisteredResultIds == {r \in ResultIds : res[r].registered}

Init ==
    /\ invocations = <<>>
    /\ res \in InitialResStates
    /\ ongoingCalls = <<>>
    /\ ongoingCallIndex = [k \in Calls \X Sessions |-> 0]
    /\ sessionEdges = {}
    /\ countedEdges = {}
    /\ sessionRelease = [s \in Sessions |->
         [phase |-> "live", snap |-> {}, active |-> 0, exitingLazy |-> 0,
          releaseReturned |-> FALSE, waitRequested |-> FALSE,
          waitReturned |-> FALSE, handles |-> {}, closing |-> FALSE]]
    /\ evals = <<>>
    /\ epoch = 1
    /\ flushed = [closing |-> FALSE, done |-> FALSE, rows |-> <<>>]

(***************************************************************************)
(* Spawn: a client issues GetOrInitCall through a serveQuery handler. The  *)
(* cache atomically refuses a released session or increments its active    *)
(* operation count before entering lookup. The server drain additionally   *)
(* prevents new handler calls after teardown begins.                       *)
(*                                                                         *)
(* SpawnNested: a call issued from INSIDE a call executor - a resolver's   *)
(* nested Select running on the detached fn goroutine. It carries the same *)
(* session ID and is not counted by the server drain. It still enters at   *)
(* the cache boundary, where the tombstone refuses it after release.        *)
(***************************************************************************)
NewInvocation(s, c, p, o, admitted) ==
    [sess |-> s, call |-> c, persistable |-> p,
     phase |-> IF admitted THEN "lookup" ELSE "refused",
     origin |-> o,
     opActive |-> admitted,
     oc |-> 0, resId |-> 0, path |-> "none",
     \* which decode attempt this invocation is parked on (DecodeJoin): its
     \* channel is closed once res.decodeGen has moved past this value
     joinedGen |-> 0,
     \* Invocations survive a modeled restart for property checking even though
     \* their real goroutines and the cache's in-memory tombstones do not, so this
     \* field ties a refusal to the epoch whose lifecycle state produced it.
     refusedEpoch |-> IF admitted THEN 0 ELSE epoch,
     lookupBarrierAtSelection |-> "none",
     \* The stored required set of the selected hit, captured inside the
     \* selection critical section (LookupHit). This is the model of the
     \* requirement-generation capture: the generation bumps exactly when
     \* the stored set changes, so "generation unchanged since capture" and
     \* "stored set equals the capture" name the same observable, and the
     \* serve-time comparison in ReadBarrierOk reads this field.
     selRequired |-> {},
     \* Only for SharedSections = "split_stale_edge": whether the session
     \* edge existed when the selection step ran. Constant FALSE otherwise.
     selHadEdge |-> FALSE,
     \* Property-only ghost: TRUE once an action modeling THIS invocation's
     \* own ctx.Done arm has fired. See CancelOnlyOwn.
     ownCancel |-> FALSE,
     \* Shared runs (ModelSharedRuns). The invocation joined a run of
     \* another session (foreign), which run (fwRun, kept for the decision's
     \* operation), where the run's decision for it is (fwState: waiting,
     \* excluded, deciding, claimed, decided) and what it decided
     \* (fwDecision), the result it claimed (fwHit), whether the result it is
     \* served came from that decision (fwServed), whether it runs its call
     \* itself after leaving a run (ownRun), and the decision's operation on
     \* its session (fwOp), kept until the run wakes its waiters (fwOpHeld)
     \* when the session was released meanwhile. failedByRun is a
     \* property-only ghost: the invocation returned the run's failure.
     \* fwJoinedClosing is one too: the invocation joined a run whose
     \* producer's session was closing.
     foreign |-> FALSE, fwRun |-> 0, fwState |-> "none", fwDecision |-> "none",
     fwHit |-> 0, fwServed |-> FALSE, ownRun |-> FALSE,
     fwOp |-> FALSE, fwOpHeld |-> FALSE, failedByRun |-> FALSE,
     fwJoinedClosing |-> FALSE,
     retLive |-> TRUE, retOwned |-> TRUE,
     retBarrierOK |-> TRUE, retClean |-> TRUE, retResourcesBound |-> TRUE,
     \* Property-only ghost, captured at the hit serve (ReadBarrierOk):
     \* whether the served result's CURRENT stored required set was a
     \* subset of the session's bound handles at that instant. See
     \* ReturnedHitSatisfied.
     retHitSatisfied |-> TRUE]

Spawn ==
    /\ Len(invocations) < InvocationLimit
    /\ ~flushed.closing
    /\ \E s \in Sessions, c \in Calls, p \in PersistableChoices :
        /\ DrainOnRelease => sessionRelease[s].phase = "live"
        /\ LET admitted == sessionRelease[s].phase = "live" IN
           /\ invocations' = Append(invocations,
                NewInvocation(s, c, p, "handler", admitted))
           /\ sessionRelease' = IF admitted
                THEN [sessionRelease EXCEPT ![s].active = @ + 1]
                ELSE sessionRelease
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

SpawnNested ==
    /\ ModelNestedCalls
    /\ Len(invocations) < InvocationLimit
    /\ ~flushed.closing
    /\ \E s \in Sessions, c \in Calls, p \in PersistableChoices :
        /\ \E o \in OngoingCallIds :
             /\ ongoingCalls[o].sess = s
             /\ ongoingCalls[o].fnState \in {"running", "canceled"}
        /\ LET admitted == sessionRelease[s].phase = "live" IN
           /\ invocations' = Append(invocations,
                NewInvocation(s, c, p, "nested", admitted))
           /\ sessionRelease' = IF admitted
                THEN [sessionRelease EXCEPT ![s].active = @ + 1]
                ELSE sessionRelease
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

(***************************************************************************)
(* LookupHit: the lookup finds a live equivalent result whose attachment   *)
(* has not failed. The egraphMu section selects the result, then nests      *)
(* sessionMu to claim the session edge. A released-session tombstone       *)
(* refuses the claim without adding an edge. Persistable hits commit their *)
(* edge only after the read barrier and payload load succeed. The section  *)
(* holds egraphMu for reading when the hit teaches the e-graph nothing,    *)
(* and for writing otherwise (see GRANULARITY).                             *)
(*                                                                         *)
(* Go: lookupCacheForRequest, cache_egraph.go. Inside the one              *)
(* lock hold:                                                              *)
(*   - a candidate in the request's equivalence class is selected          *)
(*   - the session record and ownership unit are added together             *)
(* After the lock, an accepted hit passes the read barrier before return.  *)
(***************************************************************************)
(* LookupHitSelect / LookupHitClaim: LookupHit with its egraphMu read      *)
(* section split at the point where it nests sessionMu (SharedSections #  *)
(* "atomic"). The selection step runs the candidate pick, the resource      *)
(* filter and the requirement-generation capture; it writes only its own   *)
(* invocation. The claim step is acquireSessionResultLocked's sessionMu    *)
(* section: the tombstone check, the session edge and the atomic ownership *)
(* increment. Between them other read sections, release marking and its    *)
(* sessionMu snapshot, admission and every other lock-free step can run;   *)
(* write-locked steps cannot (WriteLockAvailable), because the read lock   *)
(* is held from selection through the claim.                               *)
(*                                                                         *)
(* Go: lookupCacheForRequest (egraphMu.RLock), lookupCacheForRequestLocked *)
(* with readOnly, claimLookupHitLocked, acquireSessionResultLocked.        *)
(***************************************************************************)
LookupHitSelect(i) ==
    /\ SharedSections # "atomic"
    /\ invocations[i].phase = "lookup"
    /\ \E r \in LookupEligibleInClass(ClassOf[invocations[i].call]) :
        /\ res[r].required \subseteq sessionRelease[invocations[i].sess].handles
        /\ invocations' = [invocations EXCEPT ![i].phase = "lookupClaim",
                                ![i].resId = r,
                                ![i].path = "hit",
                                ![i].selRequired = res[r].required,
                                ![i].lookupBarrierAtSelection = res[r].barrier,
                                ![i].selHadEdge =
                                    /\ SharedSections = "split_stale_edge"
                                    /\ <<invocations[i].sess, r>> \in sessionEdges]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

LookupHitClaim(i) ==
    /\ invocations[i].phase = "lookupClaim"
    /\ LET s == invocations[i].sess
           r == invocations[i].resId
           haveEdge == IF SharedSections = "split_stale_edge"
                       THEN invocations[i].selHadEdge
                       ELSE <<s, r>> \in sessionEdges
       IN IF sessionRelease[s].phase = "live"
          THEN /\ res' = IF haveEdge THEN res
                          ELSE [res EXCEPT ![r].own = @ + 1]
               /\ sessionEdges' = sessionEdges \cup {<<s, r>>}
               /\ countedEdges' = countedEdges \cup {<<s, r>>}
               /\ invocations' = [invocations EXCEPT ![i].phase = "readBarrier"]
          ELSE /\ UNCHANGED <<res, sessionEdges, countedEdges>>
               /\ invocations' = [invocations EXCEPT ![i].phase = "refusing",
                                       ![i].refusedEpoch = epoch]
    /\ UNCHANGED <<ongoingCalls, ongoingCallIndex, sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
LookupHit(i) ==
    /\ SharedSections = "atomic"
    /\ invocations[i].phase = "lookup"
    /\ \E r \in LookupEligibleInClass(ClassOf[invocations[i].call]) :
        \* Session-resource filter (lookupPick.offerLocked, cache_egraph.go,
        \* via sessionSatisfiesResourceRequirementsLocked):
        \* a candidate is eligible only if its STORED required set is a
        \* subset of the session's bound handles. The direction is
        \* required subset-of bound (available.Subset(required),
        \* required subset-of available), confirmed by the extra-handle-still-
        \* hits case in dagql/cache_test.go. The check reads the stored set,
        \* not TrueRequired; any satisfying candidate may be picked, not
        \* necessarily the lowest ID - that is the selection over-approximation
        \* the model already makes for LookupHit.
        /\ res[r].required \subseteq sessionRelease[invocations[i].sess].handles
        /\ LET s == invocations[i].sess
               haveEdge == <<s, r>> \in sessionEdges
           IN IF sessionRelease[s].phase = "live"
           THEN /\ res' = IF haveEdge THEN res
                           ELSE [res EXCEPT ![r].own = @ + 1]
                /\ sessionEdges' = sessionEdges \cup {<<s, r>>}
                /\ countedEdges' = countedEdges \cup {<<s, r>>}
                \* selRequired is the requirement-generation capture: taken
                \* here, inside the same critical section as the filter
                \* check and the claim, exactly where the code loads the
                \* counter before releasing egraphMu.
                /\ invocations' = [invocations EXCEPT ![i].phase = "readBarrier",
                                        ![i].resId = r,
                                        ![i].path = "hit",
                                        ![i].selRequired = res[r].required,
                                        ![i].lookupBarrierAtSelection = res[r].barrier]
           ELSE /\ UNCHANGED res
                /\ invocations' = [invocations EXCEPT ![i].phase = "refusing",
                                        ![i].resId = r,
                                        ![i].path = "hit",
                                        ![i].lookupBarrierAtSelection = res[r].barrier,
                                        ![i].refusedEpoch = epoch]
                /\ UNCHANGED <<sessionEdges, countedEdges>>
    /\ UNCHANGED <<ongoingCalls, ongoingCallIndex, sessionRelease,
                   evals, epoch, flushed>>

\* LookupMiss: the lookup finds nothing usable; fall through to the
\* singleflight. A miss is allowed even when a candidate exists - that
\* over-approximates candidate selection (the lowest-ID pick, TTL, e-graph
\* routing), which is not modeled even though the session-resource filter
\* is, and exercises the engine's accepted duplicate-execution window
\* (getOrInitCallInner, cache.go:4511).
LookupMiss(i) ==
    /\ invocations[i].phase = "lookup"
    /\ invocations' = [invocations EXCEPT ![i].phase = "join"]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* Join: an ongoing call for this (call, session) already exists - become  *)
(* one of its waiters instead of executing again.                          *)
(*                                                                         *)
(* Go: getOrInitCallInner, cache.go:4491-4506, one callsMu critical        *)
(* section: bump oc.waiters, and stamp the persistence intent (the         *)
(* atomic.Bool oc.isPersistable) onto the shared ongoingCall.              *)
(*                                                                         *)
(* The run snapshots aggregate intent when it closes admission (see        *)
(* PubUnregister), and the final handoff release commits the edge (see      *)
(* PersistThenDropHold). The guarantee is that the edge exists by the       *)
(* FINAL handoff release - not by each persistable waiter's own return; a  *)
(* non-final late joiner can return before the edge lands. That is what    *)
(* PersistableIntentDurable checks.                                        *)
(***************************************************************************)
Join(i) ==
    /\ invocations[i].phase = "join"
    /\ LET k == <<invocations[i].call, invocations[i].sess>>
           o == ongoingCallIndex[k]
       IN /\ o # 0
          /\ ongoingCalls' = [ongoingCalls EXCEPT
                ![o].waiters = @ + 1,
                ![o].isPersistable = @ \/ invocations[i].persistable]
          /\ invocations' = [invocations EXCEPT ![i].phase = "waiting", ![i].oc = o,
                                  ![i].path = "wait"]
    /\ UNCHANGED <<res, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* THE RUN. A call that misses starts a RUN: a goroutine (runCall) that    *)
(* executes the fn, publishes its result if a waiter is left to receive    *)
(* it, releases what it holds, and wakes the waiters. The caller that      *)
(* started it is the first waiter and publishes nothing itself: every      *)
(* waiter, that one included, sits in wait's select until the run closes   *)
(* waitCh, and a waiter that leaves does not stop a publication under way. *)
(*                                                                         *)
(* A run has these steps, in order:                                        *)
(*   CreateOc          starts it and takes an operation on the producer's *)
(*                     session (beginSessionOperation), so that session's  *)
(*                     cleanup waits for the run                           *)
(*   FnComplete        the fn returns, and runCall decides in the same     *)
(*                     step: a success is published, because the run only  *)
(*                     runs while a waiter is left; an error takes the     *)
(*                     run out of the index at once, publishes nothing     *)
(*                     and ends the run                                    *)
(*   FnWindDown        a canceled executor returns: nothing is published,  *)
(*                     and the run ends                                    *)
(*   Pub*              the publication state machine                       *)
(*   PubUnregister     the run leaves the index, sets published, releases  *)
(*                     its leases and notes whether it must release the    *)
(*                     handoff hold itself (no waiter left)                *)
(*   RunReleaseHold    the run releases the hold, if it must               *)
(*   RunFinishOp       ends the run's operation after waitCh closed, where *)
(*                     endRun woke the waiters first                       *)
(*                                                                         *)
(* endRun has no step of its own: the step that ends the run's work does   *)
(* it too (THE END OF THE RUN, below).                                     *)
(*                                                                         *)
(* A run that publishes nothing skips every step from Pub* to              *)
(* RunReleaseHold. The decision to publish sits in FnComplete because the  *)
(* gap between the fn's return and runCall's check of the waiter count     *)
(* shows nothing the model does not already reach: a waiter that leaves in *)
(* the gap leaves the fn running or the publication under way just as well.*)
(*                                                                         *)
(* Go: runCall, publishRun and endRun, cache.go.                           *)
(***************************************************************************)

(***************************************************************************)
(* CreateOc: no ongoing call exists - create one and start executing.      *)
(*                                                                         *)
(* Go: getOrInitCallInner miss path, still the same callsMu hold:          *)
(*   - the run's operation on the producer's session is begun              *)
(*     (beginSessionOperation); a session that is released starts no run   *)
(*     (CreateOcRefused)                                                   *)
(*   - the WithCancelCause cancel is created                               *)
(*   - the operation lease is acquired                                     *)
(*   - the ongoingCall is registered (always, because the default          *)
(*     concurrency key - the session ID - is never empty)                  *)
(*   - the run goroutine starts                                            *)
(***************************************************************************)
CreateOc(i) ==
    /\ invocations[i].phase = "join"
    /\ sessionRelease[invocations[i].sess].phase = "live"
    /\ LET k == <<invocations[i].call, invocations[i].sess>> IN
       /\ ongoingCallIndex[k] = 0
       /\ ongoingCalls' = Append(ongoingCalls,
            [call |-> invocations[i].call, sess |-> invocations[i].sess,
             waiters |-> 1, fnState |-> "running", fnErr |-> FALSE,
             outcome |-> "none", reuseFrom |-> 0,
             isPersistable |-> invocations[i].persistable,
             \* final-handoff persistence bookkeeping; see PubUnregister:
             needsPersistedEdge |-> FALSE,
             \* the resolver declined persistence (ongoingCall.persistDecline,
             \* chosen when the fn returns; see FnComplete)
             declined |-> FALSE,
             pubState |-> "none", hold |-> FALSE, resId |-> 0,
             inIndex |-> TRUE,
             \* the run holds an operation on its producer's session until
             \* endRun ends it (RunEndRunOp), or RunFinishOp after it
             runOp |-> TRUE,
             \* waitCh is closed (endRun): the waiters wake
             waitClosed |-> FALSE,
             \* publishRun set oc.published: the publication ended and the
             \* decisions for foreign waiters were made
             published |-> FALSE,
             \* no waiter was left when published was set while the handoff
             \* hold was still held, so the run itself releases the hold
             \* (RunReleaseHold); false once it did
             runReleases |-> FALSE,
             \* the run's call bound its result to its session
             \* (BindToSession): it takes no join of another session, and
             \* its result requires the session's bound handle
             bound |-> FALSE,
             \* the results the run's resolver borrowed session resources
             \* through (borrowedResults): a joiner must hold what they
             \* require
             borrowed |-> {},
             \* the results the publication's attachment pinned for the
             \* released producer session's sake while a foreign waiter was
             \* waiting (attachHold): one ownership unit each
             attachHeld |-> {},
             \* the callback goroutine holds the operation lease and the
             \* client shared-work lease from creation; see
             \* SharedLeaseReleasedWhenRetired
             sharedLease |-> TRUE,
             \* results this fn's resolver acquired via inner loads
             \* (delivered by FnInnerLoadDeliver); possession survives
             \* release marking
             acq |-> {},
             \* one in-flight inner load: claimed, delivery pending on the
             \* nested operation exit (0 = none). Inner loads are
             \* serialized per call here; concurrent resolver loads
             \* interleave across calls, not within one.
             acqPending |-> 0,
             \* SharedSections # "atomic": the result an inner load's
             \* selection step picked, its claim step still to run
             \* (0 = none). Always 0 under "atomic".
             acqSel |-> 0,
             \* the inner operation was admitted (beginSessionOperation's
             \* CAS, active incremented) and has not yet exited
             acqAdmitted |-> FALSE,
             \* an inner load was refused by release marking (before or
             \* after its claim); the fn may handle the error or propagate
             \* it as a release refusal (never as an injected failure)
             loadRefused |-> FALSE,
             \* fnErr's provenance: TRUE when the fn propagated a release
             \* refusal, FALSE for an injected failure
             fnErrRefusal |-> FALSE,
             \* the attachment hook's currently selected child (0 = none):
             \* the claim attempt consumes it, successfully or refused
             attachTarget |-> 0,
             \* an attachment-time claim was refused by release marking;
             \* consumed by the deterministic attach-failure branch
             attachRefused |-> FALSE,
             \* this publication replaced an expired entry's value in place
             \* (PubReplaceInPlace); its attachment failure also drops the
             \* entry's retention edge
             replaced |-> FALSE])
       /\ ongoingCallIndex' = [ongoingCallIndex EXCEPT ![k] = Len(ongoingCalls) + 1]
       /\ invocations' = [invocations EXCEPT ![i].phase = "waiting", ![i].oc = Len(ongoingCalls) + 1,
                               ![i].path = "wait"]
       /\ sessionRelease' = [sessionRelease EXCEPT ![invocations[i].sess].active = @ + 1]
    /\ UNCHANGED <<res, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

\* CreateOcRefused: the producer's session is released, so beginSessionOperation
\* refuses and no run starts. The call fails as any call of a released
\* session does, through the refusing flow.
CreateOcRefused(i) ==
    /\ invocations[i].phase = "join"
    /\ sessionRelease[invocations[i].sess].phase # "live"
    /\ ongoingCallIndex[<<invocations[i].call, invocations[i].sess>>] = 0
    /\ invocations' = [invocations EXCEPT ![i].phase = "refusing",
                                           ![i].refusedEpoch = epoch]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* CreateOcLeaseFail: the operation lease cannot be acquired. The call
\* discharges its newly-created cancel, ends the operation it began on the
\* session, and fails before publishing any ongoing call, result, or
\* ownership edge.
CreateOcLeaseFail(i) ==
    /\ LeaseCanFail
    /\ invocations[i].phase = "join"
    /\ sessionRelease[invocations[i].sess].phase = "live"
    /\ ongoingCallIndex[<<invocations[i].call, invocations[i].sess>>] = 0
    /\ invocations' = [invocations EXCEPT ![i].phase = "failing",
                                           ![i].path = "leaseFailure"]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* FnComplete: the executing fn finishes (the run goroutine, runCall), and *)
(* the run decides to publish or not. Three possible outcomes:             *)
(*   - "fresh": fn computed a new detached value                           *)
(*   - "reuse": fn returned an already-attached result (for example, an    *)
(*     inner call hit cache). This drives publication's canonical-         *)
(*     adoption branch. The model picks any cleanly attached result in     *)
(*     the call's class - the static-partition stand-in for output-class   *)
(*     merging. Clean attachment is required because a resolver cannot     *)
(*     obtain an attachment-errored result through any current             *)
(*     result-returning cache entry point: each such path either waits at  *)
(*     the attach barrier and returns errors instead of values, or hands   *)
(*     back a value whose clean attachment was already established.        *)
(*   - error: only when FnCanFail is on                                    *)
(***************************************************************************)
\* An inner load performed by the running fn's resolver has two phases,
\* as in the code. The CLAIM is the serve's critical section
\* (trackSessionResult inside attachResult / the hit claim in
\* lookupCacheForRequest): settled result, currently satisfied, live
\* session, session edge and ownership unit recorded, the load parked as
\* acqPending. DELIVERY is the nested operation's exit check
\* (op.finish): a live exit hands the value to the resolver (acq); if
\* release marked the session between claim and exit, the exit refuses
\* with ErrCacheSessionReleased - the recorded edge stays, but the
\* resolver never possesses the value. Possession, once delivered,
\* survives marking: release refuses new claims and undelivered exits
\* but does not revoke values a running fn already holds, so the
\* consumers (FnComplete's reuse, PubIndexFresh, PubAttachAddDep,
\* AddDepLate) read acq with no liveness guard, and both orderings -
\* claim -> mark -> refused delivery, and deliver -> mark -> completion
\* -> late refusal - are representable. No consumer reads recorded
\* edges, so a hit parked at (or denied by) the read barrier neither
\* enables nor blocks anything. What the refused resolver does with the
\* error is the fn's business (fn outcomes stay nondeterministic;
\* FnCanFail injects failures).
\* FnInnerLoadAdmit: the nested operation's admission (the
\* beginSessionOperation CAS, cache.go:202): active is incremented in
\* its own step, before any graph lock. Release marking between this
\* admission and the claim makes the claim refuse on the tombstone
\* without recording anything (FnInnerLoadPreclaimRefused).
FnInnerLoadAdmit(o) ==
    /\ ongoingCalls[o].fnState \in {"running", "canceled"}
    /\ ~ongoingCalls[o].acqAdmitted
    /\ ongoingCalls[o].acqPending = 0
    /\ sessionRelease[ongoingCalls[o].sess].phase = "live"
    /\ sessionRelease' = [sessionRelease EXCEPT
         ![ongoingCalls[o].sess].active = @ + 1]
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].acqAdmitted = TRUE]
    /\ UNCHANGED <<invocations, res, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

\* the admitted load's claim: selection and the edge claim under the
\* graph locks (lookupCacheForRequest / sharedResultByResultID /
\* acquireSessionResultLocked), egraphMu held for reading (see GRANULARITY)
FnInnerLoadClaim(o) ==
    /\ SharedSections = "atomic"
    /\ ongoingCalls[o].fnState \in {"running", "canceled"}
    /\ ongoingCalls[o].acqAdmitted
    /\ ongoingCalls[o].acqPending = 0
    /\ sessionRelease[ongoingCalls[o].sess].phase = "live"
    /\ \E r \in ResultIds :
        /\ res[r].registered
        /\ res[r].barrier \in {"none", "closedOk"}
        /\ r \notin ongoingCalls[o].acq
        /\ res[r].required \subseteq sessionRelease[ongoingCalls[o].sess].handles
        /\ LET s == ongoingCalls[o].sess
               haveEdge == <<s, r>> \in sessionEdges
           IN /\ res' = IF haveEdge THEN res
                          ELSE [res EXCEPT ![r].own = @ + 1]
              /\ sessionEdges' = sessionEdges \cup {<<s, r>>}
              /\ countedEdges' = countedEdges \cup {<<s, r>>}
        /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].acqPending = r]
    /\ UNCHANGED <<invocations, ongoingCallIndex, sessionRelease, evals, epoch, flushed>>

\* FnInnerLoadSelect / FnInnerLoadClaimCommit: FnInnerLoadClaim with its
\* egraphMu read section split where it nests sessionMu
\* (SharedSections # "atomic"), as for LookupHitSelect / LookupHitClaim.
\* The selection (sharedResultByResultID's canonical pick and resource
\* check) does not read the tombstone; the claim step does, under sessionMu,
\* and a refused claim exits the operation as FnInnerLoadPreclaimRefused
\* does. Go: sharedResultByResultID (egraphMu.RLock),
\* acquireSessionResultLocked.
FnInnerLoadSelect(o) ==
    /\ SharedSections # "atomic"
    /\ ongoingCalls[o].fnState \in {"running", "canceled"}
    /\ ongoingCalls[o].acqAdmitted
    /\ ongoingCalls[o].acqPending = 0
    /\ ongoingCalls[o].acqSel = 0
    /\ \E r \in ResultIds :
        /\ res[r].registered
        /\ res[r].barrier \in {"none", "closedOk"}
        /\ r \notin ongoingCalls[o].acq
        /\ res[r].required \subseteq sessionRelease[ongoingCalls[o].sess].handles
        /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].acqSel = r]
    /\ UNCHANGED <<invocations, res, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

FnInnerLoadClaimCommit(o) ==
    /\ ongoingCalls[o].acqSel # 0
    /\ LET s == ongoingCalls[o].sess
           r == ongoingCalls[o].acqSel
           haveEdge == <<s, r>> \in sessionEdges
       IN IF sessionRelease[s].phase = "live"
          THEN /\ res' = IF haveEdge THEN res
                          ELSE [res EXCEPT ![r].own = @ + 1]
               /\ sessionEdges' = sessionEdges \cup {<<s, r>>}
               /\ countedEdges' = countedEdges \cup {<<s, r>>}
               /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].acqPending = r,
                                                       ![o].acqSel = 0]
               /\ UNCHANGED sessionRelease
          ELSE /\ sessionRelease[s].active > 0
               /\ sessionRelease' = FinishSessionOperation(sessionRelease, s)
               /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].acqAdmitted = FALSE,
                                                       ![o].loadRefused = TRUE,
                                                       ![o].acqSel = 0]
               /\ UNCHANGED <<res, sessionEdges, countedEdges>>
    /\ UNCHANGED <<invocations, ongoingCallIndex, evals, epoch, flushed>>

\* the admitted operation resolves without claiming an existing cached
\* result - a miss, a fresh nested execution, or any other completion -
\* and exits (op.finish); nothing about possession changes
FnInnerLoadDone(o) ==
    /\ ongoingCalls[o].fnState \in {"running", "canceled"}
    /\ ongoingCalls[o].acqAdmitted
    /\ ongoingCalls[o].acqPending = 0
    /\ ongoingCalls[o].acqSel = 0
    /\ sessionRelease[ongoingCalls[o].sess].phase = "live"
    /\ sessionRelease[ongoingCalls[o].sess].active > 0
    /\ sessionRelease' = FinishSessionOperation(sessionRelease, ongoingCalls[o].sess)
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].acqAdmitted = FALSE]
    /\ UNCHANGED <<invocations, res, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

\* release marked the session between admission and claim: the claim
\* sees the tombstone and refuses with nothing recorded; the operation
\* exits (op.finish) and may trigger deferred cleanup
FnInnerLoadPreclaimRefused(o) ==
    /\ ongoingCalls[o].fnState \in {"running", "canceled"}
    /\ ongoingCalls[o].acqAdmitted
    /\ ongoingCalls[o].acqPending = 0
    /\ ongoingCalls[o].acqSel = 0
    /\ sessionRelease[ongoingCalls[o].sess].phase # "live"
    /\ sessionRelease[ongoingCalls[o].sess].active > 0
    /\ sessionRelease' = FinishSessionOperation(sessionRelease, ongoingCalls[o].sess)
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].acqAdmitted = FALSE,
                                            ![o].loadRefused = TRUE]
    /\ UNCHANGED <<invocations, res, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

FnInnerLoadDeliver(o) ==
    /\ ongoingCalls[o].fnState \in {"running", "canceled"}
    /\ ongoingCalls[o].acqPending # 0
    /\ sessionRelease[ongoingCalls[o].sess].phase = "live"
    /\ sessionRelease[ongoingCalls[o].sess].active > 0
    /\ sessionRelease' = FinishSessionOperation(sessionRelease, ongoingCalls[o].sess)
    /\ ongoingCalls' = [ongoingCalls EXCEPT
         ![o].acq = @ \cup {ongoingCalls[o].acqPending},
         ![o].acqPending = 0,
         ![o].acqAdmitted = FALSE]
    /\ UNCHANGED <<invocations, res, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

\* the operation exit refuses after release marked the session: the
\* claim's edge and unit stay recorded, possession never happens, and
\* the resolver sees the release refusal (loadRefused) with no injection
\* RunClosing: the producer's session of the run has begun to close
\* (BeginClosing).
RunClosing(o) == sessionRelease[ongoingCalls[o].sess].closing

FnInnerLoadRefused(o) ==
    /\ ongoingCalls[o].fnState \in {"running", "canceled"}
    /\ ongoingCalls[o].acqPending # 0
    /\ sessionRelease[ongoingCalls[o].sess].phase # "live"
    /\ sessionRelease[ongoingCalls[o].sess].active > 0
    /\ sessionRelease' = FinishSessionOperation(sessionRelease, ongoingCalls[o].sess)
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].acqPending = 0,
                                            ![o].acqAdmitted = FALSE,
                                            ![o].loadRefused = TRUE]
    /\ UNCHANGED <<invocations, res, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

(***************************************************************************)
(* THE END OF THE RUN (endRun): it closes waitCh, which wakes the waiters, *)
(* and ends the run's operation on its producer's session. It reads        *)
(* whether that session was released. If it was not, the operation ends    *)
(* first, so a caller that returns and releases its session finds the run  *)
(* no longer holding it. If it was, the cleanup that the operation held    *)
(* back runs when the operation ends and can take long, so the waiters     *)
(* wake first and the operation ends after (RunFinishOp). The session's    *)
(* cleanup is a separate set of actions in either order.                   *)
(*                                                                         *)
(* endRun is part of the step that ends the run's work: FnComplete's error *)
(* arms, FnWindDown, or whichever of PubUnregister, RunPublished and       *)
(* RunReleaseHold is the publication's last. A gap between the two would   *)
(* add next to nothing:                                                    *)
(*   - no action needs waitCh still open, so whatever could happen in the  *)
(*     gap can also happen after endRun;                                   *)
(*   - a release that marks the producer's session in the gap can mark     *)
(*     just before the step instead, since the step's work reads nothing   *)
(*     that the mark changes.                                              *)
(* One order is given up: a run of the same call and session that starts   *)
(* in the gap, so a release never finds that older run still holding the   *)
(* session after the newer run has finished.                               *)
(*                                                                         *)
(* With the session released, the model keeps the operation apart from     *)
(* waitCh only under ModelSharedRuns with a waiter left, who may be        *)
(* foreign and then holds no operation on this session. A waiter of the    *)
(* producer's session holds an operation of its own until it has left, so  *)
(* the cleanup can't start before it has, whichever ends first. With no    *)
(* waiter left, nobody observes waitCh. That gives up one more order: every*)
(* waiter gone and only the run's operation still holding the session.     *)
(***************************************************************************)
RunSessionLive(o) == sessionRelease[ongoingCalls[o].sess].phase = "live"

\* Whether the run's operation outlasts the step that ends the run.
RunEndDeferOp(o) ==
    ~RunSessionLive(o) /\ ModelSharedRuns /\ ongoingCalls[o].waiters > 0

\* An operation that ends here is one its session still counts. Written as an
\* implication: in an action, the checker would take each side of a
\* disjunction as a step of its own and generate the successor twice.
RunEndReady(o) ==
    ~RunEndDeferOp(o) => sessionRelease[ongoingCalls[o].sess].active > 0

\* What endRun does to the sessions and to the run's own operation.
RunEndSessionRelease(o) ==
    IF RunEndDeferOp(o)
    THEN sessionRelease
    ELSE FinishSessionOperation(sessionRelease, ongoingCalls[o].sess)

RunEndRunOp(o) == IF RunEndDeferOp(o) THEN ongoingCalls[o].runOp ELSE FALSE

FnComplete(o) ==
    /\ ongoingCalls[o].fnState = "running"
    \* the fn returns only after its awaited inner loads resolved
    /\ ongoingCalls[o].acqPending = 0
    /\ ~ongoingCalls[o].acqAdmitted
    \* A fn that is running has a waiter: the last waiter to leave cancels it
    \* (WaiterCancel), and a canceled executor ends in FnWindDown. So a
    \* success is always published (runCall's publish).
    /\ \/ /\ \E d \in PersistDeclineChoices :
               \* the resolver may have declined persistence
               \* (DeclinePersistence) before returning, whichever value it
               \* returns
               ongoingCalls' = [ongoingCalls EXCEPT ![o].fnState = "done", ![o].outcome = "fresh",
                                                  ![o].pubState = "begun", ![o].declined = d]
          /\ UNCHANGED <<ongoingCallIndex, sessionRelease>>
       \/ /\ \E r \in LiveInClass(ClassOf[ongoingCalls[o].call]), d \in PersistDeclineChoices :
               \* the fn returns a result its resolver acquired
               \* (FnInnerLoadClaim/Deliver); possession only - no claim, no
               \* liveness: release marking does not revoke a held value
               /\ res[r].barrier \in {"none", "closedOk"}
               /\ r \in ongoingCalls[o].acq
               /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].fnState = "done",
                                     ![o].outcome = "reuse", ![o].reuseFrom = r,
                                     ![o].pubState = "begun", ![o].declined = d]
          /\ UNCHANGED <<ongoingCallIndex, sessionRelease>>
       \* A failed fn takes the run out of the index at once: a caller that
       \* arrives from now on runs the call itself, not the failure of the
       \* one that ended (runCall). The run publishes nothing, releases its
       \* leases (RunAbandons) and ends (endRun).
       \/ /\ \/ FnCanFail
             \* the session's module runtime stopped (BeginClosing)
             \/ RunClosing(o)
          /\ RunEndReady(o)
          /\ sessionRelease' = RunEndSessionRelease(o)
          /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].fnState = "done", ![o].fnErr = TRUE,
                                                  ![o].inIndex = FALSE,
                                                  ![o].pubState = "skipped",
                                                  ![o].sharedLease = RunLeaseAfterAbandon(o),
                                                  ![o].runOp = RunEndRunOp(o),
                                                  ![o].waitClosed = TRUE]
          /\ ongoingCallIndex' = IndexWithout(o)
       \* a refused inner load is resolver-visible without any injection:
       \* the fn may propagate it, and observers route the error to the
       \* refusing flow (fnErrRefusal preserves its provenance) - a
       \* release refusal, never a manufactured failure
       \/ /\ ongoingCalls[o].loadRefused
          /\ RunEndReady(o)
          /\ sessionRelease' = RunEndSessionRelease(o)
          /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].fnState = "done",
                                ![o].fnErr = TRUE, ![o].fnErrRefusal = TRUE,
                                ![o].inIndex = FALSE,
                                ![o].pubState = "skipped",
                                ![o].sharedLease = RunLeaseAfterAbandon(o),
                                ![o].runOp = RunEndRunOp(o),
                                ![o].waitClosed = TRUE]
          /\ ongoingCallIndex' = IndexWithout(o)
    /\ UNCHANGED <<invocations, res, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

(***************************************************************************)
(* WaiterCancel: a waiter's own context is canceled while it waits.        *)
(*                                                                         *)
(* Go: wait's !completed branch. Go's select picks nondeterministically    *)
(* among its ready arms, so a waiter can take ctx.Done at any point of     *)
(* the run, after waitCh closed included: the action has no guard on the   *)
(* run's progress. Notes:                                                  *)
(*   - the LAST leaving waiter retires the run and cancels the fn's        *)
(*     context, unless the run is publishing: a publication goes on to     *)
(*     its end, which is the run's own. Cancellation is COOPERATIVE: the   *)
(*     fn goroutine keeps executing until it notices - fnState "canceled"  *)
(*     means "cancel requested, executor still winding down", and with     *)
(*     ModelNestedCalls the wind-down window admits nested calls until     *)
(*     FnWindDown fires                                                    *)
(*   - a canceling waiter never cuts a publication short: the run reads   *)
(*     the waiter count itself when the publication ends (PubUnregister)   *)
(*     and releases the handoff hold if no waiter is left                  *)
(*   - after the publication, the last leaving waiter releases the hold,   *)
(*     with the final persistence commit, in a separate egraphMu section   *)
(*     (see WaiterDropHoldCanceled)                                        *)
(*   - the select leaves the fn's outcome alone: fnState "done" stays      *)
(***************************************************************************)
WaiterCancel(i) ==
    /\ invocations[i].phase = "waiting"
    /\ LET o == invocations[i].oc
           last == ongoingCalls[o].waiters = 1
           dropHold == last /\ ongoingCalls[o].published /\ ongoingCalls[o].hold
       IN /\ ongoingCalls' = [ongoingCalls EXCEPT ![o] = RunAfterLeave(o)]
          /\ ongoingCallIndex' = IF LeaveRetires(o) THEN IndexWithout(o) ELSE ongoingCallIndex
          /\ invocations' = [invocations EXCEPT
                ![i].phase = IF dropHold THEN "cancelDropHold" ELSE "canceling",
                ![i].ownCancel = TRUE]
    /\ UNCHANGED <<res, sessionEdges, countedEdges, sessionRelease,
                   evals, epoch, flushed>>

\* FnWindDown: the cancel-requested executor finally exits. The run finds no
\* waiter left, so it publishes nothing, releases its leases (runCall's tail)
\* and ends (endRun), all in this one step: between the release of the leases
\* and endRun, runCall takes no lock, touches no result and wakes no waiter,
\* and a canceled run has no waiter left and is out of the index, so nothing
\* could observe the gap. Until the executor exits, its resolver can still
\* issue nested cache calls (SpawnNested) - that window permits a nested call
\* during drain, which ModelNestedCalls enables so unrelated scenarios do not
\* pay for nested-executor states. The run holds an operation on its
\* producer's session until it ends, so a canceled executor that never exited
\* would hold the session's release open; the action is therefore always
\* enabled.
FnWindDown(o) ==
    /\ ongoingCalls[o].fnState = "canceled"
    \* the executor cannot exit before its in-flight inner operation
    \* resolves (delivery or refusal); that operation is still counted
    /\ ongoingCalls[o].acqPending = 0
    /\ ~ongoingCalls[o].acqAdmitted
    /\ RunEndReady(o)
    /\ sessionRelease' = RunEndSessionRelease(o)
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].fnState = "exited",
                                            ![o].pubState = "skipped",
                                            ![o].sharedLease = RunLeaseAfterAbandon(o),
                                            ![o].runOp = RunEndRunOp(o),
                                            ![o].waitClosed = TRUE]
    /\ UNCHANGED <<invocations, res, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

\* Commit aggregate persistence intent and release the publication handoff
\* hold in one egraphMu critical section. The registration check prevents a
\* stale result pointer from recreating an edge after collection.
PersistThenDropHold(o) ==
    LET r == ongoingCalls[o].resId
        persisted == IF ongoingCalls[o].needsPersistedEdge
                           /\ res[r].registered
                           /\ ~res[r].persisted
                           /\ MayRetain(r)
                    THEN [res EXCEPT ![r].persisted = TRUE, ![r].own = @ + 1]
                    ELSE res
    IN DecAndCascade(persisted, r)

\* WaiterDropHoldCanceled: the canceled final waiter drops the handoff
\* hold in its own egraphMu section. Aggregate persistence intent is
\* committed first, so late intent survives even when the final waiter
\* departs through cancellation.
WaiterDropHoldCanceled(i) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ invocations[i].phase = "cancelDropHold"
    /\ LET o == invocations[i].oc IN
       /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].hold = FALSE]
       /\ res' = PersistThenDropHold(o)
       /\ invocations' = [invocations EXCEPT ![i].phase = "canceling"]
    /\ UNCHANGED <<ongoingCallIndex, sessionEdges, countedEdges, sessionRelease,
                   evals, epoch, flushed>>

\* WaiterObserveFnErr: the fn failed and the run ended; each waiter observes
\* the error and returns it. The run took itself out of the index when the fn
\* failed. Go: wait's completionErr path.
WaiterObserveFnErr(i) ==
    /\ invocations[i].phase = "waiting"
    /\ ~invocations[i].foreign
    /\ LET o == invocations[i].oc
       IN /\ ongoingCalls[o].waitClosed
          /\ ongoingCalls[o].fnState = "done" /\ ongoingCalls[o].fnErr
          \* the failed run left the index when its fn failed (FnComplete)
          /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].waiters = @ - 1]
          /\ UNCHANGED ongoingCallIndex
          \* a propagated release refusal enters the refusing flow; an
          \* injected or unrelated fn error stays a failure
          /\ invocations' = IF ongoingCalls[o].fnErrRefusal
               THEN [invocations EXCEPT ![i].phase = "refusing",
                                        ![i].refusedEpoch = epoch]
               ELSE [invocations EXCEPT ![i].phase = "failing"]
    /\ UNCHANGED <<res, sessionEdges, countedEdges, sessionRelease,
                   evals, epoch, flushed>>

(***************************************************************************)
(* PUBLICATION - initCompletedResult, run by the run itself (publishRun)   *)
(* when its fn succeeded and a waiter is left. The next several actions    *)
(* form its state machine, driven by oc.pubState. It runs to completion    *)
(* regardless of its waiters' contexts (the publication context is         *)
(* WithoutCancel).                                                         *)
(*                                                                         *)
(* FnComplete starts it (oc.publishing is set; the prologue sets oc.res to *)
(* a fresh empty &sharedResult{} before any lock is taken). No waiter      *)
(* reads the publication's outcome before the run closes waitCh, which is  *)
(* what makes the later initCompletedResultErr reads safe.                 *)
(***************************************************************************)
\* The value a publication installs for a freshly computed result. The
\* choices are the fn's: whether the value carries deferred lazy work
\* (lazyArm), the publishing session's own handle for it (handleChoice), and
\* its structural dependencies (deps). PubIndexFresh registers it as a new
\* entry; PubReplaceInPlace installs it into an expired entry's number.
FreshResult(o, lazyArm, handleChoice, deps) ==
    [call |-> ongoingCalls[o].call, registered |-> TRUE,
     released |-> FALSE,
     own |-> 1,
     deps |-> deps,
     lateDeps |-> {},
     persisted |-> FALSE,
     \* the call declined to persist its value (sharedResult.persistDeclined,
     \* set in initCompletedResult before indexing; a replacement in place
     \* installs it with the value, replaceResultValueInPlaceLocked)
     declined |-> ongoingCalls[o].declined,
     \* property-only: whether the value was declined, which no mutation of
     \* the mark's saving touches (DeclinedNeverPersisted reads it)
     declinedTruth |-> ongoingCalls[o].declined,
     \* mixed runs: a new value keeps nothing, is open to every session, and
     \* its own step is still to run (TakeRun)
     keeps |-> {}, closed |-> FALSE, dropEdge |-> FALSE,
     run |-> IF ModelMixedRuns /\ MixedKeeping THEN "unrun" ELSE "none",
     closedTruth |-> FALSE,
     \* a computed value has its parts: no offers, native, no writer yet
     offers |-> {}, managed |-> FALSE, shell |-> FALSE, cloudRow |-> FALSE,
     acquired |-> {}, nativeWrote |-> {},
     decodeArm |-> TRUE, armedWithOffer |-> FALSE,
     barrier |-> "open",
     attachErrRefusal |-> FALSE,
     \* fresh results have their typed payload in memory;
     \* only imported entries carry encoded envelopes
     payload |-> "decoded",
     decodePhase |-> "idle", decodeErr |-> "none",
     decodeGen |-> 0, persistSyncPending |-> FALSE,
     \* session-resource validation: own handle chosen above;
     \* required is {own handle} union the deps' STORED
     \* required sets (initCompletedResult's recompute, one
     \* level deep off each dep's stored set).
     handle |-> handleChoice,
     required |-> OwnHandleReq(handleChoice)
                    \cup UNION {res[d].required : d \in deps},
     dirtyAtSnapshot |-> FALSE,
     \* lazy-evaluation state, mirroring the lazyMu block
     \* on sharedResult (cache.go:2032-2041), per group:
     imported |-> FALSE,       \* fresh, not from the store
     \* a new value is unexpired; its replacement count starts at 0
     expired |-> FALSE, indexed |-> TRUE, replacements |-> 0,
     \* group work armed? (the value's per-group callback)
     savedParts |-> {}, absentParts |-> {}, openDemand |-> {},
     partComputed |-> IF ModelContainerPartPersistence /\ lazyArm = "none"
                      THEN LazyParts ELSE {},
     badCompute |-> FALSE, badOpen |-> FALSE, badReopen |-> FALSE,
     successfulOpens |-> {}, directVisited |-> FALSE,
     lazyCb |-> [g \in LazyGroups |->
          IF ModelContainerPartPersistence /\ g \notin OriginalGroups
          THEN "none" ELSE lazyArm],
     \* Object-side GroupConsumed is separate from the
     \* cached callback. After a failed sweep, the next
     \* demand rereads the consumed object-side state.
     lazyConsumed |-> [g \in LazyGroups |-> lazyArm = "none"
          \/ (ModelContainerPartPersistence /\ g \notin OriginalGroups)],
     \* A direct copy borrows its owner's callback token
     \* and bookkeeping. Zero eval means no copy is active.
     lazySweepOwner |-> [g \in LazyGroups |-> "none"],
     lazySweepEval |-> [g \in LazyGroups |-> 0],
     \* per-group completion latch
     lazyComplete |-> [g \in LazyGroups |-> FALSE],
     \* published attempt lifecycle, per group
     lazyPhase |-> [g \in LazyGroups |-> "idle"],
     \* attempt cancel requested, per group
     lazyCancel |-> [g \in LazyGroups |-> FALSE],
     \* lazySyncPending, per group
     lazySyncPending |-> [g \in LazyGroups |-> FALSE],
     \* current attempt's waiters, per group
     lazyWaiters |-> [g \in LazyGroups |-> 0],
     \* callbacks actually running, per group
     lazyRunning |-> [g \in LazyGroups |-> 0],
     \* active callback token owner, per group
     lazyTokenSession |-> [g \in LazyGroups |-> 0]]

\* The fn's publication choices, shared by PubIndexFresh and
\* PubReplaceInPlace. A fresh result may carry deferred lazy work (a value
\* implementing HasLazyEvaluation, whose callback registerLazyEvaluation
\* stores on the sharedResult at cache.go:3455). Which results are lazy is
\* the producer's business, so the model picks nondeterministically. A lazy
\* value arms every group of its one operation together (one Lazy op covers
\* all groups; per-group work is consumed independently later), so the
\* choice is all-or-nothing, never per group.
LazyArmChoices == IF ModelLazy THEN {"none", "armed"} ELSE {"none"}

\* The publishing session's own handle for this result: "none", or a
\* handle the session has already bound. A handle leaf's resolver calls
\* BindSessionResource before returning the leaf, so at publication the
\* handle is present; PubIndexFresh mirrors initCompletedResult's
\* recompute. A handle the session never bound is not publishable as this
\* result's own.
HandleChoices(o) ==
    IF ongoingCalls[o].bound
    THEN {BoundHandle}
    ELSE {"none"} \cup {h \in Handles : h \in sessionRelease[ongoingCalls[o].sess].handles}

\* Structural deps are results the fn's resolver acquired through inner
\* loads (FnInnerLoadClaim/Deliver): claim and session unit recorded there,
\* so publication only adds the structural edge's unit and consumes
\* possession - no liveness guard, because release marking does not revoke
\* values the fn already holds. A dep collected after its session's release
\* is skipped here; the code's structural-dep pass fails loudly there and
\* rolls the partial publication back (rollbackPartialPublicationLocked).
DepChoices(o) ==
    {{}} \cup {{d} : d \in {r \in ongoingCalls[o].acq :
                   /\ res[r].registered
                   /\ res[r].barrier \in {"none", "closedOk"}}}

\* Object finality permits an eager copy in this abstraction. It is
\* conservative: real schema construction also waits for operational
\* bookkeeping. Semantic partComputed evidence controls no action.
FreshDepsFinal(lazyArm, deps) ==
    (ModelContainerPartPersistence /\ lazyArm = "none") =>
        \A d \in deps, p \in DelegationParts : ParentPartFinal(d, p)

(***************************************************************************)
(* PubIndexFresh: publish a freshly computed value. One egraphMu critical  *)
(* section (ending at cache.go:5242) that does, in order:                  *)
(*   1. allocate and register the sharedResult - it is lookup-visible      *)
(*      from this instant, before attachment completes                     *)
(*   2. add exact dependency edges from the result-call refs, each         *)
(*      incrementing its dependency                                        *)
(*   3. take the publication handoff hold                                  *)
(*   4. arm the dependency-attachment barrier                              *)
(* Registration indexes the result as its call's current entry, so it is   *)
(* enabled when the call has no current entry, live or expired (D1).       *)
(* Otherwise the publication adopts it (PubAdoptSameCall), replaces its    *)
(* expired value in place (PubReplaceInPlace), retires it (PubRetire), or  *)
(* waits for its attachment to settle - unless the current entry is live  *)
(* and settled but its stored requirements are not covered by the         *)
(* publishing session (a late retention edge can raise them without        *)
(* changing the call): then the new value registers beside it, not         *)
(* indexed, and the session's lookups find it there.                       *)
(***************************************************************************)
SessionRejectsCurrent(o) ==
    \E r \in Current(ongoingCalls[o].call) :
        /\ ~res[r].expired
        /\ res[r].barrier \in {"none", "closedOk"}
        /\ ~(res[r].required \subseteq sessionRelease[ongoingCalls[o].sess].handles)

\* The publishing session was released while the call's current entry is
\* live but its attachment is open: publication does not wait on it, since
\* the wait would hold the session's release open for as long as that
\* attachment lasts. The new value registers beside it, not indexed.
ReleasedWhileCurrentOpen(o) ==
    /\ sessionRelease[ongoingCalls[o].sess].phase # "live"
    /\ \E r \in Current(ongoingCalls[o].call) :
        /\ ~res[r].expired
        /\ res[r].barrier = "open"

PubIndexFresh(o) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ongoingCalls[o].pubState = "begun"
    /\ ongoingCalls[o].outcome = "fresh"
    /\ \/ Current(ongoingCalls[o].call) = {}
       \/ SessionRejectsCurrent(o)
       \/ ReleasedWhileCurrentOpen(o)
    /\ Len(res) < MaxResults
    /\ \E lazyArm \in LazyArmChoices, handleChoice \in HandleChoices(o),
          deps \in DepChoices(o) :
        LET withDeps == [r \in DOMAIN res |->
                IF r \in deps THEN [res[r] EXCEPT !.own = @ + 1]
                ELSE res[r]]
            fresh == [FreshResult(o, lazyArm, handleChoice, deps)
                        EXCEPT !.indexed = ~(SessionRejectsCurrent(o) \/ ReleasedWhileCurrentOpen(o))]
        IN /\ FreshDepsFinal(lazyArm, deps)
           /\ res' = Append(withDeps, fresh)
           /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].pubState = "attaching",
                                 ![o].hold = TRUE,
                                 ![o].resId = Len(res) + 1]
    /\ UNCHANGED <<invocations, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* PubAdoptSameCall: the call's current entry is live - unexpired, its     *)
(* attachment settled clean - so publication adopts it and releases its    *)
(* own new value (D1). One egraphMu critical section takes the handoff     *)
(* hold on the adopted entry, as PubAdopt does, so no concurrent release   *)
(* can collect it; publication finishes through PubIndexReuse. The new     *)
(* value has no record here: releasing it drops its snapshots and leases,  *)
(* which the model does not track. While the current entry's attachment    *)
(* is open no publication action is enabled: publication waits for it,    *)
(* as a lookup hit waits at the read barrier. Adoption applies the         *)
(* session filter that canonical adoption applies                          *)
(* (sessionSatisfiesResourceRequirementsLocked): a session that does not   *)
(* cover the entry's stored requirements registers its own value instead   *)
(* (PubIndexFresh).                                                        *)
(***************************************************************************)
PubAdoptSameCall(o) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ongoingCalls[o].pubState = "begun"
    /\ ongoingCalls[o].outcome = "fresh"
    /\ \E r \in Current(ongoingCalls[o].call) :
        /\ ~res[r].expired
        /\ res[r].barrier \in {"none", "closedOk"}
        /\ res[r].required \subseteq sessionRelease[ongoingCalls[o].sess].handles
        /\ res' = [res EXCEPT ![r].own = @ + 1]
        /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].pubState = "adopted",
                              ![o].hold = TRUE, ![o].resId = r]
    /\ UNCHANGED <<invocations, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* PubReplaceInPlace: the call's current entry has expired and nothing     *)
(* uses it (UsedByOwnership), so the new value replaces it under the same  *)
(* number (D9). One egraphMu critical section: the entry keeps its         *)
(* identity - its number, its retention edge - and takes the new value's   *)
(* state; its                                                              *)
(* replacement count goes up by one; the new value's dependency edges      *)
(* replace the old value's, and a dependency the old value alone kept is   *)
(* collected. Nothing else refers to the entry, so no ancestor's stored    *)
(* requirement goes stale. The handoff hold is taken and the attachment    *)
(* barrier armed, as for PubIndexFresh.                                    *)
(***************************************************************************)
PubReplaceInPlace(o) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ongoingCalls[o].pubState = "begun"
    /\ ongoingCalls[o].outcome = "fresh"
    /\ \E r \in Current(ongoingCalls[o].call) :
        /\ res[r].expired
        /\ ~UsedByOwnership(r)
        \* a declined value doesn't take over a retention edge; PubRetire
        /\ ~(DeclinedRetireGuard /\ ongoingCalls[o].declined /\ res[r].persisted)
        /\ \E lazyArm \in LazyArmChoices, handleChoice \in HandleChoices(o),
              deps \in DepChoices(o) :
            LET old == res[r].deps
                oldKeeps == res[r].keeps
                fresh == FreshResult(o, lazyArm, handleChoice, deps)
                replaced == [fresh EXCEPT !.own = res[r].own + 1,
                                          !.persisted = res[r].persisted,
                                          !.decodeGen = res[r].decodeGen,
                                          !.replacements = res[r].replacements + 1]
                rf == [x \in DOMAIN res |->
                        IF x = r THEN replaced
                        ELSE [res[x] EXCEPT !.own = @
                                + (IF x \in deps /\ x \notin old THEN 1 ELSE 0)
                                - (IF x \in old /\ x \notin deps THEN 1 ELSE 0)
                                \* the old value's keeps go with it
                                - (IF x \in oldKeeps THEN 1 ELSE 0)]]
            IN /\ FreshDepsFinal(lazyArm, deps)
               /\ r \notin deps
               /\ res' = Cascade(rf)
               /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].pubState = "attaching",
                                     ![o].hold = TRUE, ![o].resId = r,
                                     ![o].replaced = TRUE]
    /\ UNCHANGED <<invocations, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* PubRetire: the call's current entry has expired and something still     *)
(* uses it, so it leaves the index and keeps serving its existing users    *)
(* only (D9). In Go the same critical section then registers the new       *)
(* value; here PubIndexFresh does it in the next step, which is enabled    *)
(* once no current entry is left. A retired entry is expired, so it is     *)
(* never a lookup candidate again.                                         *)
(***************************************************************************)
PubRetire(o) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ongoingCalls[o].pubState = "begun"
    /\ ongoingCalls[o].outcome = "fresh"
    /\ \E r \in Current(ongoingCalls[o].call) :
        /\ res[r].expired
        \* or a declined value meets an entry with a retention edge, which a
        \* replacement in place would hand it (initCompletedResult)
        /\ \/ UsedByOwnership(r)
           \/ ongoingCalls[o].declined /\ res[r].persisted
        /\ res' = [res EXCEPT ![r].indexed = FALSE]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* ADOPTION BRANCH: the fn returned an already-attached result, so         *)
(* publication adopts the canonical equivalent instead of indexing a new   *)
(* sharedResult.                                                           *)
(***************************************************************************)

\* The canonical equivalent Go picks during adoption: the lowest-ID cleanly
\* attached result in the returned result's class
\* (canonicalEquivalentSharedResultLocked with requireCleanAttachment).
\* Candidates come from the returned result's own index entries, so a
\* collected result has none and Go falls back to the returned result
\* itself; the indexing step then refuses to re-register it (the
\* PubIndexReuse failure branch). A registered returned result is always
\* its own candidate - it stays cleanly attached once published - so the
\* pick over a registered result is never empty.
CanonicalPick(o) ==
    LET rf == ongoingCalls[o].reuseFrom
        s  == ongoingCalls[o].sess
    IN IF ~res[rf].registered
       THEN rf
       \* canonicalEquivalentSharedResultLocked (cache.go:2400) gathers clean
       \* candidates, applies the session filter, and returns the lowest-ID
       \* survivor, else falls back to the returned result rf when none passes.
       ELSE LET live == {r \in LiveInClass(ClassOf[res[rf].call]) :
                            /\ res[r].barrier \in {"none", "closedOk"}
                            /\ ~res[r].expired
                            /\ res[r].required \subseteq sessionRelease[s].handles}
            IN IF live = {} THEN rf
               ELSE CHOOSE r \in live : \A q \in live : r <= q

\* PubAdopt: one egraphMu critical section both picks the canonical
\* equivalent AND takes the handoff hold (initCompletedResult's adoption
\* swap), so nothing can collect the adopted result before publication
\* finishes. Taking the hold in the same section as the pick is what makes
\* adoption safe against a concurrent session release; the regression test
\* dagql/cache_canonical_race_test.go pins that property in Go. When the
\* returned result was already collected, the pick falls back to it and the
\* hold lands on the dead slot, mirroring Go's unconditional hold
\* increment; PubIndexReuse then fails the publication.
PubAdopt(o) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ongoingCalls[o].pubState = "begun"
    /\ ongoingCalls[o].outcome = "reuse"
    /\ LET r == CanonicalPick(o) IN
        /\ res' = [res EXCEPT ![r].own = @ + 1]
        /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].pubState = "adopted",
                              ![o].hold = TRUE, ![o].resId = r]
    /\ UNCHANGED <<invocations, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* PubIndexReuse: finish publication for an adopted result - the egraphMu  *)
(* section containing indexWaitResultInEgraphLocked. Behavior:             *)
(*   - if the returned result was collected before the adoption pick, the  *)
(*     pick fell back to it, and indexWaitResultInEgraphLocked refuses to  *)
(*     re-register it: publication fails rather than serve a collected     *)
(*     result                                                              *)
(*   - no attach barrier: the adoption pick only selects cleanly attached  *)
(*     results (resWasCacheBacked skips the barrier arm)                   *)
(***************************************************************************)
PubIndexReuse(o) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ongoingCalls[o].pubState = "adopted"
    /\ LET r == ongoingCalls[o].resId IN
       IF ~res[r].registered
       THEN /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].pubState = "failed"]
            /\ UNCHANGED res
       ELSE /\ UNCHANGED res
            /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].pubState = "done"]
    /\ UNCHANGED <<invocations, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* ATTACHMENT PHASE for fresh results. attachDependencyResults runs        *)
(* OUTSIDE egraphMu (cache.go:5244) while the result is already            *)
(* lookup-visible - that is why the barrier exists. Steps:                 *)
(*   - PubAttachAddDep: attachment discovers an embedded child result and  *)
(*     records the dependency edge; each such AddExplicitDependency is     *)
(*     its own egraphMu critical section (cache.go:2660)              *)
(*   - PubFinishOk: attachment succeeded; close the barrier clean          *)
(*   - PubAttachFailDropHold: attachment failed; release the hold and      *)
(*     cascade in one egraphMu critical section                            *)
(*   - PubAttachFailCloseBarrier: close the barrier with the error in the  *)
(*     following attachDepsMu critical section                             *)
(*                                                                         *)
(* STATED ASSUMPTION: dependency edges never form a cycle. The Go cache    *)
(* does not enforce this - addExplicitDependencyLocked (cache.go:2696)     *)
(* rejects only self-edges - but cycles cannot arise in practice:          *)
(* structural (call-ref) deps always point from a newer result ID to       *)
(* older ones (a fresh result gets the highest ID after its refs already   *)
(* have theirs), and explicit attachment edges mirror the value's          *)
(* embedded-object graph, which the core types build as a DAG. A cycle     *)
(* would need two values each embedding the other, which no producer       *)
(* constructs. If one ever formed, both results would hold each other's    *)
(* ownership count above zero forever: silently permanently                *)
(* uncollectable, with no error anywhere. The NoCycle guard below bakes    *)
(* the assumption into the model so that collection-liveness properties    *)
(* stay meaningful; without it, the model could form cycles the real       *)
(* producers never build, and those model-only cycles would falsely        *)
(* defeat any "everything is eventually collected" check.                  *)
(***************************************************************************)

\* Is target reachable from start by following dependency edges? Used by
\* the NoCycle guard: adding parent -> d is allowed only if parent is not
\* already reachable from d.
DepReachable(rf, start, target) ==
    LET RECURSIVE Reach(_, _)
        Reach(frontier, seen) ==
            IF target \in frontier THEN TRUE
            ELSE LET next == UNION {rf[p].deps : p \in frontier} \ seen
                 IN IF next = {} THEN FALSE
                    ELSE Reach(next, seen \cup next)
    IN Reach({start}, {start})

PubAttachAddDep(o) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ongoingCalls[o].pubState = "attaching"
    \* no dependency edge lands after the claim refusal: the hook returned
    /\ ~ongoingCalls[o].attachRefused
    /\ \E d \in ResultIds :
        /\ res[d].registered
        \* the dep's own attachment is settled, as in PubIndexFresh: the
        \* value's embedded children were resolver-held (past their read
        \* barrier) or attached to completion by attachResult first
        /\ res[d].barrier \in {"none", "closedOk"}
        /\ d # ongoingCalls[o].resId
        /\ d \notin res[ongoingCalls[o].resId].deps
        \* the stated no-cycle assumption (see the comment block above)
        /\ ~DepReachable(res, d, ongoingCalls[o].resId)
        \* attachment deps are the value's embedded children, which the
        \* fn's resolver acquired through inner loads or attachment-time
        \* claims: possession only - the claim and session unit landed at
        \* load; this edge adds the explicit-dep unit, with no liveness
        \* guard, as in PubIndexFresh
        /\ d \in ongoingCalls[o].acq
        /\ LET p == ongoingCalls[o].resId
               newDeps == res[p].deps \cup {d}
           \* addExplicitDependencyLocked runs the ancestor cascade, but
           \* here it reduces to the parent-only recompute: the parent is a
           \* fresh result still behind its open barrier, and nothing can
           \* hold it as a dep yet (both edge-adding paths require a
           \* settled barrier on the dep), so no ancestor exists to go
           \* stale.
           IN res' = GiveWay([res EXCEPT
                ![p].deps = newDeps,
                ![p].required = OwnHandleReq(res[p].handle)
                                  \cup UNION {res[dd].required : dd \in newDeps},
                ![d].own = @ + 1], p, {d})
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, sessionRelease, evals, epoch, flushed>>

PubFinishOk(o) ==
    /\ ongoingCalls[o].pubState = "attaching"
    \* the hook returns only after its in-flight claim attempt resolved,
    \* and a claim refusal fails the attachment: initCompletedResult
    \* closes the barrier with that error
    /\ ongoingCalls[o].attachTarget = 0
    /\ ~ongoingCalls[o].attachRefused
    /\ res' = [res EXCEPT ![ongoingCalls[o].resId].barrier = "closedOk"]
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].pubState = "done"]
    /\ UNCHANGED <<invocations, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* The attachment hook's attachResult claims a cache-backed child during
\* publication - after the fn completed, so fn-time acq cannot cover it.
\* The hook SELECTS the child it will attach (no lock); the claim then
\* runs FIRST, under the graph lock, before any of the unlocked refresh
\* work (attachResult's cache-backed branch claims before
\* ensurePersistedHitValueLoaded), so a successful claim pins the target
\* for the rest of the attachment. The claim's outcomes: recorded
\* (PubAttachClaimOk), or refused on the session tombstone if release
\* marked in between (PubAttachClaimRefused - the one deterministic
\* attachment error). This path runs inside the outer operation (no
\* nested op.finish).
\*
\* Selection is restricted to targets PINNED for the publishing session,
\* mirroring the Go invariant the audit established: every production
\* acquisition path claims at acquisition, so a value's embedded child
\* is a result the session claimed directly, or one reachable through a
\* claimed result's dependency edges, which retain it while the claim's
\* edge lives. A pinned target cannot be collected by another session's
\* release, so the collected-target claim arm the pre-fix model carried
\* (the registration-guard error) is unreachable and gone; a
\* temporary probe over the attach_release_reader space confirms the
\* enabling state never occurs.
PubAttachTarget(o) ==
    /\ ongoingCalls[o].pubState = "attaching"
    /\ ongoingCalls[o].attachTarget = 0
    \* the hook returns on its first claim error: no further child is
    \* selected once the refusal latched
    /\ ~ongoingCalls[o].attachRefused
    /\ \E r \in ResultIds :
        /\ res[r].registered
        /\ res[r].barrier \in {"none", "closedOk"}
        /\ r \notin ongoingCalls[o].acq
        /\ PinnedForSession(ongoingCalls[o].sess, r)
        \* the value embeds only children the fn possessed, so a selected
        \* target satisfied the session when it was acquired; the claim
        \* below re-checks the stored set under the graph lock. Neither
        \* judges mixed handles, which this claim gives (ClaimedHandles)
        /\ res[r].required \ MixedHandles
              \subseteq sessionRelease[ongoingCalls[o].sess].handles
        /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].attachTarget = r]
    /\ UNCHANGED <<invocations, res, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

PubAttachClaimOk(o) ==
    /\ ongoingCalls[o].pubState = "attaching"
    /\ ongoingCalls[o].attachTarget # 0
    /\ sessionRelease[ongoingCalls[o].sess].phase = "live"
    \* the claim runs under the graph lock and re-checks registration
    \* (acquireSessionResultLocked's guard): selection was lock-free
    /\ res[ongoingCalls[o].attachTarget].registered
    /\ LET r == ongoingCalls[o].attachTarget
           s == ongoingCalls[o].sess
           haveEdge == <<s, r>> \in sessionEdges
       IN /\ res[r].required \ MixedHandles \subseteq sessionRelease[s].handles
          /\ res' = IF haveEdge THEN res
                      ELSE [res EXCEPT ![r].own = @ + 1]
          /\ sessionEdges' = sessionEdges \cup {<<s, r>>}
          /\ countedEdges' = countedEdges \cup {<<s, r>>}
          /\ sessionRelease' = ClaimedHandles(s, r)
          /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].acq = @ \cup {r},
                                                  ![o].attachTarget = 0]
    /\ UNCHANGED <<invocations, ongoingCallIndex, evals, epoch, flushed>>

\* release marked the session between target selection and the claim:
\* trackSessionResult refuses, nothing is recorded, and the attachment
\* fails deterministically (attachRefused arms PubAttachFailDropHold)
PubAttachClaimRefused(o) ==
    /\ ongoingCalls[o].pubState = "attaching"
    /\ ongoingCalls[o].attachTarget # 0
    /\ sessionRelease[ongoingCalls[o].sess].phase # "live"
    \* with a foreign waiter waiting the claim is held instead (PubAttachClaimHeld)
    /\ (ForeignWaiting(o) = {} \/ SharedMutation = "noAttachHold")
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].attachTarget = 0,
                                            ![o].attachRefused = TRUE]
    /\ UNCHANGED <<invocations, res, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* The same critical section takes the failed entry out of the recipe index
\* (it stops being current: FailingPublication). When the publication had
\* replaced an expired entry's value in place, the value that entry's
\* retention edge kept is gone, so the edge goes too, and the entry is
\* collected like any failed publication. Only an entry that nothing used
\* was replaced, so no dependent keeps it; a reader that hit it while its
\* attachment was open keeps it until that session releases, as for any
\* failed publication.
\* PubAttachClaimHeld: the producer's session was released and a foreign waiter
\* is waiting, so the publication does not fail: the refused claim becomes an
\* ownership unit of the run's temporary hold (acquireAttachmentClaimLocked,
\* attachHold), which ends with the publication (RunReleaseAttachHold). The
\* value embeds only children the fn possessed, so the claim stands for
\* possession, and the child is registered or the claim fails as before.
PubAttachClaimHeld(o) ==
    /\ ModelSharedRuns
    /\ SharedMutation # "noAttachHold"
    /\ ongoingCalls[o].pubState = "attaching"
    /\ ongoingCalls[o].attachTarget # 0
    /\ sessionRelease[ongoingCalls[o].sess].phase # "live"
    /\ ForeignWaiting(o) # {}
    /\ res[ongoingCalls[o].attachTarget].registered
    /\ LET r == ongoingCalls[o].attachTarget IN
       /\ res' = IF r \in ongoingCalls[o].attachHeld THEN res
                  ELSE [res EXCEPT ![r].own = @ + 1]
       /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].acq = @ \cup {r},
                                               ![o].attachHeld = @ \cup {r},
                                               ![o].attachTarget = 0]
    /\ UNCHANGED <<invocations, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* RunReleaseAttachHold: the publication ended, so what the temporary hold
\* pinned is no longer needed (releaseAttachHold): the published result owns
\* what it attached. Each unit drops and the cascade collects what that
\* leaves unowned.
RunReleaseAttachHold(o) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ongoingCalls[o].pubState \in {"done", "failed"}
    /\ ongoingCalls[o].attachHeld # {}
    /\ LET drop == [x \in DOMAIN res |->
              IF x \in ongoingCalls[o].attachHeld
              THEN [res[x] EXCEPT !.own = @ - 1] ELSE res[x]]
       IN res' = Cascade(drop)
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].attachHeld = {}]
    /\ UNCHANGED <<invocations, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

PubAttachFailDropHold(o) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    \* an injected attachment failure, or the deterministic one: an
    \* attachment-time claim attempt was refused by release marking
    /\ \/ AttachCanFail
       \/ ongoingCalls[o].attachRefused
    /\ ongoingCalls[o].pubState = "attaching"
    /\ LET r == ongoingCalls[o].resId
           unretained == IF ongoingCalls[o].replaced /\ res[r].persisted
                         THEN [res EXCEPT ![r].persisted = FALSE, ![r].own = @ - 1]
                         ELSE res
       IN res' = DecAndCascade(unretained, r)
    /\ ongoingCalls' = [ongoingCalls EXCEPT
         ![o].pubState = "attachFailClosing", ![o].hold = FALSE,
         ![o].attachTarget = 0]
    /\ UNCHANGED <<invocations, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* The barrier closes carrying the attachment error. When the failure was a
\* claim refused by the publishing session's own release (attachRefused),
\* the latched error is classified (Go: errAttachRefusedByProducerRelease
\* wrapping the barrier error in initCompletedResult): parked readers from
\* other sessions convert to a miss instead of failing
\* (ReadBarrierRefusalMiss). Injected failures stay unclassified.
PubAttachFailCloseBarrier(o) ==
    /\ ongoingCalls[o].pubState = "attachFailClosing"
    /\ res' = [res EXCEPT
         ![ongoingCalls[o].resId].barrier = "closedErr",
         ![ongoingCalls[o].resId].attachErrRefusal = ongoingCalls[o].attachRefused]
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].pubState = "failed"]
    /\ UNCHANGED <<invocations, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* PubUnregister: the publication finished and the run leaves the
\* Cache.ongoingCalls index (publishRun), in its own callsMu critical
\* section. Joining stays possible until this fires. This is also where
\* admission closes, so final persistence intent is snapshotted: publication
\* must have succeeded, a result must exist, and some admitted request must
\* have asked for persistence. The same step sets oc.published and notes
\* whether any waiter is left: if none is, nobody is left to release the hold
\* on the published result, so the run does (RunReleaseHold), and a waiter
\* that leaves after this, as the last one, releases the hold itself. A hold
\* that is already released leaves the run nothing to release, so
\* runReleases is set only for a held hold: whether the last waiter left just
\* before this step or just after it would otherwise stay a difference of the
\* run for the rest of the trace. Then the run releases its shared leases. A
\* run that is published here with no hold to release ends here (endRun).
PubUnregister(o) ==
    /\ ongoingCalls[o].pubState \in {"done", "failed"}
    /\ ongoingCalls[o].attachHeld = {}
    /\ ongoingCalls[o].inIndex
    \* With no foreign waiter to decide for, the run sets published at once;
    \* otherwise the decisions come first (RunDecide*, RunPublished).
    /\ LET decided == PendingDecisions(o) = {}
           releases == decided /\ ongoingCalls[o].waiters = 0 /\ ongoingCalls[o].hold
           ends == decided /\ ~releases
       IN /\ ends => RunEndReady(o)
          /\ ongoingCallIndex' = IndexWithout(o)
          /\ sessionRelease' = IF ends THEN RunEndSessionRelease(o) ELSE sessionRelease
          /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].inIndex = FALSE,
                ![o].published = decided,
                ![o].runReleases = releases,
                ![o].sharedLease = ongoingCalls[o].sharedLease /\ ~decided,
                ![o].runOp = IF ends THEN RunEndRunOp(o) ELSE @,
                ![o].waitClosed = IF ends THEN TRUE ELSE @,
                ![o].needsPersistedEdge =
                    /\ ongoingCalls[o].pubState = "done"
                    /\ ongoingCalls[o].resId # 0
                    /\ ongoingCalls[o].isPersistable
                    /\ ~ongoingCalls[o].declined
                    /\ ~(AdoptHandoffGuard /\ res[ongoingCalls[o].resId].declined)]
    /\ UNCHANGED <<invocations, res, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

\* RunReleaseHold: every waiter left while the run published, so the run
\* releases the hold on the published result in its own egraphMu section
\* (releaseOngoingCallHandoff), which first commits the admission-close
\* persistence intent. The run then has nothing left to release, so
\* runReleases is cleared with the hold, and the run ends (endRun).
RunReleaseHold(o) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ongoingCalls[o].published
    /\ ongoingCalls[o].runReleases
    /\ RunEndReady(o)
    /\ sessionRelease' = RunEndSessionRelease(o)
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].hold = FALSE,
                                             ![o].runReleases = FALSE,
                                             ![o].runOp = RunEndRunOp(o),
                                             ![o].waitClosed = TRUE]
    /\ res' = PersistThenDropHold(o)
    /\ UNCHANGED <<invocations, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

\* RunFinishOp: after the waiters woke, the run's operation on its producer's
\* released session ends (op.finish). If this is the last operation, the
\* cleanup that was held back is assigned here.
RunFinishOp(o) ==
    /\ ongoingCalls[o].waitClosed
    /\ ongoingCalls[o].runOp
    /\ sessionRelease[ongoingCalls[o].sess].active > 0
    /\ sessionRelease' = FinishSessionOperation(sessionRelease, ongoingCalls[o].sess)
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].runOp = FALSE]
    /\ UNCHANGED <<invocations, res, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

(***************************************************************************)
(* SHARED RUNS (ModelSharedRuns). A call that missed and finds no run of   *)
(* its own session to join may join a run of ANOTHER session that is the   *)
(* same call or one in its class: a FOREIGN waiter. The model leaves out   *)
(* cycles between runs and DeclineReuse, which the Go tests cover, and     *)
(* abstracts the call's input results away (RunRequired).                  *)
(*                                                                         *)
(* A foreign waiter differs from a waiter of the producer's session:       *)
(*   - the run decides for it when the publication finished and before     *)
(*     any waiter wakes: the ordinary selection and claim of a hit, under  *)
(*     the waiter's own session, in an operation of that session           *)
(*     (RunDecideBegin, RunDecideClaim, RunDecideEnd)                      *)
(*   - the run's failure is never its own: it runs the call itself (FwWake) *)
(*   - the run may exclude it while it goes on, because the run's result   *)
(*     is not for its session (RunBinds, RunBorrow, FwExcludedLeave)       *)
(*   - it leaves when its own session is released (FwSessionReleased)      *)
(*   - it never makes the run persistable; its own claim, a hit served     *)
(*     through the read barrier, applies its own persistence request       *)
(***************************************************************************)

\* JoinForeign: the call finds no run of its own session, and the cache joins
\* it to a run of another session that takes joins (getOrInitCallInner's
\* shared candidates, joinRunLocked). The join may be missed (CreateOc is
\* enabled too): a candidate that fails its check, or a probe that finds none.
\* A call that already ran itself after a run (ownRun) joins no run of another
\* session again. The check is what a hit would check as far as it is known
\* before the run ends: the session holds every handle the run's result
\* requires so far.
JoinForeign(i, o) ==
    /\ ModelSharedRuns
    /\ invocations[i].phase = "join"
    /\ ~invocations[i].ownRun
    /\ LET s == invocations[i].sess
           c == invocations[i].call
       IN /\ ongoingCallIndex[<<c, s>>] = 0
          /\ ongoingCalls[o].sess # s
          \* the run takes joins: it is in the index, no call bound it to its
          \* session, and its session is not being released
          /\ ongoingCalls[o].inIndex
          /\ ~ongoingCalls[o].bound
          /\ sessionRelease[ongoingCalls[o].sess].phase = "live"
          /\ (SharedMutation = "joinsAfterClosing" \/ ~RunClosing(o))
          /\ ClassOf[ongoingCalls[o].call] = ClassOf[c]
          /\ (SharedMutation = "joinUnchecked"
              \/ RunRequired(o) \subseteq sessionRelease[s].handles)
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].waiters = @ + 1]
    /\ invocations' = [invocations EXCEPT ![i].phase = "waiting", ![i].oc = o,
                           ![i].path = "wait", ![i].foreign = TRUE,
                           ![i].fwRun = o, ![i].fwState = "waiting",
                           ![i].fwJoinedClosing = RunClosing(o)]
    /\ UNCHANGED <<res, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* RunBinds: the run's resolver binds its result to its session
\* (BindToSession, bindRunToProducer). The session holds the bound handle
\* from now on, the run leaves the shared indexes, and every foreign waiter
\* the run has not begun to decide for is excluded: the run's result is not
\* for it. The result the run publishes requires the bound handle, so no
\* other session is ever served it (the decision's filter), whether or not
\* the exclusion came.
RunBinds(o) ==
    /\ ModelSharedRuns
    /\ BoundHandle # "none"
    /\ ongoingCalls[o].fnState \in {"running", "canceled"}
    /\ ~ongoingCalls[o].bound
    /\ ongoingCalls[o].sess = BindingSession
    /\ sessionRelease[ongoingCalls[o].sess].phase = "live"
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].bound = TRUE]
    /\ sessionRelease' = [sessionRelease EXCEPT
         ![ongoingCalls[o].sess].handles = @ \cup {BoundHandle}]
    /\ invocations' = [w \in InvocationIds |->
         IF w \in UndecidedForeign(o) /\ SharedMutation # "bindKeepsWaiters"
         THEN [invocations[w] EXCEPT !.fwState = "excluded"]
         ELSE invocations[w]]
    /\ UNCHANGED <<res, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

\* RunBorrow: the run's resolver borrowed session resources through a result
\* it holds (borrowedResults). The foreign waiters whose sessions lack a
\* handle that result requires are excluded at once; a call that joins later
\* is checked against it (RunRequired).
RunBorrow(o, r) ==
    /\ ModelSharedRuns
    /\ ongoingCalls[o].fnState \in {"running", "canceled"}
    /\ r \in ongoingCalls[o].acq \ ongoingCalls[o].borrowed
    /\ res[r].required # {}
    /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].borrowed = @ \cup {r}]
    /\ invocations' = [w \in InvocationIds |->
         IF /\ w \in UndecidedForeign(o)
            /\ ~(res[r].required \subseteq sessionRelease[invocations[w].sess].handles)
         THEN [invocations[w] EXCEPT !.fwState = "excluded"]
         ELSE invocations[w]]
    /\ UNCHANGED <<res, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* RunDecideBegin: the publication finished and the run takes its turn for a
\* foreign waiter that is still waiting (decideForeignWaiters). From here the
\* decision is the waiter's outcome and the run cannot exclude it. The run
\* begins an operation on the waiter's session, so releasing that session
\* waits for the decision. A session that is released already gets no
\* decision.
RunDecideBegin(o, w) ==
    /\ ModelSharedRuns
    /\ ongoingCalls[o].pubState = "done"
    /\ ~ongoingCalls[o].inIndex
    /\ ~ongoingCalls[o].published
    /\ w \in UndecidedForeign(o)
    /\ LET s == invocations[w].sess IN
       IF sessionRelease[s].phase = "live"
       THEN /\ sessionRelease' = [sessionRelease EXCEPT ![s].active = @ + 1]
            /\ invocations' = [invocations EXCEPT ![w].fwState = "deciding",
                                                  ![w].fwOp = TRUE]
       ELSE /\ UNCHANGED sessionRelease
            /\ invocations' = [invocations EXCEPT ![w].fwState = "decided",
                                                  ![w].fwDecision = "none"]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

\* RunDecideClaim: selectAndClaim, the selection and claim of a hit, with the
\* waiter's own session and request. The handoff hold pins the run's result
\* meanwhile. The run's own result is "joined"; another entry is an ordinary
\* hit; nothing the waiter's session may use is "notFound"; a session
\* released since the begin refuses the claim, which is the waiter's own
\* error. The requirement generation is captured with the selection, as for
\* any hit.
RunDecideClaim(o, w) ==
    /\ ModelSharedRuns
    /\ invocations[w].fwRun = o
    /\ invocations[w].fwState = "deciding"
    /\ LET s == invocations[w].sess
           holder == IF SharedMutation = "decideUnderProducer"
                     THEN ongoingCalls[o].sess ELSE s
           cands == {r \in LookupEligibleInClass(ClassOf[invocations[w].call]) :
                       \/ SharedMutation = "decideIgnoresHandles"
                       \/ res[r].required \subseteq sessionRelease[s].handles}
       IN IF sessionRelease[s].phase # "live"
          THEN /\ invocations' = [invocations EXCEPT ![w].fwState = "claimed",
                                                     ![w].fwDecision = "err"]
               /\ UNCHANGED <<res, sessionEdges, countedEdges>>
          ELSE IF cands = {}
          THEN /\ invocations' = [invocations EXCEPT ![w].fwState = "claimed",
                                                     ![w].fwDecision = "notFound"]
               /\ UNCHANGED <<res, sessionEdges, countedEdges>>
          ELSE \E r \in cands :
               /\ res' = IF <<holder, r>> \in sessionEdges THEN res
                         ELSE [res EXCEPT ![r].own = @ + 1]
               /\ sessionEdges' = sessionEdges \cup {<<holder, r>>}
               /\ countedEdges' = countedEdges \cup {<<holder, r>>}
               /\ invocations' = [invocations EXCEPT
                    ![w].fwState = "claimed",
                    ![w].fwDecision = IF r = ongoingCalls[o].resId
                                      THEN "joined" ELSE "hit",
                    ![w].fwHit = r,
                    ![w].selRequired = res[r].required,
                    ![w].lookupBarrierAtSelection = res[r].barrier]
    /\ UNCHANGED <<ongoingCalls, ongoingCallIndex, sessionRelease, evals, epoch, flushed>>

\* RunDecideEnd: the decision's operation on the waiter's session ends. It
\* ends before any waiter wakes, so a waiter that returns and releases its
\* session finds nothing of the run on it; an operation whose session was
\* released meanwhile ends after the waiters are woken
\* (RunFinishForeignOp), because ending it starts the session's cleanup,
\* which can take long.
RunDecideEnd(o, w) ==
    /\ ModelSharedRuns
    /\ invocations[w].fwRun = o
    /\ invocations[w].fwState = "claimed"
    /\ LET s == invocations[w].sess IN
       IF sessionRelease[s].phase = "live"
       THEN /\ sessionRelease' = FinishSessionOperation(sessionRelease, s)
            /\ invocations' = [invocations EXCEPT ![w].fwState = "decided",
                                                  ![w].fwOp = FALSE]
       ELSE /\ UNCHANGED sessionRelease
            /\ invocations' = [invocations EXCEPT ![w].fwState = "decided",
                                                  ![w].fwOpHeld = TRUE]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

\* RunPublished, for a run with foreign waiters: the decisions are made, and
\* the run sets published and notes whether any waiter is left, as
\* PubUnregister does when there is none to decide for; with no hold to
\* release, it ends (endRun).
RunPublished(o) ==
    /\ ModelSharedRuns
    /\ ongoingCalls[o].pubState \in {"done", "failed"}
    /\ ~ongoingCalls[o].inIndex
    /\ ~ongoingCalls[o].published
    /\ PendingDecisions(o) = {}
    /\ LET releases == ongoingCalls[o].waiters = 0 /\ ongoingCalls[o].hold
       IN /\ ~releases => RunEndReady(o)
          /\ sessionRelease' = IF releases THEN sessionRelease ELSE RunEndSessionRelease(o)
          /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].published = TRUE,
                ![o].runReleases = releases,
                ![o].sharedLease = FALSE,
                ![o].runOp = IF releases THEN @ ELSE RunEndRunOp(o),
                ![o].waitClosed = IF releases THEN @ ELSE TRUE]
    /\ UNCHANGED <<invocations, res, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

\* RunFinishForeignOp: endRun ends the operations of the foreign waiters'
\* sessions that outlasted the decisions (finishForeignOperations), after it
\* has woken the waiters and ended the run's own operation.
RunFinishForeignOp(o, w) ==
    /\ ModelSharedRuns
    /\ invocations[w].fwRun = o
    /\ invocations[w].fwOpHeld
    /\ ongoingCalls[o].waitClosed
    /\ ~ongoingCalls[o].runOp
    /\ sessionRelease[invocations[w].sess].active > 0
    /\ sessionRelease' = FinishSessionOperation(sessionRelease, invocations[w].sess)
    /\ invocations' = [invocations EXCEPT ![w].fwOp = FALSE, ![w].fwOpHeld = FALSE]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   evals, epoch, flushed>>

\* FwExcludedLeave: the run excluded the waiter while it went on, and the
\* waiter's select takes the exclusion: it leaves and runs its call itself.
\* A waiter whose session was released meanwhile fails as any call of a
\* released session does instead. Like any waiter that leaves, the last one
\* releases the hold on a published result.
FwExcludedLeave(i) ==
    /\ ModelSharedRuns
    /\ invocations[i].phase = "waiting"
    /\ invocations[i].foreign
    /\ invocations[i].fwState = "excluded"
    /\ LET o == invocations[i].oc
           live == sessionRelease[invocations[i].sess].phase = "live"
           dropHold == ongoingCalls[o].waiters = 1 /\ ongoingCalls[o].published
                       /\ ongoingCalls[o].hold
       IN /\ ongoingCalls' = [ongoingCalls EXCEPT ![o] = RunAfterLeave(o)]
          /\ ongoingCallIndex' = IF LeaveRetires(o) THEN IndexWithout(o) ELSE ongoingCallIndex
          /\ invocations' = [invocations EXCEPT ![i] =
                IF dropHold THEN [invocations[i] EXCEPT !.phase = "fwOwnDropHold"]
                ELSE FwOwnRun(invocations[i], live)]
    /\ UNCHANGED <<res, sessionEdges, countedEdges, sessionRelease,
                   evals, epoch, flushed>>

\* FwSessionReleased: the waiter's own session was released while it waits,
\* so nothing is left to serve it, and its wait ends with the release
\* refusal, whatever the run decided for it. Like any waiter that leaves,
\* the last one releases the hold on a published result.
FwSessionReleased(i) ==
    /\ ModelSharedRuns
    /\ invocations[i].phase = "waiting"
    /\ invocations[i].foreign
    /\ sessionRelease[invocations[i].sess].phase # "live"
    /\ LET o == invocations[i].oc
           dropHold == ongoingCalls[o].waiters = 1 /\ ongoingCalls[o].published
                       /\ ongoingCalls[o].hold
       IN /\ ongoingCalls' = [ongoingCalls EXCEPT ![o] = RunAfterLeave(o)]
          /\ ongoingCallIndex' = IF LeaveRetires(o) THEN IndexWithout(o) ELSE ongoingCallIndex
          /\ invocations' = [invocations EXCEPT
                ![i].phase = IF dropHold THEN "refusedReleaseHold" ELSE "refusing",
                ![i].refusedEpoch = epoch]
    /\ UNCHANGED <<res, sessionEdges, countedEdges, sessionRelease,
                   evals, epoch, flushed>>

\* FwWake: the run closed waitCh and the foreign waiter reads what the run
\* decided for it (finishForeignWait). The run's failure, of its fn or of its
\* publication, is never the waiter's: nothing in it says whether the waiter's
\* own session would have failed too, so the waiter runs its call itself, as
\* it does when the cache has nothing for it. A failure of the waiter's own
\* claim is its own error. A decision that found an entry is served as a hit
\* is, through the read barrier and the recheck of the session-resource
\* filter. Like any waiter that leaves, the last one releases the hold on the
\* published result; the model does that before the barrier, which only
\* leaves the waiter's own claim to protect the result there.
FwWake(i) ==
    /\ ModelSharedRuns
    /\ invocations[i].phase = "waiting"
    /\ invocations[i].foreign
    /\ invocations[i].fwState \in {"waiting", "decided"}
    /\ sessionRelease[invocations[i].sess].phase = "live"
    /\ LET o == invocations[i].oc
           p == ongoingCalls[o]
           d == invocations[i].fwDecision
           dropHold == p.waiters = 1 /\ p.hold
           runFailed == p.fnErr \/ p.pubState = "failed"
           failure == SharedMutation = "takesFailure" /\ runFailed
           ownRun == ~failure /\ (runFailed \/ d \in {"none", "notFound"})
           refused == ~failure /\ ~runFailed /\ d = "err"
           ready == [invocations[i] EXCEPT !.fwServed = TRUE, !.ownRun = TRUE,
                       !.resId = invocations[i].fwHit, !.path = "hit"]
       IN /\ p.waitClosed
          /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].waiters = @ - 1]
          /\ invocations' = [invocations EXCEPT ![i] =
                IF failure
                THEN [invocations[i] EXCEPT
                        !.phase = IF dropHold THEN "pubErrDropHold" ELSE "failing",
                        !.failedByRun = TRUE]
                ELSE IF ownRun
                THEN IF dropHold
                     THEN [invocations[i] EXCEPT !.phase = "fwOwnDropHold"]
                     ELSE FwOwnRun(invocations[i], TRUE)
                ELSE IF refused
                THEN [invocations[i] EXCEPT
                        !.phase = IF dropHold THEN "refusedReleaseHold" ELSE "refusing",
                        !.refusedEpoch = epoch]
                ELSE [ready EXCEPT !.phase = IF dropHold THEN "releaseHold"
                                             ELSE "readBarrier"]]
    /\ UNCHANGED <<res, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* FwOwnDropHold: the last waiter to leave drops the handoff hold in its own
\* egraphMu section and then runs its call itself.
FwOwnDropHold(i) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ invocations[i].phase = "fwOwnDropHold"
    /\ LET o == invocations[i].oc IN
       /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].hold = FALSE]
       /\ res' = PersistThenDropHold(o)
       /\ invocations' = [invocations EXCEPT ![i] =
            FwOwnRun(invocations[i], sessionRelease[invocations[i].sess].phase = "live")]
    /\ UNCHANGED <<ongoingCallIndex, sessionEdges, countedEdges, sessionRelease,
                   evals, epoch, flushed>>

\* WaiterObservePubErr: publication failed and the run ended; each waiter
\* observes the error and returns it, decrementing the waiter count under
\* callsMu. If the departing waiter is the last one and the handoff hold is
\* still active (the failed-adoption path keeps it held), it goes on to
\* release the hold in a separate egraphMu section - see
\* WaiterDropHoldPubErr. Go: wait's initCompletedResultErr path.
WaiterObservePubErr(i) ==
    /\ invocations[i].phase = "waiting"
    /\ ~invocations[i].foreign
    /\ LET o == invocations[i].oc
           last == ongoingCalls[o].waiters = 1
           dropHold == last /\ ongoingCalls[o].hold
       IN /\ ongoingCalls[o].waitClosed
          /\ ongoingCalls[o].pubState = "failed"
          /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].waiters = @ - 1]
          \* a release-caused publication error (the refused attachment
          \* claim) enters the refusing flow; injected attach failures
          \* stay failures
          /\ invocations' = [invocations EXCEPT
               ![i].phase = IF dropHold THEN "pubErrDropHold"
                            ELSE IF ongoingCalls[o].attachRefused
                                 THEN "refusing" ELSE "failing",
               ![i].refusedEpoch = IF ~dropHold /\ ongoingCalls[o].attachRefused
                                   THEN epoch ELSE @]
    /\ UNCHANGED <<res, ongoingCallIndex, sessionEdges, countedEdges, sessionRelease,
                   evals, epoch, flushed>>

\* WaiterDropHoldPubErr: the last waiter of a failed publication drops the
\* handoff hold in its own egraphMu section (releaseOngoingCallHandoff,
\* cache.go:4896-4914). The persistence arm is vacuous here because
\* needsPersistedEdge requires a successful publication.
WaiterDropHoldPubErr(i) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ invocations[i].phase = "pubErrDropHold"
    /\ LET o == invocations[i].oc IN
       /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].hold = FALSE]
       /\ res' = PersistThenDropHold(o)
       /\ invocations' = IF ongoingCalls[o].attachRefused
            THEN [invocations EXCEPT ![i].phase = "refusing",
                                     ![i].refusedEpoch = epoch]
            ELSE [invocations EXCEPT ![i].phase = "failing"]
    /\ UNCHANGED <<ongoingCallIndex, sessionEdges, countedEdges, sessionRelease,
                   evals, epoch, flushed>>

(***************************************************************************)
(* WAITER SUCCESS PATH. In code order (wait, after waitCh closed):         *)
(*   1. claim the session edge while the handoff                           *)
(*      hold still pins the result                                         *)
(*   2. waiters--                                                          *)
(*   3. the last waiter releases the handoff hold                          *)
(*   4. the read barrier (ensurePersistedHitValueLoaded)                   *)
(*                                                                         *)
(* The claim is one egraphMu read section with sessionMu nested inside    *)
(* it (trackSessionResult; see GRANULARITY). A released tombstone refuses  *)
(* the claim. The waiter still departs,                                    *)
(* and the final waiter still commits persistence before dropping the hold. *)
(*                                                                         *)
(* 1 and 2 are one step (WaiterClaim), though the code does them in two    *)
(* critical sections, with waiters-- under callsMu. Decrementing right     *)
(* after the claim is one of the orders the two allow, so the step reaches *)
(* nothing that they don't. In the other orders a waiter that has claimed  *)
(* is still counted while other waiters act, which changes only which      *)
(* waiter is the last and drops the hold. One such order is given up: a    *)
(* waiter that claimed before a release being last, after a waiter that    *)
(* the release refused.                                                    *)
(***************************************************************************)

WaiterClaim(i) ==
    /\ invocations[i].phase = "waiting"
    /\ ~invocations[i].foreign
    \* Ordering note: a waiter wakes only when the run closes waitCh, which
    \* is after the run left the index (PubUnregister). So no Join can
    \* interleave with waiter claims.
    /\ ongoingCalls[invocations[i].oc].waitClosed
    /\ ongoingCalls[invocations[i].oc].pubState = "done"
    /\ LET o == invocations[i].oc
           r == ongoingCalls[o].resId
           s == invocations[i].sess
           \* the last waiter goes on to release the handoff hold
           dropHold == ongoingCalls[o].waiters = 1 /\ ongoingCalls[o].hold
       IN /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].waiters = @ - 1]
          /\ IF sessionRelease[s].phase = "live"
             THEN /\ res' = IF <<s, r>> \in sessionEdges
                             THEN res ELSE [res EXCEPT ![r].own = @ + 1]
                  /\ sessionEdges' = sessionEdges \cup {<<s, r>>}
                  /\ countedEdges' = countedEdges \cup {<<s, r>>}
                  /\ sessionRelease' = ClaimedHandles(s, r)
                  /\ invocations' = [invocations EXCEPT
                           ![i].phase = IF dropHold THEN "releaseHold" ELSE "readBarrier",
                           ![i].resId = r]
             ELSE /\ invocations' = [invocations EXCEPT
                           ![i].phase = IF dropHold THEN "refusedReleaseHold" ELSE "refusing",
                           ![i].resId = r,
                           ![i].refusedEpoch = epoch]
                  /\ UNCHANGED <<res, sessionEdges, countedEdges, sessionRelease>>
    /\ UNCHANGED <<ongoingCallIndex, evals, epoch, flushed>>

\* WaiterReleaseHold: the last waiter drops the publication handoff hold,
\* in its own egraphMu section - releaseOngoingCallHandoff, which first
\* commits the admission-close persistence intent. From here on, only real
\* edges (session, dependency, persisted) keep the result alive.
\* Go: wait, cache.go:4873-4876 -> releaseOngoingCallHandoff.
WaiterReleaseHold(i) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ invocations[i].phase \in {"releaseHold", "refusedReleaseHold"}
    /\ LET o == invocations[i].oc
           refused == invocations[i].phase = "refusedReleaseHold"
       IN
       /\ ongoingCalls' = [ongoingCalls EXCEPT ![o].hold = FALSE]
       /\ res' = PersistThenDropHold(o)
       /\ invocations' = [invocations EXCEPT ![i].phase = IF refused THEN "refusing" ELSE "readBarrier"]
    /\ UNCHANGED <<ongoingCallIndex, sessionEdges, countedEdges, sessionRelease,
                   evals, epoch, flushed>>

(***************************************************************************)
(* THE READ BARRIER: every return path waits for the result's dependency   *)
(* attachment to finish before handing the result out.                     *)
(*                                                                         *)
(* Go: ensurePersistedHitValueLoaded, cache_persistence_import.go:578-604. *)
(* Outcomes: a clean barrier returns the result; an error returns the      *)
(* error, except that a hit reader observing the classified               *)
(* producer-release attachment refusal converts to a miss                  *)
(* (ReadBarrierRefusalMiss). In every case the claimed session edge        *)
(* remains until session release.                                          *)
(*                                                                         *)
(* A hit serve re-validates the session-resource filter after the barrier  *)
(* (sessionStillSatisfiesResourceRequirements): the stored required set    *)
(* can grow after the hit was selected - an attached dep while the         *)
(* result's attachment is in flight, or a requirement-carrying retention   *)
(* edge (AddDepLate) after it settled - and a stale selection must not be  *)
(* served under the smaller set. The code compares a per-result            *)
(* requirement generation, captured inside the selection critical section, *)
(* with one atomic load: unchanged means the stored set is exactly what    *)
(* the selection check validated and the serve skips the locked re-check;  *)
(* changed means the full locked filter decides. The generation bumps      *)
(* exactly when the stored set changes, so the model expresses the         *)
(* comparison as set equality with the selection capture (selRequired). A  *)
(* hit that fails the re-validation falls through to the singleflight      *)
(* (ReadBarrierResourceMismatchMiss below); result-ID value loads refuse   *)
(* instead,                                                                *)
(* which is equally a non-serve. Waiter returns are the producing          *)
(* session's own results and are not re-checked in the code either.        *)
(*                                                                         *)
(* Completion is also where each invocation records its return-time        *)
(* evidence (the ret* flags) for the properties to inspect.                *)
(***************************************************************************)
ReadBarrierOk(i) ==
    /\ invocations[i].phase = "readBarrier"
    /\ LET r == invocations[i].resId
           satisfiedNow ==
               res[r].required \subseteq sessionRelease[invocations[i].sess].handles
       IN /\ res[r].barrier \in {"none", "closedOk"}
          \* An encoded payload must be decoded before the result can be
          \* returned; the decode actions below handle that arm and loop
          \* back here once the payload is in memory. An installed payload
          \* whose owner-lease sync is still pending (persistSyncPending,
          \* Go persistLeaseSyncPending) is not served either: the caller
          \* joins or leads a sync-only attempt first.
          /\ res[r].payload = "decoded"
          /\ ~res[r].persistSyncPending
          \* the serve-time re-validation: an unchanged stored set (the
          \* generation fast path) serves without re-running the filter;
          \* a changed one serves only if the full filter passes now
          /\ invocations[i].path = "hit" =>
               \/ res[r].required = invocations[i].selRequired
               \/ satisfiedNow
          /\ invocations' = [invocations EXCEPT
               ![i].phase = IF /\ invocations[i].path = "hit"
                              /\ invocations[i].persistable
                              /\ ~(SharedMutation = "servedNoPersist"
                                    /\ invocations[i].fwServed)
                             THEN "persistHit" ELSE "returning",
               ![i].retHitSatisfied = IF invocations[i].path = "hit"
                                      THEN satisfiedNow ELSE @]
          /\ UNCHANGED res
    /\ UNCHANGED <<ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* The serve-time re-validation failed: the stored required set changed
\* after selection (the generation moved) and the full filter no longer
\* passes. The serve becomes a miss and the invocation falls through to
\* the singleflight, exactly as a selection-time miss does. The session
\* edge and its ownership unit stay until session release (the code keeps
\* the recorded claim rather than growing a decrement-and-collect path);
\* the session owns the result but was never handed its value; held-result
\* choices never consult the recorded edges, so the kept edge cannot
\* masquerade as possession.
ReadBarrierResourceMismatchMiss(i) ==
    /\ invocations[i].phase = "readBarrier"
    /\ invocations[i].path = "hit"
    /\ LET r == invocations[i].resId
       IN /\ res[r].barrier \in {"none", "closedOk"}
          /\ res[r].payload = "decoded"
          /\ ~res[r].persistSyncPending
          /\ res[r].required # invocations[i].selRequired
          /\ ~(res[r].required \subseteq sessionRelease[invocations[i].sess].handles)
          \* a hit the run's decision gave the waiter that fails its recheck
          \* makes the caller run the call itself, through the cache again
          /\ invocations' = [invocations EXCEPT
               ![i].phase = IF invocations[i].fwServed THEN "lookup" ELSE "join",
               ![i].fwServed = FALSE,
               ![i].resId = 0, ![i].path = "none",
               ![i].selRequired = {}]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* A persistable cache hit takes one additional egraphMu critical section
\* after attachment and payload loading succeed. The upsert keeps the expiry
\* computed during lookup; TTL values are abstracted from this model. The
\* registration guard prevents resurrection if the result was collected in
\* the interval before this lock acquisition. A value its call declined to
\* persist stays unpersisted; the guard reads the mark in the same section.
\* Only an upsert that changes the edge holds egraphMu for writing: the code
\* first checks, under the read lock, whether the result is collected,
\* declined or already persisted, and then changes nothing
\* (persistedEdgeUpsertUnchangedLocked).
PersistHit(i) ==
    /\ invocations[i].phase = "persistHit"
    /\ LET r == invocations[i].resId
           changes == res[r].registered /\ ~res[r].persisted
                      /\ ~(PersistHitGuard /\ res[r].declined)
                      /\ MayRetain(r)
       IN /\ changes => WriteLockAvailable
          /\ res' = IF changes
                    THEN [res EXCEPT ![r].persisted = TRUE,
                                     ![r].own = @ + 1]
                    ELSE res
          /\ invocations' = [invocations EXCEPT
               ![i].phase = "returning"]
    /\ UNCHANGED <<ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* A genuine attachment failure propagates to the parked hit reader.
ReadBarrierErrHit(i) ==
    /\ invocations[i].phase = "readBarrier"
    /\ invocations[i].path = "hit"
    /\ res[invocations[i].resId].barrier = "closedErr"
    /\ ~res[invocations[i].resId].attachErrRefusal
    /\ invocations' = [invocations EXCEPT ![i].phase = "failing"]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* The barrier closed with the classified producer-release refusal: the
\* parked hit reader is innocent (its own session may still be live and a
\* fresh execution would succeed), so its serve converts to a miss and
\* falls through to the singleflight, exactly like ReadBarrierResourceMismatchMiss.
\* The recorded session edge stays until session release. Result-ID value
\* loads keep propagating the (classified) error in the code: they name
\* one exact result and have no call to re-execute, and the model already
\* folds only their serve arm into LookupHit.
ReadBarrierRefusalMiss(i) ==
    /\ invocations[i].phase = "readBarrier"
    /\ invocations[i].path = "hit"
    /\ res[invocations[i].resId].barrier = "closedErr"
    /\ res[invocations[i].resId].attachErrRefusal
    /\ invocations' = [invocations EXCEPT
         ![i].phase = IF invocations[i].fwServed THEN "lookup" ELSE "join",
         ![i].fwServed = FALSE,
         ![i].resId = 0, ![i].path = "none",
         ![i].selRequired = {}]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

ReadBarrierErrWait(i) ==
    /\ invocations[i].phase = "readBarrier"
    /\ invocations[i].path = "wait"
    /\ res[invocations[i].resId].barrier = "closedErr"
    /\ invocations' = [invocations EXCEPT ![i].phase = "failing"]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* READER CANCELLATION (ReaderCanCancel). ensurePersistedHitValueLoaded    *)
(* waits with a select in two places: on the attach barrier               *)
(* (cache_persistence_import.go:593-596) and on another caller's decode    *)
(* (:601-604). Each has a ctx.Done arm, and Go's select picks among ready  *)
(* arms nondeterministically, so a canceled caller can fail here even on   *)
(* a healthy result whose barrier is already closed. Cancellation leaves   *)
(* the session edge in place for release.                                  *)
(* The two actions here are the attach-barrier arm, which also covers a    *)
(* reader canceling before it joined or led a decode. A reader already     *)
(* parked on a decode, or leading one, cancels through DecodeJoinCancel    *)
(* and DecodeLeadCancel below.                                             *)
(* The select exists only when attachDepsWaitCh is non-nil. Fresh results  *)
(* get the channel at publication (initCompletedResult) and keep it,       *)
(* closed, for the rest of their life (finishAttachDeps closes it and      *)
(* never clears it), so both arms stay ready for them long after the       *)
(* barrier closed. Imported rows never get the channel, so a reader of a   *)
(* result whose barrier is "none" has no ctx.Done arm here at all; hence   *)
(* the barrier # "none" guard.                                             *)
(***************************************************************************)
ReadBarrierCancelHit(i) ==
    /\ ReaderCanCancel
    /\ invocations[i].phase = "readBarrier"
    /\ invocations[i].path = "hit"
    /\ res[invocations[i].resId].barrier # "none"
    /\ invocations' = [invocations EXCEPT ![i].phase = "canceling",
                                           ![i].ownCancel = TRUE]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* The WAIT-path twin: the error propagates and the claimed session edge
\* simply remains (wait, cache.go:4884-4889) - same as ReadBarrierErrWait.
ReadBarrierCancelWait(i) ==
    /\ ReaderCanCancel
    /\ invocations[i].phase = "readBarrier"
    /\ invocations[i].path = "wait"
    /\ res[invocations[i].resId].barrier # "none"
    /\ invocations' = [invocations EXCEPT ![i].phase = "canceling",
                                           ![i].ownCancel = TRUE]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* PERSISTED-PAYLOAD DECODE. An imported result can exist                  *)
(* with its payload still encoded as a persisted envelope; the read        *)
(* barrier decodes it on first use (ensurePersistedHitValueLoaded's        *)
(* decode loop, cache_persistence_import.go:606-728). Per result:          *)
(*   - one caller becomes the decode leader (publishes                     *)
(*     persistDecodeWaitCh, :616) and performs the decode itself:          *)
(*     DecodeResult, then the install of the decoded value under           *)
(*     payloadMu (DecodeInstall), then syncResultSnapshotLeases            *)
(*   - later callers wait on that channel                                  *)
(*   - the finish (:620-627) latches the error, CLEARS the channel, and    *)
(*     closes it - so unlike the lazy singleflight there is no lingering   *)
(*     published channel: after any finish, the next demand leads a        *)
(*     fresh attempt. A failure before the install leaves the payload      *)
(*     encoded, so the next attempt decodes afresh; a failure after it     *)
(*     leaves the payload decoded and sets persistSyncPending, so the      *)
(*     next attempt retries only the lease sync (sync-only attempt).       *)
(* Channels are modeled as generations: res.decodeGen counts finishes      *)
(* and cancellations of attempts on the result, a joiner records the       *)
(* generation it joined, and its channel is closed once decodeGen has      *)
(* moved past that. A woken waiter re-reads the CURRENT latched error,     *)
(* which a newer leader may have already reset to none - in that case      *)
(* the waiter just loops: re-checks the payload and either returns it,     *)
(* rejoins the running attempt, or leads a new one. That loop is the       *)
(* "continue" in the Go, and it is why a joiner of a canceled attempt      *)
(* can still end successfully: a newer leader may have installed the       *)
(* value before the old channel closed.                                    *)
(*                                                                         *)
(* A decode failure returns an error and leaves the claimed session edge   *)
(* in place for session release.                                           *)
(*                                                                         *)
(* The decode runs on the LEADER'S OWN request context: DecodeResult is    *)
(* called on ContextWithCall(ctx, call) and syncResultSnapshotLeases on    *)
(* ctx, both the leader's ctx with no WithoutCancel. A leader canceled     *)
(* mid-decode gets a context error back and returns it as its own; the     *)
(* finish latches the error together with a retry classification           *)
(* (persistDecodeRetry, computed by lazyEvalErrorCausedByContext against   *)
(* the leader's ctx). A woken joiner reads both: a genuine failure is      *)
(* returned as the joiner's own error, while a departed leader's           *)
(* cancellation sends a healthy joiner back around the loop to lead or     *)
(* join afresh - the same shape waitForLazyEvaluation gives the lazy       *)
(* singleflight. Where the cancellation landed decides the rest: inside    *)
(* DecodeResult the payload stays encoded and the next attempt decodes     *)
(* afresh; inside the lease sync, after the install, persistSyncPending    *)
(* routes every later reader through a sync-only attempt, so the           *)
(* lease set cannot be left incompletely synchronized behind a served      *)
(* value (syncResultSnapshotLeases stores the reconciled link set only on  *)
(* full success, so a retry re-diffs from the previous stored state).      *)
(* DecodeLeadCancel, DecodeLeadFinish, and DecodeWake model exactly that;  *)
(* the decode_cancel configuration holds NoSpuriousErrors green over it.   *)
(***************************************************************************)

\* DecodeLead: a reader finds no attempt published and leads one. Two
\* shapes, decided by the payload: an encoded envelope needs the full
\* decode (DecodeResult, install, lease sync), while an installed payload
\* with persistSyncPending set needs only the lease sync - the leader
\* skips the decode and reconciles the leases (sync-only attempt).
DecodeLead(i) ==
    /\ invocations[i].phase = "readBarrier"
    /\ LET r == invocations[i].resId IN
       /\ res[r].barrier \in {"none", "closedOk"}
       /\ \/ res[r].payload = "envelope"
          \/ res[r].payload = "decoded" /\ res[r].persistSyncPending
       /\ res[r].decodePhase = "idle"
       /\ res' = [res EXCEPT ![r].decodePhase = "running",
                             ![r].decodeErr = "none"]
       /\ invocations' = [invocations EXCEPT ![i].phase = "decoding"]
    /\ UNCHANGED <<ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* DecodeInstall: DecodeResult returned a value and the leader installs it
\* under payloadMu (the block after DecodeResult in
\* ensurePersistedHitValueLoaded): res.self is set, hasValue becomes true,
\* the envelope is dropped. The attempt is still running - the channel is
\* still published and the lease sync has not run - and from this instant
\* a reader reaching the top of the loop takes the fast path and returns
\* the value without joining (ReadBarrierOk): persistSyncPending is still
\* FALSE while the attempt runs. Only a post-install FAILURE of this
\* attempt sets the flag and routes later readers through a sync-only
\* attempt.
DecodeInstall(i) ==
    /\ invocations[i].phase = "decoding"
    /\ LET r == invocations[i].resId IN
       /\ res[r].payload = "envelope"
       \* The install leaves the session-resource fields alone: the decoded
       \* shell only knows the row's own handle (the same envelope value the
       \* import row was built from), and requiredSessionResources belongs
       \* to import and publication and is read under egraphMu. (The install
       \* used to copy both fields from the shell, which reduced a non-leaf's
       \* stored set to its own handle and raced the lookup filter's read.)
       \* Whether the value may decode armed is fixed here, from what
       \* the row holds now (decodeArmsRecipe, before DecodeResult): a merged
       \* row holding an offer, or a part it already acquired, decodes as a
       \* shell (containerHoldsAcquiredPart), and an offer that retires later
       \* doesn't arm it.
       /\ res' = [res EXCEPT ![r] = InstallContainerParts([res[r] EXCEPT !.payload = "decoded",
                     !.decodeArm = ~(res[r].cloudRow /\ (res[r].offers # {} \/ res[r].acquired # {}))])]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, sessionRelease, evals, epoch, flushed>>

\* DecodeLeadFinish: the leader's attempt ends and finishPersistDecode
\* latches the outcome, clears the channel, and closes it: decodeGen moves
\* on, which is what wakes the joiners. Success requires the install to
\* have happened; the leader then loops back to the top of the read
\* barrier, where the normal return path applies. Under DecodeCanFail a
\* failure has two shapes, told apart by whether the install happened:
\*   - "failEnvelope": DecodeResult (or the resolver and call lookups
\*     before it) failed. The payload stays encoded, and the next demand
\*     leads a fresh attempt.
\*   - "failDecoded": the value was installed and syncResultSnapshotLeases
\*     then failed (AttachLease can fail). The payload stays decoded and
\*     persistSyncPending is set, so later readers do not take the fast
\*     path: the next demand leads a sync-only attempt that retries the
\*     lease reconciliation. Joiners already parked read the latched
\*     error and fail (a genuine failure is not classified retryable).
\* The finish computes persistSyncPending exactly as the Go finish does:
\* installed and failed. "ok" therefore also clears the flag after a
\* successful sync-only attempt.
DecodeLeadFinish(i) ==
    /\ invocations[i].phase = "decoding"
    /\ LET r == invocations[i].resId
           installed == res[r].payload = "decoded"
       IN
       \E outcome \in {"ok"} \cup
             (IF DecodeCanFail THEN {"failEnvelope", "failDecoded"} ELSE {}) :
          /\ outcome = "ok" => installed
          /\ outcome = "failEnvelope" => ~installed
          /\ outcome = "failDecoded" => installed
          /\ res' = [res EXCEPT ![r].decodePhase = "idle",
                                ![r].decodeErr = IF outcome = "ok"
                                                 THEN "none" ELSE "fail",
                                ![r].decodeGen = @ + 1,
                                ![r].persistSyncPending =
                                     outcome # "ok" /\ installed]
          /\ invocations' = [invocations EXCEPT ![i].phase =
               IF outcome = "ok" THEN "readBarrier" ELSE "decodeErr"]
    /\ UNCHANGED <<ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* DecodeJoin: a reader finds an attempt published and parks on its
\* channel. joinedGen records which attempt; the channel closes when
\* decodeGen moves past it. A reader only reaches the singleflight while
\* the payload is encoded or its lease sync is pending; during a fresh
\* attempt's post-install window (payload decoded, flag still FALSE) it
\* takes the fast path instead and never joins.
DecodeJoin(i) ==
    /\ invocations[i].phase = "readBarrier"
    /\ LET r == invocations[i].resId IN
       /\ res[r].barrier \in {"none", "closedOk"}
       /\ \/ res[r].payload = "envelope"
          \/ res[r].payload = "decoded" /\ res[r].persistSyncPending
       /\ res[r].decodePhase = "running"
       /\ invocations' = [invocations EXCEPT ![i].phase = "decodeJoined",
                                              ![i].joinedGen = res[r].decodeGen]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* DecodeWake: the joiner's select took its closed channel - its attempt's
\* finish or cancellation moved decodeGen past joinedGen - and it re-reads
\* the CURRENT latched error and its retry classification
\* (persistDecodeErr and persistDecodeRetry): a genuine failure ("fail")
\* is returned as the joiner's own failure; a departed leader's
\* cancellation ("cancel", classified retryable by
\* lazyEvalErrorCausedByContext against the leader's ctx) sends the
\* joiner back to the top of the read barrier, exactly like "none" (the
\* attempt succeeded or a newer leader reset the error). There it returns
\* an installed value (ReadBarrierOk), rejoins the running attempt
\* (DecodeJoin), or leads (DecodeLead). Nothing here depends on
\* decodePhase: a newer attempt may well be running. Go's retrying joiner
\* first checks its own context and returns its own cause if it is dead;
\* that check folds into the cancel actions reachable from the phases the
\* retry passes through (DecodeJoinCancel, DecodeLeadCancel), which stay
\* enabled for it, so the outcome is the same.
DecodeWake(i) ==
    /\ invocations[i].phase = "decodeJoined"
    /\ LET r == invocations[i].resId IN
       /\ res[r].decodeGen > invocations[i].joinedGen
       /\ invocations' = [invocations EXCEPT ![i].phase =
            IF res[r].decodeErr = "fail"
            THEN "decodeErr" ELSE "readBarrier"]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* DECODE CANCELLATION (ReaderCanCancel).                                  *)
(*                                                                         *)
(* DecodeLeadCancel: the leader's own context is canceled while it         *)
(* decodes. Go: the leader branch of ensurePersistedHitValueLoaded. The    *)
(* decode runs on the leader's request context, so a ctx-aware step        *)
(* returns the context error, finishPersistDecode latches it, clears the   *)
(* channel, and closes it (decodeGen moves on), and the leader returns the *)
(* error as its own. Two sites, told apart by whether the install          *)
(* (DecodeInstall) has already happened; the action is the same:           *)
(*   - before install: inside DecodeResult, or in the resolver lookup      *)
(*     before it - a snapshot reopen                                       *)
(*     (loadPersistedImmutableSnapshotByResultID), a referenced-result     *)
(*     load (LoadResultByResultID), resultServerForCall. The payload stays *)
(*     encoded and the next demand leads a fresh attempt.                  *)
(*   - after install: syncResultSnapshotLeases, still on the leader's ctx, *)
(*     returned the context error. The payload stays decoded and           *)
(*     persistSyncPending is set (the finish computes it as installed and  *)
(*     failed), so later readers lead or join a sync-only attempt that     *)
(*     retries the lease reconciliation instead of serving the value       *)
(*     over an incompletely synchronized lease set. This also covers a     *)
(*     canceled sync-only leader: the flag simply stays set.               *)
(* The latch, retry classification, clear, and close are one action. What  *)
(* each joiner then sees is decided by the generation mechanism in         *)
(* DecodeWake, including the case where a newer leader published a fresh   *)
(* channel, and possibly installed the value, before this attempt's        *)
(* joiners woke; a joiner that reads this attempt's latched "cancel"       *)
(* retries rather than failing. A canceled leader whose decode has no      *)
(* ctx-aware step still succeeds, because nothing re-checks ctx after the  *)
(* decode: DecodeInstall and DecodeLeadFinish stay enabled for it. This    *)
(* is the leader's own cancellation, so ownCancel is set.                  *)
(***************************************************************************)
DecodeLeadCancel(i) ==
    /\ ReaderCanCancel
    /\ invocations[i].phase = "decoding"
    /\ LET r == invocations[i].resId IN
       /\ res' = [res EXCEPT ![r].decodePhase = "idle",
                             ![r].decodeErr = "cancel",
                             ![r].decodeGen = @ + 1,
                             ![r].persistSyncPending =
                                  res[r].payload = "decoded"]
       /\ invocations' = [invocations EXCEPT ![i].phase = "canceling",
                                              ![i].ownCancel = TRUE]
    /\ UNCHANGED <<ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* DecodeJoinCancel: a parked joiner's select takes its own ctx.Done arm
\* (the joiner branch of ensurePersistedHitValueLoaded, which returns
\* context.Cause(ctx)). Go's select picks among ready arms
\* nondeterministically, so this fires whether or not the leader has
\* already finished. Nothing shared changes; the session edge remains.
DecodeJoinCancel(i) ==
    /\ ReaderCanCancel
    /\ invocations[i].phase = "decodeJoined"
    /\ invocations' = [invocations EXCEPT ![i].phase = "canceling",
                                           ![i].ownCancel = TRUE]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* Decode failed for a HIT-path caller.
DecodeFailHit(i) ==
    /\ invocations[i].phase = "decodeErr"
    /\ invocations[i].path = "hit"
    /\ invocations' = [invocations EXCEPT ![i].phase = "failing"]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges, sessionRelease,
                   evals, epoch, flushed>>

\* Decode failed for a WAIT-path caller: the error just propagates; the
\* session edge claimed after publication remains (wait, cache.go:4873-4876).
DecodeFailWait(i) ==
    /\ invocations[i].phase = "decodeErr"
    /\ invocations[i].path = "wait"
    /\ invocations' = [invocations EXCEPT ![i].phase = "failing"]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

\* Operation exit is the return boundary. A successful value is changed to a
\* released-session refusal when release won before this atomic decrement.
\* Cleanup cannot run before the decrement because the active count is still
\* positive; if this is the last operation, the same transition assigns it.
InvocationOperationExit(i) ==
    /\ invocations[i].phase \in InvocationExitPhases
    /\ invocations[i].opActive
    /\ LET s == invocations[i].sess
           r == invocations[i].resId
           success == invocations[i].phase = "returning"
           \* op.finish's released override applies only to a value-bearing
           \* success (finish(false) returns the original error): errors
           \* keep their provenance, and release-caused errors entered the
           \* refusing flow when they were observed, not here
           lateRefusal == success /\ sessionRelease[s].phase # "live"
           terminal == CASE lateRefusal -> "refused"
                         [] invocations[i].phase = "returning" -> "done"
                         [] invocations[i].phase = "failing" -> "failed"
                         [] invocations[i].phase = "canceling" -> "canceled"
                         [] OTHER -> "refused"
       IN /\ sessionRelease[s].active > 0
          /\ sessionRelease' = FinishSessionOperation(sessionRelease, s)
          /\ invocations' = [invocations EXCEPT
               ![i].phase = terminal,
               ![i].opActive = FALSE,
               ![i].refusedEpoch = IF lateRefusal THEN epoch ELSE @,
               ![i].retLive = IF success
                    THEN res[r].registered /\ ~res[r].released ELSE @,
               ![i].retOwned = IF success
                    THEN ProtectedReturn(s, r) ELSE @,
               ![i].retBarrierOK = IF success
                    THEN res[r].barrier \in {"none", "closedOk"} ELSE @,
               ![i].retClean = IF success THEN ~res[r].dirtyAtSnapshot ELSE @,
               \* the DATA-closure requirement of the returned result is a
               \* subset of the session's bound handles: the session was never
               \* handed a result whose payload-producing closure depends on
               \* a handle leaf it never bound. Retention edges (lateDeps)
               \* are excluded: they keep a dep alive without the parent's
               \* payload needing it, and they can land after the serve, so
               \* judging them here would flag sessions that legitimately
               \* held or produced the parent before the edge existed. The
               \* data closure of a settled result is frozen, so this exit-
               \* time recount equals the serve-time one.
               ![i].retResourcesBound = IF success
                    THEN DataRequired(r) \subseteq sessionRelease[s].handles ELSE @]
    /\ UNCHANGED <<res, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, evals, epoch, flushed>>

(***************************************************************************)
(* Release first sets the tombstone with an atomic compare-and-swap. It    *)
(* then snapshots session edges while holding the session mutex and        *)
(* publishes an immutable cleanup plan. If operations remain, release      *)
(* returns with phase deferred. The last operation exit moves the plan to  *)
(* collecting. Cleanup removes ownership under the e-graph mutex, runs     *)
(* release hooks, and finally deletes session records under the session    *)
(* mutex. Release can begin at any time permitted by DrainOnRelease.       *)
(***************************************************************************)

\* BeginClosing: the session begins to close (daggerSession.beginClosing,
\* which engine session removal runs before it releases the session's cache
\* references). Closing stops what needs the session's services: its module
\* runtime ends at once, so the fn of a run of the session may fail from here
\* on (FnComplete), and a call of another session no longer joins its runs
\* (sharedCandidatesLocked, SessionClosing). A call that joined before keeps
\* waiting. Work that can finish goes on, and the session still admits
\* operations until its release is marked. The model leaves out a
\* publication that fails because its producer's session closed (publishRun's
\* producerClosed): a call of another session that hit the entry while its
\* publication was open then fails with the barrier's error, which only a
\* release refusal is classified against (errAttachRefusedByProducerRelease).
\* That path is main's, not the sharing's, and a foreign waiter never reaches
\* the barrier before the run's decision.
BeginClosing(s) ==
    /\ ModelClosing
    /\ AllowRelease
    /\ s \in ReleaseSessions
    /\ sessionRelease[s].phase = "live"
    /\ ~sessionRelease[s].closing
    /\ sessionRelease' = [sessionRelease EXCEPT ![s].closing = TRUE]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, evals, epoch, flushed>>

\* Atomic lifecycle-word update: new operation admission and tombstoning are
\* totally ordered even though neither takes the cache-wide session mutex.
\* With ModelClosing, the session began to close first.
ReleaseSessionMark(s) ==
    /\ AllowRelease
    /\ s \in ReleaseSessions
    /\ sessionRelease[s].phase = "live"
    /\ ModelClosing => sessionRelease[s].closing
    /\ DrainOnRelease =>
         \A i \in InvocationIds :
             (invocations[i].sess = s /\ invocations[i].origin = "handler")
                 => invocations[i].phase \in TerminalPhases
    /\ sessionRelease' = [sessionRelease EXCEPT ![s].phase = "marking"]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, evals, epoch, flushed>>

\* The session-mutex section snapshots records. The release mutex prevents a
\* last-operation cleanup from consuming the plan before it is published.
ReleaseSessionSnapshot(s) ==
    /\ sessionRelease[s].phase = "marking"
    /\ LET snap == {r \in ResultIds : <<s, r>> \in sessionEdges}
           old == sessionRelease[s]
       IN /\ sessionRelease' = [sessionRelease EXCEPT ![s] =
                [old EXCEPT !.phase = IF old.active = 0
                                     THEN "collecting" ELSE "deferred",
                            !.snap = snap]]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, evals, epoch, flushed>>

\* The egraphMu section: remove one unit per snapshotted, still-registered
\* result, then collect. Session records remain until hooks and arbitrary
\* value cleanup complete.
ReleaseSessionCollect(s) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ sessionRelease[s].phase = "collecting"
    /\ sessionRelease[s].active = 0
    /\ LET snap == sessionRelease[s].snap
           live == {r \in snap : res[r].registered}
           rf0 == [r \in DOMAIN res |->
                     IF r \in live
                     THEN [res[r] EXCEPT !.own = @ - 1]
                     ELSE res[r]]
       IN /\ res' = Cascade(rf0)
          /\ countedEdges' = countedEdges \ {<<s, r>> : r \in snap}
          /\ sessionRelease' = [sessionRelease EXCEPT ![s].phase = "deleting"]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex,
                   sessionEdges, evals, epoch, flushed>>

\* Release hooks and arbitrary-value cleanup run before this final
\* session-mutex section deletes every per-session record.
ReleaseSessionDelete(s) ==
    /\ sessionRelease[s].phase = "deleting"
    /\ sessionEdges' = {e \in sessionEdges : e[1] # s}
    /\ sessionRelease' = [sessionRelease EXCEPT ![s] =
         [sessionRelease[s] EXCEPT !.phase = "released", !.snap = {},
                                   !.handles = {}]]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   countedEdges, evals, epoch, flushed>>

\* ReleaseSession returns immediately once cleanup is assigned to an active
\* operation, but a synchronous release does not return until cleanup is done.
\* This action is the public API return boundary for those two cases.
ReleaseSessionReturn(s) ==
    /\ ~sessionRelease[s].releaseReturned
    /\ sessionRelease[s].phase \in {"deferred", "released"}
    /\ sessionRelease' = [sessionRelease EXCEPT
         ![s].releaseReturned = TRUE]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, evals, epoch, flushed>>

\* The engine may begin waiting only after ReleaseSession has returned. The
\* wait itself is context-aware in Go; cancellation is an external outcome and
\* does not alter the cache lifecycle, so only its successful return is modeled.
ReleaseWaitBegin(s) ==
    /\ sessionRelease[s].releaseReturned
    /\ ~sessionRelease[s].waitRequested
    /\ sessionRelease' = [sessionRelease EXCEPT
         ![s].waitRequested = TRUE]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, evals, epoch, flushed>>

\* WaitSessionRelease can return successfully only after release hooks and
\* per-session record deletion have completed.
ReleaseWaitReturn(s) ==
    /\ sessionRelease[s].waitRequested
    /\ ~sessionRelease[s].waitReturned
    /\ sessionRelease[s].phase = "released"
    /\ sessionRelease' = [sessionRelease EXCEPT
         ![s].waitReturned = TRUE]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, evals, epoch, flushed>>

(***************************************************************************)
(* BindResource: a session binds a session-resource handle. Go:            *)
(* BindSessionResource (cache.go:588) inserts the handle into              *)
(* sessionHandlesBySession under sessionMu and refuses a released session  *)
(* (the released tombstone bit). Binding is not a counted cache operation. *)
(* A handle leaf's resolver calls this before returning the leaf (for      *)
(* example core/schema/secret.go: WithSessionResourceHandle then           *)
(* BindSessionResource, both before return), which is why PubIndexFresh    *)
(* may publish a leaf whose own handle the session has already bound. The   *)
(* per-session bound set is stored in the sessionRelease record's handles  *)
(* field, cleared when the record is deleted (ReleaseSessionDelete).       *)
(* Disabled for lack of a handle when Handles = {}.                        *)
(***************************************************************************)
BindResource ==
    /\ \E s \in Sessions, h \in Handles :
        /\ h # BoundHandle
        /\ sessionRelease[s].phase = "live"
        /\ h \notin sessionRelease[s].handles
        /\ sessionRelease' = [sessionRelease EXCEPT ![s].handles = @ \cup {h}]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, evals, epoch, flushed>>

(***************************************************************************)
(* AddDepLate: an explicit retention edge is added to a result that was    *)
(* already published. Go: Cache.AddExplicitDependency ->                   *)
(* addExplicitDependencyLocked, one egraphMu critical section; the one     *)
(* caller today retains an SDK-generated typedefs module under a           *)
(* published container (core/sdk/module_typedefs.go). The caller holds     *)
(* both results, so both barriers are settled, and the edge must not form  *)
(* a cycle (the stated no-cycle assumption).                               *)
(*                                                                         *)
(* The dep may carry session-resource requirements (a module loaded over   *)
(* private git via SSH reaches the ssh-agent socket handle). The same      *)
(* critical section then recomputes the parent's stored required set and   *)
(* cascades upward through depParents until the sets stop changing; with   *)
(* stored sets exact before the edge (RequiredExact holds in every         *)
(* reachable state), that fixpoint is the transitive requirement, so the   *)
(* action assigns it directly to the parent and every registered ancestor. *)
(* Each changed set bumps that result's requirement generation in the      *)
(* code; the model's serve re-validation compares stored sets against the  *)
(* selection capture instead of counting (see ReadBarrierOk). The edge is  *)
(* recorded in lateDeps as well as deps: retention edges participate in    *)
(* ownership and in the conservative stored set, but not in the data       *)
(* closure DataRequired judges (see its comment).                          *)
(***************************************************************************)
AddDepLate ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ModelLateDeps
    /\ \E p \in ResultIds, d \in ResultIds :
        /\ p # d
        /\ res[p].registered
        /\ res[d].registered
        /\ res[p].barrier \in {"none", "closedOk"}
        /\ res[d].barrier \in {"none", "closedOk"}
        /\ d \notin res[p].deps
        /\ ~DepReachable(res, d, p)
        \* The caller runs inside an executing fn (module_typedefs runs
        \* during module loading) and holds both results through its
        \* resolver's checked loads - FnInnerLoadClaim/Deliver; this
        \* action consumes the possession and adds the explicit-dep unit,
        \* with no liveness guard. Possession of d implies the caller's
        \* session satisfied d's requirement at its claim.
        /\ \E o \in OngoingCallIds :
            /\ ongoingCalls[o].fnState = "running"
            /\ {p, d} \subseteq ongoingCalls[o].acq
        /\ LET withEdge == [res EXCEPT ![p].deps = @ \cup {d},
                                       ![p].lateDeps = @ \cup {d},
                                       ![d].own = @ + 1]
               \* the ancestor cascade: p and every registered result that
               \* reaches p through dependency edges recomputes its stored
               \* set; unaffected results keep theirs
               affected == {x \in ResultIds :
                              /\ withEdge[x].registered
                              /\ p \in DepClosureIn(withEdge, x)}
               raised == [x \in DOMAIN withEdge |->
                    IF x \in affected
                    THEN [withEdge[x] EXCEPT
                            !.required = TrueRequiredIn(withEdge, x)]
                    ELSE withEdge[x]]
           IN res' = GiveWay(raised, p, {d})
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* MIXED RUNS (ModelMixedRuns).                                            *)
(*                                                                         *)
(* TakeRun: an entry whose own step has not run takes the run of an entry  *)
(* that has one to give, and keeps it for as long as it lives: one         *)
(* egraphMu section (adoptRunsLocked, keepRowLocked). The code takes it    *)
(* from the entries of the same term; the model from any entry of the      *)
(* class, at any time. The source's own step running is part of the same   *)
(* step: nothing but TakeRun reads run (Flush and Restart only carry it),  *)
(* and a step can always run just before its run is taken.                 *)
(*                                                                         *)
(* CloseMixed: a published entry whose parts come of more than one run     *)
(* closes to new sessions, with everything computed from it: one egraphMu  *)
(* section (closeMixedLocked). Each takes the closed entry's mixed handle  *)
(* into its required set and leaves the recipe index, and the handle goes  *)
(* to the session whose demand made it so and to every session with a      *)
(* claim on any of them. The model names no demanding session: it closes   *)
(* only an entry that some session has a claim at or above, so that        *)
(* session is among those with a claim.                                    *)
(*                                                                         *)
(* FinishClosing: the retention edges of the closed set are removed        *)
(* after it unlocks, one egraphMu section each (finishClosing,             *)
(* FinishClosing here); a flush can come in between. The code closes an    *)
(* entry when a step of it runs again; the model at any time.              *)
(***************************************************************************)
TakeRun(u, s) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ModelMixedRuns
    /\ MixedKeeping
    /\ u # s
    /\ res[u].registered /\ res[s].registered
    /\ ClassOf[res[u].call] = ClassOf[res[s].call]
    /\ res[u].run = "unrun"
    /\ res[u].barrier # "closedErr"
    \* servesRunLocked: s has a run of its own to give, attached cleanly
    \* and is unexpired
    /\ res[s].run \in {"unrun", "ran"}
    /\ res[s].barrier \in {"none", "closedOk"}
    /\ ~res[s].expired
    \* mayKeepLocked: s holds nothing u may not, and doesn't own u
    /\ res[s].required \subseteq res[u].required
    /\ ~(KeepCircleGuard /\ OwnsIn(res, s, u))
    /\ res' = [res EXCEPT ![u].run = "adopted",
                          ![s].run = "ran",
                          ![u].keeps = @ \cup {s},
                          ![s].own = @ + 1]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, sessionRelease, evals, epoch, flushed>>

\* r and every registered result that depends on it, directly or not
AtOrAbove(r) ==
    {x \in ResultIds : res[x].registered /\ r \in DepClosureIn(res, x)}

CloseMixed(r) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ModelMixedRuns
    /\ MixedClosing
    /\ res[r].registered
    /\ ~res[r].closed
    /\ res[r].barrier \in {"none", "closedOk"}
    \* a session has a claim on r or on a result computed from it
    /\ \E s \in Sessions, x \in AtOrAbove(r) : <<s, x>> \in sessionEdges
    /\ LET closedSet == IF CloseAboveGuard THEN AtOrAbove(r) ELSE {r}
           \* the session that asked has such a claim, so it is one of
           \* these and needs no case of its own
           given == {t \in Sessions : \E x \in closedSet : <<t, x>> \in sessionEdges}
       IN /\ res' = [x \in DOMAIN res |->
                IF x \in closedSet
                THEN [res[x] EXCEPT
                        !.required = @ \cup {MixedHandle(r)},
                        !.indexed = FALSE,
                        !.dropEdge = @ \/ res[x].persisted,
                        !.closed = @ \/ x = r,
                        \* property-only: closed before the restart
                        !.closedTruth = @ \/ (x = r /\ epoch = 1)]
                ELSE res[x]]
          /\ sessionRelease' = [t \in Sessions |->
                IF t \in given
                THEN [sessionRelease[t] EXCEPT !.handles = @ \cup {MixedHandle(r)}]
                ELSE sessionRelease[t]]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, evals, epoch, flushed>>

\* A collection or a prune can come first; then there is nothing to remove.
FinishClosing(r) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ res[r].dropEdge
    /\ LET done == [res EXCEPT ![r].dropEdge = FALSE]
       IN res' = IF res[r].registered /\ res[r].persisted
                 THEN DecAndCascade([done EXCEPT ![r].persisted = FALSE], r)
                 ELSE done
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* PruneCut: cut one persisted root edge and let the normal cascade        *)
(* collect whatever that leaves unowned. Fireable at any time.             *)
(*                                                                         *)
(* Go: removePersistedEdge, cache.go:1294-1321. This one action is the     *)
(* only way either prune mode (disk-policy or structural) touches the      *)
(* live kernel; all prune planning happens outside the lock and is not     *)
(* modeled.                                                                *)
(***************************************************************************)
PruneCut(r) ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ AllowPruneCut
    /\ r \in ResultIds
    /\ res[r].persisted
    /\ res' = DecAndCascade([res EXCEPT ![r].persisted = FALSE], r)
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* Expire: an entry's value passes its TTL (sharedResult.expiresAtUnix).    *)
(* Time is not modeled; any registered entry may expire at any moment,     *)
(* and it stays expired until a new value replaces it in place.            *)
(***************************************************************************)
Expire(r) ==
    /\ AllowExpire
    /\ r \in ResultIds
    /\ res[r].registered
    /\ ~res[r].expired
    /\ res' = [res EXCEPT ![r].expired = TRUE]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* MergeLive: Cache.MergeValues applies a bundle to the live cache, in no  *)
(* session, in one egraphMu critical section (design 5.5). A bundle here   *)
(* is one root record, optionally with one dependency record of another    *)
(* call; every incoming record is unexpired (merge skips an expired root  *)
(* and changes nothing for it). Merge first picks a target for every       *)
(* record from the state before it, then changes anything:                 *)
(*   - no current entry: create one, imported, its value an envelope;      *)
(*   - the current entry is unexpired: keep its value;                     *)
(*   - the current entry is expired: replace its value in place if nothing *)
(*     uses it, otherwise retire it and create a new entry (D9);           *)
(*   - the current entry's attachment is open: merge waits (settle first). *)
(* A created or replaced root stores the incoming record and its           *)
(* dependency on the dependency record's target; a kept root keeps its     *)
(* own dependencies. Every root gets a retention edge. A created           *)
(* dependency that no stored root depends on is collected at once.         *)
(***************************************************************************)
MergeTarget(c) ==
    IF Current(c) = {} THEN [kind |-> "create", r |-> 0]
    ELSE LET r == CHOOSE x \in Current(c) : TRUE IN
         IF res[r].barrier = "open" THEN [kind |-> "wait", r |-> r]
         ELSE IF ~res[r].expired THEN [kind |-> "keep", r |-> r]
         ELSE IF UsedByOwnership(r) THEN [kind |-> "retire", r |-> r]
         ELSE [kind |-> "replace", r |-> r]

\* The value state a merged record gives an entry of call c: an encoded
\* envelope, imported, unexpired, with the record's dependencies. The
\* identity fields (persisted, own, replacements) are the caller's.
MergedRecord(c, handleVal, deps, requiredVal) ==
    ImportedResult(c, FALSE, deps, 0, "envelope", FALSE, handleVal,
                   requiredVal, {}, {}, {})

MergeLive ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ModelMerge
    /\ ~flushed.closing
    /\ \E c \in Calls, withDep \in BOOLEAN :
       \E dc \in (IF withDep THEN Calls \ {c} ELSE {c}) :
       \* the offers the bundle carries for a stored root or dependency
       \* (applyMergedOffersLocked); a kept entry gets later offers through
       \* OfferArrive
       \E rootOffers, depOffers \in (IF ModelOffers THEN SUBSET LazyParts ELSE {{}}) :
        LET tr == MergeTarget(c)
            td == MergeTarget(dc)
            depKind == IF withDep THEN td.kind ELSE "none"
            n0 == Len(res)
            depNew == depKind \in {"create", "retire"}
            rootNew == tr.kind \in {"create", "retire"}
            depId == CASE depNew -> n0 + 1
                       [] depKind \in {"keep", "replace"} -> td.r
                       [] OTHER -> 0
            rootDeps == IF withDep THEN {depId} ELSE {}
            \* a stored merged value: a Cloud row with the bundle's offers
            cloud(rec, offs) == [rec EXCEPT !.cloudRow = ModelOffers, !.offers = offs]
            \* a created, retired-and-created or replaced root stores the
            \* incoming record; a kept root keeps its value
            rootStores == tr.kind # "keep"
            oldRootDeps == IF tr.kind = "replace" THEN res[tr.r].deps ELSE {}
            oldDepDeps == IF depKind = "replace" THEN res[td.r].deps ELSE {}
            \* the stored requirement of a root dependency after the merge
            reqOf(d) == CASE d > n0 -> {}
                          [] depKind = "replace" /\ d = td.r -> OwnHandleReq(res[d].handle)
                          [] OTHER -> res[d].required
            rootRequired(h) == OwnHandleReq(h) \cup UNION {reqOf(d) : d \in rootDeps}
            \* ownership changes on the existing slots
            delta(x) ==
                  (IF x = tr.r /\ tr.kind \in {"keep", "replace"}
                        /\ ~res[x].persisted THEN 1 ELSE 0)
                + (IF rootStores /\ x \in rootDeps /\ x \notin oldRootDeps THEN 1 ELSE 0)
                - (IF x \in oldRootDeps /\ x \notin rootDeps THEN 1 ELSE 0)
                - (IF x \in oldDepDeps THEN 1 ELSE 0)
            existing == [x \in DOMAIN res |->
                CASE (tr.kind = "retire" /\ x = tr.r)
                        \/ (depKind = "retire" /\ x = td.r) ->
                         [res[x] EXCEPT !.indexed = FALSE, !.own = @ + delta(x)]
                  [] depKind = "replace" /\ x = td.r ->
                         [cloud(MergedRecord(dc, res[x].handle, {}, OwnHandleReq(res[x].handle)), depOffers)
                            EXCEPT !.persisted = res[x].persisted,
                                   !.own = res[x].own + delta(x),
                                   !.decodeGen = res[x].decodeGen,
                                   !.replacements = res[x].replacements + 1]
                  [] tr.kind = "replace" /\ x = tr.r ->
                         [cloud(MergedRecord(c, res[x].handle, rootDeps, rootRequired(res[x].handle)), rootOffers)
                            EXCEPT !.persisted = TRUE,
                                   !.own = res[x].own + delta(x),
                                   !.decodeGen = res[x].decodeGen,
                                   !.replacements = res[x].replacements + 1]
                  [] tr.kind = "keep" /\ x = tr.r ->
                         [res[x] EXCEPT !.persisted = TRUE, !.own = @ + delta(x)]
                  [] OTHER -> [res[x] EXCEPT !.own = @ + delta(x)]]
            newDep == [cloud(MergedRecord(dc, "none", {}, {}), depOffers)
                         EXCEPT !.own = IF rootStores THEN 1 ELSE 0]
            newRoot == [cloud(MergedRecord(c, "none", rootDeps, rootRequired("none")), rootOffers)
                          EXCEPT !.persisted = TRUE, !.own = 1]
            merged == existing
                        \o (IF depNew THEN <<newDep>> ELSE <<>>)
                        \o (IF rootNew THEN <<newRoot>> ELSE <<>>)
        IN /\ tr.kind # "wait"
           /\ depKind # "wait"
           /\ n0 + (IF depNew THEN 1 ELSE 0) + (IF rootNew THEN 1 ELSE 0) <= MaxResults
           \* the replacement count is bounded by the run's scope
           /\ tr.kind = "replace" => res[tr.r].replacements < MaxInvocations
           /\ depKind = "replace" => res[td.r].replacements < MaxInvocations
           \* the stated no-cycle assumption: a stored root's dependency
           \* never reaches the root itself
           /\ (tr.kind = "replace" /\ withDep /\ ~depNew)
                => ~DepReachable(res, depId, tr.r)
           /\ res' = Cascade(merged)
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges, countedEdges,
                   sessionRelease, evals, epoch, flushed>>

(***************************************************************************)
(* FLUSH AND RESTART. Graceful shutdown calls ReleaseSession for every     *)
(* session before Cache.Close begins. A returned release may still have a  *)
(* deferred cleanup plan. Close atomically refuses new operations, waits   *)
(* until all session and cache-wide operations and deferred cleanups are    *)
(* quiescent, and only then snapshots the retained graph. If its context    *)
(* expires first, no Flush action occurs and the store remains dirty.       *)
(*                                                                         *)
(* Snapshot selection starts at persisted roots. A root is kept only when  *)
(* its entire transitive dependency closure is registered and cleanly      *)
(* attached; every kept row is reachable from such a root. If any node is  *)
(* open, errored, or missing, that node and every root depending on it are  *)
(* rejected.                                                               *)
(*                                                                         *)
(* Each candidate row also records two verdicts used only by properties:   *)
(*   dirty    - the attach barrier was not cleanly closed at capture       *)
(*              (still open, or closed with an error). The Go writes no    *)
(*              such marker: attachDeps state lives only in memory, which  *)
(*              is why the snapshot must reject them rather than rely on   *)
(*              restart to remember the failure.                           *)
(*   ownClean - ownership at capture was fully explained by persisted +    *)
(*              dependency edges, nothing transient.                       *)
(***************************************************************************)

CleanAttachedResult(r) ==
    res[r].registered /\ res[r].barrier \in {"none", "closedOk"}

CleanPersistedRoot(r) ==
    /\ CleanAttachedResult(r)
    /\ res[r].persisted
    /\ \A d \in ResultIds :
         DepReachable(res, r, d) => CleanAttachedResult(d)

KeptByPersistedRoot(r) ==
    \E root \in ResultIds :
        CleanPersistedRoot(root) /\ DepReachable(res, root, r)

\* GracefulStop has called every ReleaseSession to its non-blocking return
\* point. This atomic closing flag rejects every later cache admission.
BeginClose ==
    /\ ModelPersistence
    /\ epoch = 1 \/ ModelContainerPartPersistence
    /\ ~flushed.done
    /\ ~flushed.closing
    /\ \A s \in Sessions :
         sessionRelease[s].phase \in {"deferred", "collecting", "deleting", "released"}
    /\ flushed' = [flushed EXCEPT !.closing = TRUE]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, sessionRelease, evals, epoch>>

Flush ==
    /\ ModelPersistence
    /\ epoch = 1 \/ ModelContainerPartPersistence
    /\ ~flushed.done
    /\ flushed.closing
    \* Quiescence includes the operation counters and completed deferred
    \* cleanup, not merely ReleaseSession's return.
    /\ \A s \in Sessions : sessionRelease[s].active = 0
    /\ \A s \in Sessions : sessionRelease[s].phase = "released"
    /\ flushed' = [flushed EXCEPT !.done = TRUE,
         !.rows = [r \in 1..Len(res) |->
         [keep      |-> KeptByPersistedRoot(r),
          parts     |-> CapturedParts(res[r]),
          observed  |-> IF ModelContainerPartPersistence THEN res[r].partComputed ELSE {},
          fresh     |-> ModelContainerPartPersistence /\ ~res[r].imported,
          sweptParts |-> IF ModelContainerPartPersistence THEN
              {p \in LazyParts : \E e \in EvalIds :
                  /\ evals[e].sweep /\ evals[e].fromRes = r /\ evals[e].part = p
                  /\ res[r].lazyConsumed[MappedGroup(res[r], p)]
                  /\ ~res[r].lazyComplete[MappedGroup(res[r], p)]}
              ELSE {},
          absent    |-> res[r].absentParts,
          closureRequired |-> IF ModelContainerPartPersistence
              THEN \E root \in ResultIds :
                  /\ res[root].persisted
                  /\ DepReachable(res, root, r)
                  /\ \A d \in ResultIds : DepReachable(res, root, d) =>
                       res[d].registered /\ res[d].barrier \in {"none", "closedOk"}
              ELSE FALSE,
          call      |-> res[r].call,
          persisted |-> res[r].persisted,
          deps      |-> res[r].deps,
          \* the row's own session-resource handle survives the flush
          \* (env.SessionResourceHandle); required is recomputed at import.
          handle    |-> res[r].handle,
          \* the value's expiry, whether the recipe index names the entry,
          \* and its replacement count are saved with it (results columns)
          expired   |-> res[r].expired,
          indexed   |-> res[r].indexed,
          replacements |-> res[r].replacements,
          \* the decline mark is saved with the row (the saved envelope's
          \* PersistDeclined)
          declined  |-> FlushKeepsDecline /\ res[r].declined,
          \* property-only, saved whatever happens to the mark, as
          \* dirtyAtSnapshot carries a verdict the restarted engine lacks
          declinedTruth |-> res[r].declinedTruth,
          \* the closing and the run are saved with the row; the keeps are
          \* not, so a row that only a keep holds isn't saved
          closed    |-> res[r].closed,
          run       |-> res[r].run,
          closedTruth |-> res[r].closedTruth,
          dirty     |-> res[r].barrier \in {"open", "closedErr"},
          ownClean  |-> res[r].own =
              PersistedCount(r) + DepParentCount(r) + KeeperCount(r)]]]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, sessionRelease,
                   evals, epoch>>

(***************************************************************************)
(* Restart: the process dies and comes back, importing the snapshot.       *)
(* Everything in-memory-only is gone: in-flight calls, ongoing-call        *)
(* bookkeeping, evaluators, session edges, attach-barrier state, decode    *)
(* state, latched errors - and, crucially, the knowledge that a dirty      *)
(* row was dirty. Imported results come back with ownership recomputed     *)
(* from their persisted + dependency edges (importPersistedState's         *)
(* increments), payloads nondeterministically decoded-eagerly or left as   *)
(* envelopes, and numeric IDs rebuilt from retained row IDs. Omitted       *)
(* record slots stay as dead husks for property bookkeeping.               *)
(* The dirtyAtSnapshot flag carries each row's dirty verdict forward so    *)
(* the                                                                     *)
(* NoDirtySnapshotResultServed property can see what the restarted engine  *)
(* cannot.                                                                 *)
(***************************************************************************)

Restart ==
    \* holds egraphMu for writing; see WriteLockAvailable
    /\ WriteLockAvailable
    /\ ModelPersistence
    /\ epoch = 1
    /\ flushed.done
    /\ epoch' = 2
    /\ \E pm \in [1..Len(flushed.rows) -> {"decoded", "envelope"}] :
       \* required is recomputed at import exactly as InitialResStates does:
       \* the dependency-first walk over the kept rows, giving every row its
       \* transitive requirement regardless of map iteration order.
         LET kept     == {x \in 1..Len(flushed.rows) : flushed.rows[x].keep}
             handleOf == [x \in kept |-> flushed.rows[x].handle]
             depsOf   == [x \in kept |-> flushed.rows[x].deps]
             required == ImportRequiredFinal(kept, handleOf, depsOf)
             \* a saved closed row is closed again, and it and everything
             \* computed from it require its handle
             closedAgain(x) == RestartClosedGuard /\ flushed.rows[x].closed
             mixedOf(x) == {MixedHandle(y) : y \in
                 {z \in DepClosureIn(flushed.rows, x) : closedAgain(z)}}
         IN res' = [x \in 1..Len(flushed.rows) |->
             IF flushed.rows[x].keep
             \* The stored projection and independent capture observation cross
             \* import separately, so a decoder error cannot replace its oracle.
             \* Every kept row is restored; the recipe index names exactly the
             \* rows it named when they were saved (Current).
             THEN [WithIndexState(ImportedResult(
                    flushed.rows[x].call, flushed.rows[x].persisted, flushed.rows[x].deps,
                    (IF flushed.rows[x].persisted THEN 1 ELSE 0)
                      + Cardinality({y \in 1..Len(flushed.rows) :
                            flushed.rows[y].keep /\ x \in flushed.rows[y].deps}),
                    pm[x],
                    flushed.rows[x].dirty,
                    flushed.rows[x].handle,
                    required[x] \cup mixedOf(x),
                    flushed.rows[x].parts, flushed.rows[x].absent,
                    flushed.rows[x].observed),
                    flushed.rows[x].expired, flushed.rows[x].indexed,
                    flushed.rows[x].replacements)
                  EXCEPT !.declined = flushed.rows[x].declined,
                         !.declinedTruth = flushed.rows[x].declinedTruth,
                         !.closed = closedAgain(x),
                         !.run = flushed.rows[x].run,
                         !.closedTruth = flushed.rows[x].closedTruth]
             ELSE DeadHusk]
    /\ invocations' = invocations
    /\ ongoingCalls' = [o \in OngoingCallIds |->
         \* "exited", not "canceled": a restart kills the process, so no
         \* executor is winding down and no nested call can spawn from it
         \* the run is over: its operation ended before the flush (the
         \* sessions' operation counts were zero), waitCh counts as closed,
         \* and no run action stays enabled
         [ongoingCalls[o] EXCEPT !.fnState = "exited", !.pubState = "none",
                                 !.hold = FALSE, !.inIndex = FALSE,
                                 !.needsPersistedEdge = FALSE,
                                 !.sharedLease = FALSE,
                                 !.replaced = FALSE,
                                 !.runOp = FALSE, !.waitClosed = TRUE,
                                 !.published = TRUE, !.runReleases = FALSE,
                                 !.waiters = 0,
                                 \* the process and its holds are gone
                                 !.bound = FALSE, !.borrowed = {},
                                 !.attachHeld = {}]]
    /\ ongoingCallIndex' = [k \in Calls \X Sessions |-> 0]
    \* A restart kills the process: evaluator goroutines die with it, so no
    \* evaluator record survives, terminal or not. (Invocations differ:
    \* they are retained across restart with epoch bookkeeping because the
    \* refusal properties must still judge pre-restart refusals; no
    \* evaluator property needs that, and a retained "done" evaluator would
    \* pair with a rebuilt incomplete result and falsely trip
    \* EvalDoneComplete.) Clearing also resets the MaxEvals budget: a new
    \* process gets new callers.
    /\ evals' = <<>>
    /\ sessionEdges' = {}
    /\ countedEdges' = {}
    /\ sessionRelease' = [s \in Sessions |->
         [phase |-> "live", snap |-> {}, active |-> 0, exitingLazy |-> 0,
          releaseReturned |-> FALSE, waitRequested |-> FALSE,
          waitReturned |-> FALSE, handles |-> {}, closing |-> FALSE]]
    /\ flushed' = [flushed EXCEPT !.closing = FALSE,
         !.done = IF ModelContainerPartPersistence THEN FALSE ELSE @]

---------------------------------------------------------------------------
(***************************************************************************)
(* LAZY EVALUATION, PER GROUP (stage 2). A resolver can return a result    *)
(* whose expensive materialization is deferred. The deferred work is       *)
(* split into evaluation GROUPS; every demandable PART maps to exactly     *)
(* one group (PartGroupOf) and an attempt is per (result, group). Values   *)
(* that do not split use the singleton shape (one group, one part), which  *)
(* is a one-to-one re-encoding of the previous per-result lazy state.     *)
(* Anyone needing a part calls Cache.Evaluate / EvaluateParts,             *)
(* which coordinates all callers per (result, group) in evaluateGroup:     *)
(*   - if evaluation already completed, return immediately                 *)
(*   - if an attempt is in flight, join it as a waiter                     *)
(*   - otherwise start the callback in a goroutine and wait               *)
(* Success is permanent: lazyEvalComplete is set and the callback is       *)
(* cleared. Failure leaves the callback in place so a later Evaluate can   *)
(* retry. Each waiter can abandon independently; the LAST waiter to leave  *)
(* a running attempt cancels that attempt's callback context.              *)
(*                                                                         *)
(* Attempt state is separate from permanent result state. The result       *)
(* publishes one current attempt while its callback runs. Callback finish  *)
(* latches the outcome on that attempt and unpublishes it under lazyMu;     *)
(* closing the attempt's done channel is the following lock-free region.   *)
(* Existing waiters retain the retired attempt record, so they cannot read *)
(* or decrement a retry's state. A new attempt can start after callback    *)
(* finish even before old waiters consume their outcome.                   *)
(*                                                                         *)
(* A healthy waiter may have joined an attempt after every earlier waiter  *)
(* abandoned and requested cancellation. If that callback returns its     *)
(* shared context's cancellation, the healthy waiter treats it as an       *)
(* intermediate retry outcome, not a returned error. Its own cancellation  *)
(* remains terminal, and a genuine callback failure still propagates.      *)
(*                                                                         *)
(* Each Evaluate caller holds one session operation token. Starting a      *)
(* callback takes a second token for the callback goroutine. Callback       *)
(* completion retires the attempt and closes its done channel before that   *)
(* second token exits, so exitingLazy represents the small but real tail.   *)
(* It is a saturating 0/1 abstraction: several overlapping tails still     *)
(* retain one release hold, and their final exit clears it. The tail       *)
(* matters only to a release, so only a session that can be released has   *)
(* one; any other returns the callback token at once.                      *)
(*                                                                         *)
(* evaluateOne consults the attempt before any object-side lazy state.     *)
(* Callback bodies (Directory/File/Container)                              *)
(* clear their object-side callback pointer while the attempt is still     *)
(* running its cache-side bookkeeping (snapshot-lease sync, lease          *)
(* release), so object-side state is only trustworthy when no attempt is   *)
(* published. Model phases of one attempt (res[r].lazyPhase[g]):           *)
(*   "idle"     no attempt is published                                    *)
(*   "running"  the callback body is running (lazyCb[g] still armed)       *)
(*   "sweeping" the own body succeeded; final parent copies run before    *)
(*              the callback returns and bookkeeping begins              *)
(*   "syncing"  the body succeeded and consumed the object-side callback   *)
(*              (lazyCb[g] now "none"); the same goroutine is running the  *)
(*              cache-side bookkeeping                                     *)
(* res[r].lazyCancel[g] means every waiter abandoned and the last one      *)
(* invoked the attempt's cancel; the attempt keeps running and remains     *)
(* joinable. res[r].lazySyncPending[g] means a previous attempt's body     *)
(* succeeded but its bookkeeping did not: the next attempt starts in       *)
(* "syncing" with no body, retrying only the bookkeeping.                  *)
(*                                                                         *)
(* Ordering across groups: GroupNeeds makes some groups prerequisites of   *)
(* others (metadata before snapshot groups). The ordering is enforced at   *)
(* lead/join (GroupNeedsMet), and the resolution phase                     *)
(* (EvalResolveDemand) lets an evaluator settle a prerequisite first,     *)
(* then re-enter demand for its part's own group. With ModelPartDelegation *)
(* bodies may demand dependency parts (EvalDelegateDemand), as real       *)
(* delegation bodies do. After an own body succeeds, EvalSweepDelegation  *)
(* runs sibling copies under their own group exclusion. The sweep uses    *)
(* the same running state and EvalBodyFinish as a demanded body. Its       *)
(* lazySweepOwner identifies the callback whose token and bookkeeping it  *)
(* shares. A direct copy publishes no cache attempt and has no waiters.    *)
(* EvalJoin can publish a cache attempt waiting on that copy's mutex.     *)
(* When the copy releases the mutex, that cache callback resumes and      *)
(* performs its own sweep and bookkeeping. lazyRunning counts the shared  *)
(* exclusion once while a copy and a waiting cache attempt coexist.       *)
(* lazyConsumed models GroupConsumed independently of lazyCb: a sweep     *)
(* failure leaves a cached callback armed after its own body succeeded.   *)
(* Without a sweep, lazyConsumed is exactly lazyCb = "none", so the       *)
(* singleton state encoding remains one-to-one.                           *)
(*                                                                         *)
(* Evaluator latched phases mean callback finish stored an attempt-local   *)
(* outcome and retired the attempt, but that attempt's done-channel close  *)
(* has not yet become observable to this waiter. Wake phases mean the      *)
(* close is observable and the select can consume either completion or the *)
(* waiter's own cancellation.                                              *)
(***************************************************************************)

\* Latch one retired attempt's outcome on the waiters that retained it:
\* exactly the evaluators waiting on THIS result's THIS group.
LatchEvalOutcomes(r, g, outcome) ==
    [e \in DOMAIN evals |->
        IF /\ evals[e].phase = "waiting"
           /\ evals[e].target = r
           /\ evals[e].curGroup = g
        THEN [evals[e] EXCEPT !.phase = outcome,
                                  !.foreignCancel = (outcome = "latchedCancel")]
        ELSE evals[e]]

\* A new Evaluate caller appears, demanding some PART of a registered
\* result its session owns. The demanded part fixes the group the caller
\* ultimately needs (PartGroupOf); curGroup is the group it is currently
\* acting on - initially the part's own group, temporarily a prerequisite
\* group while the resolution phase settles it (EvalResolveDemand).
\* A caller can only hold a result whose attachment barrier
\* is not open and not errored: every result-returning API waits at the
\* barrier and returns errors instead of values. Lazy callbacks are
\* registered at attachment completion (registerLazyEvaluation,
\* immediately before the barrier closes) and again when a persisted hit's
\* value is loaded; both sites run after the barrier settles. "none"
\* covers results that never armed a fresh barrier, such as imported rows
\* and adopted cache-backed values. Admission is atomic with the session
\* tombstone check: a caller reaching the cache after release is refused
\* without increasing the count.
\* A whole request records all its parts as demanded. One bounded evaluator
\* follows one constituent part; the singleton choice also preserves narrow
\* requests, which must leave other saved snapshots closed.
EvalSpawn ==
    /\ ModelLazy
    /\ Len(evals) < MaxEvals
    /\ ~flushed.closing
    /\ \E r \in ResultIds, s \in Sessions, p \in LazyParts :
       \E wanted \in (IF ModelContainerPartPersistence THEN {{p}, LazyParts} ELSE {{p}}) :
        /\ res[r].registered
        /\ ~ModelContainerPartPersistence \/ res[r].payload = "decoded"
        /\ res[r].barrier \notin {"open", "closedErr"}
        /\ <<s, r>> \in sessionEdges
        /\ LET admitted == sessionRelease[s].phase = "live" IN
           /\ res' = IF ModelContainerPartPersistence /\ admitted
                     THEN [res EXCEPT ![r].openDemand = @ \cup wanted] ELSE res
           /\ evals' = Append(evals,
                [target |-> r, sess |-> s, part |-> p,
                 curGroup |-> MappedGroup(res[r], p),
                 phase |-> IF admitted THEN "demand" ELSE "refused",
                 opActive |-> admitted, foreignCancel |-> FALSE,
                 fromRes |-> 0, fromGroup |-> "none",
                 sweep |-> FALSE, sweepFinal |-> TRUE])
           /\ sessionRelease' = IF admitted
                THEN [sessionRelease EXCEPT ![s].active = @ + 1]
                ELSE sessionRelease
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, epoch, flushed>>

\* The resolution phase: an evaluator in demand whose current group has an
\* incomplete prerequisite acts as an evaluator for that prerequisite
\* first. In the code this is ResolveLazyEvalGroups settling the metadata
\* part via EvaluateParts(self, metadata) before the requested group's
\* attempt is entered; completing the prerequisite re-enters demand for
\* the part's own group (EvalNoWork / EvalWake below).
EvalResolveDemand(e) ==
    /\ evals[e].phase = "demand"
    /\ LET r == evals[e].target
           k == evals[e].curGroup
       IN \E h \in LazyGroups :
            /\ <<k, h>> \in GroupNeeds
            /\ ~res[r].lazyComplete[h]
            /\ evals' = [evals EXCEPT ![e].curGroup = h]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, sessionRelease,
                   epoch, flushed>>

\* With ModelPartDelegation, a running group body spawns an internal
\* evaluator for a part of one of its result's dependencies - what real
\* delegation bodies do (delegateContainerPart: EvaluateParts(parent,
\* part) from inside the child's group body). The internal evaluator runs
\* on the callback goroutine: it takes an operation token on the callback
\* token's session (beginContextOperation inside a callback) and needs no
\* session edge on the target (Evaluate requires an attached result, not
\* an edge; the dependency edge pins the parent). The body cannot finish
\* while its internal evaluator is pending (EvalBodyFinish guard); the
\* body's OUTCOME is deliberately not coupled to the internal outcome -
\* an over-approximation that only adds behaviors (a modeled body may
\* succeed where the real one would propagate the delegation failure).
EvalDelegateDemand(r, g) ==
    /\ ModelPartDelegation
    /\ Len(evals) < MaxEvals
    /\ r \in ResultIds
    /\ res[r].lazyPhase[g] = "running"
    /\ ~ModelContainerPartPersistence \/ g \in OriginalGroups
    /\ res[r].lazySweepOwner[g] = "none"
    /\ LET s == res[r].lazyTokenSession[g] IN
       /\ s \in Sessions
       /\ \E parent \in res[r].deps, p \in LazyParts :
            /\ res[parent].registered
            /\ ~ModelContainerPartPersistence \/ res[parent].payload = "decoded"
            /\ LET admitted == /\ sessionRelease[s].phase = "live"
                               /\ ~flushed.closing
               IN /\ res' = IF ModelContainerPartPersistence /\ admitted
                            THEN [res EXCEPT ![parent].openDemand = @ \cup {p}] ELSE res
                  /\ evals' = Append(evals,
                       [target |-> parent, sess |-> s, part |-> p,
                        curGroup |-> MappedGroup(res[parent], p),
                        phase |-> IF admitted THEN "demand" ELSE "refused",
                        opActive |-> admitted, foreignCancel |-> FALSE,
                        fromRes |-> r, fromGroup |-> g,
                        sweep |-> FALSE, sweepFinal |-> TRUE])
                  /\ sessionRelease' = IF admitted
                       THEN [sessionRelease EXCEPT ![s].active = @ + 1]
                       ELSE sessionRelease
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, epoch, flushed>>

\* Each configuration fixes one op shape. Equality of group and part keys
\* identifies its copies, just as consumeFinalParentDelegations does.
\* Dependency choice abstracts ContainerLazyParent, as EvalDelegateDemand
\* already does. Busy copies remain candidates: the scan waits for their
\* group exclusion, then observes consumption before it continues.
SweepCandidates(r, g) ==
    {pair \in res[r].deps \X DelegationParts :
        /\ pair[2] # g
        /\ IsCopyCandidate(res[r], pair[2])
        /\ ~res[r].lazyConsumed[MappedGroup(res[r], pair[2])]
        /\ res[pair[1]].registered
        /\ ParentPartFinal(pair[1], pair[2])}

AfterBodyPhase(r) ==
    IF ModelPartDelegation /\ DelegationParts # {} /\ res[r].deps # {}
    THEN "sweeping" ELSE "syncing"

\* runLazyGroup -> consumeFinalParentDelegations -> EvaluateContainerGroup.
\* The initiating body has succeeded but its callback has not returned.
\* Enter the sibling's ordinary running state under that group's exclusion.
\* The sweep has no external demander and takes no new callback token.
\* It borrows the initiating callback's lifetime and bookkeeping instead.
\*
\* The copy demands the parent's same part through the ordinary
\* evaluator actions. lazySweepEval records that call. EvalBodyFinish can
\* consume the copy only after this evaluator returns done. Failure ends
\* the initiating callback and leaves its own body consumed. EvalNoWork
\* models prepareLazyGroupEvalLocked rereading that consumed state on the
\* next demand. That path does not repeat the sweep or sync its leases.
\* EvalSweepDone advances to bookkeeping only after the copies finish.
\* EvalDoneComplete keeps its ordinary cache-return check. The copy itself
\* does not return through Evaluate and does not set lazyComplete.
\* LazyAttemptDefersCollection follows from the owner's retained token.
\*
\* LazyMutualExclusion follows from the same idle/exclusion test used by
\* EvalStartAttempt. LazyCompleteSettled and LazySuccessPermanent follow
\* because this action never starts a complete group or marks one complete.
\* PartServedByItsGroup follows because the internal evaluator names the
\* copied part and starts at PartGroupOf[p]. The owner's group is never
\* used as the copied part's producer. SweepStartsFinal independently checks
\* the finality observation; sweepFinal is evidence, never an action guard.
EvalSweepDelegation(r, g) ==
    /\ ModelPartDelegation
    /\ res[r].lazyPhase[g] = "sweeping"
    /\ Len(evals) < MaxEvals
    /\ \A k \in LazyGroups : res[r].lazySweepOwner[k] # g
    /\ \E pair \in SweepCandidates(r, g) :
       LET parent == pair[1]
           p == pair[2]
           k == MappedGroup(res[r], p)
           opening == IsStoredOpen(res[r], k)
           s == res[r].lazyTokenSession[g]
           admitted == sessionRelease[s].phase = "live" /\ ~flushed.closing
       IN /\ res[r].lazyPhase[k] = "idle"
          /\ ~res[r].lazyComplete[k]
          /\ ~res[r].lazySyncPending[k]
          /\ \A h \in GroupNeedClosure(k) \ {k} : res[r].lazyConsumed[h]
          /\ res' = [res EXCEPT
               ![r].badCompute = @ \/ (ModelContainerPartPersistence
                   /\ k \in OriginalGroups /\ p \in res[r].partComputed),
               ![r].badOpen = @ \/ ~OpeningParts(res[r], k) \subseteq res[r].openDemand,
               ![r].badReopen = @ \/ OpeningParts(res[r], k) \cap res[r].successfulOpens # {},
               ![r].lazyPhase[k] = "running",
               ![r].lazyRunning[k] = @ + 1,
               ![r].lazySweepOwner[k] = g,
               ![r].lazySweepEval[k] = IF opening THEN 0 ELSE Len(evals) + 1,
               ![parent].openDemand = IF ModelContainerPartPersistence /\ ~opening /\ admitted
                                     THEN @ \cup {p} ELSE @]
          /\ evals' = IF opening THEN evals ELSE Append(evals,
               [target |-> parent, sess |-> s, part |-> p,
                curGroup |-> MappedGroup(res[parent], p),
                phase |-> IF admitted THEN "demand" ELSE "refused",
                opActive |-> admitted, foreignCancel |-> FALSE,
                fromRes |-> r, fromGroup |-> k,
                sweep |-> TRUE,
                sweepFinal |-> ParentMetadataFinal(parent) /\ ParentPartFinal(parent, p)])
          /\ sessionRelease' = IF ~opening /\ admitted
               THEN [sessionRelease EXCEPT ![s].active = @ + 1]
               ELSE sessionRelease
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, epoch, flushed>>

\* The scan returns and runLazyGroup finishes the group's body. All
\* modeled copies must return before the original callback can sync leases.
\* MaxEvals bounds internal calls as well as external calls, as it does for
\* EvalDelegateDemand. At that bound the remaining scan is omitted; a copy
\* already started is never omitted. No copy sets a cache completion latch.
EvalSweepDone(r, g) ==
    /\ res[r].lazyPhase[g] = "sweeping"
    /\ \A k \in LazyGroups : res[r].lazySweepOwner[k] # g
    /\ Len(evals) = MaxEvals \/ SweepCandidates(r, g) = {}
    /\ IF ModelContainerPartPersistence /\ g = DirectMetadataGroup
       THEN /\ res' = [res EXCEPT ![r].lazyPhase[g] = "idle",
                                  ![r].lazyRunning[g] = 0,
                                  ![r].lazyTokenSession[g] = 0]
            /\ sessionRelease' = FinishSessionOperation(sessionRelease, res[r].lazyTokenSession[g])
       ELSE /\ res' = [res EXCEPT ![r].lazyCb[g] = "none",
                                  ![r].lazyPhase[g] = "syncing"]
            /\ UNCHANGED sessionRelease
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, evals, epoch, flushed>>

\* A direct Container runner still scans after its metadata no-op. Cache
\* metadata no-body returns use EvalNoWork and do not enter this action.
\* The reserved key owns only this caller lifetime; no part maps to it.
\* directVisited bounds the scenario to one direct visit per result/process;
\* Go permits repeated visits. It is not a body-completion latch.
EvalDirectMetadata ==
    /\ ModelContainerPartPersistence
    /\ ~flushed.closing
    /\ \E r \in ResultIds, s \in Sessions :
        /\ res[r].registered /\ res[r].payload = "decoded"
        /\ res[r].barrier \notin {"open", "closedErr"}
        /\ <<s, r>> \in sessionEdges
        /\ sessionRelease[s].phase = "live"
        /\ res[r].lazyConsumed["gMeta"]
        /\ ~res[r].directVisited
        /\ res[r].lazyPhase[DirectMetadataGroup] = "idle"
        /\ res' = [res EXCEPT ![r].directVisited = TRUE,
             ![r].lazyPhase[DirectMetadataGroup] = "sweeping",
             ![r].lazyRunning[DirectMetadataGroup] = 1,
             ![r].lazyTokenSession[DirectMetadataGroup] = s]
        /\ sessionRelease' = [sessionRelease EXCEPT ![s].active = @ + 1]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, evals, epoch, flushed>>

\* A hit loads an imported result's value and registers its lazy work:
\* ensurePersistedHitValueLoaded calls registerLazyEvaluation after the
\* value (possibly just decoded) is in memory, and persisted payloads can
\* carry deferred work - a lazy container persists its recipe
\* (core/container.go, persistedContainerFormLazy). Whether a given row
\* carries lazy work is payload data the model does not track, so arming
\* is optional: rows without lazy work are the paths where this never
\* fires. Registration reads object-side state under lazyMu only with no
\* attempt published, and is a no-op once a callback is stored, evaluation
\* completed, or bookkeeping is pending, hence the guards. Fresh results
\* arm at publication (PubIndexFresh), never here. After a restart every
\* kept row is imported again and may re-arm, matching a store row whose
\* payload still carries its recipe.
ImportedLazyArm(r) ==
    /\ ModelLazy
    /\ ~ModelContainerPartPersistence
    /\ r \in ResultIds
    /\ res[r].registered
    /\ res[r].imported
    /\ res[r].payload = "decoded"
    \* A row restored from disk arms whenever it carries a recipe; a
    \* merged (Cloud) row arms only when it held no offer at decode
    \* (decodeArm), and otherwise decodes as a shell (ImportedShell). A shell
    \* or a managed row never arms.
    /\ ~res[r].shell
    /\ ~res[r].managed
    /\ res[r].decodeArm
    \* A decoded lazy form re-arms whole: all groups pending together. The
    \* guard generalizes registerLazyEvaluation's per-result clauses to
    \* every group (no attempt on any group, nothing stored, not complete,
    \* no pending bookkeeping); a partially evaluated result never
    \* persists partially (lazy form = every group pending), so a mixed
    \* group state never re-arms.
    /\ \A g \in LazyGroups :
         /\ res[r].lazyCb[g] = "none"
         /\ ~res[r].lazyComplete[g]
         /\ ~res[r].lazySyncPending[g]
         /\ res[r].lazyPhase[g] = "idle"
    /\ res' = [res EXCEPT ![r].lazyCb = [g \in LazyGroups |-> "armed"],
                          ![r].lazyConsumed = [g \in LazyGroups |-> FALSE],
                          \* property-only (ProbeArmedWithOfferManaged)
                          ![r].armedWithOffer = res[r].offers # {}]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, sessionRelease, evals, epoch, flushed>>

\* The other decode (ModelOffers): a row whose content is pending decodes as
\* a shell - the record, with nothing for dagql to evaluate - when it is a
\* merged row holding an offer, or when it has no recipe at all (a step
\* that passes a parent's part through, which restore also leaves as a
\* shell, restoredDelegation). The model doesn't track recipes, so any
\* imported row may be a recipe-less one. Every demand on a shell goes
\* through acquisition.
ImportedShell(r) ==
    /\ ModelLazy
    /\ ModelOffers
    /\ ~ModelContainerPartPersistence
    /\ r \in ResultIds
    /\ res[r].registered
    /\ res[r].imported
    /\ res[r].payload = "decoded"
    /\ ~res[r].shell
    /\ ~res[r].managed
    /\ \A g \in LazyGroups :
         /\ res[r].lazyCb[g] = "none"
         /\ ~res[r].lazyComplete[g]
         /\ ~res[r].lazySyncPending[g]
         /\ res[r].lazyPhase[g] = "idle"
    /\ res' = [res EXCEPT ![r].shell = TRUE]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, sessionRelease, evals, epoch, flushed>>

\* A later offer for a part (a later merge's applyMergedOffersLocked, or an
\* Offer request): any time, for a part not yet complete or acquired. The
\* row's next demand decides native or managed (UsesAcquisition).
OfferArrive(r, p) ==
    /\ ModelOffers
    /\ r \in ResultIds
    /\ res[r].registered
    /\ p \notin res[r].offers
    /\ p \notin res[r].acquired
    /\ ~res[r].lazyComplete[PartGroupOf[p]]
    /\ res' = [res EXCEPT ![r].offers = @ \cup {p}]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, sessionRelease, evals, epoch, flushed>>

\* A demand that takes part acquisition first makes the row managed, in its
\* own step: usesPartAcquisition sets gate.managed before the demand reaches
\* TryAcquire, and other demands can run in between. It routes a decoded
\* value only: usesPartAcquisition asks the typed value for its part host.
EvalEnterAcquisition(e) ==
    /\ ModelOffers
    /\ evals[e].phase = "demand"
    /\ LET r == evals[e].target IN
       /\ res[r].payload = "decoded"
       /\ ~res[r].managed
       /\ UsesAcquisition(res[r])
       /\ evals[e].curGroup = MappedGroup(res[r], evals[e].part)
       /\ res' = [res EXCEPT ![r].managed = TRUE]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, sessionRelease, evals, epoch, flushed>>

\* Acquisition for a demanded part of a managed row, one atomic decision
\* (TryAcquire, PrepareOriginal and the install or re-run): a part already
\* complete natively or acquired is done; a part
\* whose group has a native attempt in flight, or whose group a native body
\* already wrote (the gate's Evaluated group, its write set recorded as
\* installed, even if bookkeeping then failed), gets GateExecutionStarted: the
\* action is disabled, and the demand joins the native installation instead,
\* retrying its bookkeeping (EvalStartAttempt, EvalJoin); otherwise an offer
\* is installed, and its offer
\* retires once the part settles, or with no offer the step re-runs. Both
\* write the part (acquired), and publishing it leaves the value a shell: a
\* container installs its acquired output (PartTransferShell), and a file or
\* directory drops its recipe (core/part_store.go), so no native body runs
\* for it after. NativeGroupTaken is TryAcquire's check.
EvalAcquire(e) ==
    /\ ModelOffers
    /\ evals[e].phase = "demand"
    /\ LET r == evals[e].target
           p == evals[e].part
           g == PartGroupOf[p]
           done == p \in res[r].acquired \/ res[r].lazyComplete[g]
       IN
       /\ evals[e].curGroup = MappedGroup(res[r], p)
       /\ res[r].managed
       /\ sessionRelease[evals[e].sess].phase = "live"
       \* A native body's installed output is joined before TryAcquire
       \* (PartOutputInstalled), and TryAcquire refuses an output that isn't
       \* pending, whatever the guard; the guard is its Running-group check.
       /\ \/ done
          \/ /\ GroupParts(g) \cap res[r].nativeWrote = {}
             /\ (~TryAcquireGuard \/ ~NativeGroupTaken(res[r], g))
       /\ res' = [res EXCEPT ![r].acquired = IF done THEN @ ELSE @ \cup {p},
                             ![r].offers = IF done THEN @ ELSE @ \ {p},
                             ![r].shell = @ \/ ~done]
       /\ evals' = [evals EXCEPT ![e].phase = "returnDone",
                                 ![e].foreignCancel = FALSE]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, sessionRelease, epoch, flushed>>

\* Mutation only (ManagedStickyGuard off): the gate forgets it is managed
\* while no native attempt is in flight.
GateUnmanage(r) ==
    /\ ~ManagedStickyGuard
    /\ r \in ResultIds
    /\ res[r].registered
    /\ res[r].managed
    /\ ~NativeBodyRunning(res[r])
    /\ res' = [res EXCEPT ![r].managed = FALSE]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex, sessionEdges,
                   countedEdges, sessionRelease, evals, epoch, flushed>>

\* Fast path under lazyMu: evaluation already completed, or nothing
\* deferred remains anywhere - no published attempt, no object-side
\* callback, no pending bookkeeping. Go latches lazyEvalComplete on that
\* second shape. Requiring the attempt and bookkeeping checks is the fix
\* for the bypass bug: trusting the consumed object-side callback while
\* its attempt was still running bookkeeping reported success early.
\* Observing "nothing deferred" for the CURRENT group. On the part's own
\* group this returns done; on a prerequisite group (resolution phase) it
\* re-enters demand for the part's group instead - completing metadata is
\* an intermediate step of EvaluateParts, never its return.
\* prepareLazyGroupEvalLocked rereads the object before starting an attempt.
\* After a failed sweep, the stored callback may remain armed while the
\* group's own body is consumed. The nil reread discards that callback and
\* records completion without running either the sweep or lease sync again.
EvalNoWork(e) ==
    /\ evals[e].phase = "demand"
    \* a demand that goes through part acquisition takes EvalAcquire instead
    /\ ~UsesAcquisition(res[evals[e].target])
    /\ LET r == evals[e].target
           k == evals[e].curGroup
           main == MappedGroup(res[evals[e].target], evals[e].part)
       IN
       /\ \/ res[r].lazyComplete[k]
          \/ /\ res[r].lazyPhase[k] = "idle"
             /\ res[r].lazyCb[k] = "none" \/ res[r].lazyConsumed[k]
             /\ ~res[r].lazySyncPending[k]
       /\ res' = [res EXCEPT ![r].lazyComplete[k] = TRUE,
                             ![r].lazyCb[k] = "none"]
       /\ evals' = IF k = main
            THEN [evals EXCEPT ![e].phase = "returnDone",
                               ![e].foreignCancel = FALSE]
            ELSE [evals EXCEPT ![e].curGroup = main,
                               ![e].foreignCancel = FALSE]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, sessionRelease,
                   epoch, flushed>>

\* Start an attempt: no attempt is published, so this caller becomes the
\* leader. One lazyMu critical section publishes a fresh attempt record whose
\* wait targets, done channel, cancel function, and waiter count are already
\* initialized. An armed callback leads a full attempt ("running"); pending
\* bookkeeping leads a bookkeeping-only attempt that starts directly in
\* "syncing". Here an armed callback and pending bookkeeping cannot coexist
\* (body success consumes lazyCb before bookkeeping can fail); Go's
\* evaluateOne enforces the same precedence directly by not re-reading the
\* value's callback while lazySyncPending is set, so the correspondence does
\* not depend on implementations clearing their callback.
\* The lead and join guards require every prerequisite group complete
\* (GroupNeedsMet): the ordering the resolution phase enforces lives
\* before the attempt exists, never inside a body.
EvalStartAttempt(e) ==
    /\ evals[e].phase = "demand"
    \* RunNative is refused for a managed row, and a demand that makes the
    \* row managed takes EvalAcquire. A bookkeeping-only attempt runs no body
    \* and no RunNative: a demand on a part a native body already wrote joins
    \* that native installation and retries its bookkeeping, managed or not
    \* (demandPart → joinPartInstallation → evaluateGroup).
    /\ \/ ~UsesAcquisition(res[evals[e].target])
       \/ ~StartsLazyBody(res[evals[e].target], evals[e].curGroup)
    /\ LET r == evals[e].target
           k == evals[e].curGroup
           s == evals[e].sess
       IN
       /\ ~res[r].lazyComplete[k]
       /\ res[r].lazyPhase[k] = "idle"
       /\ (res[r].lazyCb[k] = "armed" /\ ~res[r].lazyConsumed[k])
             \/ res[r].lazySyncPending[k]
       /\ GroupNeedsMet(res[r], k)
       /\ sessionRelease[s].phase = "live"
       /\ res' = [res EXCEPT
            ![r].lazyPhase[k] = IF StartsLazyBody(res[r], k)
                                THEN "running" ELSE "syncing",
            ![r].badCompute = @ \/ (ModelContainerPartPersistence
                /\ StartsLazyBody(res[r], k) /\ k \in OriginalGroups
                /\ GroupParts(k) \cap res[r].partComputed # {}),
            ![r].badOpen = @ \/ (StartsLazyBody(res[r], k)
                /\ ~OpeningParts(res[r], k) \subseteq res[r].openDemand),
            ![r].badReopen = @ \/ (StartsLazyBody(res[r], k)
                /\ OpeningParts(res[r], k) \cap res[r].successfulOpens # {}),
            ![r].lazyCancel[k] = FALSE,
            ![r].lazyWaiters[k] = @ + 1,
            ![r].lazyRunning[k] = @ + 1,
            ![r].lazyTokenSession[k] = s]
       /\ evals' = [evals EXCEPT ![e].phase = "waiting",
                                 ![e].foreignCancel = FALSE]
       /\ sessionRelease' = [sessionRelease EXCEPT ![s].active = @ + 1]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, epoch, flushed>>

\* Release may win after the Evaluate waiter entered but before it tries to
\* create an attempt. Callback-token admission then refuses the start.
EvalStartAttemptRefused(e) ==
    /\ evals[e].phase = "demand"
    /\ LET r == evals[e].target
           k == evals[e].curGroup
           s == evals[e].sess
       IN /\ (res[r].lazyCb[k] = "armed" /\ ~res[r].lazyConsumed[k])
                 \/ res[r].lazySyncPending[k]
          /\ ~res[r].lazyComplete[k]
          /\ \/ res[r].lazyPhase[k] = "idle"
             \/ /\ res[r].lazySweepOwner[k] # "none"
                /\ res[r].lazyTokenSession[k] = 0
          /\ GroupNeedsMet(res[r], k)
          /\ sessionRelease[s].phase # "live"
          /\ evals' = [evals EXCEPT ![e].phase = "returnRefused",
                                    ![e].foreignCancel = FALSE]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, sessionRelease,
                   epoch, flushed>>

\* Join a published attempt in either stage, canceled or not: Go's join
\* checks only that an attempt is published, and cancellation is
\* cooperative. The joiner retains this attempt record and retries if its
\* outcome is foreign cancellation.
\* During a direct sweep there may be no cache attempt yet. In that case
\* this publishes the first cache attempt and takes its token, as
\* evaluateGroup does before its goroutine waits in LazyState.EvaluateGroup.
\* The direct copy keeps the group exclusion until EvalBodyFinish. Later
\* callers join this cache attempt normally. No second body starts here.
EvalJoin(e) ==
    /\ evals[e].phase = "demand"
    \* a managed row's demand joins only a bookkeeping-only native attempt
    /\ \/ ~UsesAcquisition(res[evals[e].target])
       \/ res[evals[e].target].lazyPhase[evals[e].curGroup] = "syncing"
    /\ LET r == evals[e].target
           k == evals[e].curGroup
           s == evals[e].sess
           publish == res[r].lazyTokenSession[k] = 0
       IN
       /\ ~res[r].lazyComplete[k]
       /\ res[r].lazyPhase[k] \in {"running", "sweeping", "syncing"}
       /\ ~publish \/ sessionRelease[s].phase = "live"
       /\ GroupNeedsMet(res[r], k)
       /\ res' = [res EXCEPT ![r].lazyWaiters[k] = @ + 1,
                             ![r].lazyTokenSession[k] = IF publish THEN s ELSE @]
       /\ evals' = [evals EXCEPT ![e].phase = "waiting",
                                 ![e].foreignCancel = FALSE]
       /\ sessionRelease' = IF publish
            THEN [sessionRelease EXCEPT ![s].active = @ + 1]
            ELSE sessionRelease
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges,
                   epoch, flushed>>

\* The callback body finishes while the attempt keeps running. Success
\* consumes the object-side callback (Directory, File, and Container clear
\* their Lazy pointer inside the body) and the same goroutine proceeds to
\* the cache-side bookkeeping stage. Failure ends the whole attempt: the
\* outcome is latched on the retained waiters and the attempt is retired,
\* with the cached callback retained until its next object-state check.
\* The retry decision is
\* per-error (lazyEvalErrorCausedByContext), not per-stage: a failure
\* attributable to the attempt's canceled callback context latches as
\* foreign cancellation, which healthy waiters retry, while a genuine body
\* failure (LazyCanFail) propagates even when cancellation was requested.
EvalBodyFinish(r, g) ==
    /\ r \in ResultIds
    /\ res[r].lazyPhase[g] = "running"
    /\ res[r].lazyRunning[g] > 0
    \* A body blocks on the delegation demands it issued: it cannot finish
    \* while an internal evaluator it spawned is still pending.
    /\ \A e \in EvalIds :
         (evals[e].fromRes = r /\ evals[e].fromGroup = g)
             => evals[e].phase \in EvalTerminalPhases
    /\ LET swept == res[r].lazySweepOwner[g] # "none"
           owner == IF swept THEN res[r].lazySweepOwner[g] ELSE g
           s == res[r].lazyTokenSession[owner]
           parentDone == IF swept
                         THEN res[r].lazySweepEval[g] = 0 \/ evals[res[r].lazySweepEval[g]].phase = "done"
                         ELSE IF ModelContainerPartPersistence /\ g \in DelegationParts /\ res[r].deps # {}
                              THEN \E parent \in res[r].deps :
                                  ParentPartFinal(parent, g)
                              ELSE TRUE
           parentFailed == IF swept
                           THEN res[r].lazySweepEval[g] # 0 /\ evals[res[r].lazySweepEval[g]].phase \in {"failedCallback", "refused"}
                           ELSE FALSE
           cacheWaiting == swept /\ res[r].lazyTokenSession[g] # 0
           \* Releasing a direct copy's exclusion is the same body-finish
           \* boundary as an ordinary group. Its owner still holds the
           \* callback token. A failed copy retires that owner's attempt.
           releasedCopy == IF swept
                THEN [res EXCEPT ![r].lazyRunning[g] = IF cacheWaiting THEN @ ELSE @ - 1,
                                 ![r].lazyPhase[g] = IF cacheWaiting THEN "running" ELSE "idle",
                                 ![r].lazySweepOwner[g] = "none",
                                 ![r].lazySweepEval[g] = 0]
                ELSE res
       IN
       /\ s \in Sessions
       /\ \E outcome \in ((IF parentDone THEN {"bodyOk"} ELSE {})
            \cup (IF LazyCanFail \/ parentFailed THEN {"bodyFail"} ELSE {})
            \cup (IF res[r].lazyCancel[owner] THEN {"bodyCancel"} ELSE {})) :
        IF outcome = "bodyOk"
        THEN /\ res' = IF swept
                 THEN [releasedCopy EXCEPT
                       ![r].lazyCb[g] = IF cacheWaiting /\ AfterBodyPhase(r) = "sweeping"
                                       THEN @ ELSE "none",
                       ![r].partComputed = IF ModelContainerPartPersistence
                           THEN @ \cup GroupParts(g) ELSE @,
                       ![r].successfulOpens = @ \cup OpeningParts(res[r], g),
                       ![r].lazyConsumed[g] = TRUE,
                       ![r].nativeWrote = IF ModelOffers THEN @ \cup GroupParts(g) ELSE @,
                       ![r].lazyPhase[g] = IF cacheWaiting THEN AfterBodyPhase(r) ELSE @]
                 ELSE [res EXCEPT
                                  ![r].successfulOpens = @ \cup OpeningParts(res[r], g),
                                  ![r].partComputed = IF ModelContainerPartPersistence /\ g \in OriginalGroups
                                      THEN @ \cup GroupParts(g) ELSE @,
                                  ![r].lazyConsumed[g] = TRUE,
                                  ![r].nativeWrote = IF ModelOffers THEN @ \cup GroupParts(g) ELSE @,
                                  ![r].lazyCb[g] = IF AfterBodyPhase(r) = "syncing"
                                                  THEN "none" ELSE @,
                                  ![r].lazyPhase[g] = AfterBodyPhase(r)]
             \* The same goroutine continues into bookkeeping, so the
             \* callback token stays held and no exit is staged.
             /\ UNCHANGED <<evals, sessionRelease>>
        ELSE /\ res' = [releasedCopy EXCEPT
                  ![r].lazyRunning[owner] = @ - 1,
                  ![r].lazyPhase[owner] = "idle",
                  ![r].lazyCancel[owner] = FALSE,
                  ![r].lazyWaiters[owner] = 0,
                  ![r].lazyTokenSession[owner] = 0]
             /\ evals' = LatchEvalOutcomes(r, owner,
                  IF outcome = "bodyFail"
                  THEN "latchedFail" ELSE "latchedCancel")
             /\ sessionRelease' =
                  IF AllowRelease /\ s \in ReleaseSessions /\ sessionRelease[s].exitingLazy = 0
                  THEN [sessionRelease EXCEPT ![s].exitingLazy = 1]
                  ELSE FinishSessionOperation(sessionRelease, s)
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, epoch, flushed>>

\* The cache-side bookkeeping finishes and the attempt is retired under
\* lazyMu. Success marks evaluation complete. Any failure here records
\* lazySyncPending: the body's object-side state is already consumed, so
\* only the bookkeeping remains retryable and the next attempt starts in
\* "syncing" with no body. LazyCanFail doubles as the fault switch for
\* bookkeeping failure (in Go it is environment failure, such as the
\* snapshot manager, rather than the callback's own work); a
\* cancellation-shaped bookkeeping failure latches as foreign cancellation
\* exactly like a canceled body.
EvalSyncFinish(r, g) ==
    /\ r \in ResultIds
    /\ res[r].lazyPhase[g] = "syncing"
    /\ res[r].lazyRunning[g] > 0
    /\ res[r].lazyTokenSession[g] \in Sessions
    /\ LET s == res[r].lazyTokenSession[g] IN
       \E outcome \in ({"syncOk"}
            \cup (IF LazyCanFail THEN {"syncFail"} ELSE {})
            \cup (IF res[r].lazyCancel[g] THEN {"syncCancel"} ELSE {})) :
        /\ res' = [res EXCEPT
             ![r].lazyRunning[g] = @ - 1,
             ![r].lazyPhase[g] = "idle",
             ![r].lazyCancel[g] = FALSE,
             ![r].lazyWaiters[g] = 0,
             ![r].lazyComplete[g] = @ \/ outcome = "syncOk",
             ![r].lazySyncPending[g] = outcome # "syncOk",
             \* a settled native output retires its parts' offers
             \* (settlePart's retirePartOfferLocked); failed bookkeeping
             \* keeps them
             ![r].offers = IF outcome = "syncOk" THEN @ \ GroupParts(g) ELSE @,
             ![r].lazyTokenSession[g] = 0]
        /\ evals' = LatchEvalOutcomes(r, g,
             CASE outcome = "syncOk" -> "latchedDone"
               [] outcome = "syncFail" -> "latchedFail"
               [] OTHER -> "latchedCancel")
        /\ sessionRelease' =
             IF AllowRelease /\ s \in ReleaseSessions /\ sessionRelease[s].exitingLazy = 0
             THEN [sessionRelease EXCEPT ![s].exitingLazy = 1]
             ELSE FinishSessionOperation(sessionRelease, s)
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, epoch, flushed>>

\* The callback goroutine's deferred token release occurs after done closes.
\* Multiple completed attempts may be in this tail at once. The saturating
\* flag represents their shared release hold; this action is their final exit.
EvalCallbackTokenExit(s) ==
    /\ sessionRelease[s].exitingLazy > 0
    /\ sessionRelease[s].active > 0
    /\ LET finished == FinishSessionOperation(sessionRelease, s) IN
       sessionRelease' = [finished EXCEPT ![s].exitingLazy = @ - 1]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, evals, epoch, flushed>>

\* Closing the retired attempt's done channel is the lock-free region after
\* callback finish. Each transition below represents that broadcast becoming
\* observable to one retained waiter; the waiter still has not selected
\* between completion and its own context cancellation.
EvalCallbackClose(e) ==
    /\ evals[e].phase \in EvalLatchedPhases
    /\ evals' = [evals EXCEPT ![e].phase =
         CASE @ = "latchedDone" -> "wakeDone"
           [] @ = "latchedFail" -> "wakeFail"
           [] OTHER -> "wakeCancel"]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, sessionRelease,
                   epoch, flushed>>

\* The completion arm consumes one retired attempt's outcome. Success on
\* the part's own group terminates; success on a prerequisite group
\* (resolution phase) re-enters demand for the part's group. Genuine
\* callback failure terminates in either phase - a failed resolution
\* fails the whole Evaluate, as the code's EvaluateParts does. Foreign
\* cancellation returns the healthy evaluator to demand on the SAME group
\* so it can re-check completion, join a current attempt, or lead a fresh
\* one.
EvalWake(e) ==
    /\ evals[e].phase \in EvalWakePhases
    /\ LET main == MappedGroup(res[evals[e].target], evals[e].part) IN
       evals' = [evals EXCEPT
         ![e].phase = CASE @ = "wakeDone" ->
                              IF evals[e].curGroup = main
                              THEN "returnDone" ELSE "demand"
                           [] @ = "wakeFail" -> "returnFailed"
                           [] OTHER -> "demand",
         ![e].curGroup = IF evals[e].phase = "wakeDone"
                         THEN main ELSE @,
         ![e].foreignCancel = (evals[e].phase = "wakeCancel")]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, sessionRelease,
                   epoch, flushed>>

\* A waiter gives up because its own context was canceled. While the attempt
\* is current, it decrements that attempt's waiter count and the last waiter
\* requests callback cancellation. Once callback finish retired the attempt,
\* abandonment touches no result-level state, even if a new attempt is current.
EvalAbandon(e) ==
    /\ evals[e].phase \in {"waiting"} \cup EvalLatchedPhases \cup EvalWakePhases
    \* An internal evaluator runs on its spawning body's callback context:
    \* it gives up only when that context was canceled (the spawning
    \* attempt's cancel), never on its own initiative - it has no caller
    \* of its own.
    /\ evals[e].fromRes # 0 =>
         LET r == evals[e].fromRes
             g == evals[e].fromGroup
             owner == res[r].lazySweepOwner[g]
         IN res[r].lazyCancel[IF owner = "none" THEN g ELSE owner]
    /\ LET r == evals[e].target
           k == evals[e].curGroup
           current == evals[e].phase = "waiting"
           last == current /\ res[r].lazyWaiters[k] = 1
       IN /\ ~current \/ res[r].lazyPhase[k] \in {"running", "sweeping", "syncing"}
          /\ res' = IF current
                    THEN [res EXCEPT
                         ![r].lazyWaiters[k] = @ - 1,
                         ![r].lazyCancel[k] = @ \/ last]
                    ELSE res
          /\ evals' = [evals EXCEPT ![e].phase = "returnAbandoned",
                                     ![e].foreignCancel = FALSE]
    /\ UNCHANGED <<invocations, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, sessionRelease,
                   epoch, flushed>>

\* Evaluate's outer operation exits after its final return decision. A
\* successful Evaluate is changed to a released-session refusal if release
\* began while it was active.
EvalOperationExit(e) ==
    /\ evals[e].phase \in EvalExitPhases
    /\ evals[e].opActive
    /\ LET s == evals[e].sess
           success == evals[e].phase = "returnDone"
           lateRefusal == success /\ sessionRelease[s].phase # "live"
           terminal == CASE lateRefusal -> "refused"
                         [] evals[e].phase = "returnDone" -> "done"
                         [] evals[e].phase = "returnFailed" -> "failedCallback"
                         [] evals[e].phase = "returnAbandoned" -> "abandoned"
                         [] OTHER -> "refused"
       IN /\ sessionRelease[s].active > 0
          /\ sessionRelease' = FinishSessionOperation(sessionRelease, s)
          /\ evals' = [evals EXCEPT ![e].phase = terminal,
                                    ![e].opActive = FALSE]
    /\ UNCHANGED <<invocations, res, ongoingCalls, ongoingCallIndex,
                   sessionEdges, countedEdges, epoch, flushed>>

---------------------------------------------------------------------------
\* Everything that can happen, from any state: some invocation takes its
\* next step, some ongoing call's fn or publication advances, a session is
\* released, or a persisted edge is pruned.
Next ==
    \/ Spawn \/ SpawnNested
    \/ \E i \in InvocationIds :
         \/ LookupHit(i) \/ LookupMiss(i)
         \/ LookupHitSelect(i) \/ LookupHitClaim(i)
         \/ Join(i) \/ CreateOc(i) \/ CreateOcLeaseFail(i) \/ CreateOcRefused(i)
         \/ \E o \in OngoingCallIds : JoinForeign(i, o)
         \/ FwExcludedLeave(i) \/ FwSessionReleased(i) \/ FwWake(i) \/ FwOwnDropHold(i)
         \/ WaiterCancel(i) \/ WaiterObserveFnErr(i)
         \/ WaiterObservePubErr(i) \/ WaiterDropHoldPubErr(i)
         \/ WaiterDropHoldCanceled(i)
         \/ WaiterClaim(i) \/ WaiterReleaseHold(i)
         \/ ReadBarrierOk(i) \/ ReadBarrierResourceMismatchMiss(i) \/ PersistHit(i)
         \/ ReadBarrierRefusalMiss(i)
         \/ ReadBarrierErrHit(i) \/ ReadBarrierErrWait(i)
         \/ ReadBarrierCancelHit(i) \/ ReadBarrierCancelWait(i)
         \/ DecodeLead(i) \/ DecodeInstall(i) \/ DecodeLeadFinish(i)
         \/ DecodeJoin(i) \/ DecodeWake(i)
         \/ DecodeFailHit(i) \/ DecodeFailWait(i)
         \/ DecodeLeadCancel(i) \/ DecodeJoinCancel(i)
         \/ InvocationOperationExit(i)
    \/ \E o \in OngoingCallIds :
         \/ FnInnerLoadAdmit(o) \/ FnInnerLoadClaim(o)
         \/ FnInnerLoadSelect(o) \/ FnInnerLoadClaimCommit(o)
         \/ FnInnerLoadDone(o) \/ FnInnerLoadPreclaimRefused(o)
         \/ FnInnerLoadDeliver(o) \/ FnInnerLoadRefused(o)
         \/ FnComplete(o)
         \/ PubIndexFresh(o) \/ PubAdopt(o) \/ PubIndexReuse(o)
         \/ PubAdoptSameCall(o) \/ PubReplaceInPlace(o) \/ PubRetire(o)
         \/ PubAttachTarget(o) \/ PubAttachClaimOk(o)
         \/ PubAttachClaimRefused(o)
         \/ PubAttachAddDep(o) \/ PubFinishOk(o)
         \/ PubAttachFailDropHold(o) \/ PubAttachFailCloseBarrier(o)
         \/ PubUnregister(o) \/ FnWindDown(o)
         \/ RunReleaseHold(o) \/ RunPublished(o) \/ RunBinds(o)
         \/ PubAttachClaimHeld(o) \/ RunReleaseAttachHold(o)
         \/ \E r \in ResultIds : RunBorrow(o, r)
         \/ \E w \in InvocationIds :
              RunDecideBegin(o, w) \/ RunDecideClaim(o, w) \/ RunDecideEnd(o, w)
                \/ RunFinishForeignOp(o, w)
         \/ RunFinishOp(o)
    \/ \E s \in Sessions :
         BeginClosing(s) \/ ReleaseSessionMark(s) \/ ReleaseSessionSnapshot(s)
           \/ ReleaseSessionCollect(s) \/ ReleaseSessionDelete(s)
           \/ ReleaseSessionReturn(s) \/ ReleaseWaitBegin(s)
           \/ ReleaseWaitReturn(s)
    \/ \E r \in 1..Len(res) : PruneCut(r) \/ Expire(r)
    \/ MergeLive
    \/ BindResource
    \/ AddDepLate
    \/ \E u, s \in 1..Len(res) : TakeRun(u, s)
    \/ \E r \in 1..Len(res) : FinishClosing(r)
    \/ \E r \in 1..Len(res) : CloseMixed(r)
    \/ EvalSpawn
    \/ EvalDirectMetadata
    \/ \E e \in EvalIds :
         \/ EvalNoWork(e) \/ EvalStartAttempt(e) \/ EvalStartAttemptRefused(e)
         \/ EvalEnterAcquisition(e) \/ EvalAcquire(e)
         \/ EvalJoin(e) \/ EvalCallbackClose(e) \/ EvalWake(e)
         \/ EvalAbandon(e) \/ EvalOperationExit(e)
         \/ EvalResolveDemand(e)
    \/ \E r \in 1..Len(res), g \in LazyGroups :
         EvalBodyFinish(r, g) \/ EvalSyncFinish(r, g)
           \/ EvalDelegateDemand(r, g)
           \/ EvalSweepDelegation(r, g) \/ EvalSweepDone(r, g)
    \/ \E r \in 1..Len(res) : ImportedLazyArm(r) \/ ImportedShell(r) \/ GateUnmanage(r)
    \/ \E r \in 1..Len(res), p \in LazyParts : OfferArrive(r, p)
    \/ \E s \in Sessions : EvalCallbackTokenExit(s)
    \/ BeginClose
    \/ Flush
    \/ Restart

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* FAIRNESS - which actions must eventually run if they stay enabled.      *)
(* Needed only for the liveness property; safety checking ignores this.    *)
(*                                                                         *)
(* Weak fairness on SYSTEM progress, plus one explicit strong-fairness     *)
(* term: FnComplete, the executor-termination assumption, because          *)
(* admission/exit cycles of inner loads toggle its enabledness and         *)
(* defeat weak fairness. Everything else is weak:                          *)
(*   - fn completion, the publication chain, unregistration                *)
(*   - each waiter's own forward steps                                     *)
(* These correspond to goroutines the engine runs to completion. Without   *)
(* fairness on them, TLC would report fake wedges that really mean "the    *)
(* scheduler never ran that goroutine".                                    *)
(*                                                                         *)
(* NO fairness on:                                                         *)
(*   - Spawn and SpawnNested: clients may stop arriving                    *)
(*   - WaiterCancel, ReadBarrierCancelHit/Wait,                            *)
(*     DecodeLeadCancel, DecodeJoinCancel, and every failure-injection     *)
(*     branch: possibilities, not obligations                              *)
(*   - ReleaseSession and PruneCut: external events                        *)
(*   - FnWindDown: how long a canceled executor unwinds is external. The   *)
(*     deferred-release property is conditional on the cache operation     *)
(*     count, so it does not assume a canceled executor itself unwinds.     *)
(*                                                                         *)
(* Two placement subtleties:                                               *)
(*   - FnComplete's fairness guarantees SOME outcome, not a successful     *)
(*     one (the outcome choice inside stays nondeterministic)              *)
(*   - fairness sits on the disjunction of the attach outcomes             *)
(*     (PubFinishOk or PubAttachFailDropHold), never on the success arm -  *)
(*     fairness on the success arm would wrongly forbid persistent         *)
(*     failure                                                             *)
(***************************************************************************)
SystemProgress(o) ==
    \* an admitted inner operation always exits: unclaimed it completes
    \* (Done) or is refused pre-claim; claimed it delivers or is refused
    \/ FnInnerLoadDone(o) \/ FnInnerLoadPreclaimRefused(o)
    \/ FnInnerLoadDeliver(o) \/ FnInnerLoadRefused(o)
    \/ FnInnerLoadClaimCommit(o)
    \* an in-flight attachment claim attempt always resolves too
    \/ PubAttachClaimOk(o) \/ PubAttachClaimRefused(o)
    \/ FnComplete(o)
    \/ PubIndexFresh(o) \/ PubAdopt(o) \/ PubIndexReuse(o)
    \/ PubAdoptSameCall(o) \/ PubReplaceInPlace(o) \/ PubRetire(o)
    \/ PubFinishOk(o) \/ PubAttachFailDropHold(o)
    \/ PubAttachFailCloseBarrier(o)
    \/ PubUnregister(o)
    \* the run ends: it skips or finishes publishing, releases the hold if it
    \* must, wakes its waiters and ends its operation
    \/ RunReleaseHold(o) \/ RunPublished(o)
    \/ PubAttachClaimHeld(o) \/ RunReleaseAttachHold(o)
    \/ RunFinishOp(o)

WaiterProgress(i) ==
    \/ LookupHit(i) \/ LookupMiss(i) \/ Join(i) \/ CreateOc(i)
    \/ CreateOcRefused(i)
    \/ LookupHitClaim(i)
    \/ WaiterObserveFnErr(i) \/ WaiterObservePubErr(i)
    \/ WaiterDropHoldPubErr(i) \/ WaiterDropHoldCanceled(i)
    \/ WaiterClaim(i) \/ WaiterReleaseHold(i)
    \/ ReadBarrierOk(i) \/ ReadBarrierResourceMismatchMiss(i) \/ PersistHit(i)
    \/ ReadBarrierRefusalMiss(i)
    \/ ReadBarrierErrHit(i) \/ ReadBarrierErrWait(i)
    \/ DecodeLead(i) \/ DecodeInstall(i) \/ DecodeLeadFinish(i)
    \/ DecodeJoin(i) \/ DecodeWake(i)
    \/ DecodeFailHit(i) \/ DecodeFailWait(i)
    \/ InvocationOperationExit(i)
    \* a foreign waiter's own forward steps, and the run's decision for it
    \/ FwExcludedLeave(i) \/ FwSessionReleased(i) \/ FwWake(i) \/ FwOwnDropHold(i)
    \/ \E o \in OngoingCallIds :
         RunDecideBegin(o, i) \/ RunDecideClaim(o, i) \/ RunDecideEnd(o, i)
           \/ RunFinishForeignOp(o, i)

\* An evaluator's own forward steps. Abandoning is deliberately NOT here:
\* giving up is a caller's choice, never an obligation. Resolution
\* (stepping to an incomplete prerequisite group) IS a forward step: the
\* code performs it unconditionally before entering the requested group.
EvalProgress(e) ==
    \/ EvalNoWork(e) \/ EvalStartAttempt(e) \/ EvalStartAttemptRefused(e)
    \/ EvalEnterAcquisition(e) \/ EvalAcquire(e)
    \/ EvalJoin(e) \/ EvalWake(e) \/ EvalOperationExit(e)
    \/ EvalResolveDemand(e)

\* Callback completion always proceeds to close the retired attempt's done
\* channel. This fairness covers the lock-free close becoming observable to
\* each waiter that retained that attempt.
LazyCallbackCloseProgress(e) == EvalCallbackClose(e)

\* The lazy callback goroutine always eventually finishes, canceled or
\* not. Fairness sits on the disjunction of both finish shapes for the
\* same reason it does for attachment: weak fairness on the success arm
\* alone would wrongly forbid persistent failure.
\* The scan is callback progress too. It starts at most MaxEvals internal
\* calls. Each call follows EvalProgress. A busy sibling either consumes
\* its body or releases its exclusion, so the scan eventually advances.
\* Sources are consumed before scanning, so scans cannot wait on each other
\* through an unconsumed sibling cycle. Dependency demands follow the acyclic
\* result graph. EvalEventuallyTerminal therefore includes swept callbacks.
LazyCallbackProgress(r, g) ==
    EvalBodyFinish(r, g) \/ EvalSyncFinish(r, g)
      \/ EvalSweepDelegation(r, g) \/ EvalSweepDone(r, g)

\* Publishing a release plan and consuming assigned cleanup are system
\* progress. ReleaseSessionMark itself remains an external event.
ReleaseProgress(s) ==
    ReleaseSessionSnapshot(s) \/ ReleaseSessionCollect(s) \/ ReleaseSessionDelete(s)
      \/ ReleaseSessionReturn(s)

\* Once requested, a successful release wait is normal system progress rather
\* than another external choice.
ReleaseWaitProgress(s) == ReleaseWaitReturn(s)

\* The callback goroutine releases its attempt token after closing done.
LazyCallbackTokenProgress(s) == EvalCallbackTokenExit(s)

LiveSpec ==
    /\ Spec
    /\ \A o \in 1..MaxInvocations :
         WF_vars(o \in OngoingCallIds /\ SystemProgress(o))
    \* An executor may keep issuing inner loads - each admission/exit
    \* cycle toggles FnComplete's enabledness, defeating weak fairness -
    \* but it eventually returns: strong fairness carries the fn's
    \* termination assumption across the toggling.
    /\ \A o \in 1..MaxInvocations :
         SF_vars(o \in OngoingCallIds /\ FnComplete(o))
    /\ \A i \in 1..MaxInvocations :
         WF_vars(i \in InvocationIds /\ WaiterProgress(i))
    \* Vacuous when MaxEvals = 0, so liveness runs without lazy
    \* evaluation are untouched by the lazy machinery.
    /\ \A e \in 1..MaxEvals :
         WF_vars(e \in EvalIds /\ EvalProgress(e))
    /\ \A e \in 1..MaxEvals :
         WF_vars(e \in EvalIds /\ LazyCallbackCloseProgress(e))
    /\ \A r \in 1..MaxResults, g \in LazyGroups :
         WF_vars(r \in ResultIds /\ LazyCallbackProgress(r, g))
    /\ \A s \in Sessions : WF_vars(ReleaseProgress(s))
    /\ \A s \in Sessions : WF_vars(ReleaseWaitProgress(s))
    /\ \A s \in Sessions : WF_vars(LazyCallbackTokenProgress(s))

---------------------------------------------------------------------------
(***************************************************************************)
(* PROPERTIES. The invariants below are checked in every reachable state.  *)
(* EvalEventuallyTerminal, DeferredReleaseEventuallyCompletes, and         *)
(* EventuallyTerminal are liveness properties checked against LiveSpec.    *)
(* Each .cfg selects only the subset                                       *)
(* that isolates its question - checking every property in every           *)
(* configuration would conflate independent questions: a scenario that     *)
(* exercises one failure could drown the property under test in violations *)
(* of unrelated properties.                                                *)
(*                                                                         *)
(* GUARANTEE (session-resource validation). Every path that hands a        *)
(* session a                                                               *)
(* result VALUE filters on the session's bound set: request and digest     *)
(* lookups (LookupHit), publication-adoption picks (CanonicalPick /        *)
(* FnComplete's reuse), waits for a result the session itself produced,    *)
(* and result-ID value loads, which refuse the session when neither a      *)
(* clean canonical candidate nor the exact result satisfies it             *)
(* (sharedResultLookupCanonicalEquivalentForSession,                       *)
(* cache_persistence_resolver.go; before that check existed, the exact     *)
(* fallback bypassed the filter). The filter runs at selection AND is      *)
(* re-validated at the serve (the ReadBarrierOk disjunct /                 *)
(* ReadBarrierResourceMismatchMiss; Go                                     *)
(* sessionStillSatisfiesResourceRequirements):                             *)
(* a live result's stored required set can grow after selection, through   *)
(* an attached dep while its attachment is in flight or through a          *)
(* requirement-carrying retention edge (AddDepLate) after it settled.      *)
(* Every growth bumps the result's requirement generation inside the       *)
(* mutating critical section; the serve compares its selection-time        *)
(* capture (selRequired here) and either serves the unchanged set it       *)
(* validated or re-runs the full filter. Two                               *)
(* kinds of guard follow. SELECTION-TIME checks test current               *)
(* satisfaction, exactly as the code does at candidate selection:          *)
(* LookupHit and CanonicalPick's candidate set                             *)
(* (lookupPick.offerLocked). HELD-RESULT choices consume                   *)
(* possession the inner-load machinery established: FnComplete's reuse,    *)
(* PubIndexFresh's structural deps, PubAttachAddDep's attachment deps,     *)
(* and AddDepLate's caller loads. Held-result choices never consult        *)
(* recorded edges (a counted edge can be pending or denied, so it is not   *)
(* possession); they consume oc.acq, the values the call's claims          *)
(* delivered. FnInnerLoadClaim records a claim exactly as the code's       *)
(* serve does - settled result, currently satisfied, live session, the     *)
(* nested operation counted - and FnInnerLoadDeliver hands it over only    *)
(* on a live operation exit (a marked exit refuses: FnInnerLoadRefused).   *)
(* PubAttachTarget/ClaimOk/ClaimRefused do the same for                    *)
(* attachment-time children; selection is restricted to targets pinned     *)
(* for the session (PinnedForSession), so a collected target at claim      *)
(* time is unreachable. Consumption needs no liveness: marking refuses new *)
(* claims and undelivered exits but does not revoke delivered values, so   *)
(* claim -> release-mark -> refusal and deliver -> mark -> completion ->   *)
(* late refusal are both representable.                                    *)
(* CanonicalPick's returned-result fallback stays ownership-only: the      *)
(* publisher possesses what it just produced.                              *)
(* Because possession is not revoked and retention edges can grow a held   *)
(* result's stored set after its holder acquired it, held-result serves    *)
(* (waiter returns, adoption fallback) can hand back a result whose        *)
(* CURRENT stored set the session does not cover - by design: the stored   *)
(* set is hit-eligibility bookkeeping, and the value's data closure is     *)
(* what the holder needed and had. ReturnedResourcesBound therefore judges *)
(* the                                                                     *)
(* data closure (DataRequired), and ReturnedHitSatisfied holds hit serves  *)
(* - the paths the re-validation covers - to the conservative stored set. *)
(* A requirement-checked ID load needs no action of its own: refusal      *)
(* returns nothing and serving is behaviorally a LookupHit; its canonical  *)
(* pick requires clean attachment exactly like adoption, so the ID-load    *)
(* redirect onto an unsettled sibling's barrier or attachment error is     *)
(* gone. Not yet modeled on this path: call-frame loads                    *)
(* (ResultCallByResultID) serve the recipe unchecked; modelable if an      *)
(* effort takes it up.                                                     *)
(***************************************************************************)

DerivedSessionActive(s) ==
    Cardinality({i \in InvocationIds :
        invocations[i].sess = s /\ invocations[i].opActive})
      + Cardinality({o \in OngoingCallIds :
        ongoingCalls[o].sess = s /\ ongoingCalls[o].acqAdmitted})
      + Cardinality({o \in OngoingCallIds :
        ongoingCalls[o].sess = s /\ ongoingCalls[o].runOp})
      + Cardinality({i \in InvocationIds :
        invocations[i].sess = s /\ invocations[i].fwOp})
      + Cardinality({e \in EvalIds :
        evals[e].sess = s /\ evals[e].opActive})
      + Cardinality({<<r, g>> \in ResultIds \X LazyGroups :
        res[r].lazyTokenSession[g] = s})
      + sessionRelease[s].exitingLazy

\* Basic shape sanity: bounds respected, counts non-negative, and no
\* counted edge without its record.
TypeOK ==
    /\ Len(invocations) <= MaxInvocations
    /\ Len(res) <= MaxResults
    /\ Len(evals) <= MaxEvals
    /\ countedEdges \subseteq sessionEdges
    /\ epoch \in {1, 2}
    /\ flushed.closing \in BOOLEAN
    /\ \A s \in Sessions :
         /\ sessionRelease[s].phase \in
              {"live", "marking", "deferred", "collecting", "deleting", "released"}
         /\ sessionRelease[s].active \in Nat
         /\ sessionRelease[s].exitingLazy \in 0..1
         /\ sessionRelease[s].releaseReturned \in BOOLEAN
         /\ sessionRelease[s].waitRequested \in BOOLEAN
         /\ sessionRelease[s].waitReturned \in BOOLEAN
         /\ sessionRelease[s].closing \in BOOLEAN
         /\ ~ModelClosing => ~sessionRelease[s].closing
         /\ ModelClosing => (sessionRelease[s].phase # "live" => sessionRelease[s].closing)
         /\ sessionRelease[s].waitRequested => sessionRelease[s].releaseReturned
         /\ sessionRelease[s].waitReturned =>
              /\ sessionRelease[s].waitRequested
              /\ sessionRelease[s].phase = "released"
         /\ sessionRelease[s].exitingLazy <= sessionRelease[s].active
         /\ sessionRelease[s].active = DerivedSessionActive(s)
         /\ sessionRelease[s].phase = "deferred" => sessionRelease[s].active > 0
         /\ sessionRelease[s].phase \in {"collecting", "deleting", "released"}
              => sessionRelease[s].active = 0
         /\ sessionRelease[s].phase = "released"
              => sessionRelease[s].snap = {}
    /\ \A o \in OngoingCallIds : ongoingCalls[o].waiters >= 0
    /\ \A o \in OngoingCallIds : ongoingCalls[o].sharedLease \in BOOLEAN
    /\ \A o \in OngoingCallIds :
         /\ ongoingCalls[o].runOp \in BOOLEAN
         /\ ongoingCalls[o].waitClosed \in BOOLEAN
         /\ ongoingCalls[o].published \in BOOLEAN
         /\ ongoingCalls[o].runReleases \in BOOLEAN
         \* only a held hold is left for the run to release
         /\ ongoingCalls[o].runReleases => ongoingCalls[o].hold
         /\ ongoingCalls[o].bound \in BOOLEAN
         /\ ongoingCalls[o].borrowed \subseteq 1..Len(res)
         /\ ongoingCalls[o].attachHeld \subseteq 1..Len(res)
         /\ ongoingCalls[o].pubState \in
              {"none", "skipped", "begun", "attaching", "adopted", "attachFailClosing",
               "done", "failed"}
         \* waitCh closes with the run's operation ended, unless the
         \* producer's session was released: then the operation ends after
         /\ ongoingCalls[o].waitClosed =>
              (~ongoingCalls[o].runOp \/ ~RunSessionLive(o))
    /\ \A o \in OngoingCallIds : ongoingCalls[o].replaced \in BOOLEAN
    /\ \A o \in OngoingCallIds : ongoingCalls[o].declined \in BOOLEAN
    /\ \A o \in OngoingCallIds : ongoingCalls[o].acq \subseteq 1..Len(res)
    /\ \A o \in OngoingCallIds : ongoingCalls[o].acqPending \in 0..Len(res)
    /\ \A o \in OngoingCallIds : ongoingCalls[o].acqSel \in 0..Len(res)
    /\ \A o \in OngoingCallIds :
         ongoingCalls[o].acqSel # 0 => ongoingCalls[o].acqAdmitted
    /\ SharedSections \in {"atomic", "split", "split_stale_edge"}
    /\ \A o \in OngoingCallIds : ongoingCalls[o].attachTarget \in 0..Len(res)
    /\ \A o \in OngoingCallIds :
         ongoingCalls[o].acqPending # 0 => ongoingCalls[o].acqAdmitted
    /\ \A r \in ResultIds :
         /\ \A g \in LazyGroups :
              /\ res[r].lazyWaiters[g] >= 0 /\ res[r].lazyRunning[g] >= 0
              /\ res[r].lazyPhase[g] \in {"idle", "running", "sweeping", "syncing"}
              /\ res[r].lazyCb[g] \in {"none", "armed"}
              /\ res[r].lazyConsumed[g] \in BOOLEAN
              /\ res[r].lazySweepOwner[g] \in LazyGroups \cup {"none"}
              /\ res[r].lazySweepEval[g] \in 0..Len(evals)
              /\ IF IsStoredOpen(res[r], g) THEN res[r].lazySweepEval[g] = 0
                 ELSE (res[r].lazySweepOwner[g] = "none") = (res[r].lazySweepEval[g] = 0)
              /\ res[r].lazyCancel[g] \in BOOLEAN
              /\ res[r].lazySyncPending[g] \in BOOLEAN
              /\ res[r].lazyTokenSession[g] \in Sessions \cup {0}
              /\ (res[r].lazyRunning[g] = 0) =
                   (res[r].lazyTokenSession[g] = 0 /\ res[r].lazySweepOwner[g] = "none")
         /\ res[r].savedParts \subseteq LazyParts
         /\ res[r].partComputed \subseteq LazyParts
         /\ res[r].absentParts \subseteq res[r].savedParts
         /\ res[r].openDemand \subseteq LazyParts
         /\ res[r].badCompute \in BOOLEAN /\ res[r].badOpen \in BOOLEAN
         /\ res[r].badReopen \in BOOLEAN
         /\ res[r].successfulOpens \subseteq res[r].savedParts
         /\ res[r].directVisited \in BOOLEAN
         /\ res[r].imported \in BOOLEAN
         /\ res[r].expired \in BOOLEAN
         /\ res[r].indexed \in BOOLEAN
         \* one replacement per publication, and merges replace up to the
         \* same scope bound (MergeLive)
         /\ res[r].replacements \in 0..(2 * MaxInvocations)
         /\ res[r].decodePhase \in {"idle", "running"}
         /\ res[r].decodeErr \in {"none", "fail", "cancel"}
         \* every finish or cancellation is by a distinct leader, and an
         \* invocation leads at most once
         /\ res[r].decodeGen \in 0..MaxInvocations
         /\ res[r].persistSyncPending \in BOOLEAN
         /\ res[r].declined \in BOOLEAN
         /\ res[r].declinedTruth \in BOOLEAN
         /\ res[r].offers \subseteq LazyParts
         /\ res[r].acquired \subseteq LazyParts
         /\ res[r].nativeWrote \subseteq LazyParts
         /\ res[r].managed \in BOOLEAN
         /\ res[r].shell \in BOOLEAN
         /\ res[r].cloudRow \in BOOLEAN
         /\ res[r].decodeArm \in BOOLEAN
         /\ res[r].armedWithOffer \in BOOLEAN
         \* the pending flag exists only for an installed payload: it is
         \* set by a post-install finish and the install never reverts
         /\ res[r].persistSyncPending => res[r].payload = "decoded"
         /\ res[r].handle \in Handles \cup {"none"}
         /\ res[r].required \subseteq Handles \cup MixedHandles
         /\ res[r].keeps \subseteq 1..Len(res)
         /\ res[r].closed \in BOOLEAN
         /\ res[r].dropEdge \in BOOLEAN
         /\ res[r].closedTruth \in BOOLEAN
         /\ res[r].run \in
              (IF ModelMixedRuns THEN {"none", "unrun", "ran", "adopted"}
               ELSE {"none"})
         /\ res[r].lateDeps \subseteq res[r].deps
         /\ res[r].attachErrRefusal \in BOOLEAN
         \* the classification exists only on an error-closed barrier
         /\ res[r].attachErrRefusal => res[r].barrier = "closedErr"
         /\ \A g \in LazyGroups :
              res[r].lazyWaiters[g] = Cardinality(
                {e \in EvalIds :
                    /\ evals[e].target = r
                    /\ evals[e].curGroup = g
                    /\ evals[e].phase = "waiting"})
    /\ \A e \in EvalIds :
         /\ evals[e].phase \in EvalPhaseDomain
         /\ evals[e].foreignCancel \in BOOLEAN
         /\ evals[e].sweep \in BOOLEAN
         /\ evals[e].sweepFinal \in BOOLEAN
         /\ evals[e].sess \in Sessions
         /\ evals[e].opActive \in BOOLEAN
         /\ evals[e].part \in LazyParts
         /\ evals[e].curGroup \in LazyGroups
         /\ evals[e].fromRes \in 0..Len(res)
         /\ evals[e].fromGroup \in LazyGroups \cup {"none"}
         /\ (evals[e].fromRes = 0) = (evals[e].fromGroup = "none")
    /\ \A i \in InvocationIds :
         /\ invocations[i].origin \in {"handler", "nested"}
         /\ invocations[i].opActive \in BOOLEAN
         /\ invocations[i].refusedEpoch \in 0..epoch
         /\ invocations[i].lookupBarrierAtSelection
              \in {"none", "open", "closedOk", "closedErr"}
         /\ invocations[i].ownCancel \in BOOLEAN
         /\ invocations[i].joinedGen \in 0..MaxInvocations
         /\ invocations[i].retResourcesBound \in BOOLEAN
         /\ invocations[i].selRequired \subseteq Handles \cup MixedHandles
         /\ invocations[i].retHitSatisfied \in BOOLEAN
         /\ invocations[i].foreign \in BOOLEAN
         /\ invocations[i].fwRun \in 0..Len(ongoingCalls)
         /\ invocations[i].fwState \in
              {"none", "waiting", "excluded", "deciding", "claimed", "decided"}
         /\ invocations[i].fwDecision \in {"none", "err", "notFound", "joined", "hit"}
         /\ invocations[i].fwHit \in 0..Len(res)
         /\ invocations[i].fwServed \in BOOLEAN
         /\ invocations[i].ownRun \in BOOLEAN
         /\ invocations[i].fwOp \in BOOLEAN
         /\ invocations[i].fwOpHeld => invocations[i].fwOp
         /\ invocations[i].failedByRun \in BOOLEAN
         /\ invocations[i].fwJoinedClosing \in BOOLEAN
    /\ \A s \in Sessions :
         sessionRelease[s].handles \subseteq Handles \cup MixedHandles
\* Ownership accounting is exact: for every registered result, the
\* incrementally-maintained counter equals the recount of its edges
\* (counted session edges + dependency parents + handoff holds +
\* persisted edge).
OwnershipExact ==
    \A r \in ResultIds :
        res[r].registered => res[r].own = DerivedOwn(r)

\* Session-resource accounting is exact: for every registered result, the
\* STORED required set equals the transitive recount. The same relationship
\* OwnershipExact has to DerivedOwn. It held only outside persistence until
\* the import recompute became dependency-first and the decode installs
\* stopped overwriting the stored set; it is a regression check on both.
RequiredExact ==
    \A r \in ResultIds :
        res[r].registered => res[r].required = TrueRequired(r)

\* No ownership count ever goes below zero.
NoUnderflow == \A r \in ResultIds : res[r].own >= 0

\* No registered result owns itself through dependencies and keeps: a circle
\* of owners would never be collected.
NoOwnerCircle ==
    \A r \in ResultIds :
        res[r].registered =>
            \A c \in res[r].deps \cup res[r].keeps : ~OwnsIn(res, c, r)

\* A result that requires a mixed handle has no retention edge, but for one
\* whose removal finishClosing still owes, and one a flush saved as
\* persisted in that window: it, or a result it is computed from, was closed
\* when it was saved.
ClosedNotRetained ==
    \A r \in ResultIds :
        (/\ res[r].registered
         /\ res[r].persisted
         /\ res[r].required \cap MixedHandles # {})
        => (\/ res[r].dropEdge
            \/ /\ epoch = 2
               /\ r <= Len(flushed.rows)
               /\ flushed.rows[r].persisted
               /\ \E z \in DepClosureIn(flushed.rows, r) : flushed.rows[z].closed)

\* A closed result is not in the recipe index. One published later over a
\* closed result can be, so this judges the closing, not the required set.
ClosedNotCurrent ==
    \A r \in ResultIds :
        res[r].registered /\ res[r].closed => ~res[r].indexed

\* After a restart no session is handed a result that was closed before it,
\* nor one computed from such a result.
ClosedNeverServedAfterRestart ==
    epoch = 2 => \A e \in sessionEdges :
        \A d \in DepClosureFrom(e[2]) : ~res[d].closedTruth

\* A live session that was handed a result holds every mixed handle that the
\* result requires, so it can load the result by its ID.
HolderHasHandle ==
    \A i \in InvocationIds :
        LET s == invocations[i].sess
            r == invocations[i].resId
        IN (/\ invocations[i].phase = "done"
            /\ sessionRelease[s].phase = "live"
            /\ <<s, r>> \in countedEdges)
           => res[r].required \cap MixedHandles \subseteq sessionRelease[s].handles

\* Probe, expected to fail: no step has a keep give way and collect what it
\* kept.
NoKeepGivesWayAndCollects ==
    [][~\E p, k \in 1..Len(res) :
          /\ k \in res[p].keeps
          /\ res'[p].registered
          /\ k \notin res'[p].keeps
          /\ ~res'[k].registered]_res

\* Probe, expected to fail: no step replaces in place a result that keeps
\* another.
NoKeeperReplaced ==
    [][\A r \in 1..Len(res) :
          res[r].keeps # {} => res'[r].replacements = res[r].replacements]_res

\* A collected result - one whose OnRelease hooks ran - is never
\* re-registered into the cache.
NoResurrection ==
    \A r \in ResultIds : res[r].registered => ~res[r].released

\* No invocation completes holding a result that was already collected.
ReturnedLive ==
    \A i \in InvocationIds : invocations[i].phase = "done" => invocations[i].retLive

\* At the instant GetOrInitCall returns a result, the calling session's
\* edge is recorded and the result is pinned (counted edge or active
\* handoff hold) - it cannot vanish out from under the caller.
ReturnedOwned ==
    \A i \in InvocationIds : invocations[i].phase = "done" => invocations[i].retOwned

\* No session is ever handed a result whose payload-producing closure
\* depends, directly or transitively, on a handle leaf it never bound:
\* every returned invocation satisfies the DATA-closure requirement of its
\* result (DataRequired; see the retResourcesBound capture in
\* InvocationOperationExit for why retention edges are excluded). This is
\* the session-resource rule's purpose: the concrete harm is a session
\* holding a value it could not produce or refresh, and only data edges
\* carry that. The conservative stored set - which also counts retention
\* edges - is judged separately: RequiredExact for the accounting, and
\* ReturnedHitSatisfied for the serve paths that enforce the stored set.
ReturnedResourcesBound ==
    \A i \in InvocationIds : invocations[i].phase = "done" => invocations[i].retResourcesBound

\* Every completed hit-path invocation was serving, at the instant of its
\* hit serve (ReadBarrierOk), a stored required set its session's bound
\* handles covered. This is the serve-time re-validation's contract over
\* the CONSERVATIVE stored set - the one the lookup filter reads - and it
\* is what the generation fast path preserves: an unchanged generation
\* means the served set equals the selection capture, which the selection
\* filter validated against handles the live session has only grown since.
\* Weakening the re-validation makes a stale serve reachable and trips
\* this even where the stale result's data closure is requirement-free
\* (a late retention edge on a plain parent). Judged only for invocations
\* that end done: a serve raced by the session's own release is converted
\* to a refusal at operation exit and hands nothing to the caller.
ReturnedHitSatisfied ==
    \A i \in InvocationIds :
        (invocations[i].phase = "done" /\ invocations[i].path = "hit")
            => invocations[i].retHitSatisfied

\* No reader is handed a result whose dependency attachment has not
\* finished cleanly.
NoHalfAttachedRead ==
    \A i \in InvocationIds : invocations[i].phase = "done" => invocations[i].retBarrierOK

\* PART SOURCES (ModelOffers). One writer per part: no part is written both
\* by acquisition (an installed offer or a managed re-run) and by a native
\* body, and nothing of a group is acquired while a native body for it runs.
OnePartWriter ==
    \A r \in ResultIds :
        res[r].registered =>
            /\ res[r].acquired \cap res[r].nativeWrote = {}
            /\ \A g \in LazyGroups :
                 res[r].lazyPhase[g] \in {"running", "sweeping"}
                     => res[r].acquired \cap GroupParts(g) = {}

\* A row becomes managed only in a step where it has an offer or is a shell
\* (an armed row with no address stays native). An action property: an
\* address can retire after the row went managed, and managed stays.
ManagedOnlyWithSource ==
    [][\A r \in 1..Len(res) :
         (~res[r].managed /\ res'[r].managed) => (res[r].offers # {} \/ res[r].shell)]_vars

\* Managed is sticky until the value is replaced (gate.managed).
ManagedSticky ==
    [][\A r \in 1..Len(res) :
         (/\ res[r].managed
          /\ res'[r].registered
          /\ res'[r].replacements = res[r].replacements
          /\ epoch' = epoch)
             => res'[r].managed]_vars

\* A row being evaluated natively stays native: it never becomes managed
\* while a native body for one of its groups is running. That is what the
\* running check is for; without it a demand would make the row managed in
\* mid-run, and its later demands would take acquisition instead of native
\* evaluation. One writer per part doesn't depend on it (TryAcquire).
NativeRunStaysNative ==
    [][\A r \in 1..Len(res) :
         (~res[r].managed /\ res'[r].managed) => ~NativeBodyRunning(res[r])]_vars

\* Reachability probes for part sources (each expected violated):
\*   - an armed Cloud row completes natively, never managed;
\*   - an armed row that received a late offer goes managed and installs it;
\*   - a row that decoded as a shell acquires a part (an action property:
\*     acquisition itself leaves a value a shell);
\*   - a restored row armed while holding an offer goes managed (the decode
\*     arms a row with an offer, and the next demand still takes acquisition).
ProbeArmedCloudNative ==
    ~\E r \in ResultIds :
        /\ res[r].registered /\ res[r].cloudRow /\ ~res[r].managed
        /\ \E g \in LazyGroups : res[r].lazyComplete[g] /\ GroupParts(g) \subseteq res[r].nativeWrote
ProbeLateOfferInstalled ==
    [][\A r \in 1..Len(res), p \in LazyParts :
         ~(/\ res[r].registered
           /\ ~res[r].shell
           /\ res[r].lazyCb[PartGroupOf[p]] = "armed"
           /\ p \in res[r].offers
           /\ p \notin res[r].acquired
           /\ p \in res'[r].acquired)]_vars
ProbeShellAcquired ==
    [][\A r \in 1..Len(res) :
         ~(/\ res[r].registered
           /\ res[r].shell
           /\ res[r].acquired = {}
           /\ res'[r].acquired # {})]_vars
ProbeArmedWithOfferManaged ==
    ~\E r \in ResultIds :
        /\ res[r].registered /\ ~res[r].cloudRow /\ res[r].managed
        /\ res[r].armedWithOffer
        /\ \E g \in LazyGroups : res[r].lazyCb[g] = "armed"

\* Reachability probes for shared runs (each expected violated, in its own
\* probe configuration, so that the scenario of a pass configuration is known
\* to reach the path it claims to):
\*   - the run's decision serves a foreign waiter its own result;
\*   - the run's decision serves an entry other than the run's own result;
\*   - the cache has nothing for a waiter whose run published (the entry
\*     expired before the decision), and the waiter runs the call itself;
\*   - the run holds a refused attachment claim for a foreign waiter;
\*   - the run excludes a foreign waiter while it goes on (a binding, or a
\*     borrowed result whose requirements the waiter's session lacks);
\*   - a foreign waiter completes its own run after the run left it nothing;
\*   - the run's fn returns after its producer's own call left, with a foreign
\*     waiter still waiting;
\*   - the run publishes while its producer's session is released, with a
\*     foreign waiter still waiting;
\*   - a foreign waiter is served while the run still holds its operation on
\*     the released producer's session (waitCh closed before the operation
\*     ended);
\*   - a foreign waiter is served while its run's producer's session is
\*     closing, and one runs the call itself after the closing failed the run
\*     (ModelClosing).
ProbeNoServed == \A i \in InvocationIds : ~invocations[i].fwServed
ProbeNoHitDecision == \A i \in InvocationIds : invocations[i].fwDecision # "hit"
ProbeNoNotFound == \A i \in InvocationIds : invocations[i].fwDecision # "notFound"
ProbeNoAttachHeld == \A o \in OngoingCallIds : ongoingCalls[o].attachHeld = {}
ProbeNoExcluded == \A i \in InvocationIds : invocations[i].fwState # "excluded"
ProbeNoOwnRun ==
    \A i \in InvocationIds :
        ~(invocations[i].ownRun /\ ~invocations[i].fwServed
          /\ invocations[i].phase = "done")
ProbeNoFnCompleteAfterProducerLeft ==
    [][\A o \in OngoingCallIds :
         ~(/\ ongoingCalls[o].fnState = "running"
           /\ ongoingCalls'[o].fnState = "done"
           /\ \E j \in InvocationIds :
                /\ invocations[j].oc = o /\ ~invocations[j].foreign
                /\ invocations[j].ownCancel
           /\ ForeignWaiting(o) # {})]_vars
ProbeNoPublishAfterProducerRelease ==
    [][\A o \in OngoingCallIds :
         ~(/\ ongoingCalls[o].pubState # "done" /\ ongoingCalls'[o].pubState = "done"
           /\ sessionRelease[ongoingCalls[o].sess].phase # "live"
           /\ ForeignWaiting(o) # {})]_vars
ProbeNoServedDuringCleanup ==
    \A i \in InvocationIds :
        ~(invocations[i].fwServed /\ invocations[i].oc # 0
          /\ ongoingCalls[invocations[i].oc].runOp)
\* The producer's session is closing and its run still serves a foreign waiter:
\* the work that can finish goes on.
ProbeNoServedWhileClosing ==
    \A i \in InvocationIds :
        ~(invocations[i].fwServed /\ invocations[i].fwRun # 0
          /\ RunClosing(invocations[i].fwRun))
\* The closing of the producer's session failed the run, and a foreign waiter ran
\* the call itself and completed.
ProbeNoOwnRunAfterClosingFail ==
    \A i \in InvocationIds :
        ~(/\ invocations[i].ownRun /\ ~invocations[i].fwServed
          /\ invocations[i].phase = "done"
          /\ invocations[i].fwRun # 0
          /\ ongoingCalls[invocations[i].fwRun].fnErr
          /\ RunClosing(invocations[i].fwRun))

\* Persistence intent is never lost: once a successful call's admission has
\* closed and its handoff hold has been released, an admitted persistable
\* request implies the persisted edge exists. This includes a refused or
\* canceled final waiter because final handoff commits the edge first. A
\* call whose resolver declined persistence has no such intent, and one that
\* adopted a value another call declined leaves that value unpersisted.
PersistableIntentDurable ==
    \A o \in OngoingCallIds :
        (/\ ongoingCalls[o].pubState = "done"
         /\ ongoingCalls[o].published
         /\ ~ongoingCalls[o].inIndex
         /\ ongoingCalls[o].waiters = 0
         /\ ~ongoingCalls[o].hold
         /\ ongoingCalls[o].isPersistable
         /\ ~ongoingCalls[o].declined
         /\ ongoingCalls[o].resId # 0
         /\ res[ongoingCalls[o].resId].registered
         /\ ~res[ongoingCalls[o].resId].declined)
            => res[ongoingCalls[o].resId].persisted

\* A value its call declined to persist never gains a retention edge, judged
\* by declinedTruth, which the mutations of the mark don't touch: not at
\* publication, not by a later persistable hit, not by a call that adopts it,
\* not by a replacement in place, and not after a restart, which saves and
\* restores the mark with the row (as a dependency of a persisted root, a
\* declined value is saved). Merges are out of its scope: a merge that keeps
\* a live entry retains it as the bundle's root (decideMergeRowLocked's
\* mergeKeep, cache_value_merge.go, then the commit's root retention), the
\* known way a declined entry gains an edge - the Cloud's retention wins. It
\* needs a Cloud-held root for a recipe whose value the engine declines,
\* which no engine declining the same way produces. Configurations that
\* check it run with ModelMerge off.
DeclinedNeverPersisted ==
    \A r \in ResultIds : res[r].registered /\ res[r].declinedTruth => ~res[r].persisted

\* Scenario scoping for declined persistence (configurations name these as a
\* CONSTRAINT, selecting a scenario as ReleaseSessions does; states outside
\* it are not explored). DeclineScenarioFirst and DeclineScenarioOther are
\* the two calls of a two-call configuration, picked by CHOOSE.
DeclineScenarioFirst == CHOOSE c \in Calls : TRUE
DeclineScenarioOther == CHOOSE c \in Calls : c # DeclineScenarioFirst

\* Across a restart: the invocations are, in order, a call of the first
\* call, a call of the other, and (after the restart, InvocationLimit) the
\* first call again; the second and third are persistable; only the first
\* call's fn may decline. That is a declined value kept only as the
\* dependency of a persisted value through Flush and Restart, and a
\* persistable hit on it afterwards. No session releases before the second
\* call is spawned, so (with DrainOnRelease and no failure injection) the
\* second call has published before Flush. It leaves out every other order
\* of calls, an unpersistable second or third call, a declining second
\* call, and a release or restart before the second call.
RestartDeclineScenario ==
    /\ \A i \in InvocationIds :
         /\ invocations[i].call =
              (IF i = 2 THEN DeclineScenarioOther ELSE DeclineScenarioFirst)
         /\ i > 1 => invocations[i].persistable
    /\ \A o \in OngoingCallIds :
         ongoingCalls[o].declined => ongoingCalls[o].call = DeclineScenarioFirst
    /\ (\E s \in Sessions : sessionRelease[s].phase # "live") => Len(invocations) >= 2

\* Expired entries: only the second ongoing call's fn may decline, so a
\* declined value meets an entry an earlier, non-declining call published
\* - live (adoption), expired with a retention edge (retirement), or expired
\* without one (replacement in place, carrying the mark). It leaves out a
\* first call that declines, which persist_decline_live covers while values
\* are live but no configuration covers once that declined entry expires
\* and a non-declining call replaces or retires it; and, with two
\* invocations, a hit after the replacement (PersistHit's guard, which
\* persist_decline_hitguard shows is needed).
ExpiryDeclineScenario ==
    \A o \in OngoingCallIds : ongoingCalls[o].declined => o = 2

\* Operation-lease failure terminates before an ongoing call, result, or
\* ownership edge is published. The Go branch also discharges its local
\* cancel, which has no persistent model state after the action completes.
LeaseFailureClean ==
    \A i \in InvocationIds :
        invocations[i].path = "leaseFailure" =>
            /\ invocations[i].phase \in {"failing", "failed"}
            /\ invocations[i].oc = 0
            /\ invocations[i].resId = 0

\* A run that ended - it closed waitCh, so its waiters woke - has released the
\* operation lease and the client shared-work lease its callback held,
\* whether it published or not. Session teardown waits for these leases
\* without a deadline, so an orphaned one wedges the session. The run ends its
\* operation on the producer's session in the step that closes waitCh when
\* that session is live; when it was released, the operation may end after
\* (RunFinishOp).
SharedLeaseReleasedWhenRetired ==
    \A o \in OngoingCallIds :
        ongoingCalls[o].waitClosed =>
            /\ ~ongoingCalls[o].sharedLease
            /\ (RunSessionLive(o) => ~ongoingCalls[o].runOp)

\* A call that waited on another session's run is never given the run's
\* failure: nothing in a failure says whether its own session would have
\* failed too, so it runs the call itself. failedByRun is a property-only
\* ghost, set only by an action that returns the run's failure to a foreign
\* waiter.
ForeignFailureIsOwn ==
    \A i \in InvocationIds : ~invocations[i].failedByRun

\* A run whose producer's session is closing takes no more joins: the work that
\* needs that session stops, so a call that joined it would wait for a run
\* that is likely to end in a failure (sharedCandidatesLocked). A call that
\* joined before keeps waiting. fwJoinedClosing is a property-only ghost,
\* set when a call joins a run whose producer's session is closing.
NoJoinOnClosingRun ==
    \A i \in InvocationIds : ~invocations[i].fwJoinedClosing

\* A run whose call bound its result to its session takes no foreign waiter:
\* the callers of other sessions that joined it were excluded and run the call
\* themselves, and none joins it after (bindRunToProducer). The decision's
\* resource filter would keep the bound result from them anyway, so the
\* exclusion saves the wait, not the result.
NoForeignWaiterOnBoundRun ==
    \A o \in OngoingCallIds :
        ongoingCalls[o].bound => UndecidedForeign(o) = {}

\* A foreign waiter the run has not decided for holds every handle the run's
\* result requires so far: it was checked when it joined and again when the
\* run borrowed more. A waiter whose session was released is no longer judged;
\* it leaves through FwSessionReleased.
ForeignWaitersHoldRequired ==
    \A o \in OngoingCallIds :
        \A w \in UndecidedForeign(o) :
            sessionRelease[invocations[w].sess].phase = "live" =>
                RunRequired(o) \subseteq sessionRelease[invocations[w].sess].handles

\* A foreign waiter that the run's decision served the run's own result, or
\* any entry, and that asked for persistence, has the entry persisted when it
\* returns: its own claim applies its own persistence request, as a cache hit
\* does, whatever the run's intent was (a foreign waiter never makes the run
\* persistable). A value that was declined, or collected since, is left out.
ForeignPersistIntentDurable ==
    \A i \in InvocationIds :
        (/\ invocations[i].fwServed /\ invocations[i].phase = "done"
         /\ invocations[i].persistable
         /\ res[invocations[i].resId].registered
         /\ ~res[invocations[i].resId].declined)
            => res[invocations[i].resId].persisted

\* The publication of a run is not failed by its producer's release while a
\* foreign waiter waits: the refused claim is held instead. A refusal can
\* latch only with no foreign waiter waiting. (A waiter that joins after the
\* refusal latched does not make it wrong: the hold is for those waiting when
\* the claim is refused.)
ReleaseRefusalNeverFailsSharedRun ==
    [][\A o \in OngoingCallIds :
         (/\ ~ongoingCalls[o].attachRefused /\ ongoingCalls'[o].attachRefused)
            => ForeignWaiting(o) = {}]_vars

\* Racing alone never manufactures an execution failure: if no failure
\* injection is enabled, no invocation ends in "failed". Cancellation and a
\* released-session refusal have their own terminal phases
\* (release-caused errors enter provenance-specific refusing phases
\* where they are observed - fnErrRefusal, attachRefused - while
\* unrelated errors remain failures, matching
\* op.finish's override). Ongoing calls are keyed by (call, session), so
\* no invocation waits on another session's singleflight entry, and a
\* reused result was delivered to the fn by its own inner load.
\*
\* FIXED FINDING FAMILY (attach_release_reader, now a green regression
\* check): a session's release could manufacture a failure for a live,
\* innocent caller through the attachment machinery. Three windows, one
\* family, same shape as the fixed decode_cancel finding (a leader's own
\* cancellation failing its parked joiners):
\*   1. The PUBLISHER's own release marks between fn completion and the
\*      attachment claim; the claim is refused and attachment fails -
\*      correct for the publisher's own callers, but a reader of another
\*      live session parked at the read barrier used to surface it as
\*      its own failure. Fixed by classifying the barrier error
\*      (errAttachRefusedByProducerRelease in initCompletedResult,
\*      latched by attachErrRefusal here): parked hit readers convert to
\*      a miss and execute the call themselves (ReadBarrierRefusalMiss),
\*      while genuine attachment failures keep propagating
\*      (ReadBarrierErrHit).
\*   2. ANOTHER session's release collected the attachment target
\*      between the hook's lock-free selection and its claim, and the
\*      registration guard failed the attachment, failing parked
\*      readers.
\*   3. The same collected-target failure reached the publishing call's
\*      own live singleflight waiters, which never consult the barrier
\*      (WaiterObservePubErr) - beyond any barrier classification.
\* Windows 2 and 3 are closed by the claim-at-acquisition invariant the
\* code enforces and the model now carries: the claim runs first, under
\* the graph lock, before any unlocked refresh work, and attachment
\* targets are always pinned for the session (PinnedForSession) - a
\* claimed result, or one reachable through a claimed result's
\* dependency edges - so no live session's target can be collected out
\* from under its claim. A collected target at claim time is an
\* invariant violation and fails loudly in the code; the related
\* publication failure paths roll their partially indexed result back
\* (rollbackPartialPublicationLocked) instead of stranding a
\* zero-ownership selectable record. The property stays strict.
NoSpuriousErrors ==
    (~FnCanFail /\ ~AttachCanFail /\ ~LeaseCanFail /\ ~DecodeCanFail) =>
        \* Without ModelClosing no invocation fails. With it, the one failure
        \* left is the closing's: the fn of a run whose producer's session began
        \* to close failed (FnComplete's closing arm, not the loadRefused one,
        \* whose fnErrRefusal marks a refusal), and the call waited on that run
        \* from the producer's own session. No other call fails, and no other
        \* failure of a closing session is accepted.
        \A i \in InvocationIds :
            invocations[i].phase = "failed" =>
                /\ ModelClosing
                /\ invocations[i].oc # 0
                /\ ongoingCalls[invocations[i].oc].fnErr
                /\ ~ongoingCalls[invocations[i].oc].fnErrRefusal
                /\ ongoingCalls[invocations[i].oc].sess = invocations[i].sess
                /\ sessionRelease[invocations[i].sess].closing

\* An invocation reports cancellation only for its own context. Contract:
\* the ctx.Done arms in wait and ensurePersistedHitValueLoaded return
\* context.Cause of the caller's OWN ctx; a cancellation that originated
\* with another caller reaches a waiter as an error (or, in the lazy
\* singleflight, is retried by waitForLazyEvaluation), never relabeled as
\* the waiter's own. ownCancel is a property-only ghost set by exactly the
\* actions that model an invocation's own ctx.Done arm: WaiterCancel,
\* ReadBarrierCancelHit/Wait, DecodeLeadCancel,
\* DecodeJoinCancel. The pre-exit phases are included so that a
\* DecodeWake that sent a joiner to "canceling" on a latched foreign
\* "cancel" trips this at once: the retry the code performs on a departed
\* leader's cancellation must loop the joiner, never relabel the foreign
\* cancellation as the joiner's own.
CancelOnlyOwn ==
    \A i \in InvocationIds :
        invocations[i].phase \in {"cancelDropHold", "canceling", "canceled"}
            => invocations[i].ownCancel

\* Once every session is released and all activity has settled, no session
\* ownership may remain.
NoOrphanEdgesAtQuiescence ==
    LET quiescent ==
          /\ \A s \in Sessions : sessionRelease[s].phase = "released"
          /\ Len(invocations) = MaxInvocations
          /\ \A i \in InvocationIds : invocations[i].phase \in TerminalPhases
          /\ \A o \in OngoingCallIds :
               /\ ongoingCalls[o].pubState \in {"none", "skipped", "done", "failed"}
               /\ ~ongoingCalls[o].hold
    IN /\ quiescent => countedEdges = {}
       \* A run that ended holds no temporary attachment hold either
       \* (releaseAttachHold, RunReleaseAttachHold), so a leaked hold never
       \* passes quiescence even if PubUnregister's guard were broken.
       /\ (quiescent /\ \A o \in OngoingCallIds : ongoingCalls[o].waitClosed)
            => \A o \in OngoingCallIds : ongoingCalls[o].attachHeld = {}

\* A refused claim is explained by the session tombstone. Sessions do not
\* reopen within one engine lifetime in this model.
\* The earlier-epoch arm preserves a refusal already validated before restart;
\* otherwise resetting every session to live would make it look spurious.
RefusedOnlyAfterRelease ==
    \A i \in InvocationIds :
        invocations[i].phase = "refused" =>
            \/ invocations[i].refusedEpoch < epoch
            \/ /\ invocations[i].refusedEpoch = epoch
               /\ sessionRelease[invocations[i].sess].phase # "live"

\* Attachment failure never gains a persisted edge. A concurrent hit may
\* have claimed a session edge while the barrier was open, so the errored
\* result can remain registered until that session releases it. This is
\* also the protocol design's NoRetainedFailedEntry: a live merge retains
\* only targets whose attachment settled clean, and a replacement in place
\* whose new attachment fails drops the entry's retention edge.
NoPersistedAttachErroredResult ==
    \A r \in ResultIds :
        (res[r].registered /\ res[r].barrier = "closedErr") =>
            ~res[r].persisted

\* A cache has at most one current entry per recipe (D1): no two
\* entries of one call that the recipe index names (indexed) and whose
\* attachment has not failed. An entry a session registered beside the
\* current one, because it did not cover the current one's requirements,
\* is live but not indexed, and does not count.
OneLiveEntryPerCall ==
    \A c \in Calls : Cardinality(Current(c)) <= 1

\* An entry's value is replaced in place only while nothing uses it (D9):
\* its replacement count never changes while a session, a dependent entry
\* or a task holds it. An action property; a restart rebuilds the result
\* records, so only steps within one process are judged.
NoReplaceUnderUser ==
    [][\A r \in 1..Len(res) :
         (/\ epoch' = epoch
          /\ res'[r].replacements # res[r].replacements) => ~InUse(r)]_vars

\* The selection-time marker distinguishes a forbidden lookup made after an
\* attachment error from a legitimate lookup that selected an open barrier
\* before the attachment later failed.
NoErroredLookupSelection ==
    \A i \in InvocationIds :
        invocations[i].lookupBarrierAtSelection # "closedErr"

(***************************************************************************)
(* LAZY-EVALUATION PROPERTIES. Each names what the code's lazyMu           *)
(* coordination guarantees.                                                *)
(***************************************************************************)

\* At most one lazy callback runs per (result, group) at any moment - the
\* per-(result, group) singleflight in evaluateGroup. Sibling groups of
\* one result may each have a body running; that concurrency is the
\* stage-2 behavior change and has its own reachability probe.
LazyMutualExclusion ==
    \A r \in ResultIds, g \in LazyGroups : res[r].lazyRunning[g] <= 1

\* A successful Evaluate return implies the demanded part's group is
\* complete. The pre-fix fast path violated this: it trusted the consumed
\* object-side callback while that callback's attempt was still running
\* its cache-side bookkeeping, and reported success early. Per part this
\* also refuses the stale-latch bug family: returning done off any state
\* other than the demanded part's own group's completion.
EvalDoneComplete ==
    \A e \in EvalIds :
        evals[e].phase = "done" =>
            \/ res[evals[e].target].lazyComplete[MappedGroup(res[evals[e].target], evals[e].part)]
            \* or acquisition wrote the part (ModelOffers)
            \/ evals[e].part \in res[evals[e].target].acquired

\* Completion is only ever recorded with every stage of THAT group
\* settled: the object-side callback consumed, no bookkeeping pending, no
\* attempt in flight. The pre-fix preflight violated this by converting a
\* consumed object-side callback into completion while bookkeeping had
\* failed or was still running.
LazyCompleteSettled ==
    \A r \in ResultIds, g \in LazyGroups :
        res[r].lazyComplete[g] =>
            /\ res[r].lazyCb[g] = "none"
            /\ res[r].lazyConsumed[g]
            /\ ~res[r].lazySyncPending[g]
            /\ res[r].lazyPhase[g] = "idle"

\* Success is permanent per group: once a group completed, no callback
\* for it is running or can start again (the group's work is consumed and
\* every start path checks the group's completion first).
LazySuccessPermanent ==
    \A r \in ResultIds, g \in LazyGroups :
        res[r].lazyComplete[g] => res[r].lazyRunning[g] = 0

\* A running callback or its post-close token tail keeps its owner session
\* out of collection. This is the attempt-lifetime guarantee: waiter exit
\* alone cannot make release eligible while the callback goroutine remains.
LazyAttemptDefersCollection ==
    \A s \in Sessions :
        (\/ sessionRelease[s].exitingLazy > 0
         \/ \E r \in ResultIds, g \in LazyGroups :
              res[r].lazyTokenSession[g] = s)
            => sessionRelease[s].phase \notin {"collecting", "deleting", "released"}

\* An evaluator for part p only ever acts on p's own group or that
\* group's prerequisites (the resolution phase) - the stable part-to-
\* group-mapping invariant stage 6 will deliberately relax when a pull
\* group is remapped to a run group.
PartServedByItsGroup ==
    \A e \in EvalIds :
        evals[e].curGroup \in GroupNeedClosure(MappedGroup(res[evals[e].target], evals[e].part))

\* Cache attempts require completed prerequisites, including bookkeeping.
\* Direct copies require consumed prerequisites on the object instead.
\* This lets metadata itself trigger a snapshot copy before its callback
\* returns. A cache attempt waiting on a direct copy still uses the cache
\* prerequisite rule. Completion is permanent throughout each attempt.
GroupOrderRespected ==
    \A r \in ResultIds, g \in LazyGroups :
        res[r].lazyPhase[g] \in {"running", "sweeping", "syncing"} =>
            IF res[r].lazyTokenSession[g] # 0
            THEN GroupNeedsMet(res[r], g)
            ELSE \A h \in GroupNeedClosure(g) \ {g} : res[r].lazyConsumed[h]

\* A copy retains its initiating callback until the parent demand and copy
\* finish. Its own optional token belongs to a cache caller waiting for the
\* same exclusion. The internal demand names exactly the copied part.
SweepOwnerActive ==
    \A r \in ResultIds, g \in LazyGroups :
        res[r].lazySweepOwner[g] # "none" =>
            LET owner == res[r].lazySweepOwner[g]
                e == res[r].lazySweepEval[g]
            IN /\ owner # g
               /\ res[r].lazyPhase[owner] = "sweeping"
               /\ res[r].lazyConsumed[owner]
               /\ res[r].lazyTokenSession[owner] \in Sessions
               /\ res[r].lazyTokenSession[g] = 0 => res[r].lazyWaiters[g] = 0
               /\ res[r].lazyPhase[g] = "running"
               /\ ~res[r].lazyConsumed[g]
               /\ IF IsStoredOpen(res[r], g) THEN e = 0
                  ELSE /\ e \in EvalIds
                       /\ evals[e].sweep
                       /\ evals[e].fromRes = r /\ evals[e].fromGroup = g
                       /\ MappedGroup(res[r], evals[e].part) = g

\* Finality is observed at sweep entry, before evaluating the parent's part.
\* A later parent completion cannot hide an unsolicited demand of work that
\* was unfinished at entry. This also checks metadata before mapping.
SweepStartsFinal == \A e \in EvalIds : evals[e].sweep => evals[e].sweepFinal

\* An Evaluate caller never returns a cancellation error caused by another
\* waiter. foreignCancel becomes true when the canceled callback's outcome is
\* latched on its retained waiters and remains true as a healthy waiter returns
\* to demand, so the stale-cancellation configuration reaches states that
\* exercise this predicate. Starting or joining the retry clears it. Reaching
\* any terminal phase while it is true would mean the foreign cancellation
\* escaped Evaluate instead of being retried.
NoStaleCancelError ==
    \A e \in EvalIds :
        evals[e].foreignCancel => evals[e].phase \notin EvalTerminalPhases

(***************************************************************************)
(* IMPORT/FLUSH PROPERTIES.                                                *)
(***************************************************************************)

\* At most one decode runs per result - the persistDecodeWaitCh
\* singleflight. (Ownership-exactness from imported starts and after
\* restart needs no property of its own: OwnershipExact is checked in
\* every state, and both import constructions compute counts from edges.)
DecodeMutualExclusion ==
    \A r \in ResultIds :
        Cardinality({i \in InvocationIds :
            invocations[i].phase = "decoding"
              /\ invocations[i].resId = r}) <= 1

\* The graceful-shutdown snapshot captures only clean, fully-retained state:
\* every kept row had a cleanly-closed (or never-armed) attach barrier and
\* ownership fully explained by persisted and dependency edges. Flush is
\* enabled only after operation and deferred-cleanup quiescence.
FlushCleanCapture ==
    flushed.done =>
        \A r \in DOMAIN flushed.rows :
            flushed.rows[r].keep =>
                (~flushed.rows[r].dirty /\ flushed.rows[r].ownClean)

\* Every written result belongs to a complete clean dependency closure rooted
\* at a written persisted edge. The Go closure walk
\* (snapshotPersistedRootClosureLocked) provides this by construction, and
\* import's explicit reference checks reject dangling rows at restart.
FlushReferentialIntegrity ==
    flushed.done =>
        \A r \in DOMAIN flushed.rows :
            flushed.rows[r].keep =>
                /\ ~flushed.rows[r].dirty
                /\ \A d \in flushed.rows[r].deps : flushed.rows[d].keep
                /\ \E root \in DOMAIN flushed.rows :
                     /\ flushed.rows[root].keep
                     /\ flushed.rows[root].persisted
                     /\ DepReachable(flushed.rows, root, r)

\* A result that was open or attachment-errored at snapshot time is never
\* imported and served. Flush rejects every persisted root whose dependency
\* closure contains such a result.
NoDirtySnapshotResultServed ==
    \A i \in InvocationIds :
        invocations[i].phase = "done" => invocations[i].retClean

\* Liveness (against LiveSpec): every Evaluate caller eventually
\* terminates - served, failed, or abandoned by its own choice, never
\* wedged forever.
EvalEventuallyTerminal ==
    \A e \in 1..MaxEvals :
        (e \in EvalIds) ~>
            (e \in EvalIds /\ evals[e].phase \in EvalTerminalPhases)

\* Once a release has a quiescent operation count, fair system progress
\* eventually consumes its cleanup plan and deletes the session records.
\* This is deliberately conditional: a genuinely wedged operation keeps
\* active nonzero and causes shutdown-context failure instead of a snapshot.
DeferredReleaseEventuallyCompletes ==
    \A s \in Sessions :
        (sessionRelease[s].phase # "live" /\ sessionRelease[s].active = 0)
          ~> (sessionRelease[s].phase = "released")

\* A successful WaitSessionRelease return is a proof that cleanup hooks and
\* per-session record deletion have completed.
ReleaseWaitSafe ==
    \A s \in Sessions :
        sessionRelease[s].waitReturned => sessionRelease[s].phase = "released"

\* Once a waiter exists and active operations have drained, fair cache cleanup
\* and waiter progress eventually return it.
ReleaseWaitEventuallyReturns ==
    \A s \in Sessions :
        (sessionRelease[s].waitRequested /\ sessionRelease[s].active = 0)
          ~> sessionRelease[s].waitReturned

\* Liveness (against LiveSpec): every issued call eventually terminates -
\* served, failed, or canceled, never wedged forever.
EventuallyTerminal ==
    \A i \in 1..MaxInvocations :
        (i \in InvocationIds) ~> (i \in InvocationIds /\ invocations[i].phase \in TerminalPhases)

\* Compare the encoder's projection to independent body-success evidence.
\* This detects both dropped completion (including swept copies without a
\* cache completion latch) and invented completion from pending pre-seeds.
ContainerCaptureExact ==
    ModelContainerPartPersistence /\ flushed.done =>
        \A r \in DOMAIN flushed.rows : flushed.rows[r].keep =>
            flushed.rows[r].parts = flushed.rows[r].observed
ContainerJointCompletion ==
    ModelContainerPartPersistence /\ flushed.done =>
        \A r \in DOMAIN flushed.rows : flushed.rows[r].keep =>
            flushed.rows[r].parts \in LegalSavedParts
StoredPartsNeverComputed == \A r \in ResultIds : ~res[r].badCompute
StoredOpenRequiresDemand == \A r \in ResultIds : ~res[r].badOpen
StoredOpenNotRepeated == \A r \in ResultIds : ~res[r].badReopen
ContainerDecodePreserves ==
    ModelContainerPartPersistence =>
        \A r \in ResultIds : res[r].registered =>
            /\ res[r].savedParts \subseteq res[r].partComputed
            /\ LiveComputed(res[r]) = res[r].partComputed
ContainerClosureComplete ==
    ModelContainerPartPersistence /\ flushed.done =>
        \A r \in DOMAIN flushed.rows :
            flushed.rows[r].keep = flushed.rows[r].closureRequired

\* A stored value must be available when its part returns, independently of
\* the dispatch mapping under test. This catches a stale producer latch that
\* reports success without opening the saved snapshot.
ContainerPartReturnedReady ==
    ModelContainerPartPersistence =>
        \A e \in EvalIds :
            LET r == evals[e].target
                p == evals[e].part
            IN (evals[e].phase = "done" /\ p \in res[r].savedParts \ {"pMeta"}) =>
                res[r].lazyConsumed[OpenGroup(p)]

ContainerSweepCaptureExact ==
    ModelContainerPartPersistence /\ flushed.done =>
        \A r \in DOMAIN flushed.rows : flushed.rows[r].keep =>
            flushed.rows[r].sweptParts \subseteq flushed.rows[r].parts

\* Typed decode must seed the original recipe, even though demands now use
\* opening groups. This is independent of return readiness and capture.
ContainerOriginalGroupsSeeded ==
    ModelContainerPartPersistence =>
        \A r \in ResultIds : res[r].registered /\ res[r].payload = "decoded" =>
            \A g \in OriginalGroups : GroupParts(g) \subseteq res[r].savedParts =>
                res[r].lazyConsumed[g]

\* A focused caller scenario: parent then child, retaining only the child;
\* an eager fresh parent and its dependent child, or two imported rows;
\* cached reads for imported values; one external part demand per process,
\* reserving the second evaluator for an internal copy; direct visits only
\* on the child. Snapshot demands after Restart read that saved child.
\* Shape checks apply only while rows are registered, so cleanup may erase
\* their identities and edges. No constraint reads saved/captured completion.
\* CHOOSE fixes call roles; this configuration must not use call symmetry.
ContainerSweepScenario ==
    LET parentCall == CHOOSE c \in Calls : TRUE
        childCall == CHOOSE c \in Calls \ {parentCall} : TRUE
    IN /\ \A i \in InvocationIds :
              /\ invocations[i].call = IF i = 1 THEN parentCall ELSE childCall
              /\ invocations[i].persistable = (i # 1)
       /\ Len(invocations) >= 2 => invocations[1].phase = "done"
       /\ Len(res) >= 1 /\ res[1].registered =>
              /\ res[1].call = parentCall
              /\ ~res[1].imported => \A g \in OriginalGroups : res[1].lazyConsumed[g]
       /\ Len(res) >= 2 /\ res[2].registered =>
              /\ res[2].call = childCall
              /\ res[2].deps = {1}
       /\ epoch = 2 => Len(ongoingCalls) <= 2
       /\ \A s \in Sessions : sessionRelease[s].phase # "live" =>
              Len(invocations) >= IF epoch = 1 THEN 2 ELSE 3

       /\ Len(res) >= 1 => ~res[1].directVisited
       /\ epoch = 1 /\ Len(res) >= 1 /\ res[1].imported => Len(res) = 2
       /\ \A e \in EvalIds : evals[e].fromRes = 0 =>
              IF epoch = 2 THEN evals[e].target = 2 /\ evals[e].part \in {"pFS", "pXMeta"}
              ELSE IF res[1].imported
                   THEN evals[e].target = 1 /\ evals[e].part \in {"pFS", "pXMeta"}
                   ELSE evals[e].target = 2 /\ evals[e].part = "pMeta"
       /\ Cardinality({e \in EvalIds : evals[e].fromRes = 0}) <= 1
       /\ \A i \in InvocationIds :
              (i = 3 \/ (epoch = 1 /\ Len(res) >= 1 /\ res[1].imported)) =>
                  invocations[i].path \in {"none", "hit"}

=============================================================================
