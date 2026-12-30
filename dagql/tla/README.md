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
# every configuration that takes seconds, from all the specs (~3 minutes):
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
`-tlc` gives TLC's verdicts and state counts. `-maxmem` is a soft limit, not a
cap: with it set to 4000, `shared_claims` without its `CONSTRAINT` still went
past 10 GiB.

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
pinned TLC through `tla-check one`: the `snapshot_prefetch*` rows on 8
cores on 2026-12-20, after `PrefetchHoldStored` was added, and the
others on a 16-core machine on 2026-10-28. Every run ended with its
expected outcome. A mutation's count is where TLC stopped at the
violation; it varies a little from run to run. This section's state
counts are from before `seen` was limited to probe runs
(`RecordProbes`), so the clean configurations' counts are larger than
the current ones in [The full suite on the current
model](#the-full-suite-on-the-current-model).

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

TLC did not run `snapshot_prefetch_apart` again after `PrefetchHoldStored`
was added, so its row gives no count, depth or time.
[The full suite on the current model](#the-full-suite-on-the-current-model)
has tlx's count.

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

> The counts in the older tables, in the sections before [The run
> lifecycle](#the-run-lifecycle), are from earlier models. They predate the
> run in the model, and some also predate limiting `seen` to probe runs
> (`RecordProbes`) or modeling a lazy callback's exit only where a release
> can see it (`exitingLazy`), so a count can be higher or lower today. The
> current counts are in [The full suite on the current
> model](#the-full-suite-on-the-current-model).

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
each such call on its stored entry, and sends it in bundles with the entry. A
merging engine then teaches the call onto the entry
(`teachCallIdentityLocked`, `dagql/cache_value_merge.go`). The model needs
no new action for it. Here is how each part maps onto what is modelled:

- **Teaching.** It merges the call into the entry's equivalence class
  through `teachGraphLocked`, inside the merge's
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
  a merge's guards, including
  `TestCallRecordOnAnExpiredRowLeavesTheEnginesValueAlone` and
  `TestCallRecordExpiredCallIsNotTaughtOnAValueTheEngineKept`.
- **Kept calls.** They are data on a Cloud entry, in the Cloud's own store.
  They own nothing, and change no ownership, retention or restart state the
  model tracks.
- **Call inputs.** An input entry a bundle adds for a call travels as a
  root. Each root targets its own current entry independently, as two
  `MergeLive` steps do.
- **Out of scope.** How a span says a call's identity, and the bundle's new
  version, are encoding questions, outside the model.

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

- A run holds an operation on its producer's session from `CreateOc` until
  `endRun` (below), so that session's cleanup waits for the run. A released
  session starts no run (`CreateOcRefused`). Refusing is a forward step of the
  calling invocation, so it sits in `WaiterProgress` with the other steps that
  fairness requires. `liveness_release` checks it: without that one line in
  `WaiterProgress`, TLC reports an `EventuallyTerminal` violation in which two
  invocations stay in `join` for ever, because their session is released and
  `CreateOcRefused` is their only enabled step.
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
- `endRun` wakes the waiters (it closes `waitCh`) and ends the run's
  operation, in one of two orders. If the producer's session was released,
  `waitCh` closes first and the operation ends after, because ending it can
  start the session's cleanup. Otherwise the operation ends first.
- The mutation constant `DelegatedReleaseOnly` became `AbandonKeepsLeases`:
  a run that publishes nothing never releases its leases.

Some steps of the code are one step in the model:

- `FnComplete` also makes `runCall`'s decision to publish. A fn that is
  running has a waiter (the last waiter to leave cancels it), so a success is
  always published. A waiter that leaves in the gap leaves the fn running or
  the publication under way just as well.
- `PubUnregister` also sets `published`. There is no foreign waiter yet for
  the run to decide for between the two.
- `endRun` has no step of its own. The step that ends the run's work does it
  too: `FnComplete`'s error arms, `FnWindDown`, or the last step of the
  publication (`PubUnregister`, `RunPublished` or `RunReleaseHold`). The model
  keeps the operation apart from `waitCh` in one case only: the producer's
  session was released, and under `ModelSharedRuns` a waiter is left.
  `RunFinishOp` then ends the operation.
- `WaiterClaim` claims the session edge and also does `waiters--`, which the
  code does in a second critical section, under `callsMu`.

Folding `endRun` into the step before it adds no behavior, and loses little:

- No action needs `waitCh` still open, so whatever could happen between the
  two can happen after `endRun`.
- A release that marks the producer's session between them can mark just
  before the step instead, because the step reads nothing that the mark
  changes.
- With the session released, a waiter of the producer's session holds an
  operation of its own until it has left, so the session's cleanup cannot
  start before then, whichever of `waitCh` and the run's operation ends first.
  A foreign waiter holds none on that session, so with `ModelSharedRuns` the
  two stay apart while a waiter is left. With no waiter left, nobody observes
  `waitCh`.
- A canceled run has no waiter left and is out of the index, and between the
  release of its leases and `endRun`, `runCall` takes no lock and touches no
  result. The window in which the executor can still issue nested calls is the
  one `FnWindDown` closes, and `SpawnNested` still admits a call while the
  executor is `canceled`. A run that keeps its leases (`orphaned_lease`) is
  still caught, because `SharedLeaseReleasedWhenRetired` is checked in the
  step that ends the run.

In `WaiterClaim`, decrementing right after the claim is one of the orders the
two critical sections allow, so the one step reaches nothing they do not. In
the other orders, a waiter that has claimed is still counted while other
waiters act, which changes only which waiter is last and drops the hold.

**What the model gives up.** The merged steps skip a few orderings, and no
current check fails in them:

- A waiter that claimed before a release cannot be the last to leave after a
  waiter that the release refused. `release_claim_race` reaches 32 such
  settled states only with the two steps apart.
- A run of the same call and session cannot start before the older run has
  ended, so a release never finds the older run still holding the session
  after the newer one finished. `attach_error_restart` reaches 288 such settled
  states only with `endRun` as its own step.
- With the session released and no foreign waiter possible, the model does not
  reach the state in which every waiter is gone and only the run's operation
  still holds the session.

The two counts compare every reachable state of the models with and without
these two merges, symmetry and liveness off, on six small configurations,
leaving out the states inside a merged step. The merged model reached nothing
that the other does not, and it missed none in the other four (`attach_error`,
`drain_orphan`, `shared_runs_fail` and `shared_runs_live_release`).

One state difference is removed rather than a step. `PubUnregister` sets
`runReleases` only when the handoff hold is still held, and `RunReleaseHold`
clears it. A hold that is already released leaves the run nothing to release,
so whether the last waiter left just before or just after `PubUnregister` made
no observable difference, yet it kept the two runs apart for the rest of the
trace. `TypeOK` checks that `runReleases` implies a held hold.

### Why the state counts grew

The model has more reachable states because the run is a thread of its own. A
publication can now run with no waiter left, so the states of the
publication, of the run's end and of each waiter's departure combine. Before
the merges of the run's end, `liveness` had 3,351 states with waiter
cancellation switched off (a measurement, not a configuration) and 36,769
with it, so most of the growth was waiters leaving while the run goes on.
Restricting a leaving waiter to the start and the end of a publication, which
its departure does not otherwise affect, changes no count: it only removes
transitions. With the merges above, the configurations that make calls still
have more states than on the model before the run lifecycle: typically about
twice as many, and up to 4.4 times (`persist_decline_restart` went from
114,269 to 499,899). Most lazy-evaluation ones have fewer states than before,
but `lazy` and `lazy_parts_delegate` have 1.5 to 2 times as many. The four
narrowed configurations are left out of this comparison.

### The full suite on the current model

The tla-check module's `expectedOutcome` map has 148 configurations. On tlx
0.3.3, all 148 gave their expected outcome. The runs were on AMD Ryzen 9 9955HX
machines. The configurations in `Quick` ran one at a time with one
worker on 2 shared CPUs, and each of the others had 4 shared CPUs. Shared
cores make the times rough. A configuration that must fail stops at its first
violation, so its count is where tlx stopped and can vary from run to run.

Like TLC, tlx recognizes a state by a 64-bit fingerprint, and it skips a new
state whose fingerprint it has already seen. With n distinct states, the
expected number of such skips is about n²/2^65. For every configuration that
passed, that gives a chance below 0.1% that a state was skipped. tlx prints
higher values because its formula also counts repeated visits to the same
state.

| Configuration | Expected outcome | Distinct states | Wall seconds |
| --- | --- | ---: | ---: |
| `snapshot_import` | clean | 478,905 | 11.3 |
| `snapshot_export` | clean | 2,168,363 | 11.7 |
| `snapshot_download` | clean | 1,116,045 | 5.8 |
| `snapshot_download_droppin` | violates `JoinedBlobPresent` | 116 | 0.6 |
| `snapshot_download_leaveearly` | violates `ApplyHasBytes` | 941 | 0.5 |
| `snapshot_download_ownretry` | violates `NoOwnRetry` | 469 | 0.4 |
| `snapshot_download_aheadreuse` | violates `ReuseBeforeBytes` | 44,929 | 1.4 |
| `snapshot_download_window` | clean | 857,223 | 5.1 |
| `snapshot_download_window_keepahead` | violates `CleanupComplete` | 72 | 0.6 |
| `snapshot_apart` | clean | 170,309 | 4.0 |
| `snapshot_apart_window` | clean | 39,285 | 1.8 |
| `snapshot_apart_export` | clean | 173,580 | 4.0 |
| `snapshot_apart_keeplater` | violates `CleanupComplete` | 930 | 0.6 |
| `snapshot_apart_nolock` | violates `ChainApplyExclusive` | 26,998 | 0.8 |
| `snapshot_apart_skipreuse` | violates `ReuseBeforeBytes` | 61,572 | 1.8 |
| `snapshot_prefetch` | clean | 2,708,333 | 12.5 |
| `snapshot_prefetch_apart` | clean | 8,204,663 | 34.8 |
| `snapshot_prefetch_leaveearly` | violates `PrefetchHeldPresent` | 703 | 0.3 |
| `snapshot_prefetch_keptgone` | violates `AheadRefTracked` | 181,473 | 3.1 |
| `snapshot_prefetch_closedropped` | violates `PrefetchClosed` | 230,179 | 3.8 |
| `snapshot_prefetch_await_underlock` | violates `AwaitHoldsNoLock` | 2,239 | 0.3 |
| `snapshot_prefetch_await_liveness` | clean | 986,375 | 14.7 |
| `snapshot_prefetch_await_ignoresindex` | violates `AwaitEnds` | 305,391 | 4.5 |
| `snapshot_prefetch_await_nogiveup` | violates `AwaitEnds` | 312,909 | 4.5 |
| `release_prune` | clean | 105,300,536 | 707.0 |
| `liveness` | clean | 10,031 | 2.1 |
| `liveness_release` | clean | 142,008 | 6.0 |
| `lazy` | clean | 2,566,479 | 13.8 |
| `lazy_liveness` | clean | 2,987 | 0.9 |
| `lazy_stale_cancel` | clean | 11,659 | 0.5 |
| `lazy_import` | clean | 41,968,232 | 226.0 |
| `persist` | clean | 16,882,194 | 76.0 |
| `persist_liveness` | clean | 3,547,629 | 41.7 |
| `flush_roundtrip` | clean | 147,830 | 3.6 |
| `orphan_edges` | clean | 708 | 0.2 |
| `release_claim_race` | clean | 139,536 | 2.6 |
| `drain_orphan` | clean | 43,709 | 1.4 |
| `rollback` | clean | 79,141,278 | 315.0 |
| `rollback_decode` | clean | 142,082,314 | 613.0 |
| `lost_cancel` | clean | 63 | 0.1 |
| `attach_error` | clean | 12,753 | 1.6 |
| `attach_error_adoption` | clean | 61,525,457 | 283.0 |
| `attach_error_restart` | clean | 69,668 | 2.0 |
| `flush_closure` | clean | 467,382 | 8.9 |
| `release_inflight` | clean | 139,536 | 8.3 |
| `drain_nested_call` | clean | 43,709 | 5.1 |
| `flush_inflight` | clean | 435,536 | 6.9 |
| `flush_drained` | clean | 124,760 | 2.7 |
| `lazy_release` | clean | 2,820 | 0.9 |
| `release_wait` | clean | 708 | 0.2 |
| `orphaned_lease` | violates `SharedLeaseReleasedWhenRetired` | 176 | 0.3 |
| `lazy_parts` | clean | 1,545,963 | 12.4 |
| `lazy_parts_prereq` | clean | 3,319,371 | 22.4 |
| `lazy_parts_liveness` | clean | 60,059 | 7.3 |
| `lazy_parts_delegate` | clean | 15,498,167 | 113.0 |
| `lazy_parts_release` | clean | 353,648 | 15.4 |
| `container_part_restart` | clean | 49,792,174 | 416.0 |
| `container_sweep_restart` | clean | 968,467 | 29.9 |
| `container_joint_restore` | clean | 14,422,154 | 127.0 |
| `decode_cancel` | clean | 3,260,977 | 13.3 |
| `decode_cancel_liveness` | clean | 3,260,977 | 37.2 |
| `resources` | clean | 65,042,726 | 416.0 |
| `resources_restart` | clean | 62,604,726 | 288.0 |
| `resources_latedep` | clean | 9,182,662 | 36.5 |
| `resources_requirement_growth` | clean | 15,790,553 | 97.0 |
| `resources_latedep_recheck` | clean | 84,942,329 | 553.0 |
| `resources_latedep_cascade` | clean | 25,388,858 | 129.0 |
| `attach_release_reader` | clean | 76,612,986 | 116.0 |
| `recipe_adopt` | clean | 6,669,040 | 33.3 |
| `recipe_adopt_filter` | clean | 378,979 | 6.4 |
| `recipe_adopt_liveness` | clean | 74,833 | 5.1 |
| `recipe_expiry` | clean | 26,440,952 | 156.0 |
| `recipe_expiry_deps` | clean | 1,313,829 | 8.2 |
| `recipe_expiry_restart` | clean | 226,362 | 3.7 |
| `recipe_merge` | clean | 4,352,370 | 77.0 |
| `recipe_merge_taught` | clean | 6,213,742 | 83.0 |
| `shared_claims` | clean | 7,865,862 | 44.8 |
| `shared_claims_prune` | clean | 16,253,577 | 89.0 |
| `shared_claims_resources` | clean | 94,645,089 | 524.0 |
| `shared_claims_stale_edge` | violates `OwnershipExact` | 5,892 | 0.6 |
| `shared_claims_prune_stale_edge` | violates `OwnershipExact` | 10,137 | 0.7 |
| `persist_decline_live` | clean | 14,899,960 | 78.0 |
| `persist_decline_expiry` | clean | 28,311,680 | 154.0 |
| `persist_decline_restart` | clean | 499,899 | 10.6 |
| `persist_decline_hitguard` | violates `DeclinedNeverPersisted` | 20,170 | 0.7 |
| `persist_decline_adopt` | violates `DeclinedNeverPersisted` | 469,797 | 3.2 |
| `persist_decline_retire` | violates `DeclinedNeverPersisted` | 450,079 | 3.1 |
| `persist_decline_flush` | violates `DeclinedNeverPersisted` | 59,122 | 1.7 |
| `shared_runs` | clean | 77,295 | 2.6 |
| `shared_runs_fail` | clean | 136,543 | 4.2 |
| `shared_runs_bind` | clean | 429,543 | 11.1 |
| `shared_runs_expire` | clean | 248,543 | 7.5 |
| `shared_runs_hit` | clean | 4,177,638 | 37.6 |
| `shared_runs_attach` | clean | 623,289 | 5.4 |
| `shared_runs_borrow` | clean | 571,457 | 15.1 |
| `shared_runs_release` | clean | 2,640,344 | 17.5 |
| `shared_runs_live` | clean | 18,819 | 3.3 |
| `shared_runs_live_release` | clean | 343,280 | 15.2 |
| `shared_runs_closing` | clean | 3,239,299 | 20.8 |
| `shared_runs_closing_live` | clean | 418,637 | 16.8 |
| `shared_runs_closing_joins` | violates `NoJoinOnClosingRun` | 2,342 | 0.4 |
| `probe_shared_runs_closing_served` | violates `ProbeNoServedWhileClosing` | 379,839 | 7.8 |
| `probe_shared_runs_closing_own_run` | violates `ProbeNoOwnRunAfterClosingFail` | 926,733 | 18.1 |
| `shared_runs_decide_under_producer` | violates `ReturnedOwned` | 37,735 | 1.1 |
| `shared_runs_takes_failure` | violates `ForeignFailureIsOwn` | 1,643 | 0.4 |
| `shared_runs_bind_keeps` | violates `NoForeignWaiterOnBoundRun` | 1,357 | 0.4 |
| `shared_runs_decide_ignores` | violates `ReturnedHitSatisfied` | 225,126 | 2.7 |
| `shared_runs_served_no_persist` | violates `ForeignPersistIntentDurable` | 39,770 | 2.0 |
| `shared_runs_attach_nohold` | violates `ReleaseRefusalNeverFailsSharedRun` | 5,034 | 1.1 |
| `shared_runs_join_unchecked` | violates `ForeignWaitersHoldRequired` | 5,756 | 0.8 |
| `probe_shared_runs_served` | violates `ProbeNoServed` | 23,766 | 1.4 |
| `probe_shared_runs_live_served` | violates `ProbeNoServed` | 6,610 | 0.8 |
| `probe_shared_runs_hit` | violates `ProbeNoHitDecision` | 59,881 | 2.5 |
| `probe_shared_runs_not_found` | violates `ProbeNoNotFound` | 19,504 | 1.1 |
| `probe_shared_runs_attach_held` | violates `ProbeNoAttachHeld` | 5,034 | 0.6 |
| `probe_shared_runs_bind_excluded` | violates `ProbeNoExcluded` | 1,357 | 0.3 |
| `probe_shared_runs_borrow_excluded` | violates `ProbeNoExcluded` | 5,737 | 0.9 |
| `probe_shared_runs_own_run` | violates `ProbeNoOwnRun` | 90,157 | 2.8 |
| `probe_shared_runs_producer_left` | violates `ProbeNoFnCompleteAfterProducerLeft` | 1,214 | 0.4 |
| `probe_shared_runs_publish_after_release` | violates `ProbeNoPublishAfterProducerRelease` | 24,762 | 1.2 |
| `probe_shared_runs_served_during_cleanup` | violates `ProbeNoServedDuringCleanup` | 653,180 | 12.6 |
| `part_sources_merge` | clean | 45,176 | 2.6 |
| `part_sources_import` | clean | 19,991,666 | 372.0 |
| `part_sources_late_offer_over_native` | violates `OnePartWriter` | 38,115 | 3.0 |
| `part_sources_not_sticky` | clean | 47,860 | 2.5 |
| `part_sources_imported_predicate` | violates `ManagedOnlyWithSource` | 1,085 | 0.3 |
| `probe_part_sources_armed_native` | violates `ProbeArmedCloudNative` | 834 | 0.3 |
| `probe_part_sources_late_offer` | violates `ProbeLateOfferInstalled` | 11,443 | 1.5 |
| `probe_part_sources_shell` | violates `ProbeShellAcquired` | 528 | 0.4 |
| `probe_part_sources_armed_managed` | violates `ProbeArmedWithOfferManaged` | 5,688 | 1.2 |
| `part_sources_running_guard_off` | violates `NativeRunStaysNative` | 21,389 | 2.0 |
| `part_sources_tryacquire_guard_only_off` | clean | 19,991,666 | 383.0 |
| `mixed_keeps` | clean | 3,624,675 | 42.8 |
| `mixed_keeps_circle` | clean | 20,907,783 | 339.0 |
| `mixed_keeps_expiry` | clean | 15,053,388 | 234.0 |
| `mixed_closing` | clean | 31,355,238 | 211.0 |
| `mixed_closing_above` | clean | 56,559,286 | 475.0 |
| `mixed_closing_restart` | clean | 1,177,894 | 8.3 |
| `mixed_restart` | clean | 3,744,519 | 31.1 |
| `mixed_keeps_no_circle_check` | violates `NoOwnerCircle` | 22,474 | 1.9 |
| `mixed_keeps_no_give_way` | violates `NoOwnerCircle` | 400,295 | 14.1 |
| `mixed_keeps_keeper_holds` | violates `OwnershipExact` | 22,546 | 2.0 |
| `mixed_closing_not_above` | violates `RequiredExact` | 355,795 | 8.8 |
| `mixed_closing_retains` | violates `ClosedNotRetained` | 39,276 | 1.9 |
| `mixed_closing_forgotten` | violates `ClosedNeverServedAfterRestart` | 2,883 | 0.5 |
| `mixed_closing_claim_no_handle` | violates `HolderHasHandle` | 216,421 | 5.6 |
| `probe_mixed_keeps_give_way` | violates `NoKeepGivesWayAndCollects` | 2,319,037 | 54.5 |
| `probe_mixed_keeps_expiry_replaced` | violates `NoKeeperReplaced` | 586,302 | 25.0 |

Every configuration finishes within the 20-minute budget above.

`Quick` runs the 95 configurations of `CacheLifecycle` and `SnapshotChain`
that take at most 20 seconds on one dedicated core, and the 7 of
`ClientLifecycle`. On four dedicated CPUs with nothing cached, it took 2
minutes 20 seconds and about 1.7 GiB of memory.

## Shared runs

A call that misses and finds no run of its own session can join a run of
another session when the two are the same call or in one equivalence class
(`cache_shared_runs.go`). The joining call is a **foreign waiter**. The model
describes this under the constant `ModelSharedRuns`, which every
configuration sets. It is `FALSE` in all the older ones, where the new record
fields have one fixed inert value, so it adds no state to them.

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

### `endRun` with foreign waiters

`endRun` is part of the run's last step when foreign waiters are left too. A
foreign waiter's operation is in its own session, so when only foreign waiters
are left and the producer's session is live, that step can bring the producer's
operation count to zero, and a release that marks the session afterwards
starts its cleanup at once. A release that marks it before the step leaves
`RunFinishOp` to end the operation after `waitCh` closed, so a foreign waiter
can still be served while the cleanup is held back
(`probe_shared_runs_served_during_cleanup` reaches that).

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

| Configuration | What it covers | Outcome | States |
| --- | --- | --- | ---: |
| `shared_runs` | two sessions, two calls of one class; the run decides for the foreign waiter; persistence intent on; no release | clean | 77,295 |
| `shared_runs_fail` | the run's fn and its publication's attachment may fail | clean | 136,543 |
| `shared_runs_bind` | the run binds its result to its session (`BindToSession`, handle `h1`) | clean | 429,543 |
| `shared_runs_expire` | the run's result may expire before the decision | clean | 248,543 |
| `shared_runs_attach` | an earlier entry, and the producer's release in the attachment window (`SharedEarlierScenario`) | clean | 623,289 |
| `shared_runs_borrow` | the run's resolver borrows a result that requires `h1` (`SharedEarlierScenario`) | clean | 571,457 |
| `shared_runs_hit` | an earlier entry of the class that the decision may pick over the run's result (`SharedThreeScenario`) | clean | 4,177,638 |
| `shared_runs_release` | the first session's release at any point, either session as the producer | clean | 2,640,344 |
| `shared_runs_live` | fair scheduling, one call (`SharedTwoScenario`), `EventuallyTerminal` | clean | 18,819 |
| `shared_runs_live_release` | as `shared_runs_live`, and the producer's session may be released | clean | 343,280 |
| `shared_runs_closing` | as `shared_runs_release`, and the first session begins to close before its release: its run's fn may fail, and no call of the other session joins its runs afterwards | clean | 3,239,299 |
| `shared_runs_closing_live` | as `shared_runs_live_release`, with the closing | clean | 418,637 |

Sizes are tlx's distinct states, and [The full suite on the current
model](#the-full-suite-on-the-current-model) has each configuration's time. A
scenario with two sessions that may both be released (`shared_runs_release`,
`shared_runs_attach` with `ReleaseSessions = AllSessions`) was measured once
with TLC and not kept: it reached 30,825,204 and 16,753,298 states.
`shared_runs_release` releases the first session only, and either session may
be the producer, which covers both the producer's release and the foreign
waiter's own.

Mutations: each drops one rule and must violate the named property. They stop
at the first violation, so their counts vary from run to run.

| Configuration | Rule dropped | Violates | States |
| --- | --- | --- | ---: |
| `shared_runs_decide_under_producer` | the decision claims the entry for the producer's session | `ReturnedOwned` | 37,735 |
| `shared_runs_takes_failure` | a foreign waiter returns the run's failure | `ForeignFailureIsOwn` | 1,643 |
| `shared_runs_bind_keeps` | binding the run to its session does not exclude its foreign waiters | `NoForeignWaiterOnBoundRun` | 1,357 |
| `shared_runs_decide_ignores` | the decision skips the session-resource filter | `ReturnedHitSatisfied` | 225,126 |
| `shared_runs_served_no_persist` | a served foreign waiter does not apply its own persistence request | `ForeignPersistIntentDurable` | 39,770 |
| `shared_runs_attach_nohold` | the producer's release fails the attachment while a foreign waiter waits | `ReleaseRefusalNeverFailsSharedRun` | 5,034 |
| `shared_runs_join_unchecked` | a call joins a run without checking the handles its result requires | `ForeignWaitersHoldRequired` | 5,756 |
| `shared_runs_closing_joins` | a call joins a run whose producer's session is closing | `NoJoinOnClosingRun` | 2,342 |

Probes: each probe configuration defines a witness for a path of a pass
configuration and must violate it, so that the scenario of that configuration
reaches the path. A pass that never reaches its path proves nothing. They stop
at the first violation, so their counts vary too.

| Probe configuration | Path reached | States |
| --- | --- | ---: |
| `probe_shared_runs_served` | the run serves a foreign waiter its result (`ProbeNoServed`) | 23,766 |
| `probe_shared_runs_live_served` | the same, in the scenario of `shared_runs_live` (`ProbeNoServed`) | 6,610 |
| `probe_shared_runs_not_found` | the decision finds nothing because the result expired (`ProbeNoNotFound`) | 19,504 |
| `probe_shared_runs_bind_excluded` | binding excludes a foreign waiter (`ProbeNoExcluded`) | 1,357 |
| `probe_shared_runs_borrow_excluded` | a borrowed result excludes a foreign waiter (`ProbeNoExcluded`) | 5,737 |
| `probe_shared_runs_own_run` | a foreign waiter runs the call itself and completes (`ProbeNoOwnRun`) | 90,157 |
| `probe_shared_runs_producer_left` | the fn returns after the producer's own call left, a foreign waiter still waiting (`ProbeNoFnCompleteAfterProducerLeft`) | 1,214 |
| `probe_shared_runs_publish_after_release` | the run publishes while its producer's session is released, a foreign waiter still waiting (`ProbeNoPublishAfterProducerRelease`) | 24,762 |
| `probe_shared_runs_served_during_cleanup` | a foreign waiter is served while the run still holds its operation on the released producer's session (`ProbeNoServedDuringCleanup`) | 653,180 |
| `probe_shared_runs_hit` | the decision picks an earlier entry, not the run's result (`ProbeNoHitDecision`) | 59,881 |
| `probe_shared_runs_attach_held` | the refused attachment claim is held by the run's temporary hold (`ProbeNoAttachHeld`) | 5,034 |
| `probe_shared_runs_closing_served` | the run still serves a foreign waiter while its producer's session is closing (`ProbeNoServedWhileClosing`) | 379,839 |
| `probe_shared_runs_closing_own_run` | the closing failed the run, and a foreign waiter ran the call itself and completed (`ProbeNoOwnRunAfterClosingFail`) | 926,733 |

## Mixed runs

A step can be run again, or an entry can take another entry's run, so the parts
of one entry can come from more than one run. The code has two rules for that.
An entry that takes parts from another keeps the other
(`cache_run_adoption.go`, `cache_row_holds.go`), and an entry whose parts come
from more than one run closes to new sessions (`cache_mixed_run.go`).

The model has both under the constant `ModelMixedRuns`, which a mixed-run
configuration turns on with `ModelMixedRuns <- MixedRunsOn`. It is `FALSE` in
every other configuration, where the five new result fields (`keeps`,
`closed`, `dropEdge`, `run` and `closedTruth`) each have one fixed value, so
they add no state. `MixedKeeping <- GuardOff` leaves out the keeps, for a
configuration about closing alone, and `MixedClosing <- GuardOff` leaves out
the closing, for one about keeps alone.

### What the actions stand for

- `TakeRun(u, s)` stands for `adoptRunsLocked` and `keepRowLocked`. `u`, which
  hasn't run, takes the run of `s`, an entry of an equivalent call, and keeps
  `s`. `s` must be attached and unexpired (`servesRunLocked`), require no
  handle that `u` doesn't, and not own `u` (`mayKeepLocked`). Where `s` hasn't
  run its step, the action also stands for that run.
- A keep is one ownership unit, so `OwnershipExact` counts keepers. A collected
  entry releases what it keeps (`dropRowHoldsLocked`, the model's `Cascade`),
  and so does an expired entry that is replaced in place
  (`PubReplaceInPlace`).
- A dependency that closes a circle of owners through a keep releases the keep
  in the same step, and collects what that leaves unowned (`giveWayLocked`).
  The model does so when a publication attaches a dependency
  (`PubAttachAddDep`) and when a late one is added (`AddDepLate`).
- `CloseMixed(r)` stands for `closeMixedLocked`. It adds the mixed handle of `r`,
  which no session can bind, to what `r` and every result computed from it
  require, takes them out of the recipe index, and gives the handle to every
  session with a claim on any of them.
- `FinishClosing(r)` stands for `finishClosing`, which removes the retention
  edges of the closed results after `closeMixedLocked` has unlocked, one at a
  time. A flush can come in between.
- A waiter's claim and a publication's attachment claim give their session the
  mixed handles that the claimed result requires (`giveMixedHandles`), because
  a result can close while a caller waits for it. Lookups and loads of a value
  give no handle, because they check the handles first. Loads of only a call
  (`ResultCallByResultID`, `RecipeIDByResultID`, `resultCallRefByResultID`)
  claim the result without checking the handles, and give no handle and no value.
- A result that requires a mixed handle gets no retention edge
  (`mayRetainLocked`).
- A flush saves that a result is closed (`savedBoundSession`) and each entry's
  run, the one `capturedRunLocked` names, and a restart restores both. It closes
  the result again, so it and everything computed from it require its handle. A
  flush doesn't save keeps, so a result that only a keep holds isn't saved.

### What the model leaves out

- Taint, and the binding of a session to what it computes over a mixed run
  (`bindOverMixed`).
- A closing together with expiry or late dependencies, so every configuration
  with closings keeps `AllowExpire` and `ModelLateDeps` `FALSE`. With either
  one, a result that already has a retention edge can come to require a mixed
  handle. For an entry replaced in place, the code drops the inherited edge in
  `bindOverMixed`, which the model doesn't have. For a late dependency on a
  closed result, the code keeps the parent's edge, so `ClosedNotRetained`
  doesn't hold there. No other session is served the parent, and a prune takes
  it.
- Loads of only a call. The model has only loads that check the handles.
- Merges, offers and part installs as causes: in the code they are why a run is
  taken or an entry closes, and in the model `TakeRun` and `CloseMixed` happen
  at any time that their conditions allow.
- Lazy evaluation in the same configuration. `ModelMixedRuns` requires
  `ModelLazy`, `ModelMerge` and `ModelOffers` to be `FALSE`.
- The value name (V) that an entry takes over with another's run, the joining
  of their classes (`adoptRunLocked`), and the choice of the source of each
  part.
- Overlapping calls, in the configurations that name `CallsDontOverlap` or a
  scenario built on it. There a call starts only once every earlier one has
  finished, and only the last may be canceled.

### Properties

- `NoOwnerCircle`: no result owns itself through dependencies and keeps, which
  would keep it from ever being collected.
- `OwnershipExact` and `RequiredExact`, the older invariants, count keepers and
  mixed handles too.
- `ClosedNotRetained`: a result that requires a mixed handle has no retention
  edge. Two are excused: one that `finishClosing` has still to remove, and after
  a restart one that the flush saved as persisted while the result, or one it is
  computed from, was closed.
- `ClosedNotCurrent`: a closed result is not in the recipe index.
- `ClosedNeverServedAfterRestart`: after a restart no session is handed a result
  that was closed before it, nor one computed from such a result.
- `HolderHasHandle`: a live session that was handed a result holds every mixed
  handle that the result requires, so it can load the result by its ID.
- `NoReplaceUnderUser` (an action property): no entry is replaced in place while
  something uses it, a keeper included.

### Configurations

Sizes are tlx's distinct states, and [The full suite on the current
model](#the-full-suite-on-the-current-model) has each configuration's time.

| Configuration | What it covers | Outcome | States |
| --- | --- | --- | ---: |
| `mixed_keeps` | keeps alone: one session, two calls of one class and one of another, late dependencies, release and prune | clean | 3,624,675 |
| `mixed_keeps_circle` | two sessions and a fourth call (`KeepsCircleScenario`): a keep gives way and leaves what it kept unowned | clean | 20,907,783 |
| `mixed_keeps_expiry` | keeps and expiry (`KeepsExpiryScenario`): an expired keeper that nothing uses is replaced in place | clean | 15,053,388 |
| `mixed_closing` | closing alone: two sessions, two calls, persistable requests and prune | clean | 31,355,238 |
| `mixed_closing_above` | a third invocation, so that one session can hit a result while what it is computed from closes | clean | 56,559,286 |
| `mixed_closing_restart` | a flush between a closing and `finishClosing`, then a restart | clean | 1,177,894 |
| `mixed_restart` | keeps, closings and a restart together: one session, two calls of one class | clean | 3,744,519 |

Three of these are narrower than their questions, because the wider form did not
finish in 10 minutes:

- `mixed_closing_above` has the first call finish before the others start, and
  the others are of the other call (`ClosingAboveScenario`). So it misses a
  closing while the first call is still attaching or unclaimed, which
  `mixed_closing` checks, and later calls of the first one's recipe.
- `mixed_keeps_expiry` makes its first two calls in one session and the third
  in the other, all three from the class of two calls (`KeepsExpiryScenario`), and
  releases the first session only. Its calls don't overlap, and it has no prune.
- `mixed_keeps_circle` fixes the sessions and the classes of its four calls
  (`KeepsCircleScenario`).

Mutations: each drops one rule and must violate the named property. They stop at
the first violation, so their counts vary from run to run.

| Configuration | Rule dropped | Violates | States |
| --- | --- | --- | ---: |
| `mixed_keeps_no_circle_check` | `TakeRun` takes a run from a result that owns the taker | `NoOwnerCircle` | 22,474 |
| `mixed_keeps_no_give_way` | a keep stays when a dependency closes a circle of owners through it | `NoOwnerCircle` | 400,295 |
| `mixed_keeps_keeper_holds` | a collected keeper doesn't release what it keeps | `OwnershipExact` | 22,546 |
| `mixed_closing_not_above` | a closing skips the results computed from the closed one | `RequiredExact` | 355,795 |
| `mixed_closing_retains` | a result that requires a mixed handle gets a retention edge | `ClosedNotRetained` | 39,276 |
| `mixed_closing_forgotten` | a restart forgets that a saved result was closed | `ClosedNeverServedAfterRestart` | 2,883 |
| `mixed_closing_claim_no_handle` | a waiter's or an attachment's claim gives its session no handle | `HolderHasHandle` | 216,421 |

Probes: each must violate its property, which shows that the scenario of a pass
configuration reaches the path.

| Probe configuration | Path reached | States |
| --- | --- | ---: |
| `probe_mixed_keeps_give_way` | a keep gives way and what it kept is collected, in `mixed_keeps_circle` | 2,319,037 |
| `probe_mixed_keeps_expiry_replaced` | an entry that keeps another is replaced in place, in `mixed_keeps_expiry` | 586,302 |

`mixed_restart` was also checked once, with the probe option of `tla-check
one`, to reach two states that no configuration keeps a probe for: after a
restart, an entry that took a run from an entry that wasn't saved, and an open
result that keeps a closed one.
