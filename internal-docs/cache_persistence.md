# DagQL Cache Persistence

This document describes the current persistence model for the `dagql` cache.

The source of truth is the code, mainly:

- `dagql/cache.go`
- `dagql/cache_persistence_import.go`
- `dagql/cache_persistence_worker.go`
- `dagql/cache_persistence_self.go`
- `dagql/cache_persistence_resolver.go`
- `dagql/persistdb/schema.sql`
- `core/persisted_object.go`

This doc is about the persistence model itself: what is persisted, when it is
persisted, how objects encode themselves, and what guarantees we do and do not
make.

## The Big Picture

The persistence model is intentionally simple and intentionally best effort.

The cache is fundamentally an **in-memory cache**.

While the engine is running:

- the live cache is in memory
- lookups, publication, ownership, pruning decisions, and lazy evaluation all
  operate against in-memory state
- we do **not** continuously stream cache mutations to disk

Disk persistence is only used as a startup/shutdown checkpoint:

1. on startup, load a previously persisted cache snapshot if it is considered
   valid
2. run the engine entirely from in-memory state
3. on graceful shutdown, serialize the current retained cache state back to disk

This is not meant to behave like a database with durability guarantees. If the
engine crashes or is killed ungracefully, losing the cache is acceptable. It is
just a cache.

## Guarantees And Non-Goals

### What We Intentionally Guarantee

- graceful shutdown attempts to flush the retained cache state to disk
- graceful startup attempts to load that snapshot back into memory
- persistence mirrors the current in-memory graph and metadata closely rather
  than inventing a second looser model
- if persistence is valid, restart can reuse prior dagql cache state and
  snapshot ownership metadata

### What We Intentionally Do Not Guarantee

- crash safety
- durability across ungraceful shutdown
- incremental writes during runtime
- robustness against partially corrupted or semantically inconsistent persisted
  state
- engine-independent object identities

Right now, if persistence is suspect, we do not try to salvage pieces of it. We
wipe it and cold-start.

## Lifecycle

## 1. Startup

`dagql.NewCache` is the entry point.

If no DB path is configured, the cache is just in-memory and persistence is
effectively disabled.

If a DB path is configured, dagql startup does this:

1. open the SQLite DB
2. ensure the schema exists
3. check `meta.schema_version`
4. check `meta.clean_shutdown`
5. if schema version mismatches, wipe the DB and cold-start
6. if the previous shutdown was not marked clean, wipe the DB and cold-start
7. try to import persisted state
8. if import fails, wipe the DB and cold-start
9. record the current schema version
10. mark `clean_shutdown=0`

That `clean_shutdown=0` write at startup is important: it means the store is
considered dirty until a later successful graceful close explicitly marks it
clean.

At the engine level, the dagql persisted graph is the source of truth for
restartable local cache state. If dagql startup discards persistence, or if the
dagql cache cannot be opened at all, `engine/server.NewServer` also discards
the local worker/containerd state before retrying startup. That reset removes
the worker state directory and dagql SQLite files, then recreates the
containerd metadata DB, content store, snapshotter, snapshot manager, and dagql
cache from empty state. Root-level non-cache state such as the engine secret
salt is preserved.

## 2. Runtime

During normal engine execution:

- the cache lives in memory
- no steady-state persistence writes happen
- the only normal persistence metadata writes are the startup `clean_shutdown=0`
  and the shutdown `clean_shutdown=1`

The runtime cache state may change constantly, but none of that is pushed to
SQLite during normal operation.

## 3. Graceful Shutdown

The engine shutdown path matters here.

`engine/server/server.go:GracefulStop` does the important sequencing:

1. mark the server as gracefully stopping, which also ends the garbage
   collection pass that is running, if any (see below)
2. stop the optional remote cache integration: refuse its control calls,
   detach its renewal bridge, cancel its callback and wait for it within the
   shutdown deadline
3. wait for the abandoned pass to let go of the lock that serializes
   collections
4. remove all Dagger sessions
5. collect the cache volume directory within its capacity
6. close the dagql cache, which persists current state
7. only after successful persistence mark `clean_shutdown=1`

`GracefulStop` joins the integration's stop error into what it returns,
together with the final database close result.

`GracefulStop` returns the errors collected along the way, joined with the
final database close result.

The session removal part is critical. Before persistence, the engine tries to
get rid of session-owned state first so the retained graph is in a steady state.

That means:

- services are stopped
- telemetry/client cleanup runs
- dagql in-flight activity is drained for the session
- `ReleaseSession` removes session ownership edges from the cache

By the time `Cache.Close()` persists, the cache should reflect the post-session
retained state rather than some partially attached session state.

### The Stop Runs No Collection Of Its Own

The shutdown neither prunes the dagql cache nor collects snapshot garbage. A
pass sizes what the sessions wrote before it removes anything, and that can take
longer than the whole shutdown budget (`--graceful-stop-timeout`, 5 minutes by
default). A shutdown out of time saves nothing, and the next start wipes the
state it didn't save (see [On Startup](#on-startup)).

So what gets saved is everything the persisted-edge-retained graph holds after
the sessions are released:

- session-owned state is released first
- the remaining persisted-edge-retained graph is what shutdown persistence
  writes, including entries a prune would have removed
- the cache can be saved above its limits, and stays above them until the next
  engine's first pass, which runs a second after it starts and prunes it by
  the normal policies

Snapshot garbage that the shutdown leaves on disk waits for the same pass: the
first pass after a start always collects snapshot garbage, because
containerd's count of deletions doesn't survive a restart (see
`cache_pruning.md`).

The cache volume directory is the exception, because no later pass runs in the
engine that owns it: the shutdown collects it within its capacity before it
gives the directory up. That collection is cheap, and the deletions it starts
continue in the background and then with the directory's next owner.

### The Shutdown Abandons A Running Pass

A pass that is running when the shutdown begins ends instead of finishing:
the passes the engine starts on its own (at startup, after sessions end, and
under disk pressure) run in a context that ends when the shutdown begins, and
the pass checks it while it sizes, plans and removes. A pass that is sizing or
planning ends at its next check, and an abandoned sizing publishes nothing. The
shutdown waits for the pass to let go of the lock that serializes collections
before it removes the sessions, and holds that lock until it returns, so no
pass runs while the cache closes.

The exception is a pass already removing snapshot directories. containerd
finishes a removal whatever the context, and the shutdown waits for it.

## Best-Effort Failure Handling

The failure strategy is intentionally blunt.

### On Startup

If any of these happen:

- schema mismatch
- `clean_shutdown != 1`
- import failure
- dagql persistence open failure

the persistence DB is wiped. During full engine startup, the corresponding
worker/containerd state is wiped too, because those snapshots and content are
only meaningful if the dagql graph that owns them is trusted.

### On Shutdown

If persistence fails during `Cache.Close()`:

- the error is logged
- `clean_shutdown=1` is **not** recorded
- DB handles are still closed

The same applies when the remote cache integration did not stop in time.
`GracefulStop` then closes the cache with `Cache.CloseWithShutdownError`, which
records that failure before draining, so persistence and the clean marker are
skipped even if the drain succeeds. Both close entries share one run-once
guard: a later `Close` returns the same failure and makes no second
checkpoint attempt.

Then on the next startup, the store is seen as unclean and wiped.

We do not try to preserve partial progress or repair a half-written store.

## SQLite Store

The persistence store is SQLite via `modernc.org/sqlite`.

The DB is opened with pragmas chosen explicitly for cache semantics rather than
database durability:

- `journal_mode=WAL`
- `busy_timeout=10000`
- `synchronous=OFF`
- `BEGIN IMMEDIATE` transactions

The important implication is that we intentionally choose better performance
over robust crash durability. That matches the "cache, not database" model.

## On-Disk Schema Overview

The schema lives in `dagql/persistdb/schema.sql`.

There are three broad groups of data:

### 1. Meta

- `meta`

Currently used for:

- `schema_version`
- `clean_shutdown`

### 2. Mirrored dagql cache graph/state

- `results`
- `result_records`
- `eq_classes`
- `eq_class_digests`
- `terms`
- `term_inputs`
- `read_plans`
- `read_plan_slots`
- `read_terms`
- `read_term_inputs`
- `result_output_eq_classes`
- `result_deps`
- `persisted_edges`
- `result_snapshot_links`

This is the persisted mirror of the in-memory dagql cache/e-graph state.

### 3. Snapshot-manager persistent metadata

- `snapshot_content_links`
- `snapshot_content_hashes`
- `imported_layer_blob_index`
- `imported_layer_diff_index`

These do not describe the dagql graph directly. They mirror auxiliary snapshot
manager metadata needed to reconstruct snapshot/content relationships and
imported-layer indexes on restart.

## What Is Actually Persisted

On graceful shutdown, the cache snapshots and writes:

- complete, clean result dependency closures reachable from persisted edges
- terms whose output eq-classes contain those retained results
- read records (`read_terms`) whose target is a retained result, with the
  plans they read by (`read_plans`) and each base's last use of each plan
  (`read_plan_slots`): what a module function read, and the result that
  answers a call of it at another commit
- the eq-classes and digests referenced by retained results, terms and read
  records; a read record names the classes of its answers, which no result or
  term need name (a scalar, a lock)
- result-to-output-eq-class associations
- for each result, its V where that isn't its recipe digest, whether its step has
  run, and the digests that find it and that its class doesn't say (`value`,
  `run_state`, `run_term` and `postings` in `results`; see `runs.md`)
- exact result dependency edges
- persisted root edges
- result snapshot ownership links
- snapshot manager persistent metadata rows

That is important: the store does not save only the root rows. It validates each
persisted root's full dependency closure and saves the complete clean closures
plus the metadata needed to reconstruct them. A root is omitted if any result in
its closure is still attaching, finished attachment with an error, or is missing.

In other words, persistence is trying to serialize the current cache state, not
just enough information to reconstruct everything later.

### Read records

A restart makes each read record again under the number it was saved under, so
that the next save compares each row with what the database holds. A plan is
saved as the JSON of its steps, and the steps made again must have the digest
the row is saved under. A step's literal that refers to a result holds the
result's recipe as frames that share one another, which JSON writes once for
each way a frame is reached. A literal is therefore saved without its
reference, with the recipe beside it as a `call.ID` (`ReadStepRef.MarshalJSON`),
whose digest-keyed DAG holds each call once. The restart makes the frames that
share one another again, and no more than `maxReadRecipeCalls` of them.

A row the restart can't make a record of (a plan that is not JSON or has other
steps than its digest is of, a record whose target, plan or class the cache
doesn't have) is left out with a log. The next save deletes it or, when a record
that reads by the same plan has been made since, writes the plan again.

## What Is Not Persisted

Not everything in the cache is persisted.

Important omissions:

- in-flight `ongoingCall`s
- per-session tracking state
- per-session lazy span state
- arbitrary in-memory cache entries from `cache_arbitrary.go`
- the postings of a result that its class already says
- the V that a result was made with, if it has taken another run since (`runs.md`)

Those are runtime-only.

The persisted store is about retained dagql call-cache state and snapshot
metadata, not every transient runtime structure.

A result's class says that each digest of the class finds the result. So the save
writes a posting only if it says more (`savedPostingsLocked`): the digest isn't in
the class, it finds this result before any other, the result is the current entry of
the call with that key, or that call made the result. After a restart, the same
digests find a result as before, and each finds the same one first. Only the order of
the others can change: they go by number, those that are posted under the digest
before those that it finds through their class.

## Persistable Roots

The main user-visible way something survives beyond a session is through
`IsPersistable`.

At the dagql field-definition level, `Field.IsPersistable()` sets the field spec
to mark results of that field as eligible for persistence.

At execution time, that turns into `CallRequest.IsPersistable`, and the cache
adds a persisted edge after the completed result finishes dependency attachment
successfully. A persistable cache hit adds or updates its edge only after the
hit's attachment barrier and persisted-payload load both succeed.

That persisted edge does two things:

1. it keeps the result alive after session release
2. it makes the result eligible to be written as part of the shutdown snapshot

Because retained results also keep their exact result dependencies alive, making
a result persistable retains its transitive dependency closure too.

This is why shutdown persistence naturally includes more than just the root
persistable results: the retained graph includes whatever those roots depend on.

Pruning is the part of the system that decides which persisted edges survive
over time. That deserves its own doc, but it is directly relevant here because
it controls what still exists to flush at shutdown.

## Persisted Self Payloads

The `result_records` table stores one `self_payload` blob per result, with its
`call_frame_json`, apart from the result's own fields in `results`, so that a
save that changes only those fields, such as a last use, leaves the record as
it is.

That blob is not a raw Go serialization of the whole object. It is a structured
`PersistedResultEnvelope` defined in `dagql/cache_persistence_self.go`.

The current envelope kinds are:

- `null`
- `object_self`
- `scalar_json`
- `list`

The envelope also carries:

- result-local metadata like `resultID`
- `typeName`
- `sessionResourceHandle`

The envelope is the generic dagql-level wrapper. Object-specific details live
inside object JSON payloads implemented by the object types themselves.

## Persisted Object Interfaces

There are three main interfaces to know:

### `PersistedObject`

Implemented by typed self payloads that know how to encode themselves directly:

- `EncodePersistedObject(context.Context, PersistedObjectCache) (PersistedObjectEncoding, error)`

The encoding carries object JSON and the exact snapshot links belonging to that
encoded state. Pending accessor pre-seeds can have runtime leases without being
completed outputs in the encoding.

### `PersistedObjectDecoder`

Implemented by zero-value object types that know how to reconstruct themselves:

- `DecodePersistedObject(context.Context, *Server, uint64, *ResultCall, json.RawMessage) (Typed, error)`

This is how object payloads are rebuilt on import or first hit.

### `PersistedSnapshotRefLinkProvider`

Implemented by objects that can name the durable snapshots they own:

- `PersistedSnapshotRefLinks() []PersistedSnapshotRefLink`

This is how object payloads expose snapshot ownership links for
`result_snapshot_links`.

## Cross-Object References

Persisted object payloads often refer to other persisted dagql objects.

Those references are encoded through `encodePersistedObjectRef`, which stores the
referenced object's `sharedResultID`.

This is a major current caveat:

- persisted references are engine-local result IDs
- they are not stable, portable, or engine-independent semantic IDs

That is accepted for now. The persistence format is a snapshot of one engine's
cache state, not a portable interchange format.

## Lazy Persistence

The lazy system is separate conceptually, but it matters directly to
persistence.

The core lazy interface includes:

- `Evaluate`
- `AttachDependencies`
- `EncodePersisted`

That last method is the persistence hook.

For standalone `Directory` and `File`, persisted object encoding
often has two broad forms:

- **snapshot form**
  - the object has a completed snapshot, open or retained by saved identity
  - `lazyKind` and `lazyJSON` retain the completed Lazy operation's original inputs,
    when present; completed-row decode keeps these raw bytes without loading
    the operation's input values
- **lazy form**
  - the object has not been fully materialized, but it still has a structured
    lazy operation that can be serialized

This is a big design point: laziness does not block persistence as long as the
lazy operation is structurally representable.

If an object has neither:

- a materialized snapshot/value
- nor a serializable lazy op

then persistence returns `ErrPersistStateNotReady`.

Today `Directory` and `File` explicitly do this when they have neither snapshot
nor lazy state available to encode.

`Container` uses one payload with consumed metadata, a record for each snapshot
part, and its original Lazy operation inputs even after computation completes.
Completed-row decode retains the operation's raw bytes without decoding its
input values. Each part is
pending, absent, or a completed directory, file, or exec-metadata snapshot.
Completion comes from object-side group consumption, including final parent
copies, independently of cache bookkeeping completion. A settled mapping error
leaves the affected part pending while preserving any other consumed parts.

Decode installs metadata and immutable descriptors without opening the stored
container outputs. It seeds the original completed groups and uses ordinary
attempts with separate `open:<part>` groups to open saved snapshots on demand.
Joint computation outputs can open independently after restart. Descriptors
remain on the Container after opening and after the retained operation
completes, so typed decode, usage accounting, owner-lease sync, and a second flush
retain the same identities. Absence needs no opening. Pending recipe inputs use the standalone
Directory/File decoders. These retain saved snapshot identity and path, and open
through the ordinary whole-result attempt on the first filesystem demand.
The stored identity remains after opening and supports links, usage and another
flush. Metadata path readers use saved paths only on restored snapshot forms;
fresh work still evaluates even when a path was prefilled.

This container payload change is persistence schema 18. Older stores are wiped;
there is no migration. See `core/container_persistence.go` and the bounded model
evidence in `dagql/tla/README.md`.

Shutdown persistence remains all-or-nothing from the point of view of clean
restart. If a persistable retained result cannot be serialized,
the flush fails, `clean_shutdown=1` is not recorded, and the next startup wipes
the store.

## Snapshot Handling

Snapshots are not encoded only implicitly through object JSON.

There are two related persistence mechanisms:

### 1. Result snapshot links

Objects expose `PersistedSnapshotRefLinks()`, and those are written into
`result_snapshot_links`.

These links describe:

- which snapshot ref keys a result owns
- what role each snapshot plays
- optional slot information

Examples:

- a directory snapshot
- a file snapshot
- container rootfs / mount / meta snapshot ownership
- mutable-owner objects like cache volumes and mirrors

### 2. Snapshot-manager persistent metadata

Separately, the snapshot manager exports:

- snapshot-content digest links
- per-path hash records for owned immutable snapshots
- imported-layer indexes by blob digest
- imported-layer indexes by diff ID

Those rows are written into the snapshot metadata tables and loaded back into
the snapshot manager at startup.

Imported files use XXH3 hashes, while filesystem rescans use SHA-256. Preserving
the existing records keeps directory digests stable when a session reads a
restored imported result after a clean restart. This includes subdirectories
first requested after the restart through the imported directory's persisted
handle. A fresh host import recreates the XXH3 records through filesync.

Content-hash rows record neither the metadata key nor an encoding version, and
unopened rows are carried forward on shutdown. Changes to the key or record
format require a `cachePersistenceSchemaVersion` bump. An incompatible record
makes `Checksum` fail rather than trigger a filesystem rescan.

While the engine runs, the snapshot manager keeps each hashed snapshot's tree
(about 100 bytes per file) in a file rather than in memory, under
`worker/contenthash/`, in a directory each manager makes for itself. A tree is
written when contenthash saves it and when a checkpoint loads it, read when the
contenthash package no longer holds it parsed and when a checkpoint is written,
and deleted with its snapshot's metadata, including when snapshot GC forgets a
collected snapshot. The files are a cache of the process, not a record: the
dagql checkpoint stays authoritative across restarts, so its format is
unchanged, and at startup the engine moves what the previous process left to
the trash, for the background sweeper, before the checkpoint loads the trees it
keeps (under disk pressure it removes them first, so the loaded trees have
room). A tree that can't be written stays in memory instead, as all of them do
when the manager can't make its directory, until a later save of it can write
it. One short lock covers where a tree is: a save writes its temporary file
outside it, then under it either renames the file into place and drops the
tree from memory, or keeps the tree in memory and deletes the old file; a
lookup takes the tree from memory or opens its file under it, and reads the
opened file outside it. So a tree is in one place at a time, and a lookup
finds it whatever saves run meanwhile. A dropped tree's file is deleted after
the manager's lock is released (when snapshot GC forgets many at once), and
one that can't be deleted is retried after the next snapshot GC. A tree file
that can't be read fails `Checksum` rather than trigger a rescan. Writing a
checkpoint is the exception: a tree it can't read is left out of the
checkpoint, and logged, because failing the checkpoint would discard the
whole persisted cache; the next process rescans that snapshot when it is
hashed. The checkpoint itself still carries every owned tree in its rows, so
writing one at shutdown and loading one at startup hold all of them in memory
at once, as before: the files lower the steady-state memory, not that peak.
The files are not counted toward any cache entry's size, so
`MaxUsedSpace`-style limits don't see them; they are bounded by snapshot GC,
and free-space limits see them as any disk use.

### Immutable snapshot transfers

Local snapshot export now populates the same parent/blob and parent/diff
indexes as image import. Registration uses the descriptor actually returned,
including an explicitly requested encoding. The first emitted layer uses the
empty parent key when export omits scratch or an empty root. Actual snapshot
ancestry is unchanged. These entries use the existing persistent tables; they
are reuse hints and do not own resources.

`SnapshotManager.ImportChain` imports one `ExportChain` from an in-process
provider. It shares `importLayer` with `ImportImage`. Under the parent/diff
exclusion, it first attaches and validates an existing snapshot, then checks
local content, and only then opens the provider. Content writer acquisition can
also find bytes supplied by another operation and avoid a source read. A lost
snapshot candidate is a miss; other attachment failures remain errors. Both
import and export key waits observe cancellation, so a waiting caller can
release its own pins while another transfer continues.

Nonempty chain imports and image imports own a temporary resource lease
through the returned ref's `Release`. Empty generic chains use ordinary scratch.
Ordinary result snapshot-link ownership must be established before that release. `AttachLease` validates snapshot presence after attachment because
containerd accepts resource references to absent targets. Snapshot reuse does
not require restoring missing optional historical export blobs. New exports
add their content to continuing snapshot owners.

`ExportChain.Release` ends ownership of the exported provider's snapshots and
content. Copies share the same release handle. Image assembly retains original
chains and a separate lease for image metadata and rewritten layers until
`ExportedImage.Release`. Prepared images keep that ownership through the
existing arbitrary-cache `OnRelease` hook. Arbitrary completion and cancellation
transfer that callback under `callsMu`. An independent cache operation keeps
late initialization and abandoned-value cleanup visible to `Cache.Close`.
Cleanup runs outside the lock, including when the entry was removed before
the value arrived. Failure removes only the transfer's temporary ownership. Other result owners remain intact. Committed prefixes
retain reuse entries and remain reusable while present.

A clean shutdown can preserve typed results without releasing their process-local
refs. Leases from `newResourcePin` carry `dagger.io/snapshot-transfer=true`.
At server startup, after `NewCache` restores durable owners and reports no reset,
`ReleaseLeasesAfterRestart` removes those marked leases, with the operation and
image pull leases, before new work can start. The previous process no longer
owns their Go refs.
Result owner leases and unrelated temporary leases remain intact. This helper
is specific to server startup; ordinary cache construction can occur while a
live transfer exists and must not call it. Cleanup errors fail startup through
the existing error return.

## Snapshot Owner Leases On Import

Import does more than just rebuild tables in memory.

After reading the mirrored rows, startup also:

1. loads snapshot-manager persistent metadata
2. computes the desired owner lease IDs implied by the imported retained results
3. re-attaches those owner leases to snapshots
4. deletes stale Dagger-owned owner leases that are no longer desired

This is how persisted dagql ownership is translated back into live containerd
lease ownership at startup.

The ordering matters:

- attach desired leases first
- then delete stale ones

That intentionally biases failure modes toward temporary over-retention rather
than accidental ownership loss.

## Import Behavior

`importPersistedState` rebuilds the live cache in several phases:

1. read all mirrored rows from SQLite
2. rebuild eq-classes
3. rebuild results and their saved postings
4. rebuild persisted edges and increment ownership
5. rebuild terms and term inputs
6. rebuild result-output-eq-class membership, and which term is of the call that
   made a result (`run_term`)
7. rebuild read records
8. rebuild exact dependency edges and increment ownership
9. load result snapshot links
10. recompute required session resources
11. opportunistically decode some persisted payloads eagerly
12. load snapshot-manager metadata and restore owner leases

The opportunistic eager decode is subtle:

- some payloads can be decoded immediately without a live dagql server context
- others, especially object payloads needing object decoders, may remain lazy
  until first use

The implementation detail behind that is important:

- startup import does attempt an eager decode pass
- but that eager pass calls the persisted self codec without a live dagql server
- object decode requires a current dagql server plus object-type lookup
- so object payloads that cannot be reconstructed in that reduced context remain
  as persisted envelopes and are decoded later by
  `ensurePersistedHitValueLoaded`
- lists with referenced child rows also defer before lookup when the server is
  absent, including lists of scalars
- live list decode loads each nonzero child ID through the exact empty-session
  loader, preserving its shared state and existing dependency ownership
- zero-ID list elements remain inline; referenced children resolve their schema
  from their own authoritative calls rather than the enclosing list call

This matches the current code path and is not just a vague policy choice.

This was added originally with the intention of handling dynamic object
reconstruction, especially around module objects and other schema-dependent
object types. Import-time decode does not necessarily have enough live
schema/type context to rebuild those objects correctly, so the system defers
full decode until the object is accessed through an actual server/resolver
path.

It may be worth reassessing whether that concern is still fully valid in the
current architecture, but today the lazy-on-first-use decode is still real and
intentional in the implementation.

So after import, a result may exist in the graph with:

- a `persistedEnvelope`
- `hasValue == false`

That is valid. `ensurePersistedHitValueLoaded` is the boundary that materializes
that payload before the result escapes to callers.

## Shutdown Write Path

Shutdown persistence is a two-step process:

### 1. Snapshot the in-memory state

`snapshotPersistState` reads the in-memory cache and builds a detached
`persistStateSnapshot` (`dagql/cache_persistence_walk.go`).

It reads holding `egraphMu` for reading in pieces of about 10 ms, letting it
go between them (`readInPiecesFor`), so a writer that comes during the read
waits for one piece, not the whole store, and so does every reader queued
behind that writer. While a save reads, the writers of what it saves note the
results, terms and classes they change (`noteSavedEntryLocked` and its term
and class forms). After reading every unit, the save reads again what was
noted, in pieces too, until what is left fits in one piece; then it reads
again, in one last hold, what was noted since. A unit nobody noted since the
save read it is as it was then, so what the save read is the cache as it was
in that last hold. The closure of the persisted roots is then worked out on
the save's own copy, with no lock held.

What changes under `egraphMu` held for reading is not noted, and a save reads
it at some moment of its read, as a save under one hold did: a result's record,
whose write count marks it, and its last use. While a save reads, no eq-class
or term number that is freed is taken again, so a number names one class or term,
or none, until the save ends. Those that were free before it are taken, so what
comes and goes during one save after another takes no more memory each time.

The package's tests have writers note at every write, and check at each save
that every unit that changed since the save before was noted
(`checkPersistNotes`).

The lock is released before the expensive JSON envelope encoding and SQL
writes, so the live cache is not held under the graph lock for the flush.

### 2. Apply the snapshot to SQLite

A save writes only what differs from what the database already holds. The
cache keeps, in memory, a fingerprint of the rows the database holds for each
result, term and class (`persistKept`, `dagql/cache_persistence_kept.go`). The
snapshot fingerprints the rows it would write as it reads each unit, and
copies only the units whose fingerprints moved or that the database lacks; a
unit the database holds that the snapshot no longer reaches is deleted. A
result's record is not encoded just to fingerprint it: a record held encoded
changes only under its payload lock, which counts each write (`recordLock`),
so while the count is the one its row was written at, the row is current. A
live value is encoded and its bytes compared.

`applyPersistStateSnapshot` then:

1. starts a transaction
2. deletes the rows of the units that went
3. writes the rows of the units that changed or are new
4. commits

Only once it commits does the cache replace its fingerprints, so a failed save
leaves them describing the database as it still is. After any successful save,
the database holds exactly what a save of the whole snapshot would have
written; the package's tests check every save against one, taken in the save's
last hold (`checkPersistFullSave`).

The import sets the fingerprints from the rows it reads, so the first save after
a restart writes only what changed since.

## Result Serialization Details

For each result being flushed, persistence stores:

- `call_frame_json` and `self_payload`, in `result_records`
- expiration / time metadata
- record type / description
- its V, its postings, and what it holds of a run (`runs.md`)

It also stores separately:

- exact result deps
- snapshot links
- output eq-class membership

The authoritative call frame matters a lot. It is the semantic identity and
reconstruction anchor used during later decode.

## Current Limitations And Sharp Edges

### 1. Engine-local result IDs

Persisted object references are keyed by `sharedResultID`, which is only
meaningful inside one engine cache snapshot.

### 2. Graceful-shutdown only

If shutdown is not clean, the store is wiped on the next startup.

### 3. All-or-nothing tolerance

If import or startup validation fails, the store is wiped.
If shutdown flush fails, the next startup wipes the store.

### 4. Some object forms are still unsupported

Object-specific encoders can reject unsupported states. Container metadata
encodes service, secret, socket, and mutable-mount references through existing
result dependencies and session-resource contracts. Part persistence does not
change those contracts or make engine-local resource handles portable.

### 5. Arbitrary cache entries are not part of persistence

The arbitrary in-memory cache is session/runtime-only today.

## Performance Considerations

The persistence model makes a few strong performance choices:

- no runtime mutation writes to SQLite
- SQLite opened with `synchronous=OFF`
- whole-snapshot rewrite on shutdown instead of fine-grained updates
- graph lock held only for snapshot extraction, not for SQL writes
- startup import reconstructs in-memory indexes directly instead of re-evaluating the
  whole call graph through normal execution paths

The price paid is lower durability and a willingness to wipe the store if
anything looks wrong.

## Suggested Reading Order

If you want to understand the live implementation quickly, this order works
well:

1. `dagql/cache.go`
   - `NewCache`
   - `prepareCacheDBs`
   - `ReleaseSession`
   - `Close`

2. `engine/server/server.go`
   - `GracefulStop`

3. `dagql/cache_persistence_worker.go`
   - `persistCurrentState`
   - `snapshotPersistState`
   - `applyPersistStateSnapshot`
   - `persistResultEnvelope`

4. `dagql/cache_persistence_import.go`
   - `importPersistedState`
   - `ensurePersistedHitValueLoaded`

5. `dagql/cache_persistence_self.go`
   - `PersistedResultEnvelope`
   - `PersistedObject`
   - `PersistedObjectDecoder`
   - `PersistedSnapshotRefLinkProvider`
   - `encodePersistedResultEnvelope`
   - `decodePersistedResultEnvelope`

6. `dagql/persistdb/schema.sql`
   - table layout

7. `core/persisted_object.go`
   - cross-object reference helpers

## Short Summary

The current dagql persistence model is a best-effort startup/shutdown snapshot
of the live in-memory cache: load once on startup, run entirely in memory,
flush once on graceful shutdown, and wipe the whole store whenever the on-disk
state looks unsafe or inconsistent.
