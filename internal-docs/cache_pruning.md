# DagQL Cache Pruning And Retention

This document describes the current pruning and retention model for the `dagql`
cache.

The source of truth is the code, mainly:

- `dagql/cache.go`
- `dagql/cache_prune.go`
- `dagql/cache_egraph.go`
- `engine/server/gc.go`
- `engine/server/server.go`
- `engine/server/session.go`
- `engine/config/config.go`
- `cmd/engine/metrics.go`
- `core/schema/coremod.go`
- `engine/snapshots/persistent_metadata.go`

This doc is about:

- what keeps results alive
- what makes a result prunable
- how the prune algorithm works today
- how disk-size and structural-memory accounting differ
- how pruning hands actual snapshot cleanup off to containerd

## The Core Mental Model

The live cache is a DAG of materialized results.

Each `sharedResult` may depend on other `sharedResult`s through exact dependency
edges in `sharedResult.deps`.

Conceptually, retention works like graph reachability:

- if a result is reachable from one of the current retention roots, it stays
  alive
- if it is no longer reachable from any retention root, it is collected

The implementation does not literally maintain one explicit synthetic root node.
Instead, it maintains explicit classes of ownership edges, and
`incomingOwnershipCount` is the compact runtime summary of whether a result is
still retained.

Still, the "can I reach this from a root?" mental model is the right one.

## Important Separation: Equivalence Is Not Retention

The cache's e-graph tells us about equivalence and lookup reuse.
It does **not** by itself retain results.

Retention comes from explicit ownership edges:

- session ownership
- persisted edges
- exact dependency edges between results

This distinction matters a lot.

Examples of things that are **not** retention edges:

- term membership
- output eq-class membership
- digest equivalence
- result/digest indexes

A result may be equivalent to another result and still be collectible if nothing
owns it.

## The Runtime Truth: `incomingOwnershipCount`

`sharedResult.incomingOwnershipCount` is the authoritative liveness count.

It is incremented when the cache adds a real ownership edge and decremented when
that edge goes away.

When the count reaches zero, the result becomes collectible.

Collection then:

- removes the result from the e-graph and indexes
- runs any `OnRelease` hooks
- decrements ownership on its exact dependency results
- cascades transitively

So the runtime system is not a tracing GC. It is explicit ownership accounting
with cascade cleanup.

## Retention Root Classes

There are three important root classes today.

## 1. Session Ownership

When a session obtains cache-backed results, the session gets ownership edges to
those results.

Those edges live for the duration of the session.

When the session ends:

- `ReleaseSession` drops those session ownership edges
- any results that are no longer otherwise retained become collectible

This is the most ordinary retention class: "the client is using this result, so
keep it alive."

## 2. Persisted Edges

When a field is marked `IsPersistable`, completed results of that field get a
persisted edge.

That edge does not disappear at session end.

Instead, it remains until later prune work explicitly removes it.

This is how results survive beyond the session that created them and become
eligible for shutdown persistence and later restart reuse.

Persisted edges can also carry expiration metadata and can be marked
unpruneable.

## 3. Unpruneable Engine-Lifetime Retention

There are some special cases where the engine intentionally keeps results for
its own lifetime.

The main current example is core typedef retention.

`core/schema/coremod.go` builds the static core typedef graph and then calls
`cache.MakeResultUnpruneable(...)` on each typedef result. That effectively
installs persisted edges that are never eligible for prune.

This is not a separate retention mechanism in the cache internals. It is the
same persisted-edge machinery with the `unpruneable` bit set.

## Exact Dependency Edges

Dependency edges are how retention propagates transitively.

If result A depends on result B, then A holds an ownership edge to B.

That means:

- if A is retained by a session, persisted edge, or unpruneable edge
- then B stays alive too

This is why a persistable result's transitive dependency closure is retained
even though only the top-level result was directly marked persistable.

The dependency edges that matter here are the exact ones in `sharedResult.deps`,
not symbolic graph relationships.

## Where Dependency Edges Come From

The cache adds exact dependency edges from a few important sources:

- explicit `AddExplicitDependency` calls
- dependency attachment during publication
- exact `ResultCallRef` dependencies extracted from the authoritative
  `ResultCall`
- import-time reconstruction from persisted `result_deps`

The important thing is not how they were discovered. The important thing is that
once they exist, they participate in real retention and prune simulation.

## Session Release Is The First Pruning Pass

A big part of the retention story is session teardown.

On session removal, the engine:

- stops services
- drains in-flight dagql work for the session
- then calls `engineCache.ReleaseSession`

That drops the session root set and immediately runs the same ownership cascade
logic the cache uses everywhere else.

So even before explicit disk pruning policies run, ordinary session release is
already constantly pruning the cache back to the non-session-retained graph.

Session completion also clears the metadata monitor's blocked state and
schedules the shared local-cache GC path after one second. Repeated
session-triggered runs are throttled to once per minute. This later pass handles
persisted roots that remain after the immediate ownership cascade.

## Persistable Results

User-visible persistable behavior is driven by `Field.IsPersistable()`.

At execution time this becomes `CallRequest.IsPersistable`.

When a persistable result completes dependency attachment successfully, the
final publication handoff calls `upsertPersistedEdgeLocked` before dropping its
temporary ownership.

For a persistable cache hit, the upsert instead happens after its attachment
barrier and persisted-payload load both succeed.

That:

- creates or updates a persisted edge
- increments ownership if the edge is new
- tracks expiry / unpruneable state

This is why persistable results stay alive after session close.

## Unpruneable Results

`MakeResultUnpruneable` is a special case of persisted retention.

It installs a persisted edge with:

- `unpruneable = true`
- expiry cleared

Prune candidate selection skips those results entirely.

This is what the core typedef retention path uses today.

## TTL And Expiry

Persisted edges may have an `expiresAtUnix`.

That expiration does **not** by itself immediately delete the result.
Instead, it affects candidate ordering and eligibility during prune.

Expired persisted edges are preferred prune candidates.

## What Prune Actually Cuts

The prune operation does **not** directly remove arbitrary results.

The thing it cuts is the **persisted edge**.

That is an important design point.

Why?

Because persisted edges are the durable roots for cache retention beyond live
sessions. If prune wants to stop keeping something, it removes that root edge.
The normal ownership cascade then collects anything that is no longer reachable.

So the prune algorithm is really:

- choose persisted roots to cut
- cut them
- let exact dependency/liveness rules do the rest

## Disk Policies

The current prune policy type is `dagql.CachePrunePolicy`.

It includes:

- `All`
- `Filters`
- `KeepDuration`
- `ReservedSpace`
- `MaxUsedSpace`
- `MinFreeSpace`
- `TargetSpace`
- `CurrentFreeSpace`

This policy shape is still buildkit-influenced.

That is intentional for now:

- it was already a workable policy shape
- it avoided extra redesign work during the cutover
- it preserved compatibility with existing engine GC configuration expectations

So the current pruning system is Dagger-owned in implementation, but still uses
policy concepts inspired by BuildKit.

## Where Disk Policies Come From

The engine server builds dagql prune policies in `engine/server/gc.go`.

That layer:

- resolves configured/default engine GC policy
- translates/overlays CLI or API prune options
- sets `CurrentFreeSpace` from actual disk stats
- calls `engineCache.Prune`

So `dagql` owns the prune implementation, while `engine/server` owns policy
construction and triggering.

The structural-memory pass does not create another policy language. It always
uses `KeepDuration=0`, no filters, and the current deterministic candidate
order. Its only controls are an absolute maximum estimate and a lower target
estimate.

## Local-Cache GC Scheduling

When GC is enabled and the engine cache exists, the server's five-second local
cache pressure monitor checks two independent signals:

- disk pressure from configured worker policies, when such policies exist and
  disk stats are available
- the DAGQL structural estimate, even when there are no worker disk policies or
  disk stats fail. It reads maintained counts and totals and visits no result;
  its state term is as recent as the last pass that visited every result (see
  [State Bytes](#state-bytes))

Either signal enters the existing 30-second-throttled shared GC path. Inside
that path, disk-stat failure skips only disk-policy pruning; it does not suppress
structural pruning. Startup and session completion also use the shared path.
Graceful shutdown doesn't: it ends a pass that is running, and runs none of its
own (see `cache_persistence.md`).

The server has one minimal monitor-only blocked boolean. If a monitor-triggered
structural pass remains over maximum and removes no persisted roots, later
monitor ticks suppress only the structural trigger until a session/lifecycle
entry or another GC call updates the state. The bit never suppresses disk
pressure or disk policies. Session completion and other explicit lifecycle
entries bypass or clear it, and any successful removal or return below maximum
clears it.

`gc.enabled=false` disables automatic disk and structural pruning. Legacy
BuildKit GC disablement has the same effect on automatic scheduling. An explicit
manual structural request remains allowed.

## Manual Pruning Modes

`Engine.localCache.prune` selects disk and structural stages independently while
holding the existing server `gcmu` for the complete request:

- no options preserves the legacy all-eligible disk prune
- disk options run disk pruning
- structural `maxEstimatedBytes` or `targetEstimatedBytes` options run
  structural pruning without an implicit disk prune
- combined disk and structural controls run disk first and structural second,
  matching automatic GC ordering
- `useDefaultPolicy=true` runs both configured stages when automatic GC is
  enabled

When automatic GC is disabled, `useDefaultPolicy` does not enable the disabled
structural policy. Explicit structural options still run because they are a
direct operator action rather than automatic scheduling. No default disk
policies are active in this state, so the existing manual disk path falls back
to its all-releasable policy when `useDefaultPolicy=true`.

Structural-only means that the disk-policy stage is skipped, not that the
request cannot reclaim disk. Cutting persisted roots can release owned cache
entries, and a successful structural removal invokes snapshot GC. Disk-policy
retention rules and filters do not apply to the structural pass.

Manual structural options are optional absolute byte integers. Each omitted
member of the pair inherits the server's already-resolved configured/default
value. An explicitly supplied value must be positive, and the resulting target
must be lower than the resulting maximum. The server validates the complete
request before either stage mutates cache state.

## High-Level Disk Prune Algorithm

At a high level, the prune implementation in `dagql/cache_prune.go` does this:

1. snapshot current active session roots
2. measure result sizes
3. take a quick snapshot of the retained graph under lock
4. release the lock
5. compute active closure from session roots
6. collect prune candidates from persisted edges
7. sort them heuristically
8. run a greedy simulation of cutting candidates
9. reacquire the live lock only when actually cutting persisted edges
10. compact eq-classes if needed
11. trigger snapshot metadata GC if something was actually reclaimed

Steps 1-4 run once per pass. A later policy reuses that measured state only to
decide it has nothing to do, since measuring holds the lock and is most of a
pass's cost. Before a later policy plans removals, and after any policy removes
entries, the state is measured again: results published since may retain what
the policy would remove.

This is absolutely a best-effort pruning pass, not an optimal solver.

## Structural Estimate And Memory Pruning

The cache exposes an O(1) estimate of the memory it holds, and the engine prunes
when the estimate exceeds a ceiling. Every term of it is a maintained count or
total, the state term included, which only a pass that visits every result
brings up to date (see [State Bytes](#state-bytes)). The estimate adds the
graph's cardinalities,
weighted, to the bytes that the call frames, the cached values and the engine's
snapshot metadata count for themselves:

```text
estimated bytes = 958*R + 428*T + 21*C + 235*D + 21*E + F + P + O + S + U + L + V + X
```

Where:

- `R` is `len(resultsByID)`, the number of live `sharedResult`s
- `T` is `len(egraphTerms)`, the number of live symbolic operation terms
- `C` is the number of allocated union-find class slots
- `D` is `len(egraphDigestToClass)`, the number of digests in the digest index
- `E` is the number of dependency edges between the results: each is a number
  in its parent's list of dependencies and one in its dependency's list of
  parents (`sharedResult.deps` and `depParents`). The cache keeps the count as
  edges are made and forgotten (`rememberDependencyEdgeLocked`,
  `forgetDependencyEdgeLocked`, and where a result leaves with parents still
  listed), so reading it is O(1)
- `F` is the bytes of the call frames the results hold (below)
- `P` is the sum of the live results' payload bytes (below)
- `O` is the bytes of the offer owners
- `S` is the state bytes: the weight of each of three structures that a
  result makes when it first needs them (below)
- `U` is the usage bytes: what the usage maps of the results that own an
  identity hold (below)
- `L` is the usage chain bytes: what the memo of snapshot chains that the usage
  passes carry from one to the next takes (below)
- `V` is the observed record bytes: what the records of what an exec read of the
  directories it observed take, and the lists of paths that records share
  (below)
- `X` is the external bytes: what the engine holds in memory for its snapshots,
  outside the cache (below)

Each weight is the heap that one unit of the structure its term counts takes at
rest: a result's entry, its links to its terms and its place in the indexes
(`R`), a term with the indexes of its inputs and its output class (`T`), a class
slot (`C`), a digest's entries in the digest-to-class index and the digest
postings (`D`), and the two numbers and the spare room that an edge takes in the
dependency lists (`E`). They are not claims about the isolated size of any one Go
object, and they are the same for every result, which one weight per structure
can follow only on average. Some entries grow with something a term does not
count: a second result under a digest adds to the digest's posting list while `D`
stays, and a second term for a result adds to its associations. So the weight of
a digest is an average over the postings per digest that the profiles had, and
the weight of a result over their associations. How the weights are measured is
under [Calibration And Scale Evidence](#calibration-and-scale-evidence).

No weight covers anything but its own structure. The call frames, the values and
the snapshot metadata are counted by what they hold, so the estimate follows the
heap and not only the number of results. The state of a result's lazy
evaluation and snapshot links is counted by `S`, by weights that are not those
of a result (below). The part gates of a result have no term: a profile found
2,531 of them, 0.2 MiB. Nor are the memory the engine holds apart from the cache
and the engine's schema definitions. A reachability profile of an engine that
served the second workload found 25.7 MiB of syntax-tree definitions held by
caches of the server's own, whatever the results hold: the description cache of the modules'
schema (`core.schemaASTs`, at most 128 module sets, so its size depends on the
workload) and the core schema's. A prune of results does not free those bytes.
The profile prints one path per object, so it does not show whether a result
also refers to them (a cached LLM's tools keep an `*ast.Schema`, for one). The 9
MiB more that allocation stacks put under schema building at that probe has no
verified owner. The estimate is also not a process RSS measurement: it
leaves out the memory of running execs and of Go's own free heap.

### Frame Bytes

Each result holds a call frame (`ResultCall`) that records the call that made it:
its field, its arguments, the frames its refs embed, its effects and its
digests. A frame is the largest part of what a result holds beyond the graph,
because it keeps every argument string a request sent.

A frame's memory is its spine, the frame's own struct and slices, and its nodes:
its type, strings, receiver, module and arguments. A clone or a decode allocates
the nodes once, and every fork of the frame shares them, so the nodes have a
record of their own (`frameNodes`: their bytes and a count of the held frames
that point at them), and each frame points at its record. The numbers are
counted in the walk that allocates the frame, and recorded on it
(`ResultCall.ownBytes` for the spine, `ResultCall.nodes` for the record):

- A clone (`cloneWith`) adds the bytes of each node as it allocates it, so
  publishing a result walks its frame once, as it did, and not twice. Its spine
  is its own and the rest is the record's.
- A fork records only the spine and slices it allocated, and the strings of the
  extra digests it added, and points at the record of the frame it was forked
  from. An element of a list holds a fork of the list's frame, so a list of N
  elements counts N spines and not N copies of the arguments. A fork of a fork
  points at the same record, so a row that is taught digests one after another
  keeps the current spine and the one record, and each spine it replaced can be
  collected.
- A frame decoded from a saved row, and a frame whose pending refs were resolved
  to results, are counted again by one walk before they are published
  (`sealBytes`), outside the cache's lock, and get a record of their own.

The cache counts a frame while a result holds it. A frame keeps a count of the
results that hold it (`ResultCall.holders`), and a record a count of the held
frames that point at it: the cache's total of frame bytes adds the frame's spine
when its first holder comes and the record's bytes when the first held frame
points at it, and takes them away when the last goes. Each is a few integer
operations under the graph lock, with no copy and no walk, and the record points
at no frame, so nothing chains the spines that replaced one another. A
registered result holds exactly the frame it stores, which the cache keeps true
where it registers a result (`putResultLocked`), unregisters one
(`deleteResultLocked`) and changes the frame of a registered one
(`storeResultCallLocked`, which does nothing when the new frame is the one the
result holds). The arguments that two rows share, or that a list and its
elements share, stay counted until the last frame that reaches them goes, in any
order of release. A prune that removes a result frees the frame's spine only if
that result is the sole holder of the frame, and the record's bytes only if its
frame is the only held one that points at the record; what others share is
credited to none of them, which is conservative, and the pass's last measure
shows what the removal really freed. The counts live on the frame and the record
because the entry (`sharedResult`) fits its allocator size class with two bytes
to spare and has no room for another field.

A spine also counts an allowance for the memos a frame makes once it is used: 30
bytes for the digest memos (the recipe digest, and the content-preferred digest
for telemetry) and 18 for the memo of the module IDs (`resultCallMemoBytes`).
They are averages for each spine, read from a reachability profile of an engine
at rest (29.8 and 18.1 bytes over 70,791 charged spines), and not what a memo
takes where it exists: the telemetry digest memo takes 48 and the recipe digest
24 (the digests are "xxh3:" and 16 hex digits), and a module-ID memo takes 32
with an empty list, and with IDs it keeps their list at its capacity (8 to 16
bytes for one ID). The profile has 37,287 telemetry memo objects, 13,234
recipe-digest strings (not one for each spine that has one, since a frame can be
given a digest string that exists) and 36,360 module-ID memos.
The memos are filled in outside the graph lock by whichever caller asks
first, while the cache holds and lets go of a frame under it, so a memo made in
between would change what the last holder gives back, and counting each where it
is made would need an atomic word of its own on the frame.
`TestFrameMemosTakeWhatTheAveragesOfTheirAllowancesAreOf` measures what each memo
takes, so a change of the memo or of the digest's size shows in the test.

### Request Text Is Copied And Not Pinned

The GraphQL lexer returns the names of a query, and the string arguments without
escapes, as slices of the query's text. Any value that keeps such a string keeps
the whole text alive, however short the string is, while the estimate counts the
string's length only. Such text is memory that a prune of results frees only with
the last value that points into it, and that the estimate does not show. The cache
therefore makes copies in two places, each where a request's data becomes
something the cache keeps:

- **Frames.** `ResultCall.cloneDetached` copies the strings that a request's text
  can supply to a frame, once, where a frame built from a request first becomes a
  result's or the cache's (`NewResultForCall`, publishing a value that has no
  frame, and indexing a result that has none). These are the names (the field, the
  synthetic operation, the view, and the names of types, of the module and of
  arguments), which go through a table of interned strings since a cache holds few
  distinct names and many frames, and the text of literals (string, enum and
  digested-string values), which is copied by its own bytes. A bytes literal is
  cloned. The digests (`DigestedStringDigest` and the extra digests) and the effect
  IDs are not copied: the clone has its own slices of them and shares their
  strings. Every other clone shares all the strings of the frame it clones. An
  element of a list (`cloneElement`) gets new argument nodes that share the
  strings of the list's frame.
- **Inputs.** `detachInputs` copies the inputs of a call in the callback that
  runs the field on a miss, which every kind of field goes through, so that a
  value built from an input (a path, a mount target, a name, the inputs a field
  keeps as they are) holds no slice of the text. A hit never runs it. The map that
  the call holds, which other callers of the same call read, is never written: a
  changed input goes into a new map. A call whose inputs are all of types that
  cannot hold a string (IDs, numbers and booleans) gets its own map back and
  allocates nothing. An input of a type that can hold a string counts as changed
  even when its string is empty or nil, for example a hand-made input object with
  a nil optional string, and then the map is cloned. The wrappers of this package (an
  optional, a list, a list of inputs, an enum's name, an input object) copy what
  each one holds, and any other input is copied by reflection over its exported
  fields, lists, interfaces and the strings that pointers point at. A pointer to
  anything else is not followed, so that a definition the inputs share, such as a
  module's enum, is not copied at a cost that follows the size of the schema. An
  input object also holds the inputs it was decoded from, which its literal reads,
  so its value is made again from the copies by the rules decoding used.

### Payload Bytes

A value reports what it holds in memory through the optional `CachePayloadSizer`
interface, which must only read lengths and capacities already at hand and must
not follow a reference to another cached result, whose own entry counts it. The
values that implement it are `String`, `JSON`, `JSONValue`, `File`, `Directory`,
`Container`, `ModuleObject`, `Module`, the module's type definitions (`TypeDef`,
`ObjectTypeDef`, `FieldTypeDef`, `InterfaceTypeDef`, `ScalarTypeDef`, `ListTypeDef`,
`InputTypeDef`, `EnumTypeDef`, `EnumMemberTypeDef`, `Function`, `FunctionArg` and
`SourceMap`) and the git values (`GitRepository`, `GitRef` and `GitCommit`). A `File` or `Directory` reports its
struct, its accessors, a fixed allowance for its lazy operation, the part state
of its row, and the bytes its recipe keeps: a blob's or a new file's contents stay
in memory as the value's recipe after evaluation, and so do the saved operation
bytes of a restored value. The part state of a row is its cell and its writer
gate, which grows with the groups that ran on the row: the gate keeps an entry for
each group and for each part a group wrote, in slices that are nil until the first
entry (`outputs`, `groups` and `writers`, searched in order, because a row holds
a few of each). A group's task token, with the channel
it opens for the owner sync and the outputs it installed, stays in the gate while
the group runs and while a part it installed is not settled. Once the attempt that
ran the group has succeeded, bookkeeping included, `retirePartTasks` clears the
token of each group that evaluated and of each part that is complete, and a group
that was reopened by a body that ended in preparation, after a source installed
the part, loses it when the body ends. The token is then collected. A group that
failed keeps its token. A `Container`, `Directory` or
`File` reads it from its part host (`PartHost.StateBytes`), which takes the gate's
lock to count each slice by its capacity and the map of reusable scopes by its
layout (`heapmodel`), each entry once and each distinct token once. Every site that holds the graph lock takes it before the
gate's. Under the gate's lock they take the row's payload lock, for reading and,
when a part is installed, for writing, and a part store's lock without waiting
(`TryLock`). A sizer holds none of them when it calls, so the read waits for the
holders of the gate and none of them waits for it, and the time it holds the gate
is in proportion to the gate's entries. A group that runs later is counted by the
measure that follows its evaluation. The gate also changes when a part is installed
from a record, a permit or a reuse entry is made, and nothing measures the value
again after those. In an engine at rest that had run `cli/cli` to a prune, with the
gate's collections as maps and every token kept, the part state charged 55.1 MiB
against the 55.9 MiB that the heap profile holds under the part hosts and the
rows' cells (0.98).
A `Container` reports its image configuration, mounts, secrets, sockets, ports
and services, and its mounted files, once when the mount and the unevaluated
recipe share their array, and the arrays of both, with the names counted once,
when they don't. A container derived from another refers to memory that the
other allocated and counts: the strings of its configuration, and the source, the
array and the names of a mount of files. The place that copies it marks the copy
as the other's (`CloneContainerMounts`, `CopyContainerMetadata` and
`CloneConfigOf`), so that the derived container counts the arrays it owns and
none of what it refers to, and the place that allocates it clears the mark:
attaching a published container gives it a source and an array of its own, and
decoding a persisted container allocates everything. Mounting files by
`withMountedFiles` allocates the source and the array and marks the names as the
files': each file is named for the base of its path, a substring of the path
string that the `File` holds and that file's path allowance counts, so neither the
mount nor the unevaluated recipe counts the names (`NewContainerWithMountedFiles`).
A copy that misses its mark counts the memory again. A child's own operation that adds
a string, such as a new environment variable, leaves the string uncounted. The
result of a call keeps the results the call names as its receiver and arguments
(an ownership edge that only its own collection removes), so the holder a mark
refers to stays in the cache while the container does. A type definition
reports its struct, its strings and the arrays of its handles at their capacity,
each allocation at the size class the allocator gives it (`heapmodel`), and none of
what a handle refers to. A `GitRepository` reports the refs of the listing it holds
and a `GitCommit` the metadata it has read, with the commit object that the metadata
was parsed from counted once, by its length, because the names, the message and the
hashes are substrings of it and a signature stays in memory with them. Each of them
takes its value's lock without waiting for it, because the lock is held across
`ls-remote` and across the mount that reads a commit, and a value that is busy
counts without it. Some of what these values hold is not counted:

- A remote repository is published with an empty listing, which `LoadRemote` fills
  in after that, and nothing measures a repository again, so its refs count only when
  it is decoded. A local repository loads its listing first and counts it. The profile
  of a second workload's engine at rest holds 2.94 MiB under its repositories' listings,
  whether they were loaded before publication, when decoded or afterwards, so that is
  the most this gap leaves out there, under 0.5% of its heap.
- The metadata that the schema's `log` field gives the commits it returns arrives
  after they are published (`PrefillMetadata`) and is not measured again. The
  profiles of two engines at rest hold none.
- A `GitRef` and a `GitCommit` count their structs. A ref that one of them holds of
  its own, made by a decoder, the merge base, the history walk or a lookup by name or
  by hash, is a struct and two strings that no sizer counts, and there are too many
  places that make them to mark where each allocates. The same profiles hold under
  3 KiB of them.

A `ModuleObject` reports its fields, each counted shallowly. A fixed allowance
stands for each field whose contents a sizer cannot read from the value: a
container's lazy operation, `FS`, borrowed parts and `MetaSnapshot` and the
accessor of each of its directory and file mounts, and a directory's or a file's
lazy operation, snapshot accessor and path accessor. A mount's accessor holds a
detached copy of the directory or file that the container owns
(`cloneDetachedDirectoryForContainerResult`: a new struct with accessors of its
own and a reopened snapshot reference), which no other entry counts, so the
allowance covers the copy as well as the accessor. Each allowance but the two for
mounts is the bytes under the field over the values of its type in the profiles of
two engines at rest taken together. The two for mounts are fitted on the first cli/cli
profile, which finds 10,107 directory accessors and 3,507 file accessors under the
mounts. A cross-check reads the profile of a later cli/cli round (9,959 and 9,437
accessors) at 528 and 443 bytes, and pooled with the second workload's profile
(177 and 9 accessors, too few to fit on) at 526 and 443, within a byte of the
fit's 527 and 444. The comment at `core/cache_payload_bytes.go` gives what each
profile reads. The count of directory mounts has a limit that is not explained. In
a check round the sizer charged 10,858 directory mounts (5.46 MiB), where the
profile finds 9,959 accessor objects with 5.02 MiB under them, each reached from a
live result's value, so the charge is 0.45 MiB over (0.04% of the 1,111 MiB heap).
The cause is not found. The file mounts agree: 9,437 charged and 9,437 accessors,
4.00 MiB against 3.99 MiB. A map counts its header and its slots at the load
a map has: up to eight entries count the one group of eight slots a map
takes, and a larger map the smallest table that holds it at seven slots in
eight.

Each `sharedResult` records its `payloadBytes`, and the cache keeps their sum
over `resultsByID` in step on every registration, removal and in-place value
replacement. A fresh result is measured outside the cache's locks before it is
published, and again once its dependencies are attached and its lazy evaluation
is registered, because the hooks that attach dependencies and the binding of the
part host give the value memory it did not hold when it was first measured. An
imported or merged row starts at its envelope's encoded length and switches to
its decoded value's size when it is decoded. A value that a lazy
evaluation changes is measured again when the evaluation completes, and the
measure is published in the order the evaluations ended (`remeasurePayloadAfterLazy`
serializes the sizing of one result and keeps the newest), so that a slower, older
measure can't replace a newer one.

### External Bytes

The engine holds memory for its snapshots outside the cache, and a cache of
snapshot-owning results can't be pruned to a budget without it:

- `internal/fastbolt` is the in-memory treap that replaces `bbolt` for
  containerd's metadata and the snapshotter's. Each bucket version keeps the
  byte count of the bucket and of everything under it, which each write updates
  on the versions it owns, so deleting a bucket subtracts one number and a
  database's count is its root's. `fastbolt.TotalMemoryBytes` sums the open
  databases. A bucket version counts its struct and the read-only handle that
  the first read of it leaves (`bucketData.ro`, which lives as long as the
  version, so the handles follow the stored buckets and not the reads), and an
  entry counts its node and its key, or its key and value, which are one
  allocation, at the size of the allocator's class that holds it
  (`heapBytes`), since an engine's entries are a few dozen bytes and the
  class's slack is a fifth of them.
- `engine/snapshots` counts its maps by the code that writes them: the
  metadata store, the content-hash files and the manager's own maps each add or
  take away the bytes of the entry a write adds or takes away. An entry takes
  what the allocator and the runtime's map layout give it (`util/heapmodel`, the
  model of the map slack below): the step that its insert makes its map take, so
  the first entry of a map takes a whole group and the entry that grows a table
  takes the difference of two tables, and each struct, string and slice at the
  size of the class that holds it. A map's count is a function of its length
  alone, so a map that has held more than it holds is counted at what it holds.
  `SnapshotManager.MemoryBytes` adds a few integers and takes no lock, so a
  metrics reader that asks often waits for no writer.
- The sets of a snapshot's owners (`snapshotOwnerLeases` and `leaseOwnedSnapshots`)
  hold the string that the snapshot's metadata holds for its ID, when the
  snapshot has metadata (`addOwnerLocked`), because `AttachLease` walks a chain
  of parents with a new string for each step, and each lease on a chain of depth
  `d` would otherwise add `d` copies of its IDs. A snapshot with no metadata when
  a lease attaches is held by the strings the walk gave. The sets are counted as
  they were, a member without its characters and the owners' set with a key
  string, so the count saves nothing here. For a snapshot with metadata the key
  is counted though the metadata counts it too (32 bytes over). For one without,
  the owners' set includes one 32-byte key allowance per snapshot, and the
  additional copies of the ID that leases retain on a metadata miss have no
  separate allowance.

Against the heap of a manager that holds 20,000 snapshots (a metadata, a record,
an imported layer, a blob and two leases for each, with strings of their own),
the counted bytes are 1.05 of the live heap
(`TestMemoryBytesTracksTheHeapOfALoadedManager`, which accepts 0.85 to 1.15).
They are 1.00 of the heap of 20,000 sets of three members
(`TestSetsOfAFewMembersAreCountedAtTheHeapTheyTake`: a set is a header, a group
whose slots the compiler pads to 24 bytes, a key and an entry of its map). They
are 1.00 of the heap that a restore of 4,000 snapshots with five blobs each
leaves (`TestLoadPersistentMetadataCountsTheBlobsItRetains`), and 1.00 (0.98
under `-race`) of a restore of the hashes of 4,000 snapshots that have metadata
(`TestLoadPersistentMetadataCountsTheHashesOfExistingMetadata`). The restore
makes its maps with no size, so that they grow as the count assumes. A map made
at the size of its rows keeps the tables of every row: the map of blobs, with
five rows for each snapshot, reads 0.82 that way, and the map of waiting hashes,
which stays empty, 0.79. Against the heap of an engine at rest, the manager's
maps were counted within 11% by the average-load sizes that this layout model
replaced (the 16 rest probes of a `cli/cli` round: 0.89 to 0.96 of the heap at
the sites that write them over probes 2 to 16, and 0.92 at the last, 98.8 of
107.4 MiB; the leases 0.91 of `addToSet`, and the metadata 0.95 of
`setValueLocked`, `getOrCreate` and `NewValue`). Two profiles of an engine at rest
that had run cli/cli have read the layout model since: it counted 70.0 of 72.9 MiB
(0.96) in one and 84.5 of 92.7 MiB (0.91) in the other, and 8.9 of 9.0 and 8.7
of 8.7 MiB in two of a second workload's. The gap on cli/cli is a limit. A
diagnostic that walked the manager's maps and applied the formulas of the
counters to what it found matched the counters in all seven parts (content,
imported, hash files, leases, metadata, owned and records). That shows that the
counters agree with a fresh application of the same formulas, and not where the
gap is. It grew from 2.9 to 8.2 MiB between the two profiles while the `leases`
part grew from 27.5 to 44.0 MB.

A later profile of an engine that had run cli/cli to its first prune that removed
results holds 136.8 MiB under the manager and the estimate counts 117.5 (0.86; the
second workload, which ran no prune, reads 0.99). Goref reached the manager through
`contenthash.defaultManager`, whose root holds 137.2 MiB: the 136.8 MiB under the
manager, and 0.4 MiB outside it (cached contexts, their channels and locks, and the
content-hash tree nodes). The 136.8 MiB is the manager's own maps, reached through a
cached context's `RefMetadata`, and splits the 19.3 MiB gap as follows.

| Manager's maps | Held (MiB) | Counted (MiB) | Gap (MiB) |
| --- | ---: | ---: | ---: |
| `snapshotOwnerLeases` and `leaseOwnedSnapshots` | 81.1 | 69.9 (`leases`) | 11.1 |
| `records`, with each record's metadata | 51.6 | 47.5 (`records`, `metadata`, `hash_files`) | 4.1 |
| `sharedMounts` (`topLayers` 3.83, its ring `topLayerOrder` 0.14, `entries` 0.10) | 4.1 | not counted | 4.1 |

- **The lease sets are inferred, not shown.** `removeFromSet` takes back a set's
  growth step when a member leaves, but a Go map keeps its tables, so a set that
  once held more than eight members is probably counted below what it holds. That
  fits the second workload, which ran no prune and reads 0.99. The profile does not
  show the length of each set, so it does not confirm it.
- **The top-layer ring** (`topLayerOrder`, with `topLayers`) is capped at
  `DefaultMaxIdleSharedMounts` (8,192 entries) and was full. A prune does not free
  it, and no counter covers it.
- **The records row is a residual across groupings.** The profile attributes 51.6
  MiB through `records`, and the counted 47.5 MiB adds three counters (`records`,
  `metadata` and `hash_files`; the last is 416,096 bytes and counts its own `ids`,
  `mem` and `orphans`). The 4.1 MiB is the difference of the two groups, and no
  cause is shown for it.

Besides its maps, the manager has other allocation sites. At the last probe of the
16-probe round above (98.8 of 107.4 MiB counted), the profile attributed
20.1 MiB to the following allocation sites.

| Site | MiB | What it holds |
| --- | ---: | --- |
| `get` and `mutableRef.commit` (the `immutableRef`) | 7.5 | the struct handed out for each snapshot reference |
| `sizeFromMetadata`, in `flightcontrol` | 9.0 | the map of each reference's size calls (3.0 its header, 6.0 its slots) |
| `Value.Unmarshal` | 3.0 | a snapshot ID decoded for a reference: 1.0 under `commit`, 2.0 under `getRecord`, whose holder is not established |
| `rememberTopLayer` | 0.6 | the shared mounts' top layers |

`mutableRef.commit` also allocates the new `cacheRecord` (2.0 MiB) and its ID
(0.5 MiB), which the records and the metadata count, so they are in the 107.4
MiB. The fastbolt model is 3.3% below its sites (202.1 MiB counted, 209.0 MiB at
the sites). The 20.1 MiB are the memory at those sites, 1.05% of that engine's
live heap. Of it, the 16.5 MiB of reference structs and size-call maps belong to
structures that no counter covers, so they are a gap of the estimate, as are the
1.0 MiB of IDs under `commit` and the 0.6 MiB of `rememberTopLayer`. The 2.0 MiB
under `getRecord` has no established owner, so it is not called a gap until one
is found. A weight fitted to any of these would cover a structure that the
estimate does not count.

The engine passes their sum to the cache with `dagql.WithExternalBytes`, and the
cache reads it outside its locks. During a prune simulation `X` is prorated over
the results that hold snapshot links, since removing such a result is what frees
the memory (`prorateExternalBytes`), and `measurePrunedEstimate` reads it again
after the snapshot garbage collection so that the next pass sees what remains.
A pass that removed roots then hands the freed heap pages back to the operating
system (`debug.FreeOSMemory`), since the Go runtime keeps them until its
scavenger returns them.

Before it does, it copies the metadata databases that the pass left with a part
of their entries (`bolt.CompactDue`, from `memoryReturner`). The snapshot
garbage collection that follows a removing prune deletes most of a database's
entries, and the survivors stay in the spans they were made in, among the
engine's short-lived objects, so they keep those spans in use and the free has
little to return. A database is due when the modeled bytes of entries that
committed writes have deleted or replaced since it was opened or last copied
reach the bytes it holds now, both by the model of its count. That measures how
much of the database has turned over, and not the holes it left in spans (a read
transaction can still hold a replaced value, and a large value has a span of its
own). It is the rule of the graph's maps (`mapSlack.due`), counted in bytes. The
copy takes the writer lock, copies the committed version's buckets, nodes, keys
and values into new allocations, one object each, and publishes the copy with
the store that a commit uses. The allocator gives a new object a slot in a span
of its size class that is already partly used before it takes a new span, so the
copies can fill holes, and spans that held only the old version's objects can
empty once the read transactions that began before the swap have ended and a
collection has run. A copy can also take a slot in a span that an old object is
about to vacate, which keeps the span in use, so what a copy gives back is
measured in the engine. Writes after the swap copy their paths into ordinary
allocations as before. The copy does not put the entries into chunks of its own:
Go keeps a whole allocation alive while any part of it is referenced, so one
surviving entry would hold its chunk and, through the pointers of the dead
entries in it, whatever they reach. A copy takes the same objects that the count
of bytes models, so the count is the same after it. The engine logs each copy
(`prune copied a metadata database`) with the entries copied, `copyBytes` (what
the copy's objects take by the count's model, an estimate that establishes
neither the heap's growth nor its peak while both versions are live), and the
time it waited for the writer lock and held it. A panic in the copy propagates,
as in the rest of the prune.

### State Bytes

A result makes three structures only when something first needs them, and keeps
them until it leaves the cache: its snapshot links (`resultSnapshots`), its lazy
evaluation state (`resultLazy`) and its complete parts (`rowCompleteParts`). A
result that nothing has touched has none, so they are not part of the weight of
a result. `S` charges each registered result what each of these structures it
has takes, in two parts.

- **The structure's own object**, in the allocator's size class: 64 bytes for a
  `resultSnapshots` (48 while its lease roles were a map), and 96 each for a
  `resultLazy` and a `rowCompleteParts`.
  These come from the size of the type, so a change to a structure that moves it
  to another class changes its weight, and a test names the classes the profiles
  found.
- **Its optional parts**, the objects it holds only when something has put a
  value in them, each a weight charged when the structure holds it: the slice
  of owner links (89 bytes), the slice of lease roles with their key strings
  (70), the map of evaluation groups with its group states (383), and the keys of
  the complete parts with their strings and capture versions (120). They are the
  bytes under each field over the objects of its type in the profiles of two
  engines at rest, taken together. The links, the groups and the parts were read
  from engines that held the lease roles in a map, which takes 400 bytes for its
  header and first group (48 and 352) and was charged 414. The roles are a slice
  that takes 32 bytes for one role and 64 for two, and their weight was read
  again from profiles of engines that hold slices: 69 bytes for each slice in the
  engine that had run cli/cli to its first prune that removed results (37,597
  slices) and 84 in the one that had run the second workload (2,132), 70 over
  both.

The parts are charged by presence, in the one byte that an entry already keeps
(`sharedResult.charged`: a bit for each structure and one for each optional
part, seven of its eight). The weight of a structure with all of its parts is
the same for every entry, but how many entries hold the parts is not: a
structure's own object is all that most of the structures of an engine that has
run few builds hold. A weight for the structure and its parts together, read from
one engine, charges another engine for parts that its structures do not hold.

The weights of the parts are the bytes under each part's field, over the objects
of its type, in the heap-reachability profiles of two engines at rest taken
together: one that had run `cli/cli` to a prune and one that had run a second,
larger workload. The profiles read the parts differently. The second holds links
on 16% of its snapshot structures against 66% on `cli/cli`, and groups on 19% of
its lazy structures against 70%. Projected from each engine's state gauge
and the slices of lease roles in its profile (the lower roles weight takes 344
bytes off the term for each slice), the weights charge the `cli/cli` profile a
state term of 67.7 MiB where it holds 69.8, and the second profile 25.0 MiB where
it holds 24.8. They are projections, not readings of an engine that has the weight.
Weights read from `cli/cli` alone charged the second engine 22.7 MiB, 1.3 MiB
under what it holds. One weight for each whole structure, read from
`cli/cli` (224, 233 and 188 bytes), charged the second engine 50.0 MiB, 2.08 times
what it holds.

The structures are made and dropped outside the graph lock, by an atomic
pointer, so the cache cannot count their making as it counts a result that
joins. Each result instead records what it was last charged for, and the cache
keeps the sum of those charges (`stateLedger.total`). Both change under one leaf
mutex, `chargeMu`, which is taken after the graph lock, and a result's charge
changes together with the total in one hold of it, so the total equals the sum of
the recorded charges whenever `chargeMu` is free, whatever stopped a pass.

**What a pass reads, and the lock order.** A pass reads what a result has by
atomic pointers, with two exceptions. The snapshot links and the lease roles are
fields of `resultSnapshots` that `payloadMu` guards, so they are read under it
for reading. A pass waits for the holders of `payloadMu`, and not all of them
keep it for a read or a write of a field. `storeSnapshotOwnerLinks` formats the
links of the entry to compare them and so holds it in proportion to their
number, and `CommitReadyPart` applies the part's dependencies, walks its
protections and output addresses, copies the slices of the earlier installation
and publishes to the part's store when it has one. The audited regions and their
immediate callees contain no direct acquisition of a graph lock or
`chargeSnapMu` under `payloadMu`. One takes `chargeMu` while it holds
`payloadMu` (`replaceResultValueInPlaceLocked`, through `setUsageMapsLocked`),
and a pass takes it once it has released `payloadMu`, so `chargeMu` comes after
`payloadMu` in both. Whether the lazy state has groups is an atomic flag
(`resultLazy.groupsMade`) and not a read of `partGroups` under `resultLazy.mu`,
because `mu` is held across the capture of a record, which encodes the value
through its codec and so runs code of `core` that the package cannot show takes
no graph lock. The order is `chargeSnapMu`, the graph lock, `payloadMu` and then
`chargeMu`, and a pass reads a result's code before it takes `chargeMu`.

A result that joins, leaves or replaces another at its ID changes the total at
once. A structure that a registered result makes or drops later is charged when
a pass that visits every result reaches the result, and the estimate runs no
pass of its own. Two passes do:

- **A metadata prune's snapshot** (`snapshotPruneStateLocked`) charges every
  registered result as its loop reaches it, those that the prune cannot remove
  too, and credits each removable result with that same charge. It holds the
  graph lock for reading, so the snapshots that charge are serialized by
  `chargeSnapMu`, which is taken before the graph lock: two that overlapped
  would each read what the other had charged, and the credits of one would no
  longer add up to what it summed. A snapshot publishes the sums by structure
  and the time only when it visited every result and completed.
- **The publication of the usage measurements** (`publishUsageMeasurementsLocked`,
  in the disk prune snapshot and in the measurement of all results' sizes)
  charges every result in its own loop. It holds the graph lock for writing,
  which keeps every other pass out.

The charge adds one lock of the ledger, three pointer reads, a flag and a read
lock of the entry to the loop of each pass, and the passes already visit every
result under the graph lock.

**What a stale total can and cannot do.** Between two such passes the total holds
no structure that a result made after it joined, so the estimate can be short of
the results' structures by at most the weights of all three structures and all
their optional parts of every registered result less the total (`stateUpperBoundLocked`). That bound is only an
upper limit. It is not the share of results that have structures, nor the share
of the estimate that the term is. The shortfall can only start a pass later than
the results would have: the automatic pass starts from the recorded estimate, and
from the first reading of its snapshot's own charges on it decides what to
remove. It does not change what a pass removes. An explicit prune does not stop at
the recorded estimate unless no number of structures could put it over its
maximum: it returns without a snapshot only when the estimate with every
result's every structure is still at or under the maximum, and otherwise the
snapshot charges the results and the pass plans from the estimate less the
recorded term plus what the snapshot charged.

The metrics show when the term was last brought up to date
(`dagger_dagql_cache_metadata_state_refresh_unix_seconds`) and what the pass
found by structure.

A metadata prune plans from its first reading of the estimate with the state
term, the usage term and the usage chain term (below) each replaced by the
snapshot's: `Before.EstimatedBytes - Before.StateBytes - Before.UsageBytes -
Before.UsageChainBytes + snapshot.stateBytes + snapshot.usageBytes +
snapshot.chainBytes`. A pass that finds the plan at or under the maximum
removes nothing and ends its report with the estimate as it is then.

A blob-backed cache charges no state: its estimate is its pool's.

### Usage Bytes

The publication of the usage measurements gives each result two maps for the
identities it owns: the size of each (`cacheUsageSizeByIdentity`) and its record
type, when it has one (`cacheUsageRecordTypeByID`). A result that owns no
identity has neither map. Most results are of that kind, so a map that was made
for each of them (an empty header of 48 bytes, twice) held bytes that no
result's weight covered; `publishUsageMeasurementsLocked` now stores no map for
an empty one.

`U` charges each map a result has by what a Go map of that many entries takes
(`heapmodel.MapLayout.Bytes` in `util/heapmodel`): its header of 48 bytes, and for up to eight entries one
group of slots (208 bytes for a size map, 288 for a record type map: the classes
that a control word and eight slots fall in); then a table whose capacity doubles
whenever it holds seven eighths of its slots, with 40 bytes for the table, and
past one table of 1,024 slots, tables of that size. The runtime splits a table
when it holds 896 entries (seven eighths of its slots). The model charges the
smallest power of two of tables that holds the entries at 896 each. That is the
model and not the runtime's rule: the length of the map's directory is a power of
two, but the tables split one at a time, so a map can hold a number of tables
between two powers, and the model is off for that map. Measured on the total of
many maps grown by inserts, the average number of tables passes through the
values between around 896 times a power of two (maps that grow by 25 entries:
2.0 tables on average up to 1,700 entries, 3.1 at 1,800 and 4.0 from 1,900).
Each allocation takes what the runtime gives it (`heapmodel.AllocBytes`): the size class
that holds it, with a header of 8 bytes for an object with pointers over 512
bytes, and whole pages of 8 KiB from 32,761 bytes on, with no header. The model
is checked against the heap in `TestMapLayoutBytesTrackTheHeap` (in `util/heapmodel`), which builds many
maps of each layout and size, from 1 to 100,000 entries, and compares the total
the model charges with the live heap of all of them. The test accepts a ratio of
0.6 to 1.4 at the entry counts around the first two windows and 0.88 to 1.12 at
the others. Those are results for a population of maps and bound no single map.
`core` (`mapBytes`, for the payload of results) and `internal/fastbolt`
(`sizeClasses`) keep their own copies of parts of this model, so the model is in
three places and a change to it is made in each.
The weights come from
the layout of the runtime's maps and not from a reading of the cache's maps. A profile of an engine at
rest has 96,188 objects under the size map field and 90,439 under the record
type field, for 75,064 results, which fits a header for every result and one
group for each of 21,124 size maps and 15,375 record type maps to within 1.3% of
the bytes. The profile cannot show how many entries a map holds, so the counts
of maps and the charge for entries past the eighth are projections. Each
publication logs the maps it made (`published usage maps`: the number of each
kind, their entries and the largest map), so that a later profile with that log
reads the population.

Unlike `S`, `U` is exact and needs no pass. A result's usage maps change in two
places only, both under the graph lock for writing: the publication, and the
replacement of a result's value in place, which clears them.
`setUsageMapsLocked` changes the maps and the ledger (`stateLedger.usage`) by
the difference between what the old maps and the new ones are charged, in one
step. A result that joins brings its maps' charge, one that leaves or is
replaced at its ID takes it out, and a reset zeroes it, so the ledger equals
the sum of `usageMapsBytes` over the registered results at every moment.

A metadata prune's snapshot credits each result with its maps' bytes beside its
state charge, so a plan that removes a result frees what it holds. The snapshot
reads the ledger's total under the same hold of the graph lock as the credits
(`pruneSnapshot.usageBytes`), and the plan uses it in place of the first
reading's, because a publication between the two holds can change the maps, and
a plan that kept the first reading's term would remove roots that are no longer
owed, or leave roots that are. The report keeps the first reading.

### Usage Chain Bytes

A usage pass resolves the parent chain of each snapshot that a result owns (an
owner lease retains its snapshot's whole chain, so the usage identities of a
result are the chain), and the cache keeps what the pass resolved for the next
one: a map from each snapshot to its parent, and a map from each snapshot to its
sorted chain (`snapshotChainMemo`). The memo holds only what the last pass
visited, so it follows the live snapshots, but it is kept whatever the results
are, so removing results does not free it until the next usage pass. At the probe
of the last heap-reachability profile it held 8.0 MiB in 48,644 objects, which
no term counted.

`L` is its bytes (`snapshotChainBytes`), computed once when a pass keeps the memo
and read as it stands: the two maps by the model of the runtime's maps above (a
string to string map and a string to slice map), the parent ID of each link (a
string that the snapshot manager returned for it, in its size class), and the
backing array of each chain at its capacity (`cap(chain)`). The IDs of the snapshots that rows
own are not charged here: the rows' state holds them.

`L` is read in step with the memo it counts: a pass keeps the memo and stores
its bytes in one hold of the mutex that guards the memo (`keepSnapshotChains`),
so two passes that overlap leave the bytes of the memo that was kept last. A
pass that plans from the estimate reads `L` again when it takes its snapshot
(`pruneSnapshot.chainBytes`) and plans with that reading, because a usage pass
can keep a memo between the pass's first reading and its snapshot, across the
maximum either way.

`L` is a fixed term. No result is credited with it, because removing results
frees none of it, so a pass that removes only what no session holds
(`WithRemovableOnly`) is not made to remove anything by it: a pass whose
removable bytes are at the maximum removes nothing when the memo puts the
estimate over it. A pass that plans from the estimate is owed the memo's bytes
like any other bytes of the estimate, and removes the results it can. A blob-backed
cache has no memo and charges none.

### Observed Record Bytes

A result whose run read paths of the directories it only observed keeps a record
of them (`ObservedRecord`, `dagql/cache_observed.go`): a later call that is the
same but for those directories reuses the result when the paths hold what they
held. The records are in four maps on the cache: `observedByResult` holds each
result's record (`observedEntry`), `observedByKey` indexes, under a key, at most
`maxObservedRecords` of the results a lookup may find, `observedLists` holds the
lists of paths that records name, each once, and `observedListsDropped` holds the
lists that a save still has to delete from the database. Many records name the
same list, as every check of one package does, so the lists are most of what the
records name and a list is counted once.

`V` is made of two parts:

- **What the records and lists take.** The cache adds an entry's bytes when it
  holds the entry (`holdObservedLocked`) and takes them away when it drops it
  (`dropObservedLocked`, which a result's removal calls), and the same for a list
  when the first record that names it comes and when the last goes
  (`Cache.observedBytes`, guarded by `egraphMu`, as the maps are). An entry is its
  struct, its record and the arrays and strings of the record, the saved form of
  the record and its place in the index of its key (`observedEntryBytes`). A list
  is its struct, its three arrays of paths with each path's string, and its
  saved form (`observedListBytes`). Each is the heap the allocator gives the
  object (`heapmodel.AllocBytes`), computed once, when the cache holds it, and
  kept on the entry or the list so that dropping it gives back what was added.
- **The three maps at their lengths, and the names to delete.**
  `heapmodel.MapLayout.Bytes` of `observedByResult`, `observedByKey` and
  `observedLists`, as the usage maps are counted, and nothing for a map that holds
  nothing. `observedListsDropped` is counted by its names, `observedDroppedKeyBytes`
  each (twice a slot, which is what the model's tables of a few hundred names take
  of each; the string of the key, which the record that held it counted, is not
  counted again), because the removal of a result can add a name to it, and the credit
  of a prune must be able to take that out as an exact amount (below). All four
  maps are among the graph's maps that a prune rebuilds (`Map slack` below, and the
  rebuild section above), so they come back to their lengths after a prune.

A prune that removes a result is credited with its record and each list that no
other record names, less `observedDroppedKeyBytes` for each such list, which the
removal may add to the names a save still has to delete
(`paidObservedBytesLocked`, in `pruneDirectBytesLocked`). A list that two records
name is credited to neither, as a frame that two results hold is, and stays
counted until the last record goes.

The maps are not credited. The estimate counts them at their lengths, so a
removal lowers the estimate by a step of the model only where the length crosses
the size of a table, and a prune prices every candidate before it removes any.
A step credited to each candidate would be credited once for every result, and
the prune would stop short of its target. Without it, the credit of any set of
results is at most what the estimate falls by when they are removed, in any
order.

The credit of a list is a frame's: `directResultBytes` is fixed for each result
when the snapshot is taken, so a list that several candidates name is credited to
none of them, even when the plan removes all of them. `RemovableBytes`, the
plan's whole credit, therefore leaves out the bytes of each list whose records
the plan removes together, and a plan can remove a little more than its target.
What it leaves out is at most the bytes of the lists, which follow the distinct
sets of paths and not the number of records: 200 lists took 2.1 MB at any number
of records in the heap test, which is 3% of the term at 20,000 records.

The sessions' services have their own small map (`sessionServices`), which is
not counted: it has an entry for each session that has a service running.

### Limits From The Engine's Memory

When an operator sets neither `gc.dagqlCache.maxEstimatedBytes` nor
`targetEstimatedBytes`, the engine reads its memory `M` (the lowest cgroup
memory limit it sees, capped at the host's memory) and sets the ceiling to 25% of `M` and the target
to 20% of `M`. An operator's values are used as they are, and a field the
operator left unset keeps the fixed default (4 GiB and 3 GiB), so that every
configuration that was valid stays valid. When `M` can't be read the fixed
defaults stay. The engine also sets the Go runtime's soft memory limit to 90% of
`M`, unless the operator set `GOMEMLIMIT` or a limit is already set.

The same pass runs whether sessions are connected or the engine is idle. While
sessions are connected, it removes only what no session holds (`WithRemovableOnly`,
below), and the ceiling and the target apply to those removable bytes, so the
pass can remove nothing while the total estimate stays above the ceiling. In the
31-step `cli/cli` round on an 8 GiB engine, the four passes that ran during
sessions removed nothing for that reason: the bytes they could remove were under
the ceiling while the whole estimate was above it.

The percentages of `M` size the limits only when the operator set neither
field. The fixed values, a maximum of 4 GiB and a target of 3 GiB, stay for an
engine that can't read `M`, and for the field an operator left unset beside one
they did set; they are provisional implementation defaults. They
remain subject to final tuning and canary evidence before shipping; that tuning
does not block the implementation. Configuration is under
`gc.dagqlCache.maxEstimatedBytes` and
`gc.dagqlCache.targetEstimatedBytes`. Both are absolute `int64` byte values;
zero resolves to the default of that field, and the resolved target must be
positive and lower than the maximum.

Before it estimates, `PruneMetadataEstimate` frees the classes that ended since
the last collection (joined into another, or made and never used), as the next
collection would: they hold no entry. When the estimate exceeds the maximum,
it:

1. snapshots active session roots and the retained graph in structural mode
2. computes active closure and candidates using `KeepDuration=0`, no filters,
   and the current deterministic order
3. gives each simulated collected result the same uniform structural credit plus
   what it holds of its own: its payload bytes, the frame bytes it holds alone,
   and its share of the external bytes, which are prorated among the results
   that own snapshots (among all results when none does), the remainder going to
   the lowest result IDs so that every pass over the same cache shares them alike
4. reuses the existing greedy ownership simulation until the target is reached
   or candidates are exhausted
5. applies persisted-edge cuts through the shared live collector, which frees
   the classes the cuts end
6. runs the snapshot garbage collection when roots were removed, and reports the
   final structural estimate, measured again after it so that it shows what the
   engine freed for the snapshots

The engine's automatic pass runs with `WithRemovableOnly`. A result a session
holds, and what it keeps alive, is in the estimate but can't be removed, and
against the estimate a pass would remove everything else for bytes it can't free.
With the option, steps 3 and 4 first simulate removing every candidate and take
the bytes that frees as the removable bytes. The pass removes nothing when they
are at most the maximum, and the engine blocks its monitor until a pass can
lower the estimate. When they are over it, the pass plans the shortest run of
candidates, in candidate order, that brings the removable bytes to the target.
The overshoot allowance doesn't apply to such a plan.

Structural snapshot mode skips physical size measurement, usage-identity
details, call labels, cloned call frames, digest derivation, and per-root report
entries. Structural output is one aggregate INFO record, emitted only after the
maximum is actually exceeded, plus aggregate trace events when e-graph tracing
is enabled. A manual request retains the existing detailed response for its disk
stage; its structural stage remains aggregate-only.

## Stop-The-World Avoidance

An important design goal is: prune should not become a stop-the-world GC.

The implementation addresses that in two ways:

### 1. Snapshot first, simulate later

The cache briefly takes a snapshot of the information it needs:

- current retained results
- incoming counts
- exact deps
- persisted-edge metadata
- measured sizes
- active session roots

Then it releases the lock and does the expensive reasoning outside the lock.
Structural planning carries the request context through active-root snapshotting,
graph snapshotting, active-closure traversal, candidate ordering, and ownership
simulation. It checks cancellation between phases and at bounded intervals
inside those O(N) loops, and discards partial planning state without cutting
persisted roots when canceled.

### 2. Apply actual cuts later

Only once the plan is chosen does the cache reacquire the live lock and attempt
to remove persisted edges from the real cache.

That means the slow part is simulation, not holding the live graph lock.

## The Snapshot Used For Prune

The prune snapshot is a simplified view of the live cache:

- one `pruneSnapshotResult` per live result
- incoming ownership count
- exact deps
- whether a persisted edge exists
- whether it is unpruneable
- persisted expiry

Disk mode additionally includes usage identities, physical size/detail fields,
and `pruneUsageIdentityState` for shared-storage identities. Structural mode
omits those physical fields and stores only the coarse per-result credit needed
by the shared planner.

This snapshot is enough to simulate edge cuts without touching live cache state.

## Active Closure

Before choosing prune candidates, the cache computes the active closure from
session roots.

This means:

- start from every result actively held by some session
- walk exact dependency edges
- mark the whole reachable set as active

Anything in that active closure is not a prune candidate, even if it has a
persisted edge.

This is an important subtlety:

- a result can be persistable
- and also currently active through a session
- prune will not cut it while it is still in that active closure

## Candidate Collection

Only results with persisted edges are considered.

Candidate collection skips results if:

- they have no persisted edge
- the persisted edge is unpruneable
- they are in the active closure
- they are recently used and not expired, according to `KeepDuration` in disk
  mode
- they do not match policy filters in disk mode

So pruning is not scanning "all results." It is scanning the persisted-root set
and applying a few simple eligibility rules.

Structural mode supplies no filters and `KeepDuration=0`, so active and
unpruneable protection are its only eligibility exclusions. Both modes recheck
the live persisted edge's unpruneable bit while holding `egraphMu` immediately
before a cut. A concurrent `MakeResultUnpruneable` upgrade therefore wins even
after snapshot planning.

## Candidate Ordering

The current candidate ordering is heuristic and intentionally simple.

Candidates are sorted roughly by:

1. expired before non-expired
2. least recently used first
3. oldest creation time first
4. larger reported size first
5. stable ID tie-break

This is not sophisticated. It is a basic heuristic.

In structural mode a candidate's size is its direct credit: the uniform share,
its payload bytes, the frame bytes it holds alone and its share of the external
bytes. Candidates tie on size only when those do, and when the time fields also
tie, the stable result ID is the final deterministic refinement.

There is a lot of room to improve this later.

## Greedy Simulation

The current reclaim planner is greedy.

It does **not** try to solve a globally optimal selection problem.

Given the current candidate order, it simulates cutting persisted edges one by
one until the target reclaim threshold is reached.

That is intentionally cheap and simple compared to trying to solve a more
optimal subset selection problem.

This is very much a "good enough for now" pruning strategy.

## What The Simulation Actually Simulates

The simulation state tracks:

- remaining incoming ownership count per result
- which results have already been collected in the simulation

Disk mode also tracks alive member count and measured size per physical usage
identity. Structural mode instead credits the same coarse byte value for each
result the simulation actually collects.

Applying a candidate means:

1. decrement that result's incoming count by one, representing cutting the
   persisted edge
2. if that reaches zero, enqueue the result for collection
3. when a result is collected:
   - mark it collected
   - in disk mode, decrement alive counts for its usage identities and reclaim
     bytes only when an identity's alive count reaches zero
   - in structural mode, add one coarse per-collected-result credit
   - decrement incoming counts of its exact deps
   - recursively collect newly unowned deps

This is why the simulation is "edge cut" based rather than "delete this result"
based.

## Shared Snapshot / Shared Storage Accounting

In disk mode, multiple results can represent the same underlying physical
storage.

This is handled through cache-usage identities.

The relevant interfaces are:

- `hasCacheUsageIdentity`
- `cacheUsageSizer`
- `cacheUsageMayChange`

The basic idea is:

- a result can expose one or more stable usage identities
- identical usage identities mean "this is the same physical storage for pruning
  size purposes"
- the cache chooses one owner result for each identity, currently the lowest
  `sharedResultID`
- only that owner result publishes the measured size
- reclaim bytes are only counted when the last alive member for an identity is
  collected

This is how pruning avoids double-counting shared snapshots or other shared
storage.

A snapshot's owner lease retains its whole parent chain, so a result's usage
identities are that chain, not only the snapshots its value reports. The usage
pass resolves each snapshot's parent outside the lock and adds the ancestors as
identities (`snapshotChains` in `dagql/cache_usage.go`). Ancestors are sized
directly by snapshot ID, since the value only knows how to size its own
snapshots. In practice:

- an image's lower layers count once, against the earliest result that retains
  them, so the `from` result shows the whole image
- a result stacked on others shows only its own layer while the results below
  it are alive, and pruning it is credited with only that layer
- once the results below are gone, the layers they left behind are charged to
  the result still retaining them

Parent links never change, so each pass reuses the parents and sorted chains
the previous pass resolved and keeps only the ones it visited. Rows on the same
snapshot share its chain slice. If any row's chain has an
unresolved link (a lookup failed, or the row appeared after sampling), the pass
is deferred like any other incomplete membership: a row missing ancestors would
let the simulation credit layers it still retains.

One case stays uncounted. A merge snapshot's recorded usage leaves out files
hardlinked from other merge inputs, and those inputs are not in its parent
chain. Once the inputs' results are collected, that data stays on disk with
the merge without being charged to it.

## Size Measurement

Disk prune needs approximate physical reclaim sizes, so it measures usage before
planning.

The flow is:

1. collect measurement inputs under read lock
2. release the lock
3. measure by usage identity outside the lock
4. publish the measurements back under lock

Important details:

- only materialized results with typed `self` values participate
- non-changing identities reuse existing measured size when possible
- changing identities (like mutable cache volume snapshots) are remeasured

This measurement phase is separate from candidate simulation, but the simulation
depends on its output.

Structural pruning never calls this physical measurement path. Its trigger,
target, and planning credit come only from `R`, `T`, and `C`.

## Policy Targets

`pruneTargetBytes` computes the reclaim target from policy thresholds.

The current logic is still policy-shaped rather than deeply semantic:

- `MaxUsedSpace`
- `ReservedSpace`
- `MinFreeSpace`
- `TargetSpace`

If thresholds are not triggered but the policy is effectively "prune matching
things anyway" (`All` or filters), the target becomes effectively unlimited.

That is how explicit disk-prune requests can still remove matching entries even
without disk pressure.

## Applying The Plan To Live State

Once the plan is built, the cache applies it against live state by calling
`removePersistedEdge` for each planned candidate.

This is where real-time drift matters.

Between snapshot time and apply time:

- some edges may already be gone
- some results may no longer be collectible
- ownership may have changed

The implementation accepts that.

If `removePersistedEdge` says the edge is already gone, prune just skips it.
This is fine. Pruning is best effort.

The same live path rechecks `unpruneable` under `egraphMu` in both disk and
structural modes before deleting the persisted edge.

The live apply path relies on the same ownership cascade used everywhere else:

- delete persisted edge
- decrement incoming ownership
- collect newly unowned results
- run `OnRelease`

## Containerd Leases And Actual Snapshot Cleanup

At a high level, dagql retention and pruning are expressed through snapshot
owner leases.

When a retained result owns snapshots, the cache ensures the snapshot manager
attaches a lease for that result's owner slots.

When a result is finally collected, its `OnRelease` cleanup removes those owner
leases.

Actual physical snapshot reclamation is then largely delegated to containerd:

- dagql removes the logical owner lease
- containerd metadata / GC handles actual resource cleanup

The prune path itself triggers snapshot metadata GC after it has actually
removed persisted roots. Structural reports deliberately have no per-root
entries, so this decision uses the aggregate removed-root count. The low-level
cleanup semantics are intentionally delegated to containerd rather than
reimplemented in dagql.

Removing a lease only marks the metadata DB dirty, and leases are released
outside any prune too: session teardown, failed execs, stopped services. So the
engine also tracks deletions through containerd's mutation callback and, at the
end of every GC pass, collects whatever is still pending, whatever the policies
decided (`snapshotGarbage` in `engine/server/snapshot_garbage.go`). The first
pass after startup always collects, since containerd's deletion count does not
survive a restart. This collection also runs with `gc.enabled=false`: disabling
GC stops the engine from choosing entries to drop, but nothing references this
data anymore.

Containerd's collection does not tell the snapshot manager which snapshots it
removed, and the manager keeps each snapshot's metadata in memory, and the
serialized content-hash tree of every hashed snapshot (about 100 bytes per
file) in a file under `worker/contenthash/` (see `cache_persistence.md`). So
after a collection that removed snapshots (`GCStats.SnapshotD` is set), on the
first collection after startup, and after a failed attempt, `snapshotGarbage`
runs `ForgetCollectedSnapshots`. It walks the snapshotter once and drops the
records, metadata, tree files, loaded hash records, recorded blobs and
imported-layer entries of snapshots that no longer exist, which also keeps
them out of later checkpoints. Candidates are picked under the manager lock
before the walk, so a snapshot created during the walk is never dropped. The
walk stats every snapshot, so it is skipped when nothing was removed.
Forgetting is best-effort: a failure is logged and retried after the next
collection, and does not fail the prune or GC pass, whose collection has
already reclaimed the data.

That is enough to understand the current prune story at a high level. The
lease/snapshot side can be documented in finer detail separately.

## Eq-Classes Freed As Pruning Ends Them

A prune removes results through the shared live collector, which frees each
eq-class the removal leaves with no term and no entry, and each class a union
joined away, as it finishes (`freeEndedEqClassesLocked`). Every live class keeps
its number: a number names its class for as long as the class lives. Freed
numbers are taken again by new classes; the class arrays keep their
high-water length. Structural pruning charges allocated class slots, which
are then the live classes and those ended since the last collection.

This keeps the e-graph structure tidy after repeated merge-and-prune cycles and
makes cuts lower the structural class term. It frees class slots, not the tables
of the maps that held the classes: the next section covers those.

## The Graph's Maps Are Rebuilt After A Prune

A Go map never gives back the tables it grew to. The maps of the graph grow with
the results, terms, classes and digests, and a prune that removes most of them
leaves each map holding the tables of its peak, which the structural weights then
have to count (`Map slack`, under the calibration section below).

The cache therefore copies a map that lost enough of its keys into a new map made
at its length (`rebuildGraphMaps`, `dagql/cache_graph_rebuild.go`):

- **What counts.** The runtime exposes no map's number of tables, so each map
  counts the keys deleted from it since it was made, at the cache's start or at
  its last rebuild (`mapSlack`). The counters are inside `idSetIndex` and
  `digestPostings`, for each of their two maps, and on the `Cache` for the plain
  maps (`graphSlack`). A deletion counts only when the map held the key, and every
  path counts, session release included, so the count also bounds what keys
  replaced at a steady length add.
- **When a map is due.** The map held at most its length plus its count of
  deleted keys at its peak. It is due when the model's tables for that number
  (`heapmodel.MapTables`) are at least twice the model's tables for its length:
  `MapTables(length + removed) >= 2 * MapTables(length)`.
  A map is one table up to 896 entries, and from there the smallest power of two of
  tables at 896 entries each, which is what `make(map, n)` sizes the directory
  to. The rule is the model's thresholds and nothing more, and it does not bound
  the tables a map holds: the runtime splits tables one at a time, so a map can hold
  a number of tables between two powers of two (a map of 1,792 entries can hold three
  tables where the model gives two), and a copy made at the length can take more than
  the model gives it. The rule can therefore select a map whose copy gains nothing,
  and select it again at the next prune after one key replaced, because the count
  starts again at its first deletion; each such copy costs the map's length once
  for each prune. It can also leave a map whose copy would free a table, when the
  model's tables for the length plus the deletions fall short of twice those for the
  length.
- **Which maps.** `resultsByID`, `resultIndexedDigests`, `persistedEdgesByResult`,
  `entriesByRecipe`, `egraphTerms`, `termInputProvenance`, `eqClassToDigests`,
  `egraphDigestToClass`, the four maps of the observed records (`observedByResult`,
  `observedByKey`, `observedLists` and `observedListsDropped`), and both maps of
  `egraphResultsByDigest` and of each `idSetIndex` of the graph (`graphMaps`). The sets inside the indexes, the
  slices that class numbers index, `eqClassExtraDigests` and the maps that only an
  import fills are left as they are.
- **When it runs.** At the end of a metadata prune that removed roots and of a disk
  prune that removed entries, before the metadata prune measures what it freed.
  A prune that removes nothing rebuilds nothing, nor does one whose removal loop
  ends in an error or a cancelled context; an error of the snapshot collection that
  follows the rebuild does not undo it. The end of a session rebuilds nothing. The
  counts stay when a pass doesn't rebuild, so the next prune that removes something
  finds the slack. When a prune removes the last result, the cache releases its
  maps, and keeps the count of `persistedEdgesByResult`, which that release leaves
  allocated.
- **How.** The pass reads which maps are due in one hold of the graph lock for
  reading, and holds the lock for writing for one map at a time: it checks that the
  map is still due, copies it, swaps it in and sets its count to zero. A swap
  changes no map's content. No code keeps a map across a hold of the lock except
  the walk that reads the store in pieces (`walkStoreLocked`), which ranges over
  `resultsByID` and `egraphTerms` while it lets the lock go. It already tolerates a
  map changing between two steps, and after a swap it goes on over the old map.
- **What it reports.** `CacheMetadataPruneReport.GraphRebuild` and
  `CachePruneReport.GraphRebuild` give the maps rebuilt, the entries copied, the
  time from the pass's start to its end, and the longest hold of the lock for one
  map. A pass that rebuilt maps also logs `dagql prune rebuilt graph maps`, with each
  map's entries and hold.

The estimate reports each of these maps' length and count of deleted keys
(`CacheMetadataEstimate.GraphMapEntries` and `GraphMapRemoved`, which
`GraphMapName` names), and the engine's metrics show them as
`dagger_dagql_cache_graph_map_entries{map}` and
`dagger_dagql_cache_graph_map_removed{map}`. The estimate does not charge them: a
heap profile is read against them, since the tables a map holds depend on how many
entries it has held, and a bound on its length from the number of results, terms,
class slots or digests can sit on the wrong side of a power of two of tables.

What it leaves: the sets inside the indexes keep the tables they grew to, and a
cache that serves a workload with no prune (the second workload's engine) keeps
the room its maps grew to, whatever the replacements at a steady length added.

## Usage And Metrics Reporting

The physical size-accounting machinery also feeds usage reporting.

`UsageEntriesAll`:

- snapshots current session roots
- measures result sizes
- builds sorted `CacheUsageEntry` values

The engine exposes that through `EngineLocalCacheEntries`.

So the disk-prune-size view and the user-visible cache-entry view come from the
same accounting path.

Structural pruning has Prometheus gauges for the estimate and for each term it
is built from, all set from one reading of the same O(1) estimate the trigger
uses (`cmd/engine/metrics.go`), so the terms of a scrape are those of the
estimate it shows:

- `dagger_dagql_cache_metadata_estimated_bytes`, the estimate;
- the counts `dagger_dagql_cache_metadata_results`, `_terms`, `_class_slots`,
  `_digests` and `_edges`, which the weights multiply;
- the byte terms `dagger_dagql_cache_metadata_offer_owner_bytes`,
  `_payload_bytes`, `_frame_bytes`, `_state_bytes`, `_usage_bytes`,
  `_usage_chain_bytes`, `_observed_bytes` and `_external_bytes`;
- the state term by structure, `dagger_dagql_cache_metadata_state_structure_bytes{structure="..."}`
  for `result_snapshots`, `result_lazy` and `row_complete_parts`, as the last
  pass that visited every result found them; `_state_refresh_unix_seconds`, when
  that pass completed; and `_state_bytes_since_refresh`, the part of the term
  that the results that joined or left since the pass hold, and what passes that
  stopped charged;
- the parts of the external bytes,
  `dagger_dagql_cache_metadata_external_snapshot_manager_bytes` and
  `_external_metadata_db_bytes`, and the groups of maps that add up to the first,
  `_external_snapshot_manager_part_bytes{part="..."}` for `records`, `imported`,
  `content`, `owned`, `leases`, `metadata` and `hash_files`. These are read
  together for one scrape but not with the estimate.

With them, the estimate under other weights, and each term against the part of
the heap that holds what it counts, can be worked out from a scrape and a heap
profile taken at the same time, without a prune. There are no per-type,
per-field, or per-root structural metrics.

A structural pass returns and logs only aggregate counts, estimates, outcome,
and duration. A below-threshold call emits no INFO
start/finish record. Manual pruning remains compatible with its existing
detailed response for disk-stage removals.

## Persistence And Restart

Structural pruning uses the existing persisted graph state and adds no fields.
Container part persistence now uses schema 18; older stores are wiped under the
ordinary format-version policy. This format change does not alter pruning.

A current-format cache imports normally. The startup GC scheduled after one second
can then trim cold roots if the imported estimate exceeds the maximum. The
oversized graph is necessarily loaded before that pass, so an upgrade can have
a temporary import-memory peak. This is a known limitation, not a schema hard
cut or permission to wipe worker state.

## Special Case: Core Typedef Retention

The static core schema typedef graph is intentionally retained for the life of
the engine.

`core/schema/coremod.go` does this by calling `MakeResultUnpruneable` on the
typedef results when building the core schema view state.

That means:

- these typedef results are retained even after sessions end
- prune skips them entirely

This is one of the clearest examples of "engine-owned lifetime" rather than
session-owned or merely persistable lifetime.

## Calibration And Scale Evidence

### Weights And Counted Memory Against The Heap

The weights come from heap-reachability profiles of an engine at rest. A
profile finds every live object and the path of roots and fields that holds it,
so it gives the bytes under each field of the cache, which a profile of
allocation sites cannot (it names who allocated, not who holds). The structures
that the graph weights stand for are the fields of the e-graph and of the entry
(`sharedResult`) that the profile finds under the cache, and each is assigned to
the term it grows with:

| Term | Fields |
| --- | --- |
| result (`R`) | the entry itself, `entriesByRecipe`, `resultTerms`, `outputEqClassResults`, `resultsByID`, `resultOutputEqClasses`, `persistedEdgesByResult`, `recipeKeys` and the entry's small fields |
| term (`T`) | `egraphTerms`, `termInputProvenance`, `inputEqClassToTerms`, `egraphTermsByTermDigest`, `outputEqClassToTerms`, `termResults` |
| class slot (`C`) | `egraphParents`, `freeEqClassIDs`, `egraphUses`, `endedEqClasses`, `egraphRanks` |
| digest (`D`) | `egraphDigestToClass`, `egraphResultsByDigest`, `resultIndexedDigests`, `eqClassToDigests`, `eqClassExtraDigests` |
| edge (`E`) | the entry's `deps` and `depParents` |

Two assignments are an average and not a count. `persistedEdgesByResult` has one
retention record for each result that has one, which a cold scalar can have with
no dependency and a dependency does not add, so it is charged to the result
(an average over the share of results with records) and not to the edges.
`termResults` has a member for each association of a term with a result, so its
charge to the term is an average over the results of each term.

Three structures of the entry are in no weight, and no term counts them. They are
the measured gaps of the count:

| Structure | Calibration | After a prune | After a prune, rebased |
| --- | ---: | ---: | ---: |
| the entry's `partGate` (the part gate cell, installed by `partGateCell`) | 0.4 MiB | 0.2 MiB | 2.1 MiB |
| the entry's `$sub_objects$` (objects of the entry that the profile does not name) | 1.1 MiB | 12.1 MiB | 2.1 MiB |
| `onRelease`, the release functions of the results | 2.9 MiB | 4.6 MiB | 3.8 MiB |

The state term `S` counts three other structures (the snapshot links, the lazy
state and the complete parts) and none of these. The profile puts `partGate` and
the entry's `$sub_objects$` in its entry category, which the fit reads together
with its graph category, and `onRelease` in its state category, which the fit
does not read. So a ratio over the graph and entry categories as a whole would
contain the first two gaps and not `onRelease`; the ratios below are over the
fields that the weights stand for. The graph category holds one more structure that
no weight counts, `ongoingCalls` (0.09 MiB at each profile).

Two profiles of an engine that rebuilds the maps of its graph after a prune
(`rebuildGraphMaps`) give the bytes a unit takes. One is of an engine that served the
16-step round of `cli/cli`, at the first probe after a prune that removed 24,032
persisted roots and rebuilt 18 maps (88,386 results). The other is of an engine that
served the second workload and ran no prune (95,994 results, at probe 16). The
bytes each holds under the fields of a term, over the term's count at the same
moment:

| Bytes for each | `cli/cli` | Second workload | Fitted (rounded) | Weight before this fit |
| --- | ---: | ---: | ---: | ---: |
| result | not read | 965 | 958 kept | 958 |
| term | 506 | 415 | 427.8 (428) | 630 |
| class slot | 28 | 20 | 21.1 (21) | 37 |
| digest | 232 | 235 | 234.9 (235) | 312 |
| edge | not read | 27.8 | 21 kept | 21 |

Each weight of a term, a class slot and a digest is the least-squares fit over the
two profiles, per term, with each profile's error taken against its own memory: the
profile's live heap less every group outside the cache, 858.9 and 483.6 MiB. The
second workload has more terms, class slots and digests than `cli/cli`, so it weighs
more in the fit, and `cli/cli`'s terms are counted under their bytes (428 against
506). The metrics scrape of each is the one taken after the probe's forced
collection.

**The bytes of a result and of an edge are not read from the `cli/cli` profile.**
The profile has 30,384 `sharedResult` objects by type for 88,386 results, so at
least 58,002 results were not reached by type, where the profile of that engine before
the rebuild has 97,136 for 97,075 and the second workload's 96,126 for 95,994. What
those results hold sits under `resultsByID > $sub_objects$`, 220.3 MiB in 2.8 million
objects, where earlier profiles had 4.5 MiB in the map's tables and the results'
contents under their own fields. The map reader of goref (`mapiter.go`)
returns for the whole map when it fails to load one table, and what is left of the
map is then scanned without types. Why it fails for this map is not known, and
whether the rebuild causes it was not tested. A result's bytes and an edge's (the
`deps` and `depParents` of the results) are fields of the results, so they are
missing: `deps` holds 5.51 MiB for 954,337 edges, and one `uint64` for each edge
needs 7.28 MiB. That check shows bytes that are missing and does not show that a
profile that passes it is read in full; the second workload's profile passes it
(3.07 MiB against 2.68 MiB needed), and has 96,126 `sharedResult` objects by type for
95,994 registered results. Those two counts do not show that each registered result was
reached, only that there are at least as many objects as results; that would take a
match of the identities. The fields of
the terms, class slots and digests are fields of the cache and not of a result:
`*egraphTerm` has 128,252 objects for 128,252 terms. A result's weight stays at 958,
the fit over three earlier profiles of `cli/cli` (904 to 1,056 bytes for a result),
which agrees with 965 from the second workload's profile and 959 from a profile of
`cli/cli` after them. An edge's weight stays at 21: the second workload's profile
gives 27.8 bytes for an edge, a profile of `cli/cli` before the rebuild gives 19.8
(the rebuild does not change these slices), and the fit over the two is 21.5.

How the weights count what the two profiles hold under the fields of the graph (the
count over the bytes). The first two columns are over the terms, class slots and
digests, which both profiles read; the last is over all five terms, which only the
second workload's profile reads:

| Weights | `cli/cli`, T C D | Second workload, T C D | Second workload, R T C D E |
| --- | ---: | ---: | ---: |
| Before this fit: 958, 630, 37, 312, 21 | 1.29 | 1.44 | 1.24 |
| These: 958, 428, 21, 235, 21 | 0.91 | 1.02 | 1.00 |
| Fitted on the second workload only | 0.89 | 1.00 | 1.00 |
| Fitted on `cli/cli` only | 1.00 | 1.12 | |

Fitted on one profile and read on the other, the weights are 11% and 12% off. That
is the error of these terms on a workload other than the one the weights were
fitted to.

**Charging each map by its layout was tried and not taken.** The estimate reports
the length of each of the 24 maps, so each could be charged by
`heapmodel.MapLayout.Bytes` at its length, with weights fitted to what the layouts
leave. Over the same terms, class slots and digests, it counts `cli/cli` at 0.96 and
the second workload at 1.01 when fitted on both. Fitted on one profile and read on the
other it is 5% off in both directions (0.95 on `cli/cli` fitted on the second
workload, 1.05 on the second workload fitted on `cli/cli`), against 11% and 12% for the
fixed weights, so it generalises better. The bytes that remain for a unit when the
layouts of its maps are taken off are:

| Remainder for each | `cli/cli` | Second workload |
| --- | ---: | ---: |
| term | 274 | 231 |
| class slot | 28 | 20 |
| digest | 112 | 118 |

It was not taken for three reasons. The gain is small: on `cli/cli`, the fixed
weights leave 9.7 MiB of those fields uncounted and the layouts 4.3 MiB, which is 5.4 MiB
(0.5% of a 1 GiB estimate), and fitted on one profile and read on the other the
difference is 6.3 MiB. The estimate would carry code that charges 24 maps by their
layouts, with a slot size for each map type that has to change whenever the map's
key or value type does, and the prune's simulation (`metadataDirectResultBytes`),
which prices what a prune frees by per-unit weights, would no longer match it:
a layout charge falls only when a map's length crosses a table bracket, and a rebuild
keeps the length, so it does not change at a rebuild. And it does not count the slack
that sessions ending leave in the maps between prunes, 17.8 MiB on the second workload,
which is the same order as what it gains.

The layout does not explain why a term holds 22% more in `cli/cli` than in the second
workload, 506 against 415 bytes. The model gives each of the term maps 256 tables in
both workloads (the `cli/cli` profile shows 256 in each; the second workload's does not
separate `egraphTerms`, `termInputProvenance` or `egraphTermsByTermDigest.one`, so 256
is the model's figure there), the layouts charge them alike, and the remainders still
differ by 19% (274 against 231). What does differ between the workloads is the number
of keys of the class-keyed indexes that hold several members, each of which takes a
set: `inputEqClassToTerms` holds 12,296 for 128,252 terms (9.6%) in `cli/cli` and 7,803
for 175,019 (4.5%) in the second workload. The bytes of those sets were not measured, so
that is a reading and not a finding.

### Map slack

The profiles that the weights were fitted to hold more bytes in the maps of the
graph than the model gives for their length, so the bytes that the weights were
fitted to include that room. Three profiles of an engine that did not rebuild its
maps gave the first fit, and are the table that follows; the two profiles of the
refit are after it. A profile gives the tables of a map as the objects of
the map's leaf (two for each table and two for the map), and `heapmodel.MapLayout.Bytes`
gives the bytes that a length needs. The difference is the slack. Most maps have
a length that is only bounded, by the number of results, class slots, digests or
terms. A smaller length gives an equal or smaller modeled size, so the difference
at the bound is a floor on the difference at the true length, summed over the
maps where it is positive. `entriesByRecipe` has no such bound: its length is
estimated as the key strings that the profile attributes to its field, which can
be fewer than its entries when a key shares bytes that the profile attributes
through another path, so its slack is an estimate. The one-member maps of
`inputEqClassToTerms` and `outputEqClassToTerms` share a leaf that the profile does
not divide, so they are compared together with two maps at the bound. At the
three profiles of the first fit, the slack of the maps that the profile separates is:

| Maps | Calibration | After a prune | After a prune, rebased |
| --- | ---: | ---: | ---: |
| keyed by results, bounded: `resultsByID`, the one-member maps of `resultOutputEqClasses` and `resultTerms`, `resultIndexedDigests` | 5.9 MiB | 11.8 MiB | 11.8 MiB |
| keyed by digests, bounded: `egraphDigestToClass`, the one-member map of `egraphResultsByDigest` (separated only in the calibration and rebased profiles) | 0 | 6.7 MiB | 8.1 MiB |
| keyed by class slots, bounded: `outputEqClassResults`, `eqClassToDigests` (not separated in the rebased profile), the two one-member maps of `inputEqClassToTerms` and `outputEqClassToTerms` together | 3.4 MiB | 0 | 2.3 MiB |
| **floor** | 9.3 MiB | 18.4 MiB | 22.1 MiB |
| `entriesByRecipe`, estimated | 1.7 MiB | 3.3 MiB | 3.3 MiB |
| floor and estimate | 10.9 MiB | 21.8 MiB | 25.5 MiB |

The floor is 8.0%, 7.6% and 8.7% of the graph and entry categories, and 2.2% of the
live heap in the rebased profile; with the estimate it is 9.4%, 9.0% and 10.0%.
The figures leave out what the profile does not separate: the maps of the terms
(`egraphTerms`, `termInputProvenance` and `termResults` at some probes), the sets
inside the maps, and the maps of the entries.

Two measurements of a map of results to pointers show how a map can hold more
tables than its length needs. The profiles do not record which of them, or what
peak, gave the maps of any one profile their tables, and the engine of those profiles
did not rebuild its maps:

- **Removals.** A map grown to 150,000 entries with half of them deleted is
  2.26 MiB (16-byte slots), 3.33 MiB (24-byte slots) or 5.01 MiB (32-byte slots)
  smaller when its entries are copied into a map made at their number. Those are
  the savings of rebuilding these scratch maps.
- **Replacing entries at a steady length.** A map of 37,502 entries (65.4% of the
  split load of 64 tables) takes no more heap when each of its keys is deleted once
  and a new key inserted in its place, three times over. Maps of 45,875, 51,609 and
  54,476 entries (80%, 90% and 95%) take 1.07, 1.11 and 1.04 MiB more by the second
  pass, with their length unchanged. That is about the 1.13 MiB that doubling the
  tables of a map of this size takes, which is how I read it: the run measures
  bytes.

Copying a map into one made at its length takes 1.6 to 2.1 ms for a map of 75,000
entries kept and 22 to 53 ms for 500,000, measured on a map alone. A prune that
removed something does it for the maps that lost enough keys (the rebuild, above).

The two profiles that the weights were refitted to were taken of an engine that
rebuilds. The maps they separate hold this slack, in the same way (the tables the
profile shows against the model's at the exact length that the engine reports for
each map):

| Profile | Slack in the maps it separates | Where |
| --- | ---: | --- |
| `cli/cli`, after a prune that rebuilt 18 maps | 4.7 MiB | `eqClassToDigests` and `termResults.one` 2.26 MiB each (256 tables held, 128 modeled), the `.many` maps of `inputEqClassToTerms` and `outputEqClassToTerms` 0.16 MiB |
| the second workload, no prune | 17.8 MiB | `resultIndexedDigests` 5.01, `entriesByRecipe` 3.33, and 2.26 each for `resultsByID`, `resultOutputEqClasses.one`, `outputEqClassResults.one` and `resultTerms.one`, which hold 256 tables for 128 modeled |

The `cli/cli` slack comes from the order of events. The rebuild copied
`eqClassToDigests` at 126,123 entries and `termResults.one` at 133,281, and three test
sessions ended after it. The maps lost 18,644 and 20,720 entries net (19,272 and
21,348 keys deleted, some replaced by new ones) and hold 107,479 and 112,561. The
results a running session holds are not removed by a prune, and leave the maps when
the session ends, after the rebuild. Three maps are due at the next prune: these two,
and `inputEqClassToTerms.many` (12,296 entries and 6,249 deleted keys model to 32 tables
against 16). `outputEqClassToTerms.many` is not: 6,046 entries and 829 deleted keys
model to 8 tables, as 6,046 does. The 0.16 MiB is measured for the leaf that the two
`.many` maps share. The six maps that the profile does not separate are not due by
the same rule. The second workload's slack is a limit: its sessions ended
640,964 results and no prune ran, so no rebuild did, and the cache keeps the tables
that the results had at their peak. The slack of the maps that the profile does not
separate, or separates only in part (for example `persistedEdgesByResult`, which shows
11 of 128 tables), is not in these figures.

The three populations of the whole-cache test are a check on the weights and not
a fit: the estimate of each is between 0.8 and 1.4 of its heap
(`core/cache_estimate_combined_test.go`).

The memory that is counted by what it holds is checked against the heap by tests
that build the values as the engine builds them, keep them, and compare the bytes
counted with what a collection finds live (after two collections, as
`runtime.ReadMemStats` reports `HeapAlloc`). The tests must stay in their
bands, which sit around 1: a count far below the heap lets the engine hold more
than its budget, and one far above it prunes what it could keep.

| Test | Counted / heap |
| --- | ---: |
| `TestFrameBytesTrackTheHeapOfClonedFrames` (30,000 cloned call frames) | 1.01 |
| `TestCachePayloadBytesTrackTheHeapOfRealisticValues`, containers | 0.96 |
| ... directories | 0.98 |
| ... files | 1.09 |
| ... module objects | 1.06 |
| `TestMemoryBytesTracksTheHeapOfTheEnginesMetadata` (`internal/fastbolt`, read back after it is built) | 1.00 |
| `TestMemoryBytesTracksTheHeapOfALoadedManager` (`engine/snapshots`) | 0.94 |
| `TestMetadataEstimateTracksTheHeapOfMixedCalls` (30,000 calls, the whole estimate) | 0.97 |
| `TestMetadataEstimateTracksTheHeapOfAWholeCacheBeforeAndAfterAPrune` (`core`), light scalars | 1.10, 1.06 after a prune |
| ... heavy containers with snapshots | 1.10, 1.03 after a prune |
| ... a mix of both | 1.12, 1.04 after a prune |

The test of mixed calls builds calls with a receiver, arguments of five kinds
and extra digests on a real cache, and the last three rows come from one test
that puts the parts together, which the tests of the parts can't do. It fills one
cache with real core values (integer fields of a shared container, and
containers with the fields of a real one, a recipe that mounts twelve files, the
copy of those files that an evaluated mount holds, and a receiver), a real
snapshot manager and a real metadata database, wired in as the cache's external
bytes the way the engine wires them, and compares `MetadataEstimate()` with the
live heap before and after a prune that removes about half, which also collects
half of the snapshots. Each population must be between 0.8 and 1.4 before and
after. It checks that the external bytes fall with the collected snapshots. After
the prune the ratio is lower in each population, because the estimate falls with
the results removed and the heap falls by less. The test takes about 0.3 s.

The test leaves out what only the engine has: results that own snapshot links
(so a prune's proration among owners is tested on its own), overlay mounts and
the records of pulled content, and the engine's own layout of the metadata
database. Whether the whole estimate follows the heap of a real workload is
measured on the engine itself, by comparing the `afterPruneEstimatedBytes` and
the external bytes of its `dagql metadata prune finished` record with the live
heap in a heap profile taken after the prune. The record carries every term of
the estimate, before the prune and after it (results, terms, class slots, digests,
edges, offer owner bytes, payload bytes, frame bytes, state bytes and external bytes), so the estimate
under any weights can be worked out from the records.

### Earlier Benchmarks

The benchmarks in `dagql/cache_metadata_prune_benchmark_test.go` that follow
were run before the frames, the values and the snapshot metadata were counted,
with the weights 3,072, 512 and 768, in isolated processes on 2026-08-05 with
Go 1.26.5, Linux amd64, and 16 logical CPUs. `HeapAlloc` endpoints use `runtime.GC` plus
`debug.FreeOSMemory`; peak `HeapInuse` is sampled every 5 ms. RSS comes from
`/usr/bin/time -v` and therefore includes fixture setup as well as the timed
operation.

At 200,000 results, all named metadata-dominated fixtures put both population
and prune estimate-to-post-GC-heap ratios inside the required `[0.5, 2]` band:

| Fixture | Population ratio | Prune ratio | Pass time | Sampled scratch | Automatic log |
| --- | ---: | ---: | ---: | ---: | ---: |
| Minimal persisted scalar | 1.437 | 1.468 | 3.333 s | 161,308,672 B | 878 B |
| No-match `Directory.glob` shape | 1.213 | 1.235 | 4.321 s | 159,817,728 B | 878 B |
| Rich eight-argument call | 0.811 | 0.821 | 3.333 s | 160,022,528 B | 878 B |
| Shared dependency | 1.232 | 1.255 | 3.507 s | 163,840,000 B | 878 B |

The 200,000-result churn benchmark retained a 2,000-result unpruneable floor.
Its baseline-to-peak, peak-to-session-release, and pre-to-post-compaction ratios
were 1.463, 1.561, and 1.649. The transitions were well above the 0-byte no-op
control delta. Session release took 1.395 s. Forced compaction took 11.335 ms,
reduced class slots from 202,000 to 2,000, and reduced post-GC `HeapAlloc` from
143,694,784 B to 50,541,296 B. The final floor estimate was 8,704,000 B.

A separate sparse forced-compaction measurement allocated exactly 1,000,000
class slots, released all but the same 2,000-result unpruneable floor, and then
timed the `egraphMu` write-lock hold. Compaction reduced the slots from
1,000,000 to 2,000 in 31.709 ms; the fresh benchmark process reached 4,341,664
KiB maximum RSS.

Those churn and sparse figures predate freeing classes as they end: the
churn's session release now frees its 200,000 classes in its own collection,
and there is no compaction to time.

At one million results, each fixture had `R=T=C=1,000,000` before pruning and a
4,352,000,000-byte estimate. Every fixture ended with zero results, terms, and
class slots. The no-match and shared fixtures cut 999,999 persisted roots plus
their common dependency; the other fixtures cut one million roots.

| Fixture | Pass | Ratios (population/prune) | Setup `HeapInuse` | Sampled scratch | Post-prune retained `HeapAlloc` delta | B/op; allocs/op | Max RSS | Aggregate log |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Minimal scalar | 14.276 s | 1.330 / 1.373 | 3,904,937,984 B | 874,266,624 B | 100,561,664 B | 946,794,944; 4,024,650 | 4,792,036 KiB | 895 B |
| No-match glob | 27.318 s | 1.132 / 1.162 | 4,705,189,888 B | 863,895,552 B | 100,569,480 B | 954,501,544; 5,024,617 | 5,583,412 KiB | 892 B |
| Rich call | 22.666 s | 0.776 / 0.790 | 6,930,653,184 B | 888,102,912 B | 100,284,368 B | 946,499,064; 4,024,612 | 7,846,152 KiB | 894 B |
| Shared dependency | 25.996 s | 1.149 / 1.180 | 4,741,349,376 B | 854,089,728 B | 100,719,232 B | 954,723,512; 5,024,641 | 5,612,572 KiB | 892 B |

The one-million-result estimate read took 6.524 ns/op with zero allocations.
Structural snapshot construction held the graph read lock for 1.004 s and
allocated 277,832,800 B in 1,004,099 allocations. The matching existing disk
snapshot baseline took 2.025 s and allocated 357,825,304 B in 4,003,851
allocations. Structural mode exceeds the 500 ms review threshold but remains
well below the current disk-mode baseline. All full passes completed inside the
30-second pressure throttle, and all sampled scratch peaks fit inside the
1,073,741,824-byte maximum-to-target gap. The no-match fixture's 27.318-second
pass is close to that gate and should be watched when these structures change.

The unchanged schema-17 import benchmark preserved all `R`, `T`, and `C` counts.
At 200,000 results it imported an 85,123,128-byte database in 3.543 s, with
826,048,512 B sampled peak additional `HeapInuse`. At one million results it
imported a 426,000,440-byte database in 25.982 s, with 4,432,961,536 B sampled
peak additional `HeapInuse` and 7,343,756 KiB maximum process RSS. This confirms
the known temporary import peak before startup pruning; it is not included in
the pruning scratch-gap gate.

## Limitations Of The Current Algorithm

The current algorithm is intentionally basic.

Important limitations:

- candidate ordering is crude
- the planner is greedy, not optimal
- it does not reason about richer value/cost tradeoffs
- disk mode relies on approximate/current physical size measurements
- structural mode counts frames, values and snapshot metadata by the lengths and
  capacities they hold, so it does not model payloads that a value does not
  report, a map that has grown larger than its entries need or that has not
  shrunk after deletions (the maps of the graph are copied after a prune that
  removed something; the sets inside them are not), allocator fragmentation, the free heap the Go runtime
  has not returned, or the memory of running execs, which an engine's container
  shares with its heap
- the full O(N) snapshot and simulation allocate substantial temporary memory
- it accepts drift between snapshot time and apply time

This is not trying to be the final word in pruning quality.

It is a straightforward best-effort heuristic that works with the current cache
ownership model.

## Short Summary

The current dagql prune model treats persisted edges as prunable retention roots
and protects live session closure and unpruneable roots. Disk mode uses measured
physical size and worker policies. Structural mode triggers automatically or
manually from the estimate (the weighted `R/T/C` graph cardinalities plus
the bytes of call frames, reported payloads and snapshot metadata that are
counted by what they hold), and credits each result an equal structural share
plus the frame and payload bytes it holds and its share of the snapshot
metadata, without physical details. Both modes reuse the same graph
snapshot, greedy ownership simulation, live unpruneable recheck, persisted-edge
cuts, normal ownership cascade, and containerd lease cleanup.
