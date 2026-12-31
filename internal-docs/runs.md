# Runs Of A Step

This document describes how the dagql cache keeps the results of different runs
of one step apart.

The code is the source of truth. `dagql/cache_value_digest.go`,
`dagql/cache_runs.go`, `dagql/cache_run_adoption.go`, `dagql/cache_unbound.go`
and `dagql/cache_mixed_run.go` each start with the rules that they implement.

## The Problem

Some steps can give another result each time they run: a command that prints the
time, a package manager that finds a newer version, a function of a module that
asks a server. And one step can run more than once:

- Two engines that share a remote cache run it at the same time.
- Two containers run the same command over two directories, and the cache learns
  only later that the directories are equal.
- The files of its result can't be downloaded any more, so the step runs again.

A cache that takes all runs of a step for one result can mix them. It could
answer `stdout` from the first run of a command, and give the files that the
second run wrote.

So each run of such a step has an identity of its own in the cache, and so does
everything that is computed from it.

## Which Steps Can Differ

A step **follows from its inputs** if every run of it over the same inputs gives
the same result, as `Directory.withFile` does. Any other step **can differ**, as
`Container.withExec` and a function of a module do.

A field declares that its calls follow from their inputs:

```go
dagql.NodeFunc("withFile", s.withFile).FollowsFromInputs()
```

`FieldSpec.FollowsFromInputs` in `dagql/objects.go` says what a field has to
meet. In short, two runs give the same bytes. So nothing that the field writes
may come from the order of a map, from a clock or a random number, or from the
state of the engine, and it may read from outside of the engine only what a hash
in its arguments names.

A field that declares nothing can differ. That never gives a wrong result, but
it costs hits: what was computed over one run isn't found over another.
`TestDeclaredFieldsFollowFromTheirInputs` in `core/schema` runs fields that
declare it on two engines, and compares the results.

An argument can declare it for a single call (`Argument.DeclaresFollowsFromInputs`).
`Container.withExec(reproducible: true)` is a client's promise that the command gives
the same result every time. The engine doesn't check the promise. If it is false, the
cache can mix the results of two runs.

A few cases are not up to the field alone:

- An item of a list follows from the list, whatever the list's field declares.
- A handle to state that is kept elsewhere, such as a cache volume, follows from
  its inputs too. That says that two calls name the same volume, not that the
  volume has the same files.
- A dynamic input hook can take the declaration back for some calls
  (`FollowsWithdrawnWhen`), as `GitRef.tree` does for some trees that keep `.git`.
- A call that refers to another one by its recipe, and not by a result, can
  differ if that one can. No entry holds the other's run, so nothing names it
  (`clearDeclarationOverOpenInputs`).

## The Three Digests Of A Call

| Digest | What it names | What goes by it |
| --- | --- | --- |
| Recipe digest | the call, as it was asked | telemetry, and IDs together with V |
| **K**, the call key | the call, with each input replaced by the input's V | a lookup, joining a running call (one of the same session only if its recipe is equal too), and the current entry of a call |
| **V**, the value digest | what an entry holds | the entry's class in the e-graph, and the K of every call over it |

An entry's V depends on the step that made it:

- If the step follows from its inputs, V is its K.
- If the step can differ, V is made from the name of the run: the cache that ran
  the step, the number of the entry there, and how often the entry's value was
  replaced (`protocol.RunName`).

If no step at or below a call can differ, its recipe digest, K and V are one
digest. An entry stores its V only where it isn't the recipe digest
(`sharedResult.value`).

An example, in which only `withExec` can differ:

```text
c = base.withExec(["sh", "-c", "date > /out"])
f = c.file("/out")
d = f.digest
```

If the command runs twice, on cache A as entry 7 and on cache B as entry 9:

| | Recipe digest | V in the first run | V in the second run |
| --- | --- | --- | --- |
| `c` | the same | run A/7/0 | run B/9/0 |
| `f` | the same | `file("/out")` over run A/7/0 | `file("/out")` over run B/9/0 |
| `d` | the same | `digest` over that | `digest` over that |

A client that holds the first `f` asks for its digest with a K over the first
run, so it can't get the digest of the second file.

A recipe ID names the V of each call whose recipe doesn't name its value
(`call.ExtraDigestLabelValue`). So an ID loads the run that it was made from,
where the cache still has that. If the cache can serve the result that an ID names, it
prefers that result to an equal one. So two equal directories can have files with
different modification times.

The module that a call runs is code, and not a value that the call reads. K takes
it by its implementation digest where it has one (`codeOfRef`). That is the module of
the call's field, or an argument that is declared to be one (`Argument.Code`), as
`Container.withExec` has for the command that is a module's process. So a module that
is loaded twice gives one call of its process, although its two loads are two runs.
`Query._moduleEntrypointRuntime`, which builds the container that these processes run
in, takes its module in the same way.

## Runs In The E-Graph

- An entry is in the class of its V.
- The K of a call that can differ finds the entries of its runs, and is in no
  class with them.
- Two calls over equal inputs give equal outputs only if they follow from their
  inputs. The terms of calls that can differ keep an output each
  (`egraph.Call.Differs`).
- A call that follows from its inputs can return what another step made. If that
  step can differ, the call's K and term are treated as those of a call that can
  differ (`callCanDifferLocked`).
- A content digest still says that two results are equal, whichever runs they are
  of, unless it only finds them (`JoinableContentDigest`). If two runs write a file
  with the same content digest, what was computed over the one file is found over
  the other too.
- A function of a module can return a new object. The object then gets a content
  digest, made from what it holds and from the call (`withReturnedContentDigest`).
  Both parts count a result by its held digest (`HeldDigest`, see `egraph.md`). So if
  two engines call the function over inputs that hold the same, and get objects that
  hold the same, what was computed over the one object is found over the other. Two
  runs that made other files give two objects.
- If the function takes a `Workspace`, its call doesn't name all that it reads. So a
  single object that it returns gets its content digest from what it holds alone.
- An object gets no content digest if the engine can't collect all that it holds.
- A module's implementation digest is one that only finds. If two modules share it,
  a call of a function of the one is found for the other, because both run the same
  code. What is read from the modules themselves, such as their runtimes, stays
  apart.

## An Entry Whose Step Hasn't Run

`Container.withExec` is lazy, so its entry is there before the command runs. Its V
then names a run that hasn't happened. Such an entry is **unbound**, and so is
everything above it that follows from its inputs.

If another entry of the same call over equal inputs has run its step, the unbound
one can **take that run** and not run the step itself. The cache looks for such an
entry when it publishes one, when it learns that the inputs of two are equal, and
when a step has run (`adoptRunsLocked`). The unbound entry takes the run only if

- its own step hasn't started,
- the other entry has run its whole step, hasn't expired, and has each file of the
  run or can download it (`servesRunLocked`), and
- every session that may have the unbound entry may have the other one too
  (`mayKeepLocked`).

Otherwise its own step runs once something needs it, and makes a run of its own.

When an entry takes a run:

- It gets the V of the run, and its parts come from the entries with that V.
- Everything above it that follows from its inputs gets a new V too
  (`renameAboveAdopted`), before the cache derives another key or names one of
  these entries to the remote cache.
- Each of these entries keeps the V that it was made with as its own name. A
  lookup first tries the key over those names (`callKeys`). So what a session
  asked before the entry took the run is answered the same after.

## When A File Of A Run Is Lost

An entry from the remote cache can be there without its files, which an engine
downloads when something reads them. If a download fails for good, and nothing
else has the file, the step runs again. The file then comes from the new run, but
sessions may already have used an answer from the old one.

The entry then holds parts of two runs, which is a **mixed run**:

- **Other sessions don't get it.** The entry, and all that was computed from it,
  requires a handle that only the sessions which already have some of it hold, as
  a result requires a session resource (see `session_resources.md`). None of it is
  retained after its sessions end, or sent to the remote cache.
- **The sessions that have it go on, but they are tainted.** What such a session
  computes from then on is its own. It teaches the cache nothing, and no other
  session joins its runs.

A lookup passes by an entry from the remote cache until each file of its run is
there or offered (`servableLocked`), because serving it would lead to this.

The engine logs `remote cache entry closed to new sessions for a mixed run`, and
`remote cache session tainted by a mixed run` for each session.

Four cases can still mix two runs. Two of them need a command that calls the
engine itself. The comment at the top of `dagql/cache_mixed_run.go` describes them.

In the third, one session uses a service over each of two runs of a command. A session
finds a running service by the service's content-preferred digest
(`Services.startResultWithOpts`), which also gives the service its default hostname.
That digest counts the command by its recipe, so that the hostname stays the same when
the command runs again (see `egraph.md`). So the two services have one digest, and
both uses get the process that started first. Through it, what stands on the one run
can read files of the other.

In the fourth, two engines share a remote cache, and a function returns an object
that holds a command which hasn't run yet, such as a container that the function
called `withExec` on. The function itself has run, so the object has the V of that
run, and the other engine can get the object before the command runs. If both
engines then run the command, they hold different results of it, but the object has
the same V on both. So what the one computed from the object also answers the other.

## With The Remote Cache

- **Records name their run.** The record of a step that can differ names the
  entry's run (`Row.Run`), once any of the step has run. A held row, which stands
  for an entry that the recipient has, names no run but the entry's V. A record
  that comes back lands on the entry that holds its V.
- **Such a record can also come without a run.** From an engine, this says that the
  step hasn't run there. From the service, it says that the service has no run of
  the step, or that it withholds one, as when it can't send all of the run's files.
  An engine that gets such a record takes the step as one that hasn't run. So only
  beside a run can the service say that the step has completed (`Row.Completed`),
  which leaves a `sync` of the value nothing to do.
- **An unbound entry goes by its open name, O:** its call hashed as K is, with the
  O of each unbound input in place of its V. Its V would tell another engine
  nothing, because it names a run that hasn't happened.
- **Spans say what an entry holds.** `dagger.io/cache.call.key` has K,
  `dagger.io/cache.value` V, and `dagger.io/cache.value.run` the run that the
  entry took. `dagger.io/cache.unbound` marks an unbound entry, and
  `dagger.io/cache.run_adopters` names entries that took a run. An attribute is
  left out where it would only repeat another. `engine/telemetryattrs` has the
  rules.
- **A run that an engine image shipped** is marked so (`RunOfImage`). Every engine
  with that image has the files of the results the image exports, so the records of
  those results are sent without them.
- **An image also has the steps that made its results,** without files for the steps
  themselves. The entry of such a step answers no call. A session that needs the
  step's files runs it as an entry of its own, with a V of its own. The results are
  still found, by the platform they are declared for (`Directory.withPlatform`) or
  by their content.

## What Is Saved

The saved cache has the V of an entry, whether its step has run, and the digests
that find the entry (`value`, `run_state` and `postings` in `results`). It
doesn't have the name that an entry was made with, because no session of the next
engine holds an answer that was found by it. For an entry that an image ships
without all of its run, it has the parts that are missing (`PersistedLacks`).
