# DagQL Cache Basics

This is the high-level overview doc for the dagql cache.

It is intentionally focused on the basics:

- what the cache is trying to do
- what a call is
- what `GetOrInitCall` does
- what `Result`, `ObjectResult`, and `sharedResult` are
- what the main cache APIs are that `core`, `core/schema`, and `core/sdk` actually use

For details on specific subsystems, see the other docs:

- `egraph.md`
- `runs.md`
- `cache_persistence.md`
- `cache_pruning.md`
- `session_resources.md`
- `lazy_evaluation.md`
- `typedefs.md`
- `dynamicinputs.md`
- `dagqltypes.md`

## Goals

The cache exists to give dagql a coherent identity and lifecycle model for engine values.

At a high level, it wants to:

- dedupe repeated operations by semantic identity
- track exact result dependencies as a DAG
- keep live results retained while something still owns them
- allow detached tentative results during execution and materialize them only when needed
- support content-based equivalence, persistence, pruning, lazy evaluation, and session-resource gating on top of the same core result model

The fundamental operation is: given a call, either get the existing result for that call or initialize it once.

That is `GetOrInitCall`.

## What a call is

The cache keys off a `CallRequest`.

`CallRequest` has two layers:

1. `ResultCall`, which is the semantic/provenance description of the operation
2. request-only cache policy, like:
   - `ConcurrencyKey`
   - `TTL`
   - `DoNotCache`
   - `IsPersistable`

The semantic `ResultCall` is the important part for identity. It includes:

- field name
- return type
- receiver
- module provenance
- explicit args
- implicit inputs
- view
- nth list selection
- extra digests

So when we say "cache key" here, what we really mean is "the identity derived from this structured call."

This is also why module inputs are worth mentioning explicitly: the module associated with a call is itself represented as another result reference inside `ResultCall.Module`, so it participates in both identity and dependency tracking.

### What a call is named by

Two digests of a call have different uses:

- The **recipe digest** names the call as it was asked. IDs and telemetry go by it.
- The **call key** is what the cache looks a call up by. It is the same digest, except that each result the call takes is named by what that result holds, and not by how it was asked for.

For many calls the two are equal. They differ if a step below the call can give another result each time it runs, such as `Container.withExec`. Two runs of such a step have one recipe, but the cache keeps their results apart. So a call over the first run doesn't get what was computed over the second. They also differ for a function of a module, because the key names the module by its implementation. `runs.md` describes both.

## What `GetOrInitCall` does

`Cache.GetOrInitCall(ctx, sessionID, resolver, req, fn)` is the basic call path.

High level flow:

1. Validate the request.
2. If `DoNotCache` is set, just run `fn` directly and return an uncached detached result, unless `fn` returned an already attached result.
3. Otherwise derive the request's call key from `req.ResultCall`.
4. Look for a matching cached result.
5. If there is a hit, return the attached result and add a session ownership edge.
6. If there is a miss, maybe dedupe against an in-flight equivalent call using `ConcurrencyKey`.
7. If still a miss, run `fn`, materialize/attach the result, normalize dependencies, and publish it.
8. Track session ownership, TTL, persistence eligibility, lazy state, and so on.

That is the central cache contract.

One important practical note: most `core` and `core/schema` code does not call `GetOrInitCall` directly. Normal dagql field selection does that for you. The code outside dagql more often interacts with already-created results and uses APIs like `Evaluate`, `AttachResult`, `AddExplicitDependency`, and result helper methods.

## `sharedResult`: the real thing

`sharedResult` is the fundamental underlying cache object.

It is what actually lives in the cache. `Result` and `ObjectResult` are wrappers around it.

The most important parts of `sharedResult` are:

- `id`
  The stable cache-local result identity. This is the integer identity used throughout the cache and persistence.
- `self`
  The actual typed payload.
- `resultCall`
  The authoritative call/provenance metadata for how this result was produced.
- `value`
  The digest that names what this result holds, where that isn't its recipe digest.
- `deps`
  The exact child result dependencies that this result owns.
- `incomingOwnershipCount`
  The authoritative liveness count derived from session edges, persisted edges, and result dependency edges.

It also holds:

- session-resource requirement metadata
- lazy-evaluation state
- persisted-import state
- prune/accounting metadata
- `onRelease` hooks

But the main basics are still: ID, payload, call metadata, dependencies, and ownership.

## Result IDs

When you ask a cache-backed `Result` or `ObjectResult` for its `ID()`, what you get is essentially the `sharedResult.id`, encoded as a dagql/call handle-form ID with the current type view attached.

That means:

- attached results have IDs
- detached results do not
- the same underlying `sharedResult` can be exposed through different type views without becoming a different cached result

That last point matters especially for nullables; see `dagqltypes.md`.

## `Result` and `ObjectResult`

`Result[T]` is the lightweight typed wrapper around a `sharedResult`.

It adds per-call/view behavior, like:

- whether the caller hit cache
- nullable wrapping view
- dereferenced view

`ObjectResult[T]` is the object-specialized version of `Result[T]`. It carries the dagql class/object-type machinery needed for field selection.

The important mental model is:

- `sharedResult` is the real cache entry
- `Result` / `ObjectResult` are cheap wrappers/views over that shared entry

This is why things like nullable/non-null views are handled at the `Result` layer rather than by making separate cached objects.

## Dependencies form a DAG

Every cache-backed result can depend on other cache-backed results, and those dependencies form the result DAG.

There are two main kinds of dependencies.

### Structural dependencies

These come from the call structure itself.

If a `ResultCall` refers to another result through:

- receiver
- arg values
- implicit inputs
- module provenance

then that reference becomes part of the result's structural identity and dependency closure.

### Explicit dependencies

Sometimes a result stores another result on itself outside the normal call structure. In those cases, the cache still needs to know about the edge.

There are two ways this is handled:

- most types implement `dagql.HasDependencyResults`, which lets attachment normalize and record embedded child results
- code can call `cache.AddExplicitDependency(...)` when it needs to add an ad hoc retained edge after attachment

Examples:

- `TypeDef`, `Function`, `ObjectTypeDef`, `Directory`, `Container`, and many others implement `HasDependencyResults`
- SDK codegen paths use `AddExplicitDependency` to retain loaded/generated module results, for example in `core/sdk/module_typedefs.go`

This matters for both retention and pruning: if the cache does not know the edge exists, it cannot keep the dependency alive correctly.

## Detached results

When you create a result with:

- `dagql.NewResultForCall`
- `dagql.NewResultForCurrentCall`
- `dagql.NewObjectResultForCall`
- `dagql.NewObjectResultForCurrentCall`

you are creating a detached result.

That means:

- it has payload and a call frame
- it is not yet materialized in the cache
- its underlying `sharedResult.id` is still zero
- asking for an ID will fail

This is intentional and useful.

Detached results let code build up tentative values, pass them around, rewrite metadata, or throw them away on error without immediately paying the cost of full cache materialization.

If you later need a real cache-backed result, you can attach it.

## `AttachResult`

`Cache.AttachResult(...)` materializes a detached result into the cache.

If the detached result is equivalent to an already attached cached result, attachment can reuse that existing result instead of creating a duplicate.

If a new attached result really is needed, attachment:

- normalizes pending result-call refs
- initializes the shared result
- attaches dependency results
- tracks session ownership

It is safe to use when you truly need an attached result. It is just more expensive than leaving something detached, because now the cache has to track it properly.

By default, attachment also creates a session ownership edge, so if the session ends and nothing else owns the result, it can still be released normally.

## Session ownership is automatic

Whenever a session obtains an attached result through normal cached execution or attachment, the cache records that the session owns that result.

Releasing the session drops those session edges. If nothing else still owns the results, they become releasable.

That ownership model is the reason "just attach it if you really need to" is generally safe, even if it is not always the cheapest thing to do.

## The cache APIs you will actually use

These are the cache APIs that show up most often in `core`, `core/schema`, and `core/sdk`.

### `EngineCache(ctx)`

This is how most code gets the current cache instance.

### `Evaluate(results...)`

This forces lazy-backed results to finish materializing.

This is probably the most commonly used cache API from `core` code. Many container, directory, file, service, changeset, and schema helpers call it before they need concrete snapshots or fields.

See `lazy_evaluation.md` for the real details.

### `AttachResult(...)`

Use this when you have a detached result but now need a real cache-backed result with an ID and normal lifecycle tracking.

One example is SDK helper code that scopes a module result, assigns it a content digest, and then explicitly attaches it.

### `AddExplicitDependency(...)`

Use this when one attached result should retain another attached result even though the edge is not implied by the `ResultCall`.

Example: SDK module-types generation retains a loaded/generated module result via an explicit dependency edge.

### `TeachCallEquivalentToResult(...)`

Use this when you want to teach the cache that some call is semantically equivalent to an already existing result, even though that equivalence was only discovered after execution.

The current notable example is `Directory.Without(...)` teaching the cache that a no-op removal is equivalent to the parent directory result.

This is an e-graph identity/publication API; see `egraph.md` for the deeper story.

### `Result.WithContentDigest(...)`

This is technically a result API, but it is one of the most important identity tools used throughout `core`.

When attached, it delegates to cache content-digest teaching. When detached, it updates the detached call metadata so the future attached result will carry that content digest identity.

This is used in many places to make semantically equivalent values share cache identity by content rather than by exact recipe.

### `MakeResultUnpruneable(...)`

Marks a result as retained for the life of the engine.

The main current example is core typedef retention in `core/schema/coremod.go`.

### `BindSessionResource(...)` / `ResolveSessionResource(...)`

These are the cache hooks for session resources like secrets and sockets.

See `session_resources.md`.

### `GetOrInitArbitrary(...)`

This is the in-memory-only sibling for caching arbitrary non-dagql values by key.

It is used in places like git remote metadata caching, where the value is not a dagql result DAG node.

### `LoadResultByResultID(...)`, `ResultCallByResultID(...)`, `WalkResultCall(...)`

These are more specialized introspection/provenance helpers.

They are used when code needs to:

- reload a result by handle ID
- inspect a stored call frame
- walk the graph of refs inside a call

Examples show up in query/module provenance and persistence helper code.

## TTL

TTL is a general mechanism on `CallRequest`, mainly used for function caching: a call
with one is answered with its result for so many seconds after the run that made it.

The important subtlety:

- TTL guarantees expiry after the TTL
- TTL does not guarantee retention until the TTL

In other words, TTL affects cache-hit eligibility and persisted-edge expiry. It does not mean "this result must be kept alive until then no matter what."

### How long the result of a call stands

A result stands no longer than what it was made from, so a call with no TTL stops
being answered with its result once the first of the results that its resolver's calls
gave it expires (`ongoingCall.candidateExpiryUnix`). A hit gives its caller what is left
of its time, and doesn't renew it. An example: `check` calls `version`, which has a TTL
of an hour and ran 50 minutes ago. The result of `check` stands for 10 minutes.

| The call | Until when its result stands |
|---|---|
| has a TTL | its TTL from the end of its run, whatever it was made from |
| has none | the earliest expiry of what its calls returned, or for good |
| either, and its resolver called `ExpireBy` | that time at the latest |

What a run leaves out of its reads limits nothing (`WithoutWorldReads`), and nor does a
`WorldNeutral` field, whose inputs decide what it returns.

### A call that returns an entry which stands longer

A call can return an entry that the cache already held, as a function that returns a
directory does. The entry can stand longer than the call: the function has a TTL and
the directory has none. The expiry is then the call's own, and not the entry's, which
other calls return as well:

- publication doesn't teach the entry the call's key, since the graph keeps no time
  for a key. The remote cache is told that the call declined reuse, and is given the
  binding below, which has a time;
- the call is bound to the entry until the call expires (`dagql/cache_call_bindings.go`).
  The binding is a read record with no step to read again, saved with the entry. A
  lookup looks for it once the key finds no entry. It is by the key alone, so two calls
  whose inputs are found to be equal later each keep what they returned. Once it has
  expired the call runs, even where another of its digests or its term would find it an
  entry, which can be the same one (`lookupMatchForRequestLocked`);
- the entry's retention edge lasts as long as the last of the calls that need it
  (`latestExpiryUnix`).

A call with a TTL can also be answered with an entry that stands longer, as one that
says itself what the content of its result is. It is bound to that entry in the same way.

A read record has an expiry too, for the same reason: a call that another call's record
answers stands as long as the first of the record and its target
(`ReadRecord.ExpiresAtUnix`). A record is sent and saved with its expiry.

## Concurrency key

The concurrency key controls in-flight deduplication, not general cache hits.

Within one session, two calls can be deduped while they are actively running
only if they share:

- the same recipe digest
- the same call key
- the same `ConcurrencyKey`

In normal dagql field execution, the default concurrency key is the session ID
from the current client metadata.

That lets in-flight calls from different clients in the same session be deduped
together if the clients asked for them in the same way. Calls from different
sessions have different default concurrency keys.

The call key alone isn't enough, because the output of a run goes to the client that
made the run. Two clients that each load a module call its functions with one key and
two recipes. Each runs its own call, so it shows what the function prints. The run
that ends last takes the entry of the other.

### Calls of one session in different worlds

A resolver can read more than its call's key names: the workspace bound into the
context it runs in, or the files of the client that workspace is on. That is the
call's world, and calls of one session with one key can have different ones. For
example, two workspaces can hold the same check, and the labels of both run one
`Check.__run`, each with its own workspace bound.

A call runs in an execution scope: its session, and its world there
(`dagql/cache_execution_scope.go`). The engine names the world
(`WithExecutionWorld`, `Server.executionWorld`) from the bound workspace with its
edits, the nearest client that is not a module, a module below it that declared a
workspace of its own, the client that host reads go through, and how many times
those clients exported a workspace. The
cache adds the scope the context has for keys per client
(`WithPerClientCacheScope`), which work that refreshes or replaces the
workspace's lock sets. Names are compared only within one session. The cache asks for the name of each
call that misses, before it looks for a run to join.

Calls of different worlds still share a run, since most runs read nothing of
theirs, and they share its failure too, as calls of one session always did. That
ends when the run's resolver first reads something of its world
(`runFacts.observe`):

- the run releases the callers of other scopes (its foreign waiters) at once,
  those of other sessions included, and each makes the call itself, in a run of
  its own scope;
- a caller of another scope that arrives later doesn't join the run. It starts
  one beside it, which the later callers of its own scope join;
- callers of the run's own scope keep joining it.

A read that has another answer for each call (`readPerCall`) ends more: the run releases
every caller that joined it, those of its own scope too, and no later one joins it.

What the workspace's lock says is the exception, for a run of a module function
(`dagql/cache_lock_waiters.go`). Two sessions of one checkout have the same lock, so the
run keeps the callers of other scopes when it reads the lock, and each caller compares
what the run read with its own lock:

- a caller whose lock pins something else for a lookup of the run is released as the run
  makes the lookup;
- when the run ends, any other caller has the run's result if the run's read record
  answers its call too, with nothing run for it (`takeByReads`). It makes the call itself
  if not.

The comparison at the end is the one that decides. A caller's session can pin something
after the caller compared it, a run that a record answered made no lookup to compare, and
a function that the run called has a record of its own. Which file the lock was read from
says none of that.

The run of a call with a TTL keeps every caller, and none of them compares anything: its
author says how long its result stands, whatever it read. A failure is no result. When a
run that read something of its world fails, it releases the callers of other scopes that
it still has, and each makes the call itself.

A join of another world that would close a cycle is refused, and doesn't fail, unless the
call is made by its own run (see [Cycles between sessions](#cycles-between-sessions)).

### What a run reads of its world

What a resolver reads of its world is noted on the facts of its run, by kind
(`dagql/cache_world_reads.go`):

- `readExternal`: something outside the engine that can change at any time, as
  the commit a Git branch is at;
- `readBinding`: the workspace that the context binds, or the client is at. Work
  that is given its workspace by a run, as a check's label gives it, covers the
  read for that run (`WithWorkspaceBound`);
- `readHost`: goes with a read of what a client of the session has, as a file on its
  host. The session itself can change it, by an export;
- `readUnverifiable`: goes with a read that no later call can make again and
  compare;
- `readPerCall`: a read with another answer for each call, as the time has;
- `readLock`: which answer the lock of the workspace pins for a lookup, or that it pins
  none yet. A run whose key names the lock, as that of an entrypoint's runtime does,
  covers the read for its work (`WithWorkspaceLockKeyed`, `core.KeyByWorkspaceLock`);
- `readStandsAlone`: the use of a result that declined reuse.

A read is noted as it is made. A field that is keyed to its session, or not
cached, says what a call of it tells its caller (`Field.World`,
`ReadMetadata.World`), and a test of the core schema fails for one that doesn't:

| Role | The caller is told | Example |
|---|---|---|
| `WorldExternal` | that the call read the world | a file of a workspace on a host |
| `WorldUnverifiable` | that, and that nothing can compare it | the time, an agent's state |
| `WorldInherited` | what the resolver, and the calls it makes, read | a Git branch, `Check.sync`, a module function |
| `WorldByPolicy` | what a `WorldUnverifiable` field tells, and what a `WorldInherited` one does | a function with `+cache="session"` or `"never"` |
| `WorldNeutral` | nothing | a registry login, a publish, a getter |

`AmbientHandle`, `PinCaller`, `ClientEffect`, `HandleIdentity` and `CallIdentity`
imply a role. A call that is keyed to neither its session nor itself says, by
that, that its inputs decide what it returns, so its field tells nothing and its
caller is told what its resolver read. So a file of a workspace that holds its own
content is no read of the world, and a file of one on a host is.

A call that reads back what the run itself did tells it nothing, whatever the field's
role (`Field.ReadsOwnWork`). The host of a module function's process is the container
that the function runs in, so `Host.file` and `CurrentModule.workdir` are no reads of
the world to the function (`core.ReadsOwnContainer`). To a function that it calls, and that
reads the same host, they are.

Where the field can't say, the engine notes the read where it makes it
(`MarkExternalRead`, `MarkUnverifiableRead`, `MarkLiveRead`, `MarkBindingRead`):

- the listing of a remote Git repository, the workspace lock's pin of one of its
  refs, and the refs of a scoped checkout. The branch of a local repository is no
  read of the world, so the fields of a repository inherit;
- which remote a Git URL without a scheme names, since each candidate is tried. A
  whole URL names its remote, and nothing is read to make its repository;
- an HTTP fetch that no checksum names, and one that the origin may refuse whatever
  its checksum: with an `authHeader`, a service host, or a URL that has userinfo or a
  query (`core.HTTPURLMayAuthorize`);
- each read of a client's host (`engineutil.Client`), an `env://` setting included;
- the conversation of an agent, which keys the call that reads it
  (`agentConversationCacheKey`);
- the lock of the workspace, by a lookup that it can pin (`core.NoteWorkspaceLookup`): the
  tag of a container image, a ref of a Git remote, or a module's vanity URL. A field that
  speaks for its call doesn't speak for this, since what is told is not that the lookup
  was made but which answer the workspace has for it;
- the bound workspace (`core.WorkspaceFromContext`), and the client's own.

A resolver can leave out what says nothing of its result:

- `WithoutWorldReads`: reads that decide only whether it may go on, as a listing that
  checks access does, or that return what its key names, as the full name of a ref
  whose commit the caller gave, or the body that a checksum names;
- `WithRepeatableReads`: that a read is unverifiable, where a later call of the
  resolver's own field makes it again, as a file of a workspace reads its host;
- `WithKeyedReads`: the same for the planning of a call, whose key has what it read, as
  the files on a host that a function is given by default. They are read for each call,
  which says nothing of the run that makes the call either.

A result that stands alone (`DeclineReuse`) is never left out: a call that uses one
stands alone too. A resolver whose reason is in its caller's key and not in its own
calls `KeepToCaller`, which says nothing to the caller. The runtime of a module that
was built from more of a commit than the module fixes is kept to the function call
that it was built for, whose key names the commit.

What the session loads once and keeps, as a client's workspace, its modules and its
lock, is no read of the function that needed it first (`WithoutReadState`).

A failure is an observation, and nothing speaks for it: no TTL keeps one, and a read
that said nothing of a result can be what the call failed for. So a call that read the
world and failed tells its caller that it did, with `readUnverifiable`, whatever its
field says and whatever it left out. The run counts its reads (`worldReadCount`), so
that a call which is not cached, or whose planning fails, is told apart from what its
caller had read before. A run that makes do without the failure of a call under
`WithoutWorldReads` is noted as if it had left nothing out. Under
`WithRepeatableReads` it is not: the failure is found out again with the read.

These are not noted yet: what a registry has at the tag of a container image, and the
redirect of a module's vanity URL. A call that looks up either is told apart by what the
workspace's lock pins for it only.

What a run read goes up to the run that made the call, when the call returns or
fails, and on from there. A call with a TTL stops it, all but
`readStandsAlone`. What planning a call reads, such as the default of an argument
that comes from a path, is the caller's. What a nested client of a module function
reads is the function's (`RunContext`), and what lazy work or an exec's own nested
client reads is nobody's.

The session keeps what the run of each call that is keyed to it read, by the key of
the call (`sessionReads`), and a later call of the session that is answered with
the result is told the same. The entry doesn't keep it: calls of other keys can return
the same entry, in this session and in others, that read nothing. A hit on any other
result tells its caller nothing.

The reads decide who may join a run while it goes on (above), and which calls its
result answers once it has ended (below).

### A result that its call's key does not name

The key of a call finds its result for every call that has the key, in every
session. That is right only if the key names all that the run read. A run that read
its world has a result for the scope it ran in (`dagql/cache_scoped_results.go`,
`CallRequest.keptToScope`), so publication says nothing of the key to the result:

- The session keeps the result under the key and the world of the run
  (`Cache.scopedAnswers`), so a call made again in that scope is answered with it
  (hit route `scope`). A call of another session, or of another world of the same
  one, runs.
- The entry is stored under a recipe of its own, with an input that no other run
  has (`scopedResultFrame`), and is taught neither the call's key nor its term. It
  keeps its content digest, so calls on two results with one content are still
  answered with each other's. The remote cache is told that the call declined reuse.
- No later session would find the entry by the key, so it gets a retention edge only
  if the function left a record that finds it (`ongoingCall.findable`).

What the run read decides which calls are kept to their scope:

| The run read | Its result answers |
|---|---|
| nothing | every call with the key |
| its world, or its workspace's lock | the calls of its session and world |
| something that has another answer for each call (`readPerCall`) | no other call |
| a result that declined reuse (`readStandsAlone`) | no other call |

A TTL is its author's word on how long the result stands, so all but the last row give
way to it. The key of a call that is keyed to its session already answers it nowhere
else. So such a call is kept to its scope only for what that key doesn't name: the
binding, a client's host, which an export in the session changes, something with
another answer for each call, or, where the key names the session alone, the lock of
the workspace: one session can have clients of two, which each call a function that runs
in every session. A field that says it reads its client's host itself, as
`Host.directory` and `Workspace.file` do, has a key made for that, and its calls are
not kept to their scope for it. One that has the client in its key and leaves the
reading to the calls it makes (`WorldInherited`) is, as `Workspace.withConfigValue`,
which edits what the config file on the host says. An explicit
`+cache="session"` is no word on that: a function that has it and calls one with
`+cache="never"` runs at every call.

An example: `build` calls `git(url).branch("main").tree`, and `main` moves. The
session that ran `build` keeps its result to the end, and a later session runs it
again. If the tree is the same there, what is built on it is not built again.

### Joining a run of another session

A call whose request sets `CrossSessionJoin`, and whose concurrency key is its
own session, may also join a run that another session started, so two sessions
that ask for the same work at the same time run it once. `preselect` sets the
field, next to the concurrency key, for every call of a field, so a cacheable
call may join unless something keeps it with its session:

- a field's cache hook clears the field (`Check.__run` does, because whether a
  check passes is learned only when it ends, and a failed check returns a
  result bound to its session);
- a hook extends the concurrency key beyond the session ID, as a module function
  called on an agent's behalf does (`agentConcurrencyKey`), so the call joins
  only calls with that key;
- the call is asked for from the cache alone (`ReadVerifyNoExec`), which a
  record may answer at once and which otherwise ends in a miss without running
  anything, so it neither waits for a run of another session nor takes the
  waiters of other sessions into its own, who would wait for a miss;
- the call is not cached (`DoNotCache`), which runs inline and joins no run, or
  it reads an item of a list (`ListItem`).

A run that takes joins is indexed by its call key and by its self digest, which
is its call's field and arguments without the results it takes as inputs: the
runs of one self digest are the same call on all the receivers and inputs it is
made on. A call joins a run only if the cache finds nothing against it among
what is known before the run ends: the call's session holds every session
resource that the run's input results (as they are now) and the results its
resolver borrowed through require, and, for a run found by its self digest, the
run's e-graph term is the call's own. Both terms are formed when the call looks,
from the equivalence classes that the inputs are in then. A run keeps no term
from the time it started, because joining classes moves an input to another
class, and a freed class's number can be reused. That does not say that the
run's result will be usable, which only the result tells.

The run belongs to the session that started it (its producer session), so it
goes on, publishes and is released on that session's behalf even when other
sessions have joined it. A caller of another session that joined it, which is a
foreign waiter too, gets, when the run publishes, the cache's ordinary decision
for a hit, made with the waiter's own session and request, before any waiter
wakes. It never gets the run's failure. When the run fails, or its
publication fails, or the cache has nothing the waiter's session may use, the
waiter makes the call itself, in a run of its own scope, which no other
scope joins. A waiter that already holds a successful result keeps it,
whatever happens to the producer's session afterwards. `SharedCallStats` counts
the joins, and the calls that had to run themselves by reason, with how long
they had waited.

Nor does a call join a run of a session that a mixed run has tainted, because what
such a session computes is its own (`runs.md`).

When the producer's session begins closing (its scope authority raises
`Closing`, as the main client's shutdown or the session's removal does), the run
takes no more joins, and the work that needs the session's client stops: the
runtime of a module function, whichever it is (a container's exec or a Dang
evaluation), runs under a context that `ModuleFunction.Call` derives with
`engine.StopWhenSessionCloses`, which cancels it. The build of a module
entrypoint's runtime container (`EvalEntrypointRuntime`), which the module's
calls in every session share, stops the same way. Callers that joined before keep
waiting. If the run then succeeds they get its result. If it fails, they make the
call themselves, and the release counts as `producer_closed`.

A run can also learn, while it goes on, that its result is not for a foreign
waiter's scope. It then releases that waiter at once, in the same way: the
waiter makes the call itself, and the release counts under the reason below.

- `observed`: the resolver read something of the world the run is in (see
  [Calls of one session in different worlds](#calls-of-one-session-in-different-worlds)).
  The run releases every caller of another scope and leaves the shared indexes.
- `session_bound`: the call is bound to its producer's session. The resolver says
  so (`BindToSession`), or it stands for the calls it makes, as module loading
  and a collection listing do (`StandForCalls`), and makes one that is keyed to
  the session. The run releases every waiter of another session and leaves the
  shared indexes, so no other session joins it. Callers of its own session still do.
- `borrowed`: the resolver borrowed session resources (`RequireSessionResourcesOf`,
  which a module function calls as its work records what it borrowed, not only
  at its end) that the waiter's session lacks. A waiter whose session holds
  them keeps waiting.
- `reuse_declined`: the resolver declined reuse of its result (`DeclineReuse`),
  or it stands for the calls it makes, and one of them did. Callers of the
  producer's session are released too, as they always were.

The run excludes a waiter only until it begins to decide for it at its end: a
waiter excluded before that gets no decision. The decision, once begun, is the
waiter's outcome.

### What a wait on a run shows in the trace

A caller that waits on a run records the wait as a wait link on its own span
(`EmitOTelWait`), and in the profile as a wait, when profiling is on. The run's
publication has its own op and span, and goes on after the execution ended, so a
wait of a caller that joined the run, which goes on through the publication, is
recorded as two (`endCallWait`): one on the execution, which ends where the
publication began, and one on the publication, from there, or from where the
caller joined if that was later. A caller of the run's own session that joined
splits as one of another session does. A wait that ends before the publication
begins, or on a run whose publication has no op or span to wait on, is the one
wait it always was, and so is the wait of the run's own caller: it waits on its
own execution, inside its own row.

A caller of another session also starts a span, `waiting on another session`
(`dagger.io/wait.session`), when it joins, as a child of its own span. It ends
it when the wait ends, however it ends: the run's end, the caller leaving, its
session's release, or the run releasing it. The wait link is emitted only when
the wait ends, so while the wait goes on, a view of the trace reads this span
instead (`dagql/dagui`: the row shows "waiting on another session"). The span
is internal and names nothing of the producer or its session. A call that joined
a run is not a hit: its span is not `cached`, and its profile outcome is
`joined`. The exception is a run that the read record of a call at another
commit answered (`egraph.md`, "Answering A Call From Another Commit's
Record"): the call that ran it is a hit then, and so is every call that joined
it, of its session or of another.

### What a waiter's trace holds of the run

While a caller of another session waits, its trace also shows what the run did:
a copy of the spans and logs the run emits beneath its call, hung beneath the
waiter's own call span, at the times they happened (a caller that joined late
shows spans that began before its call). A session with no such waiter does
nothing of this.

The cache knows nothing of where telemetry is kept. A run's leader tells the hook
(`RunTelemetry`, `dagql/cache_run_telemetry.go`) when the run begins, with the
span of its own call. Each foreign waiter follows the run with the span of its
own call, and stops the copy when its wait ends. `engine/server/run_telemetry.go`
implements it: one goroutine per waiter reads the run's client store for what is
beneath the run's call (`clientdb.SubtreeTail`), rewrites it for the waiter
(`engine/telemetry/copy.go`), and posts it through the waiter's session as the
waiter's own client would, so routing, the delivery of call frames and the
publication to Cloud work as they do for anything the waiter emitted.

A check function's output is the exception to "beneath the run's call": it hangs
beneath the check's own span, which is not beneath the call that runs the function
(`FieldSpec.CallerAttributedTelemetry`). When the engine made the call on its own
behalf, as `Check.runFunction` does, that span is the check's alone, and the cache
tells the hook of it (`RunSpans.Attribution`). When the leader's call and the
waiter's both have one, the copy follows the leader's span as well
(`clientdb.TailAlso`): the spans beneath it and its logs, except its direct
children that report the leader's own calls of `Check.__run`
(`core.CheckRunSpanName`), which the waiter's session makes for itself. What
hangs directly on the leader's span hangs directly on the waiter's, as real
children, and the end of the leader's output streams is not copied, since the
waiter's span has streams of its own. A call made for a module function, which a
Dang handle's direct selection of `__check_<fn>` is, is attributed to that
function's span, which holds the function's other calls too, so it has no such
span and its output is not copied.

A copy is not the run's telemetry, and it says nothing the run's own would not
show to the waiter:

- A copy keeps only what the UI draws from, by an allowlist of attributes
  (`copiedSpanAttrs`, `copiedLogAttrs`). It drops the cache's facts, wcprof,
  checks, tests, modules, the engine's identity, and the run's origin. A span's
  status becomes unset, and one that failed gets `dagger.io/telemetry.copy.error`
  with its status message, which can be empty: the attribute is the mark of the
  failure, and the run's failure is not the waiter's. A frontend shows a failed
  copy as failed and a cut copy (`dagger.io/telemetry.copy.cut`, below) as
  stopped (`Span.IsFailedCopy`, `Span.IsCutCopy`), and nothing above the copy
  changes. Links and events are dropped, and the resource is the waiter's own
  session's. Only text logs are copied.
- A copy hangs beneath the waiter's call, under new span IDs
  (`CopySpanID`), and carries `dagger.io/telemetry.copy`, which a reader treats
  as what the run did, not as work of the session that shows it: no row's time
  breakdown counts it (`dagql/dagui`), the remote cache reads none (`cacheSpanRow`),
  and it is no call of the trace's own in the digest indexes, nor where the trace
  begins (`DB.Epoch`): a copy keeps the time it happened, which may be before.
- The frame of each copied call, and of the calls it references, is posted to
  the waiter's store as a payload log, because the waiter's session never saw
  them. A copied span names its call by `dagger.io/dag.digest`, with the frame
  inline or, for a frame too large for a span, in the payload logs, so the copy
  asks for every digest a copied span names but those of the profile's
  operations. A frame can reach the run's store after the span that names it,
  or after a frame that references it, so the copy asks again for the frames it
  lacks whenever the store has changed.
- The run cuts a waiter's copy where it excludes the waiter (`session_bound`,
  `borrowed`, `cycle`, `reuse_declined`), before it goes on, and the waiter's
  copy ends there, marked `dagger.io/telemetry.copy.cut`. A waiter that the run
  has already left when it would follow gets no copy: `followRun` checks and
  follows in one hold of `callsMu`, which the run also holds where it cuts. A
  waiter that leaves before the run ends keeps what it has copied. So does one
  that wakes without the run's own result (the run failed, or the result is not
  usable by its session): it runs its call itself. Only a waiter that takes the
  run's own result has the copy brought to the run's end first, which is one
  flush of the run's session for all such waiters of the run.
- A copy holds at most `runCopyMaxSpans` spans and `runCopyMaxLogBytes` bytes of
  log rows. Past either, it posts a span saying so, and ends what it holds open.

### Cycles between sessions

Sharing can make work wait on itself through the runs of different sessions:
A's `x` calls `y`, B's `y` calls `z`, and A's `z` calls `x`, and each call joins
a run that already exists. No session alone recurses, so the call's own context
does not show it. The cache keeps a wait graph for this
(`dagql/cache_wait_graph.go`). Its nodes are the runs of calls and the attempts
of lazy evaluations, and an edge says that the work of one node waits on another
for as long as the wait lasts. The node a context runs the work of is
`waitNodeOf(ctx)`. A module function's runtime and a process in an exec
make their calls through a nested client, and those are new requests that carry
nothing of the context they were started from, so the engine hands the node
over with the caller's recipe (`RunContext`, which `FunctionCall` and
`ExecutionMetadata` install in each request with their `ContextForRequests`).
A node whose work is over records no wait, since what it left running, such as a
service, makes its requests under it after its end, and the search follows no
wait it recorded before: a run that is publishing waits on nothing, whatever a
request its callback left behind still waits on.

Runs of one session in different worlds can wait on each other in the same way, so
what follows about joins across sessions holds for joins across worlds too, except
that `SharedCallStats` counts only those across sessions.

A call that its own run waits for fails with `ErrCacheRecursiveCall`, whichever world it
is made in: a function whose exec calls the function again would otherwise run in a world
after a world, since the process in each exec is a client of its own. The cache looks for
that run among all the runs of the call in the session whose resolvers still run
(`Cache.workingCalls`), those that take no more joins included (`recursesLocked`). Only
waits that the engine can't end count: where one of them is a join of another scope, the
engine releases that join instead.

Every join looks for the cycle it would close, under `callsMu`:

- A call of another session whose join would close a cycle is refused. It runs
  its call itself, in a run of its own scope, and waits on nothing. The cache
  counts it in `SharedCallStats().CycleRefusals` and logs it.
- Another join that closes a cycle that no join across sessions can end fails
  with `ErrCacheRecursiveCall`, as a call that waits on itself always did, before
  any waiter is released for a cycle that would stay.
- Any other join goes on, and breaks every cycle it closed at the newest join
  across sessions on it. The cache releases every foreign waiter on that edge, and
  each makes its call itself, counted under the reason `cycle`.
- A wait on a lazy evaluation is never refused. It breaks what it can at joins
  across sessions, and a cycle with none keeps the handling it always had.

## The short mental model

If you just need the shortest usable mental model, it is:

- `GetOrInitCall` is the basic cache operation
- `ResultCall` is the semantic description of the operation
- two runs of an operation can have two results, and the cache keeps them apart
- `sharedResult` is the real cache entry
- `Result` / `ObjectResult` are wrappers over that cache entry
- dependencies form a DAG and drive retention
- detached results are tentative values with no cache ID yet
- attach only when you actually need materialization
- most `core` code interacts with the cache through `Evaluate`, `AttachResult`, explicit-dependency helpers, and result identity helpers

That is the basic shape of how the dagql cache works.
