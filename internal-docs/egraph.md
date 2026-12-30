# DagQL E-Graph Cache

This document describes the current `dagql` cache implementation centered on
the e-graph: the graph itself is package `dagql/egraph`, and `dagql/cache.go`,
`dagql/cache_egraph.go` and `dagql/cache_graph.go` are the cache around it.

The code is the source of truth. This doc is meant to make the current model
faster to load into your head, not replace reading the code.

For test-running and debugging workflow, see
`../skills/engine-debugging/SKILL.md`. This doc is about how the cache is
structured and how it behaves.

## What This "E-Graph" Is Here

This is not a full rewrite engine or a generic academic e-graph implementation.
In practice, the important pieces are:

- equivalence classes of digests
- symbolic terms keyed by operation shape plus canonical input eq-classes
- congruence repair when eq-classes merge
- separate materialized results attached to terms and digest indexes

The useful mental model is:

1. A call is named by its recipe, and what an entry holds by a digest of its own.
2. Some different calls can still be known equivalent because they produce the
   same output.
3. The cache stores those equivalences as digest eq-classes.
4. Structural lookup uses a term:
   `selfDigest + canonical input eq-classes -> output eq-class`.
5. Actual cached payloads are `sharedResult`s hanging off the graph, not nodes in
   the graph itself.

So the "e-graph" part is the classes and the congruence closure over terms.
The cache behavior around ownership, sessions, persistence, and lazy payloads
lives around it.

## Identity Layers

There are six distinct identity layers worth keeping separate in your head:

1. **Recipe digest**
   - The authoritative identity of a specific call recipe.
   - Derived from `ResultCall` / `call.ID`.
   - It names what was asked, and not what came back. Telemetry and recipe IDs go
     by it.

2. **Call key (K)**
   - The call, hashed as its recipe is, with each result that it takes replaced by
     the V of that result (`Cache.callKey`).
   - Used for exact request lookup first.

3. **Value digest (V)**
   - Names what an entry holds (`dagql.ValueDigest`).
   - It is K if the step follows from its inputs. If another run of the step can
     give another result, V names the run.
   - `runs.md` describes K, V and runs. If no step at or below a call can give
     another result, its recipe digest, K and V are one digest.

4. **Extra digests**
   - Additional equivalence evidence attached to a result or request.
   - The most important one is content digest.
   - They do not replace recipe identity; they enlarge equivalence.
   - Some only find a result and say nothing of what it holds, such as one made
     from what the call was given (`findsOnly`). Those join nothing.

5. **Structural term**
   - A symbolic cache lookup key made from:
     - self digest
     - canonicalized input eq-classes
   - This is the real "e-graph lookup" key.

6. **Shared result ID**
   - A local cache identity for one materialized result payload.
   - This is not semantic identity. It is ownership/lifecycle identity inside the
     current cache instance.

## The Core Invariant

The most important invariant is:

- recipe digests identify specific calls
- value digests identify what entries hold
- eq-classes identify interchangeable outputs
- terms express congruence over equivalent inputs, for the calls that follow from
  their inputs
- `sharedResult`s hold real payloads and lifecycle state

That separation is why the implementation works as well as it does:

- lookup can stay symbolic and cheap
- ownership does not depend on the e-graph shape
- multiple materialized results can share one output eq-class
- a hit can preserve request-facing recipe shape while still reusing an
  equivalent output

## Main Data Structures

### Cache Lock Domains

`dagql/cache.go` splits the cache into three main lock domains:

- `callsMu`
  - in-flight call bookkeeping
  - arbitrary in-memory call maps

- `sessionMu`
  - per-session result ownership tracking
  - per-session resource handles
  - per-session lazy span tracking

- `egraphMu`
  - eq-classes
  - terms
  - result indexes
  - dependency ownership graph
  - persisted edges

This split matters both for correctness and performance. In particular, recent
fixes deliberately avoid cross-locking `callsMu` and `egraphMu` in observational
paths.

### The Graph

`Cache.graph` is an `egraph.Graph`. It has the digests, their classes, the terms
and which entries a digest finds. It has no payload: an entry is a number in it
(the `sharedResultID`), with until when the entry can be used. `egraphMu` guards
it, for reading while it is asked and for writing while it is told.

The graph keeps its rows in pages without pointers, and rows name each other by
number, so the garbage collector doesn't scan them. A row that is freed is used
again by the next one. The pages themselves are given back only when the cache
is empty (`maybeResetEgraphLocked`).

The rest of the cache asks and tells it through the methods of
`dagql/cache_graph.go`:

- `teachGraphLocked`: a call gave this result
- `leaveGraphLocked`: a result leaves
- `settleGraphLocked`: what follows from classes that were joined
- `classOfDigestLocked`, `classOfEntryLocked`, `entriesOfClassLocked`,
  `digestsOfClassLocked`, `labeledDigestsOfClassLocked`, `termsOfClassLocked`:
  what is in a class
- `digestsFindingEntryLocked`: what an entry is posted under
- `pinDigestsLocked`, `unpinLocked`: classes stay until they are unpinned

### Eq-Classes

- every known digest is in one eq-class
- a class has at most one number (`eqClassID`), which names it until the class
  is joined into another or goes, and can name another class after that
- to say that two digests are equal joins their classes

A class stays while something uses it: an entry whose value is in it, a term
that has it as an input or as its output, or a pin. It goes with all of its
digests as soon as nothing does.

A class also has the labeled digests that calls gave with a label, such as a
content digest. They are facts of the class, and not what a lookup reads first:
that is what results are posted under.

What the cache keeps by class number follows the classes: the read index has the
classes it names stay with pins, and asks the graph after each join which pins
had a class that was joined into another (`TakeMovedPins`).

### Terms

A term is a call as the graph knows it (`egraph.TermInfo`):

- the self digest
- the class of each input, and whether any call had a result there or a digest
  alone
- the class of the output

Important detail: terms are symbolic only. They do **not** hold payloads.

A term is found by a key over its self digest and its inputs' classes. That means
if input eq-classes are joined later, the term has another key. That is what
congruence repair does.

If a call can give another result each time it runs, each run of it has a term
with an output of its own (`TermInfo.Differs`), so several terms can have one key.

### Materialized Results

Materialized results are `sharedResult`s in `dagql/cache.go`.

These hold:

- payload (`self`, `hasValue`, `isObject`)
- authoritative `ResultCall`
- dependency edges (`deps`)
- session resource requirements
- snapshot ownership links
- TTL / prune metadata
- persisted envelope for imported lazy payloads
- ownership count (`incomingOwnershipCount`)
- dependency-attachment barrier state
- lazy-evaluation state

This is a major design point: the e-graph decides equivalence, but the
`sharedResult` owns the payload and lifecycle.

### Results In The Graph

An entry of the graph is in one class at most, the class of the digest that names
its value (V). A later call that gave it says that more digests are of that value,
and their classes are joined:

- its extra digests, but for those that only find a result (`findsOnly`)
- its key, if both the call and the step that made the value follow from their
  inputs (`callCanDifferLocked`)

Two things find an entry by a digest:

- **Postings.** A result is posted under the key and the extra digests of each
  call that gave it, in the order the cache learned of them
  (`digestsFindingEntryLocked`). A posting says that the digest finds the entry,
  and nothing of what the entry holds.
- **Its class.** Every digest of the class finds all of its entries
  (`entriesOfClassLocked`).

A lookup reads the postings of the call's key first (see "Lookup In Detail"). One
posting of a key can also mark the current entry of the call. When a run of the call
ends, its publication then takes that entry, or puts the new value in it if it has
expired, instead of adding a second entry. `dagql/cache_current_entry.go` has the
rules and the exceptions.

A save writes the postings that an entry's class doesn't say, and the first posting
of each digest, so that a call keeps its answer across a restart
(`savedPostingsLocked`).

## Why Terms And Results Are Separate

One output eq-class can have multiple materialized results.

For example:

- different sessions may have compatible but not identical attached resources
- a result may be imported from persistence and later re-materialized
- the cache may know several digests are equivalent before it has canonicalized
  down to one surviving payload

So a term leads to a class, and a lookup picks one of the results of the class
that the session may have.

## How Call Identity Feeds The E-Graph

The e-graph consumes structural identity produced upstream by `ResultCall`.

The relevant derivations are in `dagql/result_call_frame.go` and
`dagql/cache_value_digest.go`:

- `ResultCall.SelfDigestAndInputRefs` derives structural identity.
- `Cache.callKeys` derives the call's key.
- `ResultCall.ContentPreferredDigest` derives content-preferred identity.

The shape is:

- receiver contributes as an ordered structural input
- ID-valued literals contribute as structural inputs, not self bytes
- implicit inputs contribute to self digest
- module contributes as an input, not self

Each input that is a result is named by its V, both in the term and in the key. The
module is the exception, because it is the code that the call runs and not a value
that the call reads. It is named by its implementation digest where it has one
(`codeOfRef`). So is an argument that is declared to be such a module
(`Argument.Code`).

That distinction is why structural equivalence works: the cache can say
"same operation over equivalent inputs" without flattening the whole call into
one undifferentiated digest.

Content-preferred identity is related but separate. If a `ResultCall` has an
explicit content digest, `ContentPreferredDigest` returns it, or the content name
beside it (see below); otherwise, it hashes the call shape while recursively
preferring content identity for referenced results. It does not replace the
authoritative recipe digest.

A content-preferred digest is derived once, and a record takes it to other engines. It
counts an input by its content digest or else by its recipe, whichever run of the
input's call this is. So a service has the same hostname on every engine, and keeps it
when its commands run again. Callers need that, because they put the hostname into
strings that the cache holds on to. But such a digest doesn't say what a result holds.
Services over two runs of one command have the same digest, so a session that uses both
gets one process for them, over the run of the one that started first.

A digest of a value that holds results, such as an object of a module, counts each of
them by its held digest instead (`HeldDigest`). That is the first of these that the
result has:

- its content digest, unless that only finds the result (`JoinableContentDigest`)
- its V, if its step can give another result each time it runs
- a hash of its call, with each input counted in the same way, and the module that the
  call runs counted by its implementation digest where it has one

Held digests are derived anew for each value that gets a digest.

Such a digest can become the content digest of the value (`Result.WithDigestOver`). For
example, the content digest of a copy is made of the held digests of the container and
the directory. It tells the runs below the copy apart, so a content-preferred digest
can't count the copy by it. Where it counts a run, the engine therefore also derives it
from content-preferred digests and records that as the copy's content name, in
`ResultCall.ContentPreferred`. Content-preferred digests count the copy by its content
name. A saved or sent record keeps the content name, and a result that gets another
content digest loses it. The cache finds and joins nothing by a content name.

So choose the digest by what has to follow from it:

- Where two values with one digest are taken for each other, count results by their
  held digests. That is so for a content digest, for the handle of a module's secret or
  host socket, and for a key that shares an answer outside of the cache, such as what a
  session lists of a Git remote with a provider's credentials.
- What has to stay the same when a command runs again takes the content-preferred
  digest. That is so for a service's hostname and for the network domain of a module's
  services.

The content digest of an object of a module counts two things: what the object holds,
and the call that made it. If a function that takes a workspace returned the object, the
digest counts only what the object holds (`ModuleFunction.withReturnedContentDigest`),
and `ResultCall.ContentAlone` says so. The walk that explains why two recipes differ
(`dagql/recipediff`) reads that flag. It compares two such objects by their fields, and
all others by the calls that made them.

An object of a module still gets another content name when what its own fields hold
changes, such as a string that its function read from a command's output. A service
behind a socket or an endpoint of the object then gets another hostname too.

## Content-preferred telemetry identity

Completed API spans carry `dagger.io/dag.content_preferred_digest` alongside
`dagger.io/dag.digest`. The cloud backend can use the additional string attribute
to identify repeated work across different recipes that depend on the same
recorded content.

`ResultCall.ContentPreferredDigestForTelemetry` implements this identity:

- Use the operation's recorded content digest when available, or its content name.
- Otherwise use the exact recipe byte encoding, substituting each result input's
  recursively computed content-preferred digest. This includes the receiver,
  explicit arguments (including refs inside lists and objects), implicit inputs,
  and module provenance.
- With no recorded content in the graph, the value equals the recipe digest.
  Other extra-digest labels do not participate.

The span completion hook prefers content recorded on the returned result,
including a cached result. Without output content it hashes the request frame,
so returning an unrelated recipe does not silently substitute that recipe.
Derivation is best effort: an unavailable input omits the attribute and logs a
warning without failing the operation. Recording-disabled spans do no work.

Lazy evaluation emits the attribute again on its completion span, after newly
learned content is available. The earlier pending API span remains an observation
of what was known when it ended. Existing recipe attributes, span relationships,
cache decisions, and metric attributes are unchanged. The digest does not force
evaluation, compute file checksums, or traverse e-graph equivalence classes.

The historical `ContentPreferredDigest` helper is kept because core uses it for
runtime identities such as service hostnames. Its byte layout lacks one recipe
delimiter, and its permanent frame memo can retain an observation made before an
input learned content. The telemetry method deliberately shares the recipe
encoder and uses a fresh traversal memo instead. It reads each shared
result's frame once per observation and hashes each distinct visited frame once;
content digests stop recursion. Cost is proportional to the visited graph and
literal bytes, not constant across arbitrarily large operations.

This identity does not capture all cache equivalences. For example, no-op
`withoutFile` and `withNewDirectory` can teach equality with their parent without
recording content. Different content schemes can also describe identical files
with different digests: remote Git tree identity includes source URL and checkout
metadata, while HTTP file identity includes filename, permissions, Last-Modified,
and checksum options. Equality discovered only in the e-graph, content never
recorded on a referenced frame, or content learned after a span ends can still
produce different observations for repeat work. The attribute is an identity
hint, not a cache-hit decision or a guarantee of equal file bytes across all
source types. The `content` label names a registered semantic identity, not
necessarily a byte checksum: host sockets, for example, use their resource handle
as a content digest.

## Main Entry Points Into The E-Graph

These are the functions that really matter when reading the system.

### 1. `lookupCacheForRequest`

This is the normal lookup path for a new call.

High-level flow:

1. Derive the call's keys (`callKeys`).
2. Derive structural self digest and structural input refs.
3. Try exact digest lookup first.
4. If that misses, do structural term lookup.
5. Filter candidates by session resource requirements, and by whether they have all
   that a hit may need (`servableLocked`).
6. Bind session ownership before returning.
7. Normalize imported payloads before the hit escapes.

The actual structural lookup is in `lookupMatchForCallLocked`.

### 2. `lookupCacheForDigests`

This is a digest-only lookup path. Loading a recipe ID uses it.

It does not compute a structural term. It looks up by:

- the V that the ID names, if it names one (`selectValueCandidateLocked`)
- then recipe digest
- then the extra digests, but for those that only find a result

This is useful when the caller already has digest evidence and does not need the
full request-term path.

### 3. `indexWaitResultInEgraphLocked`

This is the main publication path for a newly completed result.

It:

- gathers request and response digests
- ensures the result has a `sharedResultID`
- gives a new result its V. If the step can give another result each time, V names
  the run by that number (`runValue`)
- tells the graph of the request and, when there is one, of the result's own
  call: each gave this result, so they find it, and their terms have its class as
  output. The key of a call is in that class too if both the call and the step
  that made the result follow from their inputs (`callCanDifferLocked`)

This is the main place where fresh execution results become lookup-visible.

What the calls of a new result say of other entries waits until the result has
attached what it holds, because only then is it known whether it was computed over
a mixed run (`runs.md`).

### 4. `teachResultIdentityLocked`

This is the "we got a hit, now teach the graph more about what this result is"
path.

This matters because a cache hit may arrive through one route, but we still want
future requests for the new recipe shape to resolve directly.

Typical uses:

- a structurally equivalent hit should become addressable by the new request
  digest too
- new extra digests learned later should merge into the same equivalence set

Some hits teach nothing:

- one that was found only by a digest that says nothing of what the result holds
  (`foundOnlyLocked`)
- one on a result that is still attaching what it holds
- one of a session that is tainted by a mixed run

### 5. `TeachCallEquivalentToResult`

This is an externalized way to say:

"this call frame is equivalent to this existing result"

It attaches the result if needed, derives the structural identity for the call,
and then teaches that identity onto the result.

### 6. `TeachContentDigest`

This is the path for late output-equivalence evidence.

It updates the result call frame with a content digest and teaches that new
digest into the e-graph without replacing recipe identity.

### 7. `AttachResult`

This is a big one conceptually even though it is not "e-graph logic" in the
narrow sense.

It takes a detached result, normalizes any pending `ResultCallRef`s, tries to
resolve it against the cache, and if necessary publishes it as a new
`sharedResult`.

This is one of the main ways semantic attachment and result-call references get
bridged into the e-graph world.

### 8. `importPersistedState`

On engine startup, persisted mirror tables are read back into memory.

This reconstructs:

- eq-classes
- digests
- results
- terms
- the class of each result
- the postings of each result that its class doesn't say, and the first of each
  digest
- persisted edges
- snapshot ownership links

This is how the in-memory e-graph is restored after restart.

### 9. `removeResultFromEgraphLocked`

This removes a materialized result from the graph when ownership drains to zero.

It:

- takes the result out of the current entries of calls (`unindexRecipesLocked`)
- removes the read terms the result is the target of (see "Read Index")
- takes the entry out of the graph with its postings (`leaveGraphLocked`)
- if no result of its class can be used any more, takes out the terms that have
  the class as output
- possibly resets the whole e-graph if nothing remains

Whether a result can be used is by the same expiry as in a lookup. An
expired-but-not-yet-collected result therefore does not delay term cleanup. It
does not opportunistically collect expired results or change ownership timing.
The graph asks this only when an entry leaves a class, so that is when it is told
again of the others (`graphEntryLocked`).

The classes that nothing uses then go at once, with their digests, at the cost of
what goes: no walk of the graph frees them. `Graph.Has` tells whether a number
names a class.

## Lookup In Detail

### Exact Digest Hits Come First

`lookupMatchForDigestsLocked` does:

1. the results posted under the call's key, in the order they were: one whose
   value was replaced in place comes last then, and after a restart those behind the
   first go by number
2. the others equal to the key, by number
3. the result that the calls with the key are bound to for a time, if they are
   (`takeBindingLocked`, see `cachebasics.md`)
4. the results that the extra digests find, by number, unless what the call was bound
   to has expired (`lookupMatchForRequestLocked`). Nor does its term find it one then

If the request is a simple pure key hit, on a result posted under the key:

- no extra digests
- no TTL
- not persistable
- no key over own names that the result isn't posted under yet (see below)

then `lookupCacheForRequestLocked` takes a fast path and skips teaching the graph
anything new. This keeps exact-hit overhead down.

Each step takes the first result that the session may have (see "Session Resource
Filtering"), and goes on to the next step only if there is none. What is equal to
the key is read only if nothing posted will do, because a class can have thousands
of results.

An input can have taken a run since it was made, and has another V then (`runs.md`).
So a call over it has a second key, over the names that its inputs were made with.
The lookup tries that one before all else (`lookupMatchByOwnKeyLocked`), so that
what was asked before the input took the run is answered the same after.

### Structural Term Hits Are The Fallback

If exact digest lookup misses, `lookupMatchForCallLocked`:

1. resolves each input digest to its eq-class
2. misses if any input digest is still unknown
3. finds the terms with this self digest over these classes. There are several only
   if the call can give another result each time it runs
4. takes the first result of the classes the terms gave: by class, the one that the
   call gave first before the others, and then by number

A class is left out if the lookup by digests already passed by one of its results
for a lost part (`lostClassesLocked`). The other results of the class don't have
that part either, so the call runs, and its new run is whole.

### Session Resource Filtering

Even if a result is structurally equivalent, it may depend on session-scoped
resources the current session does not have.

Each step of a lookup picks one (`lookupPick`), using:

- `requiredSessionResources` on the result
- `sessionHandlesBySession` for the current session

A result that is bound to the session (`BindToSession`) comes before the others of
its step.

This filter also keeps a mixed run with the sessions that already have some of it,
because the run requires a handle that only those sessions hold (`runs.md`).

A result that the session may have is still passed by if a part of it is lost, or if
it awaits files of its run from the remote cache (`servableLocked`).

So the e-graph gives you semantic candidates, then session/resource filtering
chooses a result that is actually usable.

### Canonical Equivalent Selection

Some paths do not start from a fresh request lookup. They start from an already
attached result or a specific result ID and need a result that the current session
can be served.

That is what `canonicalEquivalentSharedResultLocked` does. It returns:

1. the result itself, if the session can be served it
2. otherwise another result with the same V
3. otherwise an equal result, but only if the first one would fail the call: the
   session lacks a resource that it requires, or its attachment failed
4. otherwise the result itself

An equal result with another V comes so late because calls are named by the V of
what they take. A call that is made again over another V can be answered with another
run than the first time.

A module that a call runs is code, so any result of its class stands for it.

## Publication In Detail

### `GetOrInitCall` / `wait`

Normal execution goes:

1. lookup miss
2. maybe singleflight via `ongoingCall`
3. underlying function runs
4. `wait()` calls `initCompletedResult`

### `initCompletedResult`

This is the center of fresh result publication.

Important work done here:

- materialize a `sharedResult`
- preserve existing attached result when the returned value is already cache-backed
- derive request and response structural terms, and their keys
- collect result-call dependency refs embedded in the authoritative `ResultCall`
- take the current entry of the call instead of the new value, if there is one that
  can be served (`dagql/cache_current_entry.go`)
- index the result into the e-graph
- add exact dependency ownership edges
- recompute required session resources
- install persisted edge if needed
- take a temporary handoff ownership hold
- set up the dependency-attachment barrier
- run `attachDependencyResults`
- sync snapshot owner leases
- register lazy evaluation
- bind the result to the session if it was computed over a mixed run
  (`bindOverMixed`)
- take a run that another entry of the call has, or give this one to entries that
  have none (`joinRunsOfLocked`)

`runs.md` describes the last two.

That temporary handoff hold is important. It prevents publication races where a
freshly published result becomes unowned before the producing waiters or direct
attach path have claimed the real session ownership.

### Why There Is A Dependency-Attachment Barrier

The current publication order intentionally publishes before attachment is fully
complete, because semantic module object attachment needs the parent result to
already exist in the cache.

That creates a visibility race: another reader could otherwise observe the
payload while `AttachDependencyResults` is still rewriting it.

The fix is not "publish later." The fix is:

- publish
- keep an attachment barrier on `sharedResult`
- make hit-return paths wait for that barrier in
  `ensurePersistedHitValueLoaded`

That preserves the required publication order for semantic attachment while
blocking readers from seeing partially rewritten payloads.

## Congruence Repair

This is `Graph.join` and `Graph.rekey` of package `egraph`. When two digests are
said to be equal:

1. their two classes become one. The class that fewer terms take as an input is
   joined into the other, because each of those terms has to have another key
2. each term that took the joined class as an input is found under a key over its
   inputs' classes as they are now
3. if another term has that key, one of the two goes, and their output classes are
   joined too

That last step is the actual congruence-closure behavior, and is what propagates
"equivalent inputs imply equivalent outputs."

That holds only for calls that follow from their inputs. If one of the two calls can
give another result each time it runs, both terms stay, each with its own output.
The graph says which keys came to have such terms (`TakeCollided`). An entry of
theirs whose step hasn't run can then take the run of another (`settleGraphLocked`,
`runs.md`).

## Read Index

`dagql/cache_reads.go` keeps what a module function's calls read, so that a
call can be answered again at another commit of its module. It sits beside the
e-graph and uses its classes, and its terms are **not** terms of the e-graph.

- A `ReadPlan` is the steps a function reads by, in order, with its
  arguments as the caller wrote them. Its digest is of the steps alone, so a
  function that reads the same way at every commit has one plan.
- A `ReadTerm` ties the result a call returned (its target) to a plan and to
  eq-classes: those of the call's non-revision inputs and of what each frontier
  step returned (the answers).
- A base (`BaseSelfDigest`) keeps at most `maxReadPlansPerInputs` plans for each
  set of non-revision inputs, the ones used last, by the same `boundedBucket`
  rule other candidate lists use. A call is answered only by a plan that has
  terms with its own inputs, so those are the plans its lookup tries: a function
  called on a hundred workspaces keeps the plans of each, and a workspace's
  plans neither displace another's nor cost its lookup a check. A bucket holds
  a base's plans for one set of inputs, under the classes of the inputs
  (`readPlansKey`), and a plan in it is a slot (`readPlanSlot`) that has the
  terms of that plan and those inputs. The index holds one plan for all the
  slots that read by it (`heldReadPlan`) and counts its bytes once. A plan
  leaves when the bound evicts it, or with its last term.
- Each term is indexed under a key for every count of its answers from none to
  all, so a plan being made again is checked step by step, and the last step
  finds the terms. Lookups only read, so a reader holding `egraphMu` for
  reading may use them.
- A term has the classes of its inputs stay with a pin (`Graph.PinClasses`), so
  each class it names is there while it is indexed. When a class a term names is
  joined into another, the term has another key (`rekeyReadTermsLocked`), and
  nothing else is joined:
  two terms that came to share a key are two answers, and their targets'
  classes stay apart. This is why the terms are not e-graph terms, which
  congruence closure would merge. The plans of a base for inputs that named the
  joined class are kept again too (`rebucketReadSlotsLocked`): two sets of
  inputs that became one have one bucket, a plan both had is one slot with the
  terms of both, and the bound evicts from the bucket as it does when a record
  is indexed.
- A term leaves with its target (`removeResultFromEgraphLocked`). A save
  writes the index with the cache (`dagql/cache_persistence_reads.go`:
  `read_terms`, `read_term_inputs`, `read_plans`, `read_plan_slots`), as it
  follows the index's changes, and a restart makes each record again from its
  plan's steps. What the cache keeps of it is counted in
  `CacheMetadataEstimate.ReadIndexBytes`.

### Recording What A Function Read

`dagql/cache_read_collector.go` makes the records. A field that runs a module
function declares a `ReadPlanHook` (`ReadMetadata.PlanHook`). When a call of
it runs, `runCall` asks the hook about the call at the start of the run
(`Prepare`: the base, the inputs that carry the commit, the other inputs) and
puts a `ReadCollector` in the context of the function. A call that joins a run
never starts one and asks nothing. No hook is asked between a call's lookup
and its check of the calls that are running, because what a hook loads of the
graph takes the graph lock, and a call that waited for it there could find that
the run it would have joined had ended. The collector sees each call
the function makes directly, as it exits `GetOrInitCall`, whether the call was
answered by the cache, joined a call that was running, or ran. It does not see
the calls a cached call's own resolver makes: that call's result stands for
them, as `StandForCalls` treats them. A call that is not cached runs whenever
the function does, but from a context of its own, which a plan could not make
its calls again from, so the calls its resolver makes are not steps: the
collector only decides whether they leave the function a record
(`readState.pinOnly`).

- A call that takes a value that carries the commit (a tainted one), or runs
  a module function, is a step: a handle derivation when its field declares
  `PassthroughHandle` (the plan reads through the result and keeps no
  answer), and otherwise a frontier read, with the answer a call at another
  commit must return. An object's answer is the class of its entry, named by
  the entry's V, as a term names an input (a content digest or a manifest digest
  that the entry has is a digest of the same class, so a result of the class has
  the same answer whichever of them names it), and a value's is the class named
  by a digest of its type and literal.
- A call that takes a result that has a place in the plan, one a frontier read
  returned or an input of the call, and returns an object, derives a value
  from it: a step with no answer, since the plan checks what it takes, whose
  result has a place of its own. One that cannot be made again (not cached
  under its own key, failed, a list's item, given a result inside a list or an
  object) is no step and pins nothing, but its result is remembered as made
  from the plan (`ReadCollector.reached`), and so is the result of any call
  that takes it. A step that nothing takes the result of is pruned.
- A step takes each result it is given from a place of the plan: a slot (an
  input that carries the commit), the step that returned it, or one of the
  call's other inputs that is a result (`ReadRefInput`). Any other result is a
  recipe of its own that holds no entry of the cache. A result made from the
  plan (`reached`), a recipe that names one or one that has a place, a recipe
  with a sensitive argument, and one with a call that is not a field's, cannot
  be a plan's: a kept call that takes one pins the function. An argument is
  sensitive if its field says so, or if it is a URL that has a credential in it
  (`urlHasCredential`), since a record is saved and sent to other engines. The collector
  decides this from the calls it saw, not from the frame of the entry a
  result has: when the cache answers a derivation, the entry it returns keeps
  the frame of the call that made it first, which names the results of that
  call.
- A function's process names a result by the number an ID gave it, and an ID
  is resolved to another result if the session can't be served that one (see
  [Canonical Equivalent Selection](#canonical-equivalent-selection)). The
  reference the cache makes of such an ID keeps the number it named
  (`ResultCallRef.named`, runtime only), and the collector looks a reference up
  by that number first and by the resolved one second. A call that hands a handle
  through (`HandleIdentity`, as loading a result from its ID does)
  gives the result it returns the place of the result its ID named
  (`handThrough`), and pins the function when the plan holds that result in
  another way. A slot is found by the number its ID named as well as by the
  result it resolved to when the call was made (`nameAs`), since the cache's
  pick can move between two decodes of one ID. An input is not: it is found by
  the resolved number and keyed by its answer, so a move costs a recipe in a
  plan and never a wrong answer.
- Two slots that are one result, or an input that is also a slot, are no
  slots the collector can tell apart: what is read through the second would
  be recorded through the first. Such a call has no collector. Two inputs that
  are one result are compared by what they are, so they are no hazard.
- A call the function makes twice, with the same results taken from the same
  places, is one step. Calls that run together on a cold cache each make an
  entry, because the cache keeps one current entry per call key and a read made
  through two results of one class can have two keys, so a step seen again can
  return another result. The step is the same when the two agree. A frontier
  read agrees when its answers are equal. A read that returned an object, a
  derivation and a handle agree when the entries are of one class of the graph
  (`readResultsAgree`: the entries are the output of classes, and one of them is
  the same), which the cache holds as interchangeable. The later result takes
  the place of the step, a result of a frontier read or a derivation among the
  step's outputs and a handle's among the places it carries the commit, so a
  call that takes either takes it from the step. An entry that has the step's
  place already, which the cache returns for a later call (the same call made
  again hits by its own key, and a call through another handle of the class
  hits by the lowest entry of the class, which need not be the first recorded),
  is the step's. A value read twice with two answers pins the function
  (`read_differs_when_repeated`), whatever the graph says of the entries: two
  calls of one step take results of one class, so their entries are of one
  class whatever they returned. So does an effect whose answers differ.
- The steps are in the same order for the same reads, whatever order the calls
  returned in (`finish`): by depth, and by the digests of the steps within it.
  A plan that is made again makes the steps of one depth at once
  (`ReadStep.WithPrevious`), since the function made none of them that can read the
  world again after another had returned (`recordedReadStep.asks`). What a step read when
  the function ran doesn't say that: a call of another function can be answered by a plan
  that asks a remote though the last did not, and a checkout can have a remote that the
  last did not have. A step that changes what the client is served is made by itself.
- Anything else the function does with its commit that a plan cannot make again pins the
  function: it has no record that answers a call at another commit. The reasons are
  listed at the top of the file.
- The call's own key says what its commit is. So a function that is pinned and that read
  its world still has a record, which answers the same call alone in a later session
  (`ReadCollector.narrowed`). It is kept by what the cache looks the call up by
  (`sameCallKey`), and its plan has only what the key doesn't fix: the steps that read the
  world, those that read through what one of them returned uncompared
  (`recordedReadStep.handsOn`), and those that say what the workspace's lock pins, for the
  function itself or for one that it calls (`recordedReadStep.ofLock`). A read of the world
  that no step makes again leaves no record of either kind, and nor does something that no
  plan makes again and that took what a step handed on, or read the lock in a function that
  it called.

  An example: `engineDev` lists the modules of the workspace that it is given, which no
  plan does again, and loads one of them, `github.com/dagger/go-sdk@<commit>`. At another
  commit of the workspace it runs. In another session at the same commit, the plan loads
  that module again, and the function is answered.
- The collector keeps results and digests while the function runs. The class
  of each answer is taken in the hold of the cache that indexes the record
  (`finishReadRecord`), as no class number may be kept across a hold.
- What a call reads of the commit outside its inputs (`MarkAmbientRevision`)
  pins the function. The marks of a call's planning are set on its request,
  and so are those of its resolver when the call is not cached, unless the
  request has none and a function is collecting: the resolver's are then kept
  in the call's own `callReads` (`callReads.marks`). Those of the resolver of a
  call keyed to its session are kept on its result (`sharedResult.readMarks`),
  so a later call that the result answers has read the same, and the calls
  made inside that resolver tell it, as marks, that they ran module
  functions. What a resolver read is its call's even when the call fails
  (`callReads.resolver`, which the run sets from its own `runFacts.marks`,
  so the call that ran the resolver and every call that joined it have it).
  The resolver of any other cached call sets none: its key must hold what it
  read.
- What a call looks up that the lock of the client's workspace can pin (a container's
  tag, a Git ref, a vanity URL) is what a plan checks by a step of its own, and no pin
  (`dagql/cache_lock_lookups.go`). The function keeps one step for each lookup
  (`ReadStepWorkspaceLock`), which names it, and the answer is what the lookup returned
  (`MarkWorkspaceLookup`). A function is answered under another lock too, then, where
  each of its lookups finds what it did, whatever else the lock pins.
- A lookup that the lock doesn't pin is made, and the lock pins what it returns if it is
  a file that the client has. So a function that made one has two records of one plan:

  | The lock of a later call | `from("alpine")`, which the lock pinned to A | `from("alpine")`, which looked up A |
  |---|---|---|
  | pins A | answered | answered |
  | pins B | runs | runs |
  | pins nothing for it | runs, and looks it up | answered |

  The last row is why it has two: a function that is cached doesn't look a tag up again to
  see whether it moved. Whether the lock pinned a lookup is taken from the lock as the
  session read it (`workspace.Lock.PinnedWhenRead`), so a function that finds the pin that
  another one of its session added has the two records as well.

  A function that made two of them has two records too: where the lock pins all that they
  returned, and where it pins none of it. It runs where the lock pins one of the two,
  though it would return the same, since a record for each part of what a function looked up
  would double their number with each lookup.
- A lock that can't be had, as one that a newer Dagger wrote or that has a conflict, says
  nothing of a lookup. What a function does then answers only its session, and only the
  clients that are at the same workspace, and it has no record (`MarkWorkspaceLockRead` and
  `MarkUnverifiableRead`, in `Server.CurrentWorkspaceLock`).
- A call that takes the whole lock, as one whose key has the digest of it does, gives the
  function one step that names no lookup (`MarkWorkspaceLockRead`). Its answer is the
  identity of the lock as the session read it, as the hook tells it
  (`ReadPlanCall.WorkspaceLockIdentity`): from the workspace's sparse tree for a Git
  workspace, and by the digest of what it pins for one on a client's disk. A function whose
  module's entrypoint declares a runtime has it, and runs where the lock differs at all. So
  has one that makes a cached call which isn't a step and which called a module's function
  that read the lock: what that function looked up is with its own record, and its caller is
  told only that it read the lock (`callReads.readOfCommit`).
- A lock the hook cannot tell apart marks the read as uncheckable;
  a hook that gives no way to tell it pins like a read of the commit. What a call keyed to
  its session read of the lock is kept with the session (`sessionReads`), so a function
  that finds a lookup that the session already made has made it too. It isn't kept on the
  call's result, which a session with another lock can be answered with. A
  declaration of a field (`readsCovered`) covers none of it, but a step that a plan makes
  again covers its own. A lookup is also a read of the
  world (`readLock`), so the call's key answers for the session only
  ([A result that its call's key does not name](cachebasics.md#a-result-that-its-calls-key-does-not-name)):
  a call whose workspace has another lock asks the records.
- What a call reads of the world outside its key
  ([What a run reads of its world](cachebasics.md#what-a-run-reads-of-its-world))
  pins the function (`world_read`), unless a plan makes the call again as a step with all
  it reads (`readState.unplanned`): a call of a module function, one of a field that is
  declared to be `Repeatable`, to have `PlannedReads` or to be a `ClientEffect`, one of a
  field that is declared to read what the owner of its receiver has (`ReadsOwner`) and
  that takes what the commit changes, or a handle to the commit that read only which
  workspace its client is at. Another step, as a derivation, is answered by the
  cache where the call was made already, whatever has changed that it read. What a call's planning and
  the resolver of a call that is not cached read is kept with the call's marks until
  it ends (`worldNotes.call`), since only then is it known whether it is a step. A
  function with a TTL is not pinned: its author said how long its result stands. Its plan
  has no step for such a read either, unless another step takes what the call returned.
- A field says that a plan may make its call again to compare what it read of the
  world (`ReadMetadata.Repeatable`): it only reads, and runs no command and no
  function, but for those of an SDK built into the engine, which loading a module's
  source calls. A call of one that the function makes itself, and that read the world, is
  a step with an answer, whatever it takes. Which fields say so is a list that is
  looked at one by one (`TestCoreFieldsThatAPlanMayCallAgain`), and no consequence of
  another declaration: a command can be declared to follow from its inputs, and still
  isn't run to check a plan. Such a step comes after each one with an answer that had
  returned when its call was made (`orderLocked`), whether that one read the world or
  only what the call was given, since the first can be why the function made the second:
  one that looks up a remote for some commits only has no lookup made for another. So does
  a step that serves a module (`ClientEffect`), whatever it read, since a plan loads the
  module to compare it. The steps whose calls hadn't returned when it was made come after it:
  a call of what it served takes no result of its.
- A field whose hook reads all that its call reads of the world, and names the result by
  it with a manifest digest, says that a plan may plan its call again
  (`ReadMetadata.PlannedReads`). The tree of a Git ref does: its hook lists the remote's
  tags where the tree has them. A call of one that the function makes itself is a step
  with an answer, as that of a `Repeatable` field is, though making the tree is no read
  that checking a plan may do. The step finds the result of the digest, or is answered by
  the digest alone ([Naming A Read By The Files It Selects](#naming-a-read-by-the-files-it-selects)).
- A field that reads what the owner of its receiver has, as the file of a workspace on a
  client's disk, says so (`ReadMetadata.ReadsOwner`). Its call is a step though it is
  keyed to its session, and a plan makes it again as the client that calls the function:
  the owner is asked for what it reads, whoever asks, so the caller lends nothing. The
  answer is what was read. A workspace on a client's disk is a slot of the call then, as
  the commit is that a Git workspace is of. A plan keeps such a step even where nothing
  was read through its result, as it does a call of a module function
  (`recordedReadStep.canFail`): one workspace is in a Git repository and another isn't,
  and a function can have looked only at whether the call returned.
- A step compares the whole of what its field returned, unless the field says what a
  function that has the result knows of it (`ReadMetadata.ReadAnswer`). A ref of a
  checkout on a client's disk is identified by all of the checkout's files, since what is
  read through it can be any of them, and a function that looked it up knows its name and
  commit. The result still carries what the commit changes, so each read through it is a
  step of its own.
- A function that reads no commit, as one of a module on the client's disk that is
  called on it, is answered at every commit by its own key. It has a record only if it
  read the world (`ReadPlanCall.OnlyWorld`).
- A module function keyed to its session, and one whose result is bound to its
  session, leave no record. Neither does one that computed over a mixed run
  (`runs.md`), nor one whose call took the entry of another run in place of its own
  result, since what it read says nothing of that run.
- A field that reads the commit from outside its inputs in a way a plan can
  state says so, and its reads are covered (`ReadMetadata.readsCovered`). The
  collector and a replay use the same test, so a plan never holds a step that
  fails every time it is made again, nor a call the collector would have
  pinned. A declaration covers a call that the function makes itself and that
  returned, or a step that is made again. It covers no call that a resolver
  makes which is not cached, or is keyed to its session: such a call is no
  step, and what it read is the reads of the call above it, which the marks
  tell that call (`passMarksUp`). It covers no call that failed either.
  - `AmbientHandle`: the field returns a handle to the commit the function runs
    at, without taking it (`Query.currentModule`). Its call is a handle step on
    the root of the schema. A replay makes it again under the context the
    module gives for the commit of the call (`ReadPlanCall.Context`), where it
    returns that commit's handle. Inside a resolver keyed to its session, a
    call of it tells the resolver that it read the commit, whatever the field
    stamped.
  - `StaticImplementationField`: the field of a handle returns what the
    function's implementation fixes, whatever the commit (`CurrentModule.name`).
    A call of it on a result that carries the commit is a derivation with no
    answer, and its result carries nothing of the commit.
  - `CallIdentity`: the field says what the call's own key fixes
    (`Query.currentFunctionCall`). A call of it is no step.
  - `Repeatable`: the call is a step with an answer. Made again for another commit, it
    reads that commit, and its answer is made of what it read there. Loading a module
    whose SDK is built into the engine is such a call (`Query.moduleSource`): it calls
    functions of the SDK's module, as the function's own load of it did.
- A field that hands a handle through (`HandleIdentity`: `<Type>.id`, and
  loading a result from its ID) is no step either, and what it takes does not
  pin the function, but its reads from outside its inputs are not covered. An
  ID that names a recipe and not a handle does pin it, taken or returned,
  since the recipe of a result of the commit names the commit it was made at
  (`namesRecipe`).
- The runtime container of a module's entrypoint
  (`Query._moduleEntrypointRuntime`) is a cached call whose result every call of
  the module is given, so no function's collector sees what the entrypoint reads
  to build it. For a module served from a revision of a Git tree, whose commit is
  in the call's key, the resolver puts a collector of its own in the context of
  the evaluation (`WithStaticReadCheck`) and asks it afterwards
  (`StaticReadCheck.OnlyStaticAndWorkspaceLock`). The container is shared as
  any result is only when that collector pinned nothing and kept no step but the
  workspace lock's: the evaluation then read no more of the commit than the
  implementation fixes (`StaticImplementationField`, whose derivations the
  collector prunes) and the lock. Otherwise the resolver declines reuse
  (`DeclineReuse`): the container is built again for each call, and the
  function that is given it has no record (`reuse_declined`). The engine's own
  work to evaluate the entrypoint is run without read state, so only the
  entrypoint's requests are the collector's.

### Naming A Read By The Files It Selects

A read of a Git workspace that nothing but its commit's files decides, one with
no edits and no mounts (`Workspace.file`, and `Workspace.directory` with or
without a filter), is named by the files it selects, so that the same read at
another commit finds the result before anything runs. Its field's cache key
gives the call a manifest digest (`call.ExtraDigestLabelManifest`,
`withManifestDigest` in `core/schema/workspace.go`). The call is found by it as
by any other digest of its class, and it is a digest of the same class as the
call's key: two reads whose files are the same are one class, whichever commit
made them.

- The digest is a function of the selected files (each one's mode and object
  ID), of the attribute and ignore files that apply to them, and of where the
  read is rooted, and of no commit (`core/git_sparse_tree.go`). Its domain says
  what the read is: `ws-git-file` for a file, `ws-git-dir-copy` for a directory
  read with a filter, which copies the files that select, and `ws-git-dir-view`
  for one with none, a view into the whole tree.
- A read has no digest where the lists of the commit's tree can't tell what it
  selects: the lists are not held by this engine (`heldManifest`), the tree has
  submodules or was written without its objects' IDs, the path is not a regular
  file reached through directories only (for a file) or not a directory of the
  tree (for a directory), a gitignore filter would read an ignore file that is a
  symlink, or the read is a view of the root, which is the tree itself. Such a
  read runs as it did without one.
- A view's digest names the files under its directory when no symlink or
  submodule is at, above or under it. A subdirectory view stays confined to its
  own root, so refusing symlinks under it is stricter than confinement
  requires; a submodule's files are not in the lists, and directories with
  symlinks are still left to the full read.
- A call that carries a manifest digest may be asked for with
  `Selector.ReadVerifyManifest`, which makes it a `ReadVerifyNoExec` call, and
  has no effect on a call that carries none. A plan that is made again asks each
  of its steps this way: where the cache holds no result of those files, the
  call does not run to read them, and the plan learns that from the miss
  (`readVerifyMiss`).

The lists of a commit's tree (its manifest and the list of its objects) are a
directory of their own, `GitRef.__sparseWorkspaceLists`, small compared with
the files, which `GitRef.__sparseWorkspaceTree` fetches (`GitSparseTree.ListsDir`
and `GitSparseTree.Root`). An engine that holds the tree only as another
engine's record needs the lists and not the files to name a read.

- Whether a lookup of a path answers as the full tree does is a call on the lists
  (`__gitSparseCovers`), which workspace detection and the config readers ask in
  every session under no cached call: a hit answers it from the call's record
  without the lists, and a miss reads the manifest from the lists' snapshot.
- A read asks for the digest only where this engine already holds the lists'
  snapshot (`Snapshot.Peek()`), so it never waits for them. When loading the
  workspace finds them not held, it asks for them in the background, once,
  bounded in time and by the session (`GitSparseTree.DemandLists`). A read made
  before they arrive has no digest, and runs.
- A part of a value that its sender left out, which no source supplies and no
  operation of the value makes, is made by running the call of its entry again
  (`runCallForPart`, `dagql/cache_part_demand.go`): for the lists, a fetch from
  Git.

### Answering A Call From Another Commit's Record

`dagql/cache_read_serve.go` is the only reader of the records
(`serveFromReads`). A call of a module function that misses by its own key
joins the singleflight as any call does. The call that runs asks its hook at
the start of its run (`beginReadRecord`). When the hook has prepared it (it has
a collector), the call looks, before its callback does, at the plans the base
keeps for the call's non-revision inputs (`readPlansLocked`, at most eight)
and makes each one again at the commit of this call: the steps run on
`ReadPlanCall.Server`, in the plan's order, as the function made them. After
every step that returns an answer, the
index is asked whether any term has the call's other inputs and the answers so
far, and a plan that has none is dropped before its remaining steps are made.
The graph lock is taken for that brief look, and never while a step runs.

- A step that takes what the commit changes runs: a handle derivation, or a
  read, made from a slot, or from a step that no read has yet been compared
  with. This is what compares the commits.
- The steps are made under the module's context (`ReadPlanCall.Context`) but
  not under the call's own scopes: the call has declined to persist, limited
  its expiry and borrowed session resources for nothing the steps do, so the
  steps carry neither its `runFacts` nor its `borrowedResults`, and no
  collector. A step that reads the commit from outside its inputs, as
  the plan did not (`MarkAmbientRevision`, or a hook or resolver that sets
  `readMarkAmbientRevision`), fails the plan. A module function's step is no
  such read, whatever its hook does at planning time to the function above it
  (`readState.replaying`).
- A step that takes only results of the plan that were compared (a value
  derived from a read's result or from an input), and a step that is a module
  function's call, are asked for from the cache alone
  (`Selector.ReadVerifyNoExec`). dagql honors that for every call: after a
  miss by the call's own key, and for a call that is never cached, it returns
  `ErrReadVerifyMiss` and runs nothing. A call of a module function that is
  asked this way still tries its own records (`serveFromReads`), as it would
  if it were called by a function, and it never runs its callback. Such a call
  has a singleflight key of its own (`concurrencyKey + "\x00read-verify"`),
  because it may fail where the call that runs it must not, and the two must
  not share their work. Across sessions it is not shareable (`shareable` in
  `getOrInitCallInner`): it joins no run of another session, and no other
  session joins its run.
- A step whose field a plan may call again (`ReadMetadata.Repeatable`) runs whatever
  it takes, or its result is found as that of any call is. Unless it only derives a
  handle to the commit, which reads nothing, it is made by a client of
  the replay's own (`ReadPlanCall.Client`, `Server.OpenReplayClient`), which is opened
  at the first such step and is that of all the plans of the call. The client is what
  the function's own would be, a child of the caller that serves the module, but it has
  no host, and its request carries nothing of the caller's context: the caller can lend
  a plan neither its credentials nor a way to look things up. The step may do no more
  than read, either. A Git ref that the workspace's lock doesn't pin is looked up, and no
  pin is recorded for it: only a function that runs pins what it looked up. An image's tag
  that would be pinned, or a remote that is reached through a service, fails the plan
  (`core.RefuseReplay`), and the function runs and does it. The calls that wait for such a
  step make it themselves.
- What a plan looked up without recording a pin must not answer a call that has to record
  it. A step that the replay's own client makes has keys that no other client's calls have.
  A step that is made as the client that calls the function has that client's, so there a
  lookup that would record a pin fails the plan (`core.RefuseUnpinnedReplay`).
  `Query.serveModule` is made as that client, and gives all that it loads the keys of
  a scope of its own (`dagql.WithPlanCacheScope`), so it can look up what no lock pins. The
  files that it reads of a host keep the keys that they have for the function.
  The hook of a field that has `PlannedReads` is run by that client too, whether or not the
  plan compares the step. Its resolver is run only where the hook gave the call no manifest
  digest, as for a remote's tree without `.git`, whose call names its commit. The plan
  compares the directory that it returns, which nothing is checked out for.
  When a step fails, no other plan of the call is made again: the answers before it are
  why the function would make that call next, and it would fail there too. So is none
  once the plans have made 256 of these steps.
- A step that reads the workspace lock has no call to make: the plan asks the
  hook what the lock pins for the lookup (`ReadPlanCall.WorkspaceLockPin`), or which lock it
  is, and the answer is compared as any other. A lookup that another
  step makes when it is made again is no read the plan did not
  compare where the plan has the step for it, and fails the plan where it has none.
- Each step is asked for with `Selector.ReadVerifyManifest`, which has an effect
  only on a step whose call names its result by a manifest digest (see
  [Naming A Read By The Files It Selects](#naming-a-read-by-the-files-it-selects)).
  Where the cache holds a result of that digest, the step is answered as any
  other is. Where it holds none, a step that is a leaf of the plan
  (`ReadPlan.isLeaf`) is answered by the digest the miss carries
  (`readVerifyMiss`): a call that carries a digest returns a result of its
  class whether it hits or runs, so the digest is the answer the step would
  have had. That answer has to be one that a record holds (`readPrefixHeld`):
  where the cache holds no class for the digest, the files differ from every
  read it knows, and the plan is not made again. Such a step has no result,
  which nothing needs, except to name it as a place of what the function
  returned: `planReplay.ref` refuses that, and a record that does is not served.
  A call reports how many steps a digest answered this way as
  `ReadStepsByManifest`, summed over the plans it checked.
- A literal in a step is the result of the cache that its recipe is, found as a
  lookup of that call finds it (`resultIDForCall`, a read of the graph). A literal that
  the cache does not hold is made again if each call of its recipe is of a field that a
  plan may call again, as a Git repository is made from its URL
  (`planReplay.literalResult`). Any other fails the plan, which is dropped.
- A term answers the call when neither it nor its target has expired and the
  target can be given to the call: no part of it is lost and it awaits no files of its run
  (`servableLocked`), the call's session has the resources it requires, and its
  value can be given. The term of an earlier run of the same call is tried first
  (`ReadTerm.madeFor`), then the newest, and a target
  that cannot be given leaves the next. An object that holds what the plan has a place
  for, as the commit it was called at or the workspace that was bound, is made again with
  what is in those places now (`ReadPlanHook.Rebind`), for the same call too: its key
  doesn't name the bound workspace. The hook returns the target itself where the cache
  holds each place's result as interchangeable with the one the target has. Any other
  value that the same call returned, as in an earlier
  session, is the target itself, as it would be by the call's key (`isOfCall`). Of
  another call's, an object, and a value made of results
  (a list of objects, a nullable object), is the target itself, as a hit on it
  is. A scalar or a list of scalars is a copy, published under the call's own
  frame, so that the call keeps nothing of the commit it was recorded at. The
  copy is the value the call's own resolver would have returned
  (`copyReadServedValue`): the value without the nullable view that a decoded
  row of a nullable type holds it through, which the cache attaches nothing
  of, and a list made again, with a result of its own for each item, framed as
  an item of the call. Publishing it attaches those items as rows of the call,
  so the call depends on its own items and on none of the call that made the
  target. A null is given as no value, as a resolver that returned none gives
  it. What the call is given in either of those two cases is its own result, so
  it requires the session resources its target does
  (`RequireSessionResourcesOf`) and is not persisted if its target was not
  (`DeclinePersistence`). The call's session owns the target before the lock is
  let go, as it does for a hit, and the call stands as long as the first of the
  record and the target does.
- The call that was answered is indexed as a record of its own, by the plan
  it matched and the answers it got, so a call at a third commit finds it as
  well. It is a hit: `HitCache()` is true, and a call with cache evidence
  reports route `read-record` and where its target came from (`HitRemote`
  and the merge that installed it). A call that missed by its own key also
  reports how many plans were made again and how many steps they made
  (`ReadPlansChecked`, `ReadStepsChecked`), which is what a check that fails
  costs. A call whose record the bound on the base's plans for its inputs kept
  only by evicting plans reports how many (`ReadPlansEvicted`), so that a
  function whose plans are many shows it where it happens.
- A call that waited for the run of a call that a record answered, of its
  session or of another, is a hit as well, with the same route and origin. A
  call that waited for a run that executed stays joined and reports the record
  that run made (`CallReads`). What the work cost (the plans and steps made
  again) is reported by the call that did it only (`noteReadOutcome`).
- A call says that a later one can be answered with its entry (`ReuseRecorded`) only if the
  cache kept a record, which the entry carries or the call reports. The bound on the
  base's plans can leave none (`record_not_kept`).

Everything that goes wrong (a hook that cannot prepare, a step that fails, a
target that cannot be loaded) fails nothing: the call runs.

### Sending What A Function Read To Another Engine

The remote cache moves a record between engines as digests, since the classes a
record names mean nothing to a cache that doesn't hold them
(`TransferredRead`: the base, the plan's digest and steps, how a call at
another commit is given the entry, and for the call's other inputs and for each
answer the digests of its class: the V of a member first, and then the labeled
ones).

- An entry carries the records of the calls that made it
  (`TransferredValue.Reads`), so a cache that merges the entry indexes them
  with it.
- A call that returned an entry another call made has records of its own, which
  the entry does not carry. The call's span reports them as
  `dagger.io/cache.call.reads` (`dagql/cache_call_reads.go`): a JSON list,
  compressed with zstd and base64 encoded, at most `maxCallReadsBytes` (16 KiB)
  compressed. The last records of a larger list are left out, and the span says how large
  it was (`dagger.io/cache.read_omitted_bytes`). The remote cache keeps the records
  with the entry that the call returned, and sends them with it
  (`TransferredValue.ReturnedReads`). A call whose record is its entry's own reports none.
- A call that is answered with another call's entry for a time reports what binds it to
  the entry (`dagql/cache_call_bindings.go`) in the same attribute, before the records of
  what it read: it answers the call whatever changed that the function read. An engine that
  merges the entry answers the call with it until the same time.
- The call of a tainted session reports none, whichever session made the record.
- A call whose key doesn't say all that its result was made of reports
  `dagger.io/cache.reuse_declined`, so the remote cache keeps nothing of the
  call by its key. If a later call can be answered with the entry by its
  record, the span also reports `dagger.io/cache.reuse_recorded`
  (`CacheDecision.ReuseRecorded`). The remote cache then keeps the record that
  the span has, and still nothing of the request.
- Bundle version 16 (`ValueBundleVersion`) is the first that carries these.
  An engine merges only its own version.

## Why Input Provenance Exists

Each term says of each input whether it was

- a result (`result`)
- or a digest alone (`digest`)

That is subtle but important. The cache wants to remember not just that a result
matched a term, but whether the match came from fully attached result-backed
inputs or from digest-only witness inputs. An input is a result's once any call of
the term had a result there.

Today this mostly matters for preserving more honest associations and for keeping
the door open to stricter behavior if provenance-sensitive cases matter more in
the future.

## Persistence And Imported Hits

Persisted import is not a side feature. It is a first-class part of the cache
model.

`importPersistedState` reconstructs the in-memory graph from mirrored rows.

Imported results may start life in a partially materialized state:

- `persistedEnvelope != nil`
- `hasValue == false`

That means the cache knows the result exists and can index it, but has not yet
decoded the typed payload.

`ensurePersistedHitValueLoaded` is the boundary that makes those hits safe before
they escape:

1. wait for dependency attachment barrier if present
2. if payload is already materialized, wrap and return it
3. otherwise decode the persisted envelope using the authoritative `ResultCall`
4. install the decoded payload into the shared result
5. sync snapshot owner leases
6. wrap back into the correct result shape

This function is why imported object hits no longer silently leak out as
unresolved nil payloads.

## Ownership And The E-Graph

The e-graph does not own liveness by itself.

Liveness comes from:

- session ownership edges
- persisted edges
- dependency edges between results

`incomingOwnershipCount` on `sharedResult` is the real truth for whether a result
is still live.

When that count reaches zero, the cache can collect the result and remove its
graph associations.

This is an important architectural boundary:

- e-graph answers equivalence / lookup questions
- ownership graph answers liveness / release questions

## Determinism

A lot of the implementation is deliberately deterministic.

Important examples:

- a digest's results come in the order that they were posted under it
- of the classes that calls over equal inputs gave, the one given first comes first
- of the results that are only equal to what a call names, the lowest
  `sharedResultID` comes first
- freed eq-class numbers are taken back last freed first
- cache debug snapshots sort IDs and digests before writing

This is not just nice-to-have polish. It makes:

- tests more stable
- cache behavior easier to reason about
- debugging traces diffable
- tie-breaking predictable

## Performance Notes

### Exact Hits Are Kept Cheap

The fast path for pure key hits avoids extra teaching work.

### Structural Lookup Only Happens When Inputs Are Known

If any input digest has never been seen before, structural term lookup does not
try to invent anything. It records that primary lookup was not possible and
falls back to miss behavior.

### Miss Path Avoids A Second E-Graph Lookup Under `callsMu`

`GetOrInitCall` intentionally does not do a second lookup while holding
`callsMu`. That means it can occasionally re-execute work instead of catching a
very late hit, but it avoids adding more lookup cost and lock coupling on the
normal miss path.

### Congruence Repair Is Localized

A class has a list of the terms that take it as an input, so a join revisits only
those of the class that is joined into the other, which is the one with fewer.

### Freeing A Class Costs What Ended

A class goes with the last thing that uses it, at a cost of that class and its
digests. No hold walks the graph to free classes, however large the graph grows.

### Session Filtering Happens After Candidate Discovery

The graph finds semantic candidates first. Session resource compatibility is a
second-stage filter. This keeps the graph structure global while still making
session-scoped results safe to reuse.

### Debug Snapshot Writing Is Streaming

`WriteDebugCacheSnapshot` writes JSON incrementally instead of building one huge
in-memory object. This matters because the cache can get large, and the debug
path itself should not become a second problem.

## Debugging Surface

The live engine exposes two especially useful debug endpoints:

- `/debug/dagql/egraph`
  - object snapshot of the symbolic graph
  - good for quick inspection

- `/debug/dagql/cache`
  - streamed full cache snapshot
  - includes results, result calls, digest indexes, terms, ownership
    counts, payload state, snapshot links, and in-flight call state

The streamed cache snapshot is generally the more useful one when debugging real
cache behavior, because it shows both the graph and the payload / lifecycle side
around it.

## Things That Are Easy To Miss

### 1. This Cache Preserves Request Shape On Hits

A hit does not mean "return the canonical result call frame and forget the
request." The cache teaches new request identity onto the result so future
lookups can resolve through that route too.

### 2. A Term Leads To A Class, Not To A Result

That a term's output is a class says that a call of it gave a value equal to those
of the class. It doesn't say which of the results of the class that call gave.

### 3. Terms Are Not The Ownership Graph

Do not confuse term edges with real retention edges. Real retention lives in
`sharedResult.deps`, persisted edges, and session ownership.

### 4. Imported Results Can Exist Before Typed Payload Decode

That is valid. It is why `ensurePersistedHitValueLoaded` exists.

### 5. Session Compatibility Is Part Of Hit Selection

Two results can be semantically equivalent and still not both be valid hits for
the same session.

### 6. One Recipe Can Have Several Results

If a step can give another result each time it runs, results of different runs have
the same recipe digest and different contents. To tell what a result holds, compare
its V (`dagql.ValueDigest`) and not its recipe digest.

## Recommended Reading Order In Code

If you are trying to load this implementation into your head, this order works
well:

1. `dagql/cache.go`
   - `Cache`
   - `sharedResult`
   - `GetOrInitCall`
   - `wait`
   - `initCompletedResult`
   - `AttachResult`

2. `dagql/cache_egraph.go`
   - `lookupMatchForDigestsLocked`
   - `lookupMatchForCallLocked`
   - `lookupCacheForRequestLocked`
   - `teachResultIdentityLocked`
   - `indexWaitResultInEgraphLocked`
   - `removeResultFromEgraphLocked`

3. `dagql/cache_value_digest.go`, and then the files that `runs.md` names
   - call keys and value digests
   - the runs of a step

4. `dagql/cache_graph.go`
   - what the cache asks of the graph and tells it

5. package `dagql/egraph`
   - `doc.go`
   - `graph.go`: `Teach`, `join`, `rekey`, `RemoveEntry`

6. `dagql/cache_persistence_import.go`
   - `importPersistedState`
   - `ensurePersistedHitValueLoaded`

7. `dagql/result_call_frame.go`
   - structural identity
   - content-preferred digest

## Short Summary

If you only remember one sentence, make it this:

The current dagql cache is a symbolic equivalence engine over call structure and
output digests, with concrete cached payloads managed separately by explicit
ownership edges, persistence state, and session/resource constraints.
