# dagql cache TLA+ model

A model of the dagql cache's concurrency kernel, checked with
[tlx](https://github.com/tlaplus-x/tlx): lookup,
in-flight call deduplication, publication, session ownership and release,
per-session release completion waits,
the read barrier, lazy evaluation, persistence (import, decode, flush,
restart), and calls issued by detached call executors.

The spec is `CacheLifecycle.tla`. It is self-contained: its header
explains the modeling rules, and every action's comment names the Go code
it models. Each `CacheLifecycle_*.cfg` checks one scenario; the comment
at the top of each config says what the scenario is and whether the run
is expected to pass or to violate one named invariant. Expected
violations are reserved for deliberate mutations that prove a gate can
fail, and for deliberately accepted model findings.
`CacheLifecycle_orphaned_lease.cfg` restores the rule under which a run
that publishes nothing never released its operation and client leases,
and must violate `SharedLeaseReleasedWhenRetired`. None
is tracked today: every configuration is a green regression check, and
the `expectedOutcome` map is the authoritative list. (The most
recently closed findings: `attach_release_reader` — a session's release
manufacturing failures for live, innocent callers through the
attachment machinery — fixed by classifying the producer-release
barrier error so parked readers convert their hit to a miss and execute
the call themselves (the same retry shape as the fixed `decode_cancel`
joiner finding), and by claiming the attachment target under the graph
lock before any unlocked refresh work, with target selection pinned by
the claim-at-acquisition invariant so no other session's release can
collect a target out from under its claim;
`resources_requirement_growth` — a
result's stored requirement set growing after the lookup filter ran —
fixed by a serve-time re-validation keyed on a per-result requirement
generation captured at selection (explicit retention edges accept
requirement-carrying deps again and cascade the growth to ancestors;
`resources_latedep_recheck` covers that serve window and
`resources_latedep_cascade` the ancestor cascade, each from an
imported starting graph);
`resources_restart` — the stored requirement set drifting from the true
transitive requirement — fixed by recomputing dependency-first at
import and leaving the stored set alone at decode install; and
`decode_cancel` — a decode leader's own cancellation failing its parked
joiners — fixed by retrying a departed leader's cancellation and the
post-install lease sync.)

Run the checks (the module is dev-env scoped and deliberately does NOT
run in CI). They run tlx, a native checker that reads the same `.tla` and
`.cfg` files as TLC:

```sh
# every configuration that takes seconds, from all the specs (~2 minutes):
# the right default while iterating
dagger --env dev check tla-check:quick

# chosen configurations, expectations enforced
dagger --env dev call tla-check some --configs=resources,resources_latedep

# one configuration, raw tlx output, optional probe injection
dagger --env dev call tla-check one --config=resources

# the full suite: run it once when a model change is finished. It takes
# hours, and the largest configurations exceed 100 million distinct states
dagger --env dev check tla-check:cache-lifecycle
```

The module runs tlx 0.3.3 as
`tlx check MODEL.tla -config X.cfg -workers N -deadlock -tlc -checkpoint 0 -maxmem 4000`.
`-tlc` gives TLC's verdicts and state counts.

Configuration budget: target every configuration under ~20 minutes on a
dev box. The scenario-scoping constants (`ReleaseSessions`,
`PersistableIntent`) narrow which external events a configuration
explores, in the existing style — configurations select scenarios, never
implementations — and their defaults preserve every prior state space
exactly. When a configuration is re-scoped, its comment records the
one-time exhaustive bound the scope replaced (`attach_release_reader`:
~863M distinct states unscoped, ~26M scoped; its re-break evidence was
re-verified at the reduced scope). A configuration whose `ReleaseSessions`
is a proper subset of `Sessions` must not declare session symmetry
(`SymmCalls` instead of `Symm`).

Every run compares each configuration's outcome to the `expectedOutcome`
map in `.dagger/modules/tla-check/main.go` (a new config must be added
to that map; cheap ones belong in `quickConfigs` too). On failure, the
message names the configuration and how its outcome diverged from the
expectation. CI runs none of this, so give a finished model change its
one full run.

Container part persistence is opt-in through `ModelContainerPartPersistence`.
Existing configurations set it to false. Their new fields have one fixed inert
value, and routing reduces to the original part mapping. The enabled model
compares the encoder's consumed-group projection with separate body-success
evidence, retains saved descriptors across two process epochs, and routes saved
snapshots to independent local opening groups. A second flush can preserve an
unopened typed value or an encoded envelope.

The direct metadata owner represents the caller's operation lifetime while it
scans parent copies. It has no part, cache completion, or bookkeeping callback.
Demand evidence belongs to the requested container and part. The explicit parent
request made by a copy records demand on the parent; selecting the child copy
records no demand on that child. This distinction lets an incorrect stored-copy
selection fail the opening assertion itself.

For this feature, the approved selected validation plan supersedes the full-suite
instruction above. The completed set is all 18 `quickConfigs`, the exact `lazy`
anchor, `lazy_parts`, `lazy_parts_prereq`, `lazy_parts_delegate`, and the three
container configurations. No full suite was run. None of the new configurations
is added to the quick set.

The following evidence was recorded on 2026-09-05 UTC against model SHA-256
`c397ada06da89afd1ea2f8e171bc93f50bb86ea8e26656b0ce2a808687a8c6b0`.
The saved `run_tlc.py` used the module's pinned TLC 1.7.4 jar and invocation:

```sh
java -Xmx8g -XX:+UseParallelGC -cp /tmp/tlatools/tla2tools.jar tlc2.TLC \
  -workers auto -deadlock -config model.cfg CacheLifecycle.tla
```

Each run has its own source/config, `command.json`, `result.json`, and
`output.log` under
`/tmp/per-part-persistence-implementation-20260905/implementer`.
`final-bounded-summary.log` contains 24 passing runs; the separate
`final-sweep-container_sweep_restart-20260905T043003` supplies the 25th.
All finished with an empty queue and the registered successful outcome.

| Configuration | Distinct states | Wall seconds |
| --- | ---: | ---: |
| `lazy` | 6,398,997 | 80.23 |
| `container_part_restart` | 13,501,639 | 146.81 |
| `container_joint_restore` | 3,491,003 | 42.09 |
| `drain_nested_call` | 14,833 | 4.34 |
| `drain_orphan` | 14,833 | 2.58 |
| `flush_closure` | 119,670 | 3.50 |
| `flush_drained` | 38,684 | 2.79 |
| `flush_inflight` | 141,104 | 3.49 |
| `flush_roundtrip` | 53,818 | 2.48 |
| `lazy_liveness` | 6,977 | 3.69 |
| `lazy_parts_liveness` | 145,457 | 43.53 |
| `lazy_parts_release` | 238,825 | 33.53 |
| `lazy_release` | 1,505 | 1.82 |
| `lazy_stale_cancel` | 28,017 | 2.68 |
| `liveness` | 5,365 | 2.99 |
| `lost_cancel` | 45 | 1.17 |
| `orphan_edges` | 267 | 1.17 |
| `attach_error` | 6,999 | 1.48 |
| `attach_error_restart` | 22,650 | 1.83 |
| `release_inflight` | 35,565 | 7.35 |
| `release_claim_race` | 35,565 | 2.48 |
| `lazy_parts` | 3,821,617 | 35.77 |
| `lazy_parts_prereq` | 8,251,257 | 75.11 |
| `lazy_parts_delegate` | 22,518,204 | 275.96 |
| `container_sweep_restart` | 394,070 | 14.63 |

The disabled-feature anchor remains exactly 6,398,997 states. The affected
existing shapes also retain their recorded state counts.

Successful BFS reachability probes in `final-probes-summary.log` deliberately
assert the negation of each desired witness. Each stopped at the named probe
violation (exit 12); these are reached witnesses, not exhaustive passing checks.

| Witness | Probe violated | Distinct states | Wall seconds |
| --- | --- | ---: | ---: |
| `fresh_sweep_roundtrip` | `NoFreshSweepRoundTrip` | 139,034 | 5.10 |
| `direct_sweep` | `NoDirectSweep` | 1,420 | 2.24 |
| `stored_sibling_sweep` | `NoStoredSiblingSweep` | 811 | 1.83 |
| `stored_open` | `NoStoredOpen` | 1,441 | 1.53 |
| `stored_open_after_restart` | `NoStoredOpenAfterRestart` | 199,203 | 4.05 |
| `open_join` | `NoOpenJoin` | 10,205 | 3.14 |
| `open_retry` | `NoOpenRetry` | 45,946 | 2.90 |
| `open_release` | `NoOpenRelease` | 30,119 | 2.78 |
| `typed_second_flush` | `NoTypedSecondFlush` | 174,346 | 4.27 |
| `envelope_second_flush` | `NoEnvelopeSecondFlush` | 135,233 | 3.92 |
| `joint_independent` | `NoIndependentJointOpen` | 1,306,158 | 13.61 |

The fresh sweep witness reaches depth 56: an eager parent, fresh lazy child,
actual fs copy, capture with `parts = observed = {pMeta, pFS}` while the fs copy
has no cache completion, actual Restart, then a successful saved fs opening.
It does not prove the real mounted mutation with a pending ancestor exec; Go
restart evidence must establish that case.

Final deliberate breaks in `final-breaks-summary.log` all stop at their intended
assertion (exit 12). The two Restart mutations fail at the actual import
boundary. The separate invented-completion mutation fails at an imported start.

| Mutation | Assertion violated | Distinct states | Wall seconds |
| --- | --- | ---: | ---: |
| `restart_drop` | `ContainerDecodePreserves` | 3,541 | 2.13 |
| `restart_invent` | `ContainerDecodePreserves` | 4,265 | 2.23 |
| `drop_completion` | `ContainerCaptureExact` | 1,872 | 1.73 |
| `cache_only_capture` | `ContainerSweepCaptureExact` | 19,751 | 2.28 |
| `invent_completion` | `ContainerDecodePreserves` | initial state | 1.53 |
| `recompute_stored` | `StoredPartsNeverComputed` | 1,497 | 1.73 |
| `open_both` | `StoredOpenRequiresDemand` | 842,899 | 14.34 |
| `stored_copy` | `StoredOpenRequiresDemand` | 1,139 | 2.60 |
| `open_accessor_capture` | `ContainerCaptureExact` | 3,819 | 2.60 |
| `drop_partial_root` | `ContainerClosureComplete` | 2,133 | 2.19 |
| `retry_body` | `StoredOpenNotRepeated` | 33,059 | 3.54 |

`recompute_stored` removes routing and original-group seeding together;
`open_both` opens both members of a joint output; `stored_copy` treats an opening
key as a parent copy; `retry_body` repeats a successful opening after failed
bookkeeping. Each mutation and its trace are retained with its run.

Scope limits are explicit. `ContainerSweepScenario` fixes parent/child call
roles, eager fresh parents, child dependencies, one external evaluator per
process, and room for an internal copy. It has no call symmetry and reads no
saved/captured completion evidence. Imported starts include a pending child
copy beside a closed stored sibling. Release starts after both calls exist;
publication/release races remain in the existing release shapes. Non-final
parent skipping remains covered by `lazy_parts_delegate` and `SweepStartsFinal`.
The joint shape has one evaluator; joining, failure, retry, and release use the
part shape. A direct metadata visit is bounded to once per result/process;
Go permits repeated visits. One evaluator follows one constituent of a whole
request; Go tests must check whole-result return readiness and two actual
restarts, including typed and untouched-envelope middle processes.

Earlier constrained simulations in `final-sweep-probes-summary.log` and
`final-sweep-breaks-summary.log` did not reach their predicates. They are not
positive evidence. Earlier broad-cost joint and sweep runs were stopped with
queued states; they are incomplete cost measurements, not successful bounds.

The independent `SnapshotChain.tla` component covers immutable chain import and
export below DagQL. `snapshot_import` and `snapshot_export` are registered short
names for `Some` and `One`. Existing short names still select `CacheLifecycle`.
The cache spec and its existing configurations are unchanged.

```sh
dagger --env dev call tla-check some --configs=snapshot_import,snapshot_export
dagger --env dev call tla-check one --config=snapshot_import
```

The component separates snapshot/index presence, handles, actual resources,
source reads, and layer apply. It models partial ancestry attachment and a
presence check after attachment. containerd's resource insertion validates no
target presence; its metadata writes serialize with GC. A lost candidate may
leave temporary references to absent resources, but cannot be returned as a hit.
Selection evidence is recorded at the reuse decision, since another export can
publish after an importer accepts a miss. Existing and generated export blobs
remain pinned until provider consumption. Imported refs remain pinned through
owner adoption. Snapshot IDs change on reapply, preserving actual parent keys.

The two bounds allow two importers, two owners, prefix/suffix chains, failure,
pruning, and later apply. The import shape allows three requests and three
physical creations. The export shape starts with two local layers and allows
two imports and one further creation. File bytes, metadata, compression,
containerd resources, actual cleanup, and typed adoption/restart require Go
checks. These bounds do not establish those facts.

For the bounded snapshot implementation, run the existing quick set through the
changed runner and the relevant snapshot shapes, probes, and deliberate breaks.
The approved selected plan supersedes the full-suite instruction for this work.
Every individual run has a 30-minute ceiling; measure before increasing bounds.
Measured on 2026-09-05 with the runner's pinned TLC jar, Java 21, 8 GiB heap,
and 16 workers: import reached 475,119 distinct states (1,295,189 generated)
in 4.51 seconds; export reached 5,185,181 (17,628,508 generated) in 24.80 seconds.
The existing quick set passed all 18 shapes through the changed runner in
77.19 seconds including Dagger startup, using `dagger --env dev check tla-check:quick`.
The two snapshot short names also passed through `Some` in 74.74 seconds.
These runner checks preceded the final owner-content refinement; the counts
above are the direct TLC runs of the final behavioral source. All 42 existing
cache source/config files remain byte-identical to the private baseline.

Private controls retain the selected snapshot handle but send it to byte work,
omit terminal producer cleanup, remove exclusion, skip snapshot/blob selection,
skip presence validation, omit blob/ancestor pins, omit export registration,
omit the existing producer blob pin, and retain failed operation resources.
All eleven violate their intended assertions. The first source checkpoint
missed the first two controls; the revised evidence and cleanup assertions
reject both. Nine basic reachability probes also reached their named states.
Three earlier probes record ordered events for the same snapshot: reuse
after prefix failure, consumer adoption after another owner releases, and
provider consumption after another owner releases. These reached 3,653,
15,236, and 246,413 distinct states in 1.22, 1.52, and 2.79 seconds, before
the continuing-owner refinement below. Their source copies remain in the evidence.

Commands, source/config hashes, logs, mutation copies, and traces are under
`/tmp/snapshot-foundations-implementation-20260905/implementer`. Early malformed
scratch probes are recorded as errors, not evidence. The model has a normalized
root already; root omission and requested compression require Go controls.
The local-build shape starts with one ordinary owner of the original
snapshot ancestry. Its first export must attach new content to that continuing
owner. Evidence records present content at adoption and extends that expectation
on export registration. It does not demand missing historical bytes merely to
reuse a usable snapshot.
The continuing-owner witness reaches provider consumption and producer release
with both new blobs still owned (40,429 states, 1.72 seconds). Omitting the
owner content update violates `OwnerHasRecordedContent` (8,130 states, 1.53
seconds). All prior eleven controls and nine basic probes were repeated on
this source and reached their intended assertions.

The single producer does not establish concurrent export cancellation. Focused
Go race checks use real containerd metadata, native snapshots, content stores
and leases for active/waiting export cancellation and waiting import cancellation.
They consume the surviving provider after canceled-owner cleanup. Separate Go
checks exercise mounted apply failure, source failure, actual GC, owner release,
and usable snapshots whose historical blob disappears during attachment.
The typed check clears manager rows before SQLite hydration and reimports the
chain with the original snapshot ID and unchanged read/apply counts. This is a
local cache/manager reopen witness, not a full engine restart run.

The startup ownership boundary is also checked in Go. A retained imported ref
leaves its private lease at clean cache close. After SQLite restores durable
owners, startup removes only leases marked as snapshot transfers. An unrelated
temporary lease survives; GC and reimport retain the original snapshot with no
additional reads or applies. The test leaves the old ref unreleased, matching
the process lifetime endpoint. The snapshot model does not include this startup
sequence; `core-restart-race-20260905T085338` records the physical witness.

`CacheLifecycle` explicitly omits arbitrary-cache initialization. Its existing
operation accounting contract is checked in Go: a canceled arbitrary initializer
that returns late retains a cache operation through callback cleanup, so Close
waits for the initializer and its release. Deterministic tests include blocked
release, cleanup errors, other live waiters and replacement entries. A real
prepared image lease check covers the provider consumer. These checks do not
expand the old model's state spaces or prove its omitted implementation paths.

Private production controls remove export reuse registration and, separately,
restore an omitted root as the reuse parent. The same-manager observations
reject both with one unexpected apply; scratch and known-empty roots both reject
the second control. Omitting startup transfer deletion also fails the expected
surviving-lease count in `restart-cleanup-control-20260905T085558`.
Controls remain outside production source. The evidence root
contains `production-controls.json`, per-run command manifests, source copies and
logs. Focused race evidence is in `snapshot-race-20260905T084725`,
`core-race-20260905T084859` and `dagql-race-20260905T083624`. Provider race checks
are in `prepared-race-20260905T085744` and `assembled-race-20260905T085911`.
`final-evidence.md` reconciles source revisions, commands, counts and limitations.
No full TLA or Go suite was run for this implementation.

## Snapshot chains: layers applied apart, and prefetch

`SnapshotChain.tla` models two more engine behaviours behind constants that
the earlier configurations leave off.

**Layers applied apart (`ModelApart`).** On containerd's overlay
snapshotter outside a user namespace, `ImportChain` applies every missing
layer at once, each into a mutable snapshot with no parent, and commits them
onto their parents in layer order (`importChainApart` and `applyChainLayer`
in `engine/snapshots/import.go`). In the model, each importer gets one
goroutine per layer (`ap`), from the first layer its index walk found
missing. A goroutine takes the layer's chain-ID lock (`clocks`). Under that
lock it either skips a layer the indexes now have, or gets the layer's bytes
and applies them. It ends holding its mutable snapshot and the lock. The
importer's main loop takes the results in order. It commits an applied
layer under the key lock unless the index already has the layer, imports a
skipped layer in order, and fails on a failed layer. A failed import first
waits for every goroutine to end, then releases every later result. A later
layer can therefore finish applying after an earlier one has failed.

- `ChainApplyExclusive`: two imports never hold one chain layer applied apart
  at the same time.
- `CleanupComplete` now also requires a finished import to hold no
  goroutine result and no chain lock.
- `ReuseBeforeBytes` now also rejects committing an applied layer over a
  snapshot that was chosen and survives.

**Prefetch (`ModelPrefetch`).** The prefetcher (`dagql/cache_part_prefetch.go`)
joins or starts a layer's download with no chain owner. It links the blob
into a TTL lease of its own, then leaves the download. A blob the content
store has already is linked into a TTL lease at once, with no download
(`HoldContent`, `PrefetchHoldStored`). Once one blob of a chain is held,
it imports the chain ahead of demand (`importAhead`). In the model,
importer 2 runs that import and owner 2 keeps its ref. Importer 1 and
owner 1 are demand. Offers are not modelled. Any hold may be released at
any time, which covers retirement, TTL and an install consuming the blob.
Any import ahead may be dropped at any time, which covers retirement,
replacement by an offer of another meaning, and TTL. A replacement of the
same meaning changes nothing in the model. A dropped import ahead waits in
`droppedAheads` for the janitor. An import that ends after its drop releases
its own ref. Close cancels every job and import ahead, waits for them all,
then releases everything.

- `PrefetchHeldPresent`: a held blob is present.
- `AheadRefTracked`: an import ahead's kept ref is always in `aheads` or
  `droppedAheads`.
- `PrefetchClosed`: a closed prefetcher holds no blob, no download and no
  import ahead.

**The import ahead's wait for each blob.** The import ahead has no provider:
its chain's blobs arrive through `ExportChain.Await`, which is
`partPrefetcher.awaitBlob`, and it never downloads anything itself. Each
layer it lacks waits for its blob before taking that layer's lock: the key
lock when layers apply in order, or the chain-ID lock when they apply apart
(`awaitLayer` in `engine/snapshots/import.go`). The wait ends when the
blob's hold lands, or when another import has indexed the layer. The wait
gives up when no prefetch of the blob is coming, or when the import ahead
has been dropped. After the wait, a blob that has since gone from the
content store fails the layer. A job may also end without a hold
(`PrefetchSkip`), for example when the disk had no room for it or the
blob left the store before it was held.

- `AwaitHoldsNoLock`: a layer waiting for its blob holds no lock on its own
  layer, so another import of that layer never waits behind the wait.
- `AwaitEnds` (liveness): a wait whose outcome is settled ends. Settled
  means the blob is held, the layer is indexed, nothing is coming, or the
  import ahead was dropped. Fairness covers only the wait's own steps, so
  downloads, prefetches and the other import may stall.

Below the model's abstraction: a prefetch job's blobs have no order among
themselves, since any layer's prefetch may start at any time. Requests,
streams and ranged-read chunks are not modelled; their bounds are in-memory
semaphores that hold no lease and no content. A blob downloaded for an offer
retired meanwhile settles with no hold, which is a hold released at once
(`PrefetchSettle`, then `PrefetchExpire`).

Limits of the bounds: the window is wider than every modelled chain, so
all goroutines start together. Each layer is prefetched at most once. One
import ahead runs at a time. Deadlock is not checked, because the runner
passes `-deadlock`.

Each configuration's header says what it checks. The runs below used the
pinned TLC through `tla-check one`: the `snapshot_prefetch*` rows on 8 cores
on 2026-12-20, after `PrefetchHoldStored` was added, and the others on a
16-core machine on 2026-10-28. Every run ended with its expected outcome.
A mutation's count is where TLC stopped at the violation; it varies a little
from run to run.

| Configuration | Expected outcome | Distinct states | Depth | Wall time |
| --- | --- | ---: | ---: | ---: |
| `snapshot_apart` | clean | 987,911 | 62 | 8 s |
| `snapshot_apart_window` | clean | 111,745 | 42 | 2 s |
| `snapshot_apart_export` | clean | 1,245,593 | 53 | 10 s |
| `snapshot_apart_keeplater` | violates `CleanupComplete` | 875 | 8 | <1 s |
| `snapshot_apart_nolock` | violates `ChainApplyExclusive` | 26,186 | 13 | 1 s |
| `snapshot_apart_skipreuse` | violates `ReuseBeforeBytes` | 127,137 | 17 | 2 s |
| `snapshot_prefetch` | clean | 58,315,706 | 60 | 420 s |
| `snapshot_prefetch_apart` | clean | not counted | — | — |
| `snapshot_prefetch_leaveearly` | violates `PrefetchHeldPresent` | 2,465 | 8 | <1 s |
| `snapshot_prefetch_keptgone` | violates `AheadRefTracked` | 950,319 | 19 | 5 s |
| `snapshot_prefetch_closedropped` | violates `PrefetchClosed` | 1,269,072 | 20 | 7 s |
| `snapshot_prefetch_await_underlock` | violates `AwaitHoldsNoLock` | 4,762 | 9 | <1 s |
| `snapshot_prefetch_await_liveness` | clean, `AwaitEnds` holds | 10,128,137 | 59 | 300 s |
| `snapshot_prefetch_await_ignoresindex` | violates `AwaitEnds` | 121,157 | — | 3 s |
| `snapshot_prefetch_await_nogiveup` | violates `AwaitEnds` | 114,617 | — | 3 s |

With both new constants off, the existing configurations keep exactly
the distinct-state counts of the model before this change: `import`
1,328,781, `export` 11,278,293, `download` 12,909,703 and `download_window`
4,509,264. The existing mutations still violate their named properties.

`snapshot_prefetch_apart` was not run through `tla-check one` again after
`PrefetchHoldStored` was added, so its row gives no count, depth or time.

The reachability probes in the `apart`, `apart_export`, `prefetch` and
`prefetch_apart` headers each reached their witness. The `prefetch` probe
of `PrefetchHoldStored` reached it at depth 6, after 389 distinct states.
With three import starts, `apart` passed at 106,384,020 distinct states
(depth 86, 14 minutes), on a revision of this change before the commit
evidence moved to the lookup. That is too large to register, so `apart`
allows two.

## One current entry per recipe

The model keeps at most one current entry per call, the entry the recipe
index names (`Current`; the call identity stands for the recipe digest).
The rules, and where the engine applies them (`initCompletedResult`,
`dagql/cache_current_entry.go`):

- **Adoption.** `PubIndexFresh` registers and indexes a fresh value only when
  its call has no current entry. `PubAdoptSameCall` adopts the call's live
  entry, one whose attachment has settled clean, and takes the handoff hold
  in the same step, as `PubAdopt` does. While that attachment is open, no
  publication action is enabled, so publication waits, unless the publishing
  session has been released: then `PubIndexFresh` registers the value beside
  the entry, not indexed (`ReleasedWhileCurrentOpen`), so the release doesn't
  wait on another session's attachment. Adoption keeps the
  existing session filter. When the publishing session does not cover the
  entry's stored requirements, `PubIndexFresh` registers the value beside the
  entry, live but not indexed. A late retention edge can raise those
  requirements without changing the call.
- **Expiry.** `Expire` (`AllowExpire`) marks a value expired: time with no
  clock.
  - `PubReplaceInPlace` installs the new value into an expired current entry
    that nothing uses, under the same number, and counts the replacement.
  - `PubRetire` takes an expired entry that something uses out of the index;
    the next `PubIndexFresh` registers the new value.
  - The guard, `UsedByOwnership`, is the engine's own check: ownership beyond
    the retention edge, or a session record. The action property
    `NoReplaceUnderUser` judges every replacement against the full
    definition, `InUse`: sessions, dependent entries, handoff holds, lazy
    attempts, decodes and evaluators. The recipe configurations run without
    lazy evaluation (`ModelLazy` off), so its lazy-attempt clause is not
    exercised there; `TestCachePublicationRetiresAnExpiredEntryUnderLazyEvaluation`
    in `dagql/cache_current_entry_test.go` covers a running lazy attempt as a
    use.
  - A replacement whose new attachment fails also drops the entry's retention
    edge, in `PubAttachFailDropHold`.
- **Live merge.** `MergeLive` (`ModelMerge`) merges one unexpired root record,
  optionally with one dependency record of another call. Each record targets
  its call's current entry by the same rules: create, keep, replace or retire.
  Merge waits while a target's attachment is open, and every root gets a
  retention edge.
- **Restart.** `Flush` and `Restart` keep each entry's expiry, whether the
  index named it (`indexed`), and its replacement count. Boot indexes exactly
  the entries that were indexed.

Invariants:

- `OneLiveEntryPerCall`: no two indexed, unfailed entries of one call.
- `NoPersistedAttachErroredResult` also states the design's
  `NoRetainedFailedEntry`.
- `NoReplaceUnderUser`, an action property. The tla-check runner recognises
  action-property violations.

Every existing configuration sets `AllowExpire` and `ModelMerge` off. D1
itself is always on, so configurations where one call can publish twice now
adopt instead.

Imported rows (`ImportIndexed`): a saved store holds at most one indexed row
per call, and any number of unindexed ones (dependencies, rows the session
filter kept out of the index, retired rows).

- Under `AllowExpire` the row sets choose the flag.
- Without it, each call's first row is indexed and its later rows are not.
  That is exactly the base model's import space, with no index dimension
  added.
- This leaves out stores whose current entry is a later row of its call, or
  that have none. The recipe configurations' focused rows
  (`RequirementImportRows`, `DependentImportRows`) and `recipe_expiry_deps`,
  which chooses the flag freely, cover those.

**D1 off reproduces the base exactly.** A private variant in which the recipe
index never names an entry (every write of `indexed` is FALSE) leaves
adoption, the fresh-publication guard, retirement and replacement nothing to
act on. Its state space must equal the model's before this change: that
shows the lower counts with D1 come from D1, and that no other action is lost.
Each run went to completion:

| Configuration | Before this change | D1 off | With D1 |
| --- | ---: | ---: | ---: |
| `liveness` | 5,365 | 5,365 | 4,941 |
| `lazy` | 6,398,997 | 6,398,997 | 2,601,301 |
| `persist` | 46,871,600 | 46,871,600 | 9,337,888 |

This check found an earlier version of the import rows that allowed at most
one row per call when `AllowExpire` was off: D1 off then gave `persist`
550,006 states.

| Configuration | Question | Distinct states | Wall seconds |
| --- | --- | ---: | ---: |
| `recipe_adopt` | two sessions on one call, with an attachment failure | 2,579,792 | 45.1 |
| `recipe_adopt_liveness` | the waiting publication still terminates | 30,205 | 11.8 |
| `recipe_adopt_filter` | the session filter, across a restart (`RequirementImportRows`) | 159,209 | 9.4 |
| `recipe_expiry` | replacement, retirement and a failed replacement, with release | 8,131,336 | 188.0 |
| `recipe_expiry_deps` | a restored dependent, encoded or decoded (`DependentImportRows`) | 792,543 | 22.4 |
| `recipe_expiry_restart` | a restart after a retirement whose current entry also expired | 119,236 | 5.2 |
| `recipe_merge` | `MergeLive` racing publication, release, expiry and a failed attachment | 2,276,670 | 157.7 |

`recipe_expiry_restart` is bounded to one publication before its restart,
with `DrainOnRelease`. The variant with a call after the restart was stopped
at its 1,000-second bound, at about 37 million states with its queue still
growing. Publication after a restart is covered by the Go restart tests in
`dagql/cache_current_entry_test.go`.

Re-breaks mutate one rule in a private copy of the model, and each must trip
its invariant:

| Mutation | Configuration | Violated | Distinct states |
| --- | --- | --- | ---: |
| `PubIndexFresh` beside a live entry of its call | `recipe_adopt` | `OneLiveEntryPerCall` | 21,507 |
| the unindexed registration indexed | `recipe_adopt_filter` | `OneLiveEntryPerCall` | 267 |
| `PubReplaceInPlace` under any user | `recipe_expiry` | `NoReplaceUnderUser` | 60,253 |
| `PubReplaceInPlace` with a dependent present | `recipe_expiry_deps` | `NoReplaceUnderUser` | 37,298 |
| a failed replacement keeps its retention edge | `recipe_expiry` | `NoPersistedAttachErroredResult` | 827,309 |
| `MergeLive` onto an open attachment | `recipe_merge` | `NoPersistedAttachErroredResult` | 5,485 |

Reachability probes assert the negation of a witness, and each stopped at it:

- by publication: an adoption; an unindexed registration, also after a
  restart; a replacement; a retirement for a dependent; a failed replacement
  collected;
- by merge: a kept published entry, a replacement, and a retirement.

The merge probes disable the publication replace and retire actions, so a
witness can only come from merge.

**Declined persistence.** A resolver of a persistable field can decline to
persist its result once it sees it (`dagql.DeclinePersistence`; File.contents
does over 1 MiB). `FnComplete` chooses whether the call declined, from
`PersistDeclineChoices`, which is `{FALSE}` unless a configuration overrides
it, so every other configuration keeps its state space. A declined call's
publication creates no retention edge, and its fresh value carries the mark
(`FreshResult`). `PubUnregister` gives a call that adopted a marked value no
persistence intent either, and `PersistHit` leaves a marked value unpersisted.
A declined value doesn't replace an entry that has a retention edge in place:
`PubRetire` retires the entry, and the value registers beside it. `Flush`
saves the mark with the row and `Restart` restores it, so a declined value kept
as a dependency of a persisted value stays unpersisted after a restart.

`DeclinedNeverPersisted` checks that a declined value never has a retention
edge. It reads `declinedTruth`, a property-only copy of the decline that
`Flush` saves whatever happens to the mark, as `dirtyAtSnapshot` carries a
verdict across a restart; the actions read the mark, as the code does.
`PersistableIntentDurable` excludes declined calls and declined adopted values,
judged by the mark.

Merges are outside the invariant's scope. A merge that keeps a live entry
retains it as the bundle's root (`decideMergeRowLocked`'s `mergeKeep` in
`dagql/cache_value_merge.go`, then the commit's root retention), and that is
the known way a declined entry gains a retention edge: the Cloud's retention
wins. It needs a Cloud-held root for a recipe whose value the engine declines,
which no engine declining the same way produces.

The pass configurations are scoped, each stating what it leaves out:

- `persist_decline_live`: two sessions, one call, release, any call may
  decline, no expiry.
- `persist_decline_expiry`: the same with expiry, where only the second call
  may decline (`ExpiryDeclineScenario`). Left out of both: a declining first
  call whose entry later expires and is replaced or retired by a non-declining
  call, and, with two invocations, a hit after a replacement.
- `persist_decline_restart`: cA declines, cB depends on it and is persisted, a
  restart, then a persistable cA hit (`RestartDeclineScenario`). Left out:
  other call orders, an unpersistable cB or second cA, a declining cB, and a
  release or restart before cB.

Each mutation turns one guard off with `GuardOff` and must break
`DeclinedNeverPersisted`, which shows the guard is reached and needed:
`hitguard`, `adopt` and `retire` on the unscoped live-and-expiry scope, `flush`
in the restart scenario. Run one at a time with TLC 1.7.4, 4 workers, -Xmx6g,
on a local engine, against this specification:

| Configuration | Question | Expected | Distinct states | Depth | Wall seconds |
| --- | --- | --- | ---: | ---: | ---: |
| `persist_decline_live` | declines while values are live | clean | 6,980,920 | 46 | 228 |
| `persist_decline_expiry` | a declined value at an expired entry | clean | 11,434,888 | 49 | 549 |
| `persist_decline_restart` | a declined dependency across a restart | clean | 114,269 | 66 | 9 |
| `persist_decline_hitguard` | `PersistHit` without its guard | violates `DeclinedNeverPersisted` | 27,430 | | 4 |
| `persist_decline_adopt` | `PubUnregister` without reading the adopted value's mark | violates `DeclinedNeverPersisted` | 737,528 | | 25 |
| `persist_decline_retire` | `PubReplaceInPlace` without its guard | violates `DeclinedNeverPersisted` | 952,685 | | 51 |
| `persist_decline_flush` | `Flush` without saving the mark | violates `DeclinedNeverPersisted` | 32,721 | | 3 |

> The counts in the tables above and below were measured before the model
> followed the run (see [The run lifecycle](#the-run-lifecycle)). Every
> configuration that has calls has more states now; the re-measured ones are
> in that section, and the whole suite is in
> [The full suite on the current model](#the-full-suite-on-the-current-model).

**The full suite on this model.** Every configuration in the tla-check
module's `expectedOutcome` map ran one at a time on the committed
specification, with the pinned TLC 1.7.4 and 6 workers. Wall seconds
exclude waits between runs. Every run ended with its expected outcome,
except `resources_restart`, which stopped at its cap:

| Configuration | Expected outcome | Distinct states | Wall seconds |
| --- | --- | ---: | ---: |
| `snapshot_import` | clean | 475,119 | 7.0 |
| `snapshot_export` | clean | 5,185,181 | 39.5 |
| `release_prune` | clean | 48,956,036 | 938.4 |
| `liveness` | clean | 4,941 | 3.4 |
| `lazy` | clean | 2,601,301 | 76.7 |
| `lazy_liveness` | clean | 6,977 | 3.0 |
| `lazy_stale_cancel` | clean | 28,017 | 2.4 |
| `lazy_import` | clean | 168,076,353 | 4,191.3 |
| `persist` | clean | 9,337,888 | 159.2 |
| `persist_liveness` | clean | 2,313,667 | 516.8 |
| `flush_roundtrip` | clean | 55,370 | 2.4 |
| `orphan_edges` | clean | 538 | 1.3 |
| `release_claim_race` | clean | 85,670 | 3.3 |
| `drain_orphan` | clean | 25,503 | 2.2 |
| `rollback` | clean | 43,532,245 | 744.2 |
| `rollback_decode` | clean | 100,445,634 | 1,936.3 |
| `lost_cancel` | clean | 45 | 1.4 |
| `attach_error` | clean | 6,095 | 1.8 |
| `attach_error_adoption` | clean | 17,010,279 | 333.5 |
| `attach_error_restart` | clean | 27,978 | 2.2 |
| `flush_closure` | clean | 148,890 | 4.4 |
| `release_inflight` | clean | 85,670 | 10.9 |
| `drain_nested_call` | clean | 25,503 | 4.2 |
| `flush_inflight` | clean | 269,558 | 6.6 |
| `flush_drained` | clean | 74,948 | 3.1 |
| `lazy_release` | clean | 2,806 | 1.9 |
| `release_wait` | clean | 538 | 1.6 |
| `orphaned_lease` | violates `SharedLeaseReleasedWhenRetired` | 192 | 1.1 |
| `lazy_parts` | clean | 3,821,617 | 80.0 |
| `lazy_parts_prereq` | clean | 8,251,257 | 258.9 |
| `lazy_parts_liveness` | clean | 145,457 | 42.5 |
| `lazy_parts_delegate` | clean | 18,537,076 | 571.7 |
| `lazy_parts_release` | clean | 424,114 | 43.6 |
| `container_part_restart` | clean | 34,893,206 | 1,255.2 |
| `container_sweep_restart` | clean | 678,052 | 52.4 |
| `container_joint_restore` | clean | 5,660,086 | 167.4 |
| `decode_cancel` | clean | 2,087,399 | 39.5 |
| `decode_cancel_liveness` | clean | 2,087,399 | 480.5 |
| `resources` | clean | 27,608,598 | 520.6 |
| `resources_latedep` | clean | 3,510,650 | 107.6 |
| `resources_requirement_growth` | clean | 4,642,858 | 108.2 |
| `resources_latedep_recheck` | clean | 44,941,765 | 1,190.4 |
| `resources_latedep_cascade` | clean | 13,592,856 | 250.1 |
| `attach_release_reader` | clean | 25,893,992 | 372.3 |
| `recipe_adopt` | clean | 2,579,792 | 70.2 |
| `recipe_adopt_filter` | clean | 159,209 | 6.7 |
| `recipe_adopt_liveness` | clean | 30,205 | 7.5 |
| `recipe_expiry` | clean | 8,131,336 | 164.4 |
| `recipe_expiry_deps` | clean | 792,543 | 18.1 |
| `recipe_expiry_restart` | clean | 119,236 | 5.1 |
| `recipe_merge` | clean | 2,276,670 | 140.8 |
| `resources_restart` | clean | stopped at 274,152,504 | 5,401.1 (cap) |

- `resources_restart` stopped at its 5,400-second cap with no violation
  found: 274,152,504 distinct states at depth 34, with 19,329,143 still
  queued and the queue shrinking slowly. The count is above the ~110M
  recorded for it before this change. The likely reason, not measured:
  with session handles set, as in the `resources` configurations, the
  session filter's unindexed registrations and the index state add states
  that D1 does not otherwise remove.
- `lazy_import` ran under a 10,800-second cap and finished in 4,191
  seconds. An earlier run of it was lost to a tooling error at about 89
  million states and is not counted.
- `release_prune` took 938 seconds, within the 20-minute budget above; an
  earlier run on a busier machine took 29 minutes.
  Several import and restart configurations exceed that budget:
  `lazy_import`, `rollback_decode`, `container_part_restart` and
  `resources_restart`.

Scope limits:

- Merge bundles carry one dependency at most.
- Incoming records are never expired: merge skips an expired root, and the
  both-expired row of the merge table is not modeled.
- Merge configurations bind no session-resource handle.
- Other caches' holdings are not modelled. `UsedByOwnership` matches the
  engine's `resultInUseLocked`, which leaves holdings out, only for entries
  without holdings; the engine's Go tests cover entries with them.

The TLC runs' outputs are not committed.

## Call records

A call that returns an entry of another recipe, such as a module function
returning a container its body built, makes no entry of its own. The cache
teaches the entry the call's identity. With call records, the Cloud keeps
each such call on its stored entry (`keepCallLocked`), saves it in
`result_calls`, and sends it in bundles with the entry. A merging engine then
teaches the call onto the entry (`teachCallIdentityLocked`,
`dagql/cache_call_records.go` and `cache_value_merge.go`). The model needs
no new action for it. Here is how each part maps onto what is modelled:

- **Teaching.** It merges the call into the entry's equivalence class
  through `applyPreparedResultIdentityLocked`, inside the merge's
  write-locked section. It adds no entry, owner, dependency or retention
  edge, and no recipe-index key. So `Current` and `MergeTarget` are
  unchanged by it, and a fresh-value publication of the taught call adopts
  only that call's own entries. (A publication of an existing returned
  result may instead adopt across equivalent entries, through `PubAdopt`
  and `CanonicalPick`.) Equivalence is the static `ClassOf`, so a
  configuration that puts the taught call in the entry's class lets its
  lookups select the entry at any time, or miss. That checks the lifecycle
  of the cross-call lookup candidate teaching produces, against ownership,
  attachment, release and replacement. It does not check that teaching is
  correct or when it may happen: no action teaches, and the probe below
  shows a cross-call hit, not a teach. `recipe_merge_taught` runs it with
  the lookup hit split into selection and claim (`SharedSections =
  "split"`). Both steps sit in one read section, so a merge waits until it
  closes, as in Go, while release marking interleaves. It covers
  publication, release, expiry, a failed attachment and merges, with every
  `recipe_merge` invariant. Two overlapping lookup readers are the
  `shared_claims` configurations' scope.
- **A taught hit.** It is an ordinary class hit, under the same
  eligibility filter: registered, attachment not failed, unexpired, session
  requirements met. It decodes or arms the selected entry's own recipe, not
  the taught call's.
- **Expiry folding.** An entry takes the earliest expiry of its own call and
  the calls taught onto it (`mergeSharedResultExpiryUnix`). That only moves
  its expiry earlier, and `Expire` may already fire on any entry at any
  moment. That covers the lifecycle effects of a shorter expiry, but not
  which call report may shorten it. The admission guards keep or teach no
  call whose expiry has passed, and fold a span's expiry only while it is
  to come. They are a deliberate scope limit, not something TLA+ would need
  a clock for. Two pieces of state are abstracted out: whether an incoming
  call or row has expired, kept apart from the local entry's expiry, and
  which identities have actually been taught. With them, removing the
  guard at `dagql/cache_value_merge.go` would teach an expired incoming
  call onto a live value and let the next lookup hit. The present model
  can't detect that mutation: incoming records are never expired (see the
  scope limits above), and static equivalence already allows the
  cross-call hit. The Go tests in `dagql/cache_call_records_test.go` cover
  the guards, including
  `TestCallRecordOnAnExpiredRowLeavesTheEnginesValueAlone`,
  `TestCallRecordExpiredCallIsNotTaughtOnAValueTheEngineKept` and
  `TestCallRecordPastExpiriesLeaveAReplacementAlone`.
- **Kept calls and `result_calls`.** Kept calls are data on a Cloud entry.
  They own nothing, are saved only for entries the snapshot keeps, and are
  deleted with their entry (a foreign key with `ON DELETE CASCADE`). They
  change no ownership, retention or restart state the model tracks.
- **Call inputs.** An input entry a bundle adds for a call travels as a
  root. Each root targets its own current entry independently, as two
  `MergeLive` steps do.
- **Out of scope.** Deriving a call's identity from its span encoding, and
  the bundle's new version, are encoding questions, outside the model.

| Configuration | Question | Distinct states | Depth | Wall seconds |
| --- | --- | ---: | ---: | ---: |
| `recipe_merge_taught` | another call's hits on merged entries, racing shared-lock lookups | 3,211,758 | 48 | 82 |

The reachability probe
`ProbeTaughtHit == ~\E i \in DOMAIN invocations : invocations[i].path = "hit" /\ invocations[i].phase = "readBarrier" /\ res[invocations[i].resId].call # invocations[i].call /\ res[invocations[i].resId].imported`
is violated at 391 distinct states. A lookup of one call claims a merged
entry of the other, so the configuration reaches the case it is for.

## Part sources

A record from another engine that holds no download address for any of its
parts decodes with its recipe armed, as a value restored from local
persistence does, and is evaluated natively: its inputs are read in memory
instead of searched for hop by hop. The model adds this behind `ModelOffers`
(a scenario switch: off, no row has an offer, is managed or is a shell, and
every other configuration keeps its state space):

- **Offers.** A merged record can carry a download address (an offer) for a
  part, and an offer can arrive later on any row (`OfferArrive`). Settling a
  part retires its offer, whether acquisition or a native body computed it;
  failed native bookkeeping keeps it.
- **Decode.** A merged row arms its recipe when, at decode, it holds no
  offer and no part it already acquired, and has a recipe
  (`ImportedLazyArm`); otherwise it decodes as a shell, with nothing for
  dagql to evaluate (`ImportedShell`). The choice is made at decode
  (`decodeArm`): an offer that retires later doesn't arm a shell. A row
  restored from disk arms whenever it has a recipe; a row with no recipe is
  a shell either way.
- **Native or managed.** A demand goes through part acquisition when the row
  is managed already, or has an offer or is a shell and no native body is
  running for it (`UsesAcquisition`). That demand first marks the row managed
  in its own step (`EvalEnterAcquisition`), as `usesPartAcquisition` sets the
  gate's managed flag before TryAcquire. Managed is sticky until the value is
  replaced.
- **Acquisition** (`EvalAcquire`), one atomic decision per demanded part:
  done if the part is complete or acquired; refused for a part a native body
  already wrote (its installed output, joined before TryAcquire and refused
  by it in every configuration) and, under `TryAcquireGuard`, for a group
  with a native attempt in flight (the gate's Running check); otherwise
  install the offer, or re-run when there is none. A demand on a part a
  native body already wrote joins that native installation and retries its
  bookkeeping, managed or not.

Properties: `OnePartWriter` (no part is written both by acquisition and by a
native body), `ManagedOnlyWithSource` (a row goes managed only with an offer
or as a shell), `NativeRunStaysNative` (never while a native body runs, the
running check's job), and `ManagedSticky`. `EvalDoneComplete` accepts an
acquired part.

Not modeled: the gate's internal exclusion between acquisition writers (one
atomic decision here), a failed download (it re-runs, still one writer), a
recipe's parents decoding when it arms, and part delegation
(`ModelPartDelegation` is off in these configurations).

The configurations use one part in one group:

- `part_sources_merge`: a merged root of `cA`, one invocation hitting it or computing
  its own value, two evaluators, late offers on any row.
- `part_sources_import`: lazy_import's restored starting graphs, without release, with
  late offers.

Run with the pinned TLC 1.7.4 through `tla-check one`, one JVM per
configuration (16 workers, 8 GB), three at a time, on an arm64 spot machine
(c8gd.4xlarge, 16 CPUs). A mutation's or probe's count is where TLC
stopped, which varies with worker order:

| Configuration | Question | Expected | Distinct states | Depth |
| --- | --- | --- | ---: | ---: |
| `part_sources_import` | restored rows, late offers, native and managed | clean | 27,504,854 | 42 |
| `part_sources_merge` | merged rows, armed or shells, late offers | clean | 87,446 | 38 |
| `part_sources_tryacquire_guard_only_off` | no TryAcquire Running check | clean | 27,504,854 | 42 |
| `part_sources_not_sticky` | managed resets when no native attempt is in flight | clean | 91,506 | 38 |
| `part_sources_late_offer_over_native` | no running check and no TryAcquire Running check | violates `OnePartWriter` | 37,956 | 10 |
| `part_sources_running_guard_off` | a row goes managed while a native body runs | violates `NativeRunStaysNative` | 20,320 | 9 |
| `part_sources_imported_predicate` | the old predicate: imported means managed | violates `ManagedOnlyWithSource` | 1,258 | 5 |
| `probe_part_sources_armed_native` | an armed merged row completes natively | witness | 1,224 | 14 |
| `probe_part_sources_late_offer` | an armed row installs a late offer | witness | 10,682 | 8 |
| `probe_part_sources_shell` | a row that decoded as a shell acquires a part | witness | 573 | 11 |
| `probe_part_sources_armed_managed` | a restored row armed with an offer goes managed | witness | 7,061 | 7 |

Either running check alone keeps one writer per part. With the check in
`usesPartAcquisition` on, a row never goes managed while a native attempt
is in flight, so acquisition never meets one: `part_sources_tryacquire_guard_only_off`
reaches exactly `part_sources_import`'s states. With that check off alone, one writer
still holds through TryAcquire, but the row goes managed in mid-run, so its
later demands take acquisition instead of native evaluation
(`part_sources_running_guard_off`). With both off, acquisition takes a part a native
body is computing (`part_sources_late_offer_over_native`).

`part_sources_not_sticky` passes: acquisition is one atomic step here and leaves the
value a shell, which routes every later demand to acquisition, so a gate
that forgets it is managed lets no native body write an acquired part. The
window sticky managed covers is inside one acquisition, between TryAcquire
and the install, which the model doesn't split.

`part_sources_imported_predicate`'s shortest witness is a decoded restored row that
never armed. A scratch invariant (`tla-check one`), violated when an
imported row is armed and managed with no offer and no shell, shows the
armed case too: it is violated under that mutation (depth 6) and holds in
`part_sources_import` and `part_sources_merge`.

## The run lifecycle

A call that misses the cache starts a **run**: a goroutine (`runCall`) that
executes the call's function, publishes its result if a waiter is left to
receive it (`publishRun`), releases what it holds, and wakes its waiters
(`endRun`). Every caller, the one that started the run included, is a waiter.
Before this change the model let one waiter publish, as the code did when the
publication ran in the waiter's `sync.Once`; the model now follows the run.

What the model describes now, and what changed in it:

- A run holds an operation on its producer's session from its start to its
  end (`CreateOc`, `RunEnd`, `RunFinishOp`), so that session's cleanup waits
  for the run. A released session starts no run (`CreateOcRefused`). Refusing
  is a forward step of the calling invocation, so it sits in `WaiterProgress`
  with the other steps that fairness requires. `liveness_release` checks it:
  without that one line in `WaiterProgress`, TLC reports an
  `EventuallyTerminal` violation in which two invocations stay in `join` for
  ever, because their session is released and `CreateOcRefused` is their only
  enabled step.
- A waiter that leaves does not stop a publication. The run reads the waiter
  count when it leaves the index (`PubUnregister`), and if no waiter is left,
  it releases the hold on the published result itself (`RunReleaseHold`).
  Otherwise the last waiter to leave does.
- A waiter can leave at any point, because Go's `select` picks among its ready
  arms: while the fn runs, while the run publishes, and after the run closed
  `waitCh`. `WaiterCancel` is that one action; it replaces `WaiterCancel` and
  `WaiterCancelLate`, which were guarded to the windows the old publisher
  allowed.
- A run whose fn fails leaves the index at once (`FnComplete`), so a call that
  arrives later runs itself. The run releases its leases on every path that
  publishes nothing (`FnComplete`'s error arms, `FnWindDown`).
- A canceled executor always ends (`FnWindDown` no longer depends on
  `ModelNestedCalls`), because the run it belongs to holds an operation on its
  session.
- `endRun` has two orders. If the producer's session was released, `waitCh`
  closes first and the operation ends after, because ending it can start the
  session's cleanup (`RunEnd`, then `RunFinishOp`). Otherwise the operation
  ends and `waitCh` closes in one step (`RunEnd`). The read of the session and
  the first step are one action; the session's cleanup is a separate set of
  actions in either order.
- The mutation constant `DelegatedReleaseOnly` became `AbandonKeepsLeases`:
  a run that publishes nothing never releases its leases.

Four steps are merged, each because the gap between them shows nothing the
model does not already reach:

- `FnComplete` also makes `runCall`'s decision to publish. A fn that is
  running has a waiter (the last waiter to leave cancels it), so a success is
  always published. A waiter that leaves in the gap leaves the fn running or
  the publication under way just as well.
- `PubUnregister` also sets `published`. There is no foreign waiter yet for
  the run to decide for between the two.
- When the producer's session is live, `RunEnd` ends the run's operation and
  closes `waitCh` in one step. In the gap, a waiter that is left holds an
  operation of its own, so a release that marks the session there only defers
  its cleanup, exactly as it does right after `waitCh` closes. With no waiter
  left, nobody observes `waitCh`. A waiter's cancellation needs no closed
  `waitCh`. When the session was released, the two steps stay apart
  (`RunEnd`, `RunFinishOp`), because the cleanup that ending the operation
  starts is the part a woken waiter can overlap.
- `FnWindDown` also releases the leases and ends the run (`RunEnd`'s step),
  because a canceled run has nothing in the gap to show. Between the release
  of the leases and `endRun`, `runCall` takes no lock, touches no result and
  wakes no waiter, and a canceled run has no waiter left and is out of the
  index. The window in which the executor can still issue nested calls is the
  one `FnWindDown` closes, and `SpawnNested` still admits a call while the
  executor is `canceled`. A run that keeps its leases (`orphaned_lease`) is
  still caught, because `SharedLeaseReleasedWhenRetired` is checked in the
  step that ends the run.

One state difference is removed rather than a step. `PubUnregister` sets
`runReleases` only when the handoff hold is still held, and `RunReleaseHold`
clears it. A hold that is already released leaves the run nothing to release,
so whether the last waiter left just before or just after `PubUnregister` made
no observable difference, yet it kept the two runs apart for the rest of the
trace. `TypeOK` checks that `runReleases` implies a held hold.

### Why the state counts grew

The model has more reachable states because the run is a thread of its own.
A publication can now run with no waiter left, so the states of the
publication, of the run's end and of each waiter's departure combine. Before
the merges of the run's end, `liveness` had 3,351 states with waiter
cancellation switched off (a measurement, not a configuration) and 36,769 with
it, so most of the growth was waiters leaving while the run goes on.
Restricting a leaving waiter to the start and the end of a publication, which
its departure does not otherwise affect, changes no count: it only removes
transitions. With the merges above, the configurations that make calls grow
by about 2 to 5 times against the model before the run lifecycle; the
lazy-evaluation ones barely grow.

### Re-measured configurations

TLC 1.7.4, `-workers auto` on four cores of one machine, `-Xmx8g`. The
before column is the same configuration on the model before the run
lifecycle. "TLC seconds" is TLC's own wall time.

| Configuration | Outcome | States before | States now | TLC seconds |
| --- | --- | ---: | ---: | ---: |
| `lost_cancel` | clean | 45 | 73 | 0 |
| `orphan_edges` | clean | 538 | 1,030 | 0 |
| `orphaned_lease` | violates `SharedLeaseReleasedWhenRetired` | 175 | 209 | 0 |
| `attach_error` | clean | 6,095 | 20,701 | 1 |
| `lazy_release` | clean | 2,806 | 3,688 | 1 |
| `lazy_stale_cancel` | clean | 28,017 | 28,071 | 1 |
| `attach_error_restart` | clean | 27,978 | 113,408 | 2 |
| `drain_orphan` | clean | 25,503 | 85,735 | 2 |
| `lazy_liveness` | clean | 6,977 | 7,031 | 2 |
| `liveness` | clean | 4,941 | 16,113 | 3 |
| `flush_drained` | clean | 74,948 | 234,360 | 4 |
| `flush_roundtrip` | clean | 55,370 | 243,446 | 5 |
| `persist_decline_adopt` | violates `DeclinedNeverPersisted` | 737,528 | 444,964 | 6 |
| `drain_nested_call` | clean | 25,503 | 85,735 | 7 |
| `release_claim_race` | clean | 85,670 | 389,818 | 8 |
| `flush_closure` | clean | 148,890 | 745,918 | 14 |
| `recipe_adopt_liveness` | clean | 30,205 | 118,617 | 18 |
| `flush_inflight` | clean | 269,558 | 1,155,696 | 20 |
| `lazy_parts_liveness` | clean | 145,457 | 145,511 | 22 |
| `release_inflight` | clean | 85,670 | 389,818 | 31 |
| `lazy_parts_release` | clean | 424,114 | 424,996 | 32 |
| `liveness_release` | clean | new | 399,954 | 64 |

`orphaned_lease` and `persist_decline_adopt` stop at their first violation,
so their counts vary from run to run and are not comparable.

The configurations that did not finish in 20 minutes on four cores, and the
ones not run at all, are listed in
[The full suite on the current model](#the-full-suite-on-the-current-model).
The module returns TLC's output only when TLC exits, so a configuration
stopped by its cap can leave no progress line and its size is then not known.
The full suite is required before pushing changes under `dagql/tla` unless a
selected set is approved.

### The full suite on the current model

All 132 configurations of the tla-check module's `expectedOutcome` map were
planned for one run of the model at `CacheLifecycle.tla` SHA-256
`23ba3d3c7ae0a46fb27e594fcf2115d69c48b31f618cdc574e6444657d99e17a` and
`SnapshotChain.tla` SHA-256
`1f17b12d04d22041a81415c4dffb61a7927b187c3130086fa02272a4ded306a3`. Five
leases of four CPUs and 12 GiB each took configurations from one queue, each
through `tla-check one` with TLC 1.7.4, `-workers auto` and `-Xmx8g`. Each
configuration had a 20-minute cap, and the whole run stopped after one hour
from the first lease's start. Each lease ran one configuration at a time,
and at most three of the large ones ran at once across the leases. The
leases' cores were shared with other work on their machines, not dedicated,
so the times below are not isolated timings. The queue ran the cheapest
configurations first, so the configurations the hour limit left out are
mid-sized ones.

112 of the 132 ran, 10 were skipped and 10 were not run. 101 of the 112 ended
as `expectedOutcome` says: every configuration that expects a violation found
exactly that violation, and every clean one was clean. The other 11 were
stopped by the cap or the hour limit before they finished. No configuration
gave an outcome different from its expected one.

**Finished configurations.** A configuration that expects a violation stops
at its first one, so its count varies from run to run and is not comparable.

| Configuration | Outcome | Distinct states | TLC seconds |
| --- | --- | ---: | ---: |
| `attach_error` | clean | 20,701 | 2 |
| `attach_error_restart` | clean | 113,408 | 4 |
| `container_sweep_restart` | clean | 970,880 | 88 |
| `decode_cancel` | clean | 4,747,799 | 154 |
| `drain_nested_call` | clean | 85,735 | 9 |
| `drain_orphan` | clean | 85,735 | 3 |
| `flush_closure` | clean | 745,918 | 20 |
| `flush_drained` | clean | 234,360 | 6 |
| `flush_inflight` | clean | 1,155,696 | 28 |
| `flush_roundtrip` | clean | 243,446 | 7 |
| `lazy` | clean | 8,082,755 | 251 |
| `lazy_liveness` | clean | 7,031 | 2 |
| `lazy_parts` | clean | 3,821,671 | 117 |
| `lazy_parts_liveness` | clean | 145,511 | 27 |
| `lazy_parts_prereq` | clean | 8,251,311 | 242 |
| `lazy_parts_release` | clean | 424,996 | 42 |
| `lazy_release` | clean | 3,688 | 1 |
| `lazy_stale_cancel` | clean | 28,071 | 1 |
| `liveness` | clean | 16,113 | 4 |
| `liveness_release` | clean | 399,954 | 104 |
| `lost_cancel` | clean | 73 | 0 |
| `orphan_edges` | clean | 1,030 | 0 |
| `orphaned_lease` | violates `SharedLeaseReleasedWhenRetired` | 202 | 0 |
| `part_sources_imported_predicate` | violates `ManagedOnlyWithSource` | 1,292 | 0 |
| `part_sources_late_offer_over_native` | violates `OnePartWriter` | 39,444 | 1 |
| `part_sources_merge` | clean | 88,544 | 8 |
| `part_sources_not_sticky` | clean | 92,604 | 8 |
| `part_sources_running_guard_off` | violates `NativeRunStaysNative` | 22,165 | 2 |
| `persist_decline_adopt` | violates `DeclinedNeverPersisted` | 544,848 | 9 |
| `persist_decline_flush` | violates `DeclinedNeverPersisted` | 77,946 | 3 |
| `persist_decline_hitguard` | violates `DeclinedNeverPersisted` | 20,531 | 1 |
| `persist_decline_restart` | clean | 623,839 | 20 |
| `persist_decline_retire` | violates `DeclinedNeverPersisted` | 454,435 | 8 |
| `probe_part_sources_armed_managed` | violates `ProbeArmedWithOfferManaged` | 6,095 | 0 |
| `probe_part_sources_armed_native` | violates `ProbeArmedCloudNative` | 858 | 1 |
| `probe_part_sources_late_offer` | violates `ProbeLateOfferInstalled` | 11,632 | 1 |
| `probe_part_sources_shell` | violates `ProbeShellAcquired` | 652 | 1 |
| `probe_shared_runs_attach_held` | violates `ProbeNoAttachHeld` | 5,204 | 1 |
| `probe_shared_runs_bind_excluded` | violates `ProbeNoExcluded` | 947 | 0 |
| `probe_shared_runs_borrow_excluded` | violates `ProbeNoExcluded` | 3,446 | 1 |
| `probe_shared_runs_closing_own_run` | violates `ProbeNoOwnRunAfterClosingFail` | 1,907,573 | 53 |
| `probe_shared_runs_closing_served` | violates `ProbeNoServedWhileClosing` | 562,337 | 14 |
| `probe_shared_runs_hit` | violates `ProbeNoHitDecision` | 64,115 | 3 |
| `probe_shared_runs_live_served` | violates `ProbeNoServed` | 6,825 | 1 |
| `probe_shared_runs_not_found` | violates `ProbeNoNotFound` | 20,458 | 1 |
| `probe_shared_runs_own_run` | violates `ProbeNoOwnRun` | 174,618 | 6 |
| `probe_shared_runs_producer_left` | violates `ProbeNoFnCompleteAfterProducerLeft` | 810 | 0 |
| `probe_shared_runs_publish_after_release` | violates `ProbeNoPublishAfterProducerRelease` | 31,912 | 1 |
| `probe_shared_runs_served` | violates `ProbeNoServed` | 34,800 | 2 |
| `probe_shared_runs_served_during_cleanup` | violates `ProbeNoServedDuringCleanup` | 939,297 | 20 |
| `recipe_adopt` | clean | 16,859,544 | 493 |
| `recipe_adopt_filter` | clean | 604,979 | 18 |
| `recipe_adopt_liveness` | clean | 118,617 | 23 |
| `recipe_expiry_deps` | clean | 1,616,365 | 51 |
| `recipe_expiry_restart` | clean | 265,542 | 8 |
| `recipe_merge_taught` | clean | 7,604,686 | 483 |
| `release_claim_race` | clean | 389,818 | 11 |
| `release_inflight` | clean | 389,818 | 45 |
| `release_wait` | clean | 1,030 | 0 |
| `shared_claims_prune_stale_edge` | violates `OwnershipExact` | 79,905 | 2 |
| `shared_claims_stale_edge` | violates `OwnershipExact` | 24,123 | 1 |
| `shared_runs` | clean | 121,801 | 5 |
| `shared_runs_attach` | clean | 935,677 | 40 |
| `shared_runs_attach_nohold` | violates `ReleaseRefusalNeverFailsSharedRun` | 5,586 | 1 |
| `shared_runs_bind` | clean | 691,245 | 26 |
| `shared_runs_bind_keeps` | violates `NoForeignWaiterOnBoundRun` | 926 | 0 |
| `shared_runs_borrow` | clean | 902,464 | 46 |
| `shared_runs_closing` | clean | 5,170,227 | 195 |
| `shared_runs_closing_joins` | violates `NoJoinOnClosingRun` | 2,471 | 0 |
| `shared_runs_closing_live` | clean | 631,595 | 195 |
| `shared_runs_decide_ignores` | violates `ReturnedHitSatisfied` | 328,416 | 9 |
| `shared_runs_decide_under_producer` | violates `ReturnedOwned` | 55,236 | 2 |
| `shared_runs_expire` | clean | 406,211 | 17 |
| `shared_runs_fail` | clean | 220,941 | 9 |
| `shared_runs_join_unchecked` | violates `ForeignWaitersHoldRequired` | 2,215 | 0 |
| `shared_runs_live` | clean | 29,001 | 7 |
| `shared_runs_live_release` | clean | 519,794 | 119 |
| `shared_runs_release` | clean | 4,192,562 | 140 |
| `shared_runs_served_no_persist` | violates `ForeignPersistIntentDurable` | 57,279 | 3 |
| `shared_runs_takes_failure` | violates `ForeignFailureIsOwn` | 2,973 | 0 |
| `snapshot_apart` | clean | 987,911 | 17 |
| `snapshot_apart_export` | clean | 1,245,593 | 21 |
| `snapshot_apart_keeplater` | violates `CleanupComplete` | 1,202 | 0 |
| `snapshot_apart_nolock` | violates `ChainApplyExclusive` | 27,360 | 1 |
| `snapshot_apart_skipreuse` | violates `ReuseBeforeBytes` | 133,497 | 3 |
| `snapshot_apart_window` | clean | 111,745 | 3 |
| `snapshot_download` | clean | 12,909,703 | 178 |
| `snapshot_download_aheadreuse` | violates `ReuseBeforeBytes` | 135,194 | 3 |
| `snapshot_download_droppin` | violates `JoinedBlobPresent` | 166 | 0 |
| `snapshot_download_leaveearly` | violates `ApplyHasBytes` | 1,433 | 0 |
| `snapshot_download_ownretry` | violates `NoOwnRetry` | 576 | 0 |
| `snapshot_download_window` | clean | 4,509,264 | 68 |
| `snapshot_download_window_keepahead` | violates `CleanupComplete` | 111 | 0 |
| `snapshot_export` | clean | 11,278,293 | 166 |
| `snapshot_import` | clean | 1,328,781 | 17 |
| `snapshot_prefetch_await_ignoresindex` | violates a temporal property | 76,913 | 3 |
| `snapshot_prefetch_await_nogiveup` | violates a temporal property | 68,849 | 3 |
| `snapshot_prefetch_await_underlock` | violates `AwaitHoldsNoLock` | 3,957 | 0 |
| `snapshot_prefetch_closedropped` | violates `PrefetchClosed` | 797,894 | 10 |
| `snapshot_prefetch_keptgone` | violates `AheadRefTracked` | 572,954 | 8 |
| `snapshot_prefetch_leaveearly` | violates `PrefetchHeldPresent` | 1,310 | 0 |

**Stopped before they finished (11).** These ended with no violation found,
and the module returns TLC's output only when TLC exits, so a configuration
stopped by the cap has no progress line unless TLC had printed one before it
was stopped. Their cap result is not a pass: the model is not checked for them
on this build.

| Configuration | Stopped by | Distinct states when stopped | Seconds | Count in an earlier run |
| --- | --- | ---: | ---: | --- |
| `persist_decline_expiry` | 20-minute cap | 33,379,979 | 1,201 | 11,434,888 in 549 s, before the run lifecycle |
| `resources` | 20-minute cap | 43,023,347 | 1,201 | 27,608,598 in 521 s, before the run lifecycle |
| `persist_liveness` | 20-minute cap | not known | 1,200 | 2,313,667 in 517 s, before the run lifecycle |
| `part_sources_import` | 20-minute cap | 36,774,668 | 1,201 | 27,504,854 on 16 CPUs |
| `part_sources_tryacquire_guard_only_off` | 20-minute cap | not known | 1,200 | 27,504,854 on 16 CPUs |
| `shared_claims` | 20-minute cap | 46,271,908 | 1,201 | about 205 million, 90 minutes at ten workers (its `.cfg` header) |
| `shared_claims_prune` | 20-minute cap | 45,378,324 | 1,200 | about 309 million (its `.cfg` header) |
| `shared_claims_resources` | 20-minute cap | 35,627,873 | 1,201 | none recorded |
| `container_joint_restore` | one-hour limit | 12,861,136 | 629 | 5,660,086 in 167 s, before the run lifecycle |
| `resources_latedep` | one-hour limit | 17,671,459 | 605 | 3,510,650 in 108 s, before the run lifecycle |
| `resources_requirement_growth` | one-hour limit | 8,931,149 | 365 | 4,642,858 in 108 s, before the run lifecycle |

**Skipped (10).** We skipped ten configurations because earlier runs exceeded
the 20-minute cap or model growth suggested they would exceed it this time:

- `lazy_import` (4,191 s at 168,076,353 states) and `rollback_decode`
  (1,936 s at 100,445,634). Both were measured on an earlier model, and the
  model has grown since: `lazy` went from 2,601,301 states to 8,082,755.
- `container_part_restart` (1,255 s at 34,893,206 states) and
  `snapshot_prefetch_apart` (1,836 s at about 216 million states).
- `resources_restart`: stopped at its own cap after 5,401 s at 274,152,504
  states.
- `attach_error_adoption` (17,010,279 states in 333 s) and
  `persist_decline_live` (6,980,920 states in 228 s) finished before the run
  lifecycle, but did not finish in 20 minutes on four cores on the model
  before the run's end was merged. The model has grown since.
- `release_prune` (938 s at 48,956,036 states), `rollback` (744 s at
  43,532,245) and `resources_latedep_recheck` (1,190 s at 44,941,765): each
  was measured before the run lifecycle, and the configurations that make
  calls grew by 2 to 5 times with it.

**Not run (10).** The hour limit ended the run before these started:
`snapshot_prefetch`, `recipe_merge`, `persist`, `recipe_expiry`,
`shared_runs_hit`, `snapshot_prefetch_await_liveness`,
`decode_cancel_liveness`, `resources_latedep_cascade`, `lazy_parts_delegate`
and `attach_release_reader`.

`Quick` held 18 configurations at the end of the run lifecycle model.
`release_inflight` (the same scenario as `release_claim_race`) left it,
because it takes more than 30 seconds now; `orphaned_lease` joined it. The
shared runs below add 13, so it holds 31 now. On four cores it takes about 4
minutes (3 minutes 44 seconds measured), and with four TLC JVMs running at
once it peaks at about 14 GiB of memory. On a smaller machine the kernel
kills JVMs, which shows as `Killed` in the output of a configuration.

## Shared runs

A call that misses and finds no run of its own session can join a run of
another session when the two are the same call or in one equivalence class
(`cache_shared_runs.go`). The joining call is a **foreign waiter**. The model
describes this under the constant `ModelSharedRuns`, which every
configuration sets. It is `FALSE` in all the older ones, where the new record
fields have one fixed inert value, so the older configurations keep the state
counts of [Re-measured configurations](#re-measured-configurations) exactly.
The 22 configurations of that table ran again on this model, and each clean
one has the state count it had in that table. `orphaned_lease` and
`persist_decline_adopt` stop at their first violation, so their counts vary.

The constant `ModelClosing` adds the session's closing, with the same rule: it
is `FALSE` in every configuration but the closing ones, and the new record
field of a session, `closing`, then stays `FALSE`.

### What a foreign waiter changes

A foreign waiter differs from a waiter of the run's own session in these
ways, each with an action in the model:

- It joins a run that is in the index, takes joins, and whose result the
  waiter's session can use (`JoinForeign`). The join may be missed: a
  candidate that fails its check, or a probe that finds none, leaves
  `CreateOc` enabled.
- When the publication ends and before any waiter wakes, the run decides for
  it with the ordinary selection and claim of a hit, under the waiter's own
  session and inside an operation of that session (`RunDecideBegin`,
  `RunDecideClaim`, `RunDecideEnd`, then `RunPublished`). The decision finds
  the run's own result, another entry, nothing (the entry expired), or a
  refusal, because the waiter's session was released.
- The run's failure is never its own. A waiter whose run failed, or whose
  decision found nothing, runs the call itself (`FwWake`, `FwOwnRun`).
- The run can exclude it while it goes on, because the run's result is not
  for its session: the run binds its result to its session (`RunBinds`), or
  its resolver borrows a result whose handles the waiter's session lacks
  (`RunBorrow`). The waiter then leaves and runs the call itself
  (`FwExcludedLeave`).
- It leaves with a release refusal when its own session is released, whatever
  the run decided for it (`FwSessionReleased`).
- It never makes the run persistable (see below).

When the producer's session is released during the publication's attachment
and a foreign waiter waits, the refused claim is held by a temporary hold of
the run instead of failing the publication (`PubAttachClaimHeld`), and the
run drops it when the publication ends (`RunReleaseAttachHold`).

### What the model leaves out

- Cycles between runs (`checkJoinCycleLocked`) and `DeclineReuse`. The model
  does not check them. The Go tests cover them.
- The call's input results. They are abstracted into the results the run's
  resolver borrowed (`RunRequired`).
- Late dependencies. Every shared-run configuration sets `ModelLateDeps =
  FALSE`, so no result's required set grows while a foreign waiter waits. The
  code compares a waiter's handles with the run's requirements only at the join
  (`confirmSharedCandidates`) and when the resolver borrows through another
  result (`releaseWaitersLackingBorrowed`), so a waiter whose session lacks a
  handle that a late dependency added keeps waiting until the decision. That
  is still correct: the decision's selection and `finishHit`'s recheck of the
  requirement generation are the ones of an ordinary hit, and send that waiter
  to run the call itself. The `resources_latedep*` configurations check those
  two with `ReturnedHitSatisfied`. `ForeignWaitersHoldRequired` below is
  therefore a property of the configurations without late dependencies, not a
  guarantee of the code at every instant.
- The order in which a woken foreign waiter drops the handoff hold. `FwWake`
  drops it before the read barrier, the recheck and the persisted-edge upsert,
  while `finishForeignWait` runs `finishHit` first and `leaveForeign` after it,
  so the code keeps the hold through the barrier. The model's order covers the
  code's. For safety, the hold is one ownership unit, so dropping it earlier
  only allows more collections of the waiter's result during the barrier, not
  fewer. For liveness, nothing waits for the hold's release: `handoffHoldActive`
  is read only by the waiters that leave and by the run itself, so a hold kept
  through a blocked barrier stalls nothing else.
- A publication that fails because its producer's session closed
  (`publishRun`'s `producerClosed`). A call of another session that hit the
  entry while its publication was open then fails with the read barrier's
  error, because only a refusal by the producer's release is classified
  (`errAttachRefusedByProducerRelease`). The first closing configuration let
  the publication fail at the closing, and TLC reported that failure of a
  reader from a live session as `NoSpuriousErrors`. The path is not the
  sharing's: it exists without foreign waiters, and a foreign waiter reaches
  the barrier only after the run's decision. The model injects no such
  failure, and `shared_runs_fail` covers what a foreign waiter does when a
  publication fails, with `AttachCanFail`.

### The producer's closing

Engine session removal begins the session's closing (`beginClosing`) before it
releases the session's cache references. With `ModelClosing`, the model has the
same two steps: `BeginClosing` sets the session's `closing`, and a release can
be marked only after it (`ReleaseSessionMark`). The closing changes three
things:

- **Joins stop.** A call of another session joins no run whose producer's
  session is closing (`JoinForeign`, from `sharedCandidatesLocked`). A call that
  joined earlier keeps waiting. The code lets a live run take the closing run's
  slot in the indexes (`indexSharedRunLocked`). The model has no slot, since any
  run in the index may be joined, so a live run is joinable at once.
- **The fn may fail.** The module runtime of the session stops at once, so the
  fn of one of its runs may return an error from then on (`FnComplete`). The
  work that can finish goes on, and its foreign waiters are served as before.
  A failed run leaves the index and its foreign waiters run the call
  themselves, as for any failure (`FwWake`).
- **Only the closing's failure is accepted.** `NoSpuriousErrors` accepts one
  failure without an injected one: a call that waits, from the producer's own
  session, on a run whose fn failed because that session began to close. Every
  other failure is still reported, a refusal that ends as a failure in a
  closing session included, and a foreign waiter whose own session is live
  never fails.

`NoJoinOnClosingRun` judges the first rule through the ghost field
`fwJoinedClosing`, set when an invocation joins a run whose producer's session is
closing. `shared_runs_closing_joins` removes the rule (`joinsAfterClosing`) and
must violate it.

### Persistence intent

A foreign waiter never marks the run persistable, because it might be
cancelled or released and the producer's result would then be persisted for
nobody (`joinRunLocked`). The decision's claim is `selectAndClaim` with the
waiter's own request, so it applies the waiter's own persistence request the way
any cache hit does. In the model the served waiter returns through the read
barrier and `PersistHit`, and `ForeignPersistIntentDurable` requires the edge
to exist when a persistable foreign waiter that was served returns. The
producer's own waiters keep `PersistableIntentDurable`. `shared_runs`, with two
recipes of one class, persistable requests and no session releasing, judges
both; `shared_runs_served_no_persist` drops the waiter's own application and
must violate `ForeignPersistIntentDurable`.

### Why `RunEnd` stays one step with foreign waiters

The merged `RunEnd` of [The run lifecycle](#the-run-lifecycle) rests on this: a
waiter left in the gap holds an operation of its own in the producer's
session. A foreign waiter's operation is in its own session instead. When
only foreign waiters are left, ending the run's operation can bring the
producer's operation count to zero, and a release that marks the producer's
session in the gap starts its cleanup before `waitCh` closes. The merge still
loses nothing, because no waiter action has a `~waitClosed` guard: every step
a foreign waiter can take in the gap (its cancellation, its exclusion, its
session's release), it can take after `waitCh` closes, and the cleanup steps
are separate actions that interleave with a woken waiter in either case.
`RunEnd` is the only action guarded by `~waitClosed`.

### Properties

- `ForeignFailureIsOwn`: no foreign waiter is ever given the run's failure.
- `NoForeignWaiterOnBoundRun`: a run that bound its result to its session takes
  no foreign waiter, and none stays on it.
- `ForeignWaitersHoldRequired`: a foreign waiter that the run has not begun to
  decide for holds every handle the run's result requires so far. It holds in
  the configurations without late dependencies (see above).
- `ForeignPersistIntentDurable`: see above.
- `NoJoinOnClosingRun`: no call joined a run whose producer's session was
  closing.
- `ReleaseRefusalNeverFailsSharedRun` (an action property): the producer's
  release does not fail a publication that a foreign waiter waits for.
- The older invariants `ReturnedOwned`, `ReturnedHitSatisfied`,
  `NoSpuriousErrors`, `CancelOnlyOwn` and `RefusedOnlyAfterRelease` cover what
  a foreign waiter is served. A result bound to a session requires the
  session's bound handle, which is a requirement like any session resource's,
  so the decision's session-resource filter keeps a bound result from other
  sessions whether or not the exclusion came.
- `NoOrphanEdgesAtQuiescence` also requires that a run that ended holds no
  temporary attachment hold, so a leaked hold never passes quiescence even if
  `PubUnregister`'s guard were broken. `Restart` clears the hold, the binding
  and the borrowed results of every run along with its other run state.

### Configurations

The three-call configurations name a scenario as a `CONSTRAINT`, as the
declined-persistence ones do: `SharedThreeScenario` fixes the sessions and the
recipes of three calls, and `SharedEarlierScenario` also has the first call
finish before the second starts. `SharedTwoScenario` is the two-call form for
the liveness configurations. They use `CHOOSE`, so none of these declares a
symmetry. The liveness configurations list no invariants and no symmetry,
because TLC's symmetry is unsound with liveness.

| Configuration | What it covers | Outcome | States | TLC seconds |
| --- | --- | --- | ---: | ---: |
| `shared_runs` | two sessions, two calls of one class; the run decides for the foreign waiter; persistence intent on; no release | clean | 121,801 | 4 |
| `shared_runs_fail` | the run's fn and its publication's attachment may fail | clean | 220,941 | 7 |
| `shared_runs_bind` | the run binds its result to its session (`BindToSession`, handle `h1`) | clean | 691,245 | 19 |
| `shared_runs_expire` | the run's result may expire before the decision | clean | 406,211 | 13 |
| `shared_runs_attach` | an earlier entry, and the producer's release in the attachment window (`SharedEarlierScenario`) | clean | 935,677 | 35 |
| `shared_runs_borrow` | the run's resolver borrows a result that requires `h1` (`SharedEarlierScenario`) | clean | 902,464 | 34 |
| `shared_runs_hit` | an earlier entry of the class that the decision may pick over the run's result (`SharedThreeScenario`) | clean | 8,700,912 | 387 |
| `shared_runs_release` | the first session's release at any point, either session as the producer | clean | 4,192,562 | 110 |
| `shared_runs_live` | fair scheduling, one call (`SharedTwoScenario`), `EventuallyTerminal` | clean | 29,001 | 5 |
| `shared_runs_live_release` | as `shared_runs_live`, and the producer's session may be released | clean | 519,794 | 111 |
| `shared_runs_closing` | as `shared_runs_release`, and the first session begins to close before its release: its run's fn may fail, and no call of the other session joins its runs afterwards | clean | 5,170,227 | 140 |
| `shared_runs_closing_live` | as `shared_runs_live_release`, with the closing | clean | 631,595 | 143 |

Sizes are from TLC 1.7.4 with four workers on four cores of the same kind of
machine as the table above, `-Xmx8g`. A scenario with two sessions that may
both be released (`shared_runs_release`, `shared_runs_attach` with
`ReleaseSessions = AllSessions`) was measured once and not kept: it reached
30,825,204 states in 16 minutes 41 seconds and 16,753,298 states in 9 minutes
50 seconds. `shared_runs_release` releases the first session only, and either
session may be the producer, which covers both the producer's release and the
foreign waiter's own.

Mutations: each drops one rule and must violate the named property. They stop
at the first violation, so their counts vary from run to run.

| Configuration | Rule dropped | Violates | States |
| --- | --- | --- | ---: |
| `shared_runs_decide_under_producer` | the decision claims the entry for the producer's session | `ReturnedOwned` | 48,743 |
| `shared_runs_takes_failure` | a foreign waiter returns the run's failure | `ForeignFailureIsOwn` | 2,804 |
| `shared_runs_bind_keeps` | binding the run to its session does not exclude its foreign waiters | `NoForeignWaiterOnBoundRun` | 1,208 |
| `shared_runs_decide_ignores` | the decision skips the session-resource filter | `ReturnedHitSatisfied` | 279,414 |
| `shared_runs_served_no_persist` | a served foreign waiter does not apply its own persistence request | `ForeignPersistIntentDurable` | 53,462 |
| `shared_runs_attach_nohold` | the producer's release fails the attachment while a foreign waiter waits | `ReleaseRefusalNeverFailsSharedRun` | 5,129 |
| `shared_runs_join_unchecked` | a call joins a run without checking the handles its result requires | `ForeignWaitersHoldRequired` | 9,517 |
| `shared_runs_closing_joins` | a call joins a run whose producer's session is closing | `NoJoinOnClosingRun` | 1,954 |

Probes: each probe configuration defines a witness for a path of a pass
configuration and must violate it, so that the scenario of that configuration
reaches the path. A pass that never reaches its path proves nothing. They stop
at the first violation, so their counts vary too.

| Probe configuration | Path reached | States |
| --- | --- | ---: |
| `probe_shared_runs_served` | the run serves a foreign waiter its result (`ProbeNoServed`) | 26,729 |
| `probe_shared_runs_live_served` | the same, in the scenario of `shared_runs_live` (`ProbeNoServed`) | 6,271 |
| `probe_shared_runs_not_found` | the decision finds nothing because the result expired (`ProbeNoNotFound`) | 15,118 |
| `probe_shared_runs_bind_excluded` | binding excludes a foreign waiter (`ProbeNoExcluded`) | 680 |
| `probe_shared_runs_borrow_excluded` | a borrowed result excludes a foreign waiter (`ProbeNoExcluded`) | 6,221 |
| `probe_shared_runs_own_run` | a foreign waiter runs the call itself and completes (`ProbeNoOwnRun`) | 175,050 |
| `probe_shared_runs_producer_left` | the fn returns after the producer's own call left, a foreign waiter still waiting (`ProbeNoFnCompleteAfterProducerLeft`) | 1,409 |
| `probe_shared_runs_publish_after_release` | the run publishes while its producer's session is released, a foreign waiter still waiting (`ProbeNoPublishAfterProducerRelease`) | 19,048 |
| `probe_shared_runs_served_during_cleanup` | a foreign waiter is served while the run still holds its operation on the released producer's session (`ProbeNoServedDuringCleanup`) | 744,414 |
| `probe_shared_runs_hit` | the decision picks an earlier entry, not the run's result (`ProbeNoHitDecision`) | 58,575 |
| `probe_shared_runs_attach_held` | the refused attachment claim is held by the run's temporary hold (`ProbeNoAttachHeld`) | 5,345 |
| `probe_shared_runs_closing_served` | the run still serves a foreign waiter while its producer's session is closing (`ProbeNoServedWhileClosing`) | 585,403 |
| `probe_shared_runs_closing_own_run` | the closing failed the run, and a foreign waiter ran the call itself and completed (`ProbeNoOwnRunAfterClosingFail`) | 1,744,773 |
