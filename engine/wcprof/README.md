# wcprof: engine wall-clock profiling

`wcprof` is an experimental, cheap wall-clock profiler for the Dagger engine,
built to find latency bottlenecks that CPU/memory profiles can't see (e.g. a
300ms serial tax before every container start). It is intentionally separate
from OTel: events are fixed-size structs appended to sharded in-memory
buffers with interned strings, and all heavy analysis happens offline.

## What it records

Event types, written by hooks at the engine's blocking choke points:

- **ops**: timed intervals with a *kind* (`call`, `call_exec`, `lazy`, `exec`,
  `exec_phase`, `service_start`, `session_phase`, ...), a *class* (e.g.
  `Container.withExec`, `exec.setupNetwork`), an instance ident (recipe
  digest, exec ID), a structural parent (from context), and an outcome
  (`hit`/`executed`/`joined`/...).
- **waits**: exact blocked-on intervals — who waited, on which op (or named
  resource, e.g. a cache-volume lock), why, from when to when. These are
  recorded *at the choke points themselves* (dagql singleflight, lazy-eval
  waiters, service starts, exec completion), not inferred from span nesting.
- **links**: non-blocking correlations, most importantly "exec op X hosts
  nested client Y" so module-function calls back into the API are stitched
  under the exec that made them (wcprof-report puts them under the exec's
  `exec.processRun`, or its `exec.workload` when the run is split). A `fact`
  link says something was true of its op (its ident, e.g. `hit.remote`),
  optionally about a result; a `part` link says a result has a part (its
  ident) of `b` bytes.
- **spans**: the OTel span an op owns, when telemetry is on and the engine
  emits a span for the same work: a `call` with its own span, `call_exec`,
  `dagql.publishResult`, `lazy`, `exec`, its `exec.containerStart`,
  `exec.runtimeStart` and `exec.processRun` phases, and `service_start`.
  Dumped as `{"e":"span","id":<op>,"tr":<trace ID>,"sp":<span ID>}` in hex,
  so offline analysis can join an op to its span's attributes exactly.
- **holds**: each hold of a `wcprof.RWMutex` for writing (the dagql cache's
  graph lock, `dagql.egraph`), as it ends: `{"e":"hold","id":<hold>,"p":<op>,
  "c":<kind>,"i":<lock>,"m":<stack>,"s":<took>,"d":<released>}`. `id` is the
  hold's own id, which a wait on the lock names as its holder (`h`); `p` is the
  op of the context that took the lock (absent when the take had none, as the
  prefetcher's and a direct `Lock()` have none); `c` is the kind of work the
  taker named (`publication`, `part`, ...; `other` for none); `i` is the lock's
  ident (empty for a take that named none); and `m` is the code that took it,
  the function names of its stack, innermost first, separated by ` < `, at most
  8 program counters deep, starting at the code that asked for the lock (a
  helper that takes it for its callers leaves itself out,
  `wcprof.WriteLockAsFrom`). A wait on the lock names the hold that kept it out
  when it began; holds that took the lock while it waited are the ones that
  overlap it, and a wait ends where its own hold begins. A taker records its
  hold and its own wait after it has let the lock go, so the records cost the
  lock's waiters only two reads of the clock, an id and a copy of the hold's
  state. A hold still held at the dump isn't in it. A take is recorded when
  work under its context would be (a take with no context, as `Lock` has,
  while engine-global recording is on); once global recording is turned off,
  the recorder keeps its buffer for dumping and records the holds of flows
  that are still recorded, no others. A take that isn't recorded keeps
  nothing and looks nothing up.

Current hook points:

- `dagql/cache.go getOrInitCall`: one `call` op per caller (cache hits and
  do-not-cache calls included — this deliberately records what OTel
  suppresses), one shared `call_exec` op per actual resolver execution,
  wait edges from every caller to it, and a `dagql.publishResult` op for
  publication cost. A publication that waits for the dependency attachment
  another publication, or a merge, holds open on its recipe's entry records an
  `attach` wait on that publication's op (in a trace, a wait link to its
  span; a merge has no span to link to).
- `dagql/cache.go evaluateOne`: one `lazy` op per lazy-evaluation run, classed
  by the call that created the lazy value, with wait edges from the
  triggering and joining ops.
- `engine/engineutil/executor.go`: one `exec` op per container run, one
  `exec_phase` op per setup phase (`exec.setupNetwork`, `exec.setupRootfs`,
  ..., `exec.runContainer`), plus a split of the container run into
  `exec.containerStart` (engine overhead up to launching runc),
  `exec.runtimeStart` (runc creating the container, up to the pid file it
  writes once the workload is released) and `exec.processRun` (user work).
  When the container runs under the injected `/.init`, `/.init` reports its
  own timing on a pipe and `exec.processRun` is split further into
  `exec.initStart` (exec of `/.init` up to its main), `exec.processSpawn`
  (its setup and the fork/exec of the command), `exec.workload` (the command,
  user work) and `exec.processExit` (`/.init` exiting, runc reaping it and
  exiting, and the stdio drain).
  The exec op is linked to every nested client the container connects.
- `core/lazy_state.go`, `dagql/cache.go syncResultSnapshotLeases`: lock waits
  on a lazy group's body (`core.lazyGroupOnce.mu`), the whole-op latch
  (`core.LazyState.LazyMu`) and a result's snapshot lease sync
  (`dagql.sharedResult.leaseSyncMu`), recorded only when the lock is
  contended (`wcprof.Lock`).
- `core/container_exec.go`: cache-volume lock waits, mount preparation and
  output-commit phases, and the wait on the executor.
- `core/services.go`: `service_start` ops with singleflight wait edges.
- `engine/server/session.go serveQuery`: per-query `session_phase` ops
  (attachables wait, workspace load, module load, schema build, query).
- `dagql/cache.go getOrInitCall`, lookup facts: `fact` links from the `call`
  op saying why its lookup decided what it did, named as its span's
  `dagger.io/cache.*` attributes without the prefix: `hit.remote` (about
  the result hit), `miss.saw_expired`, `miss.expired_remote`,
  `miss.incompatible_candidates`, `miss.incompatible_remote`,
  `miss.unavailable_parts`,
  `miss.chosen_remote`, `miss.producer_released`, `miss.requirements_grew`,
  `miss.unknown_input`, `miss.fresh_inputs`, `adopted` and
  `adopted.remote`. They read the call's `CacheDecision`; when no recording
  span armed one, the profile arms it for the call and disarms it after (the
  carrier's own fact gathering, such as the new-inputs check, is then the
  profile's only added cost).
  Lookups and publications record contended waits for the cache's graph
  lock as lock waits on `dagql.egraph`, as an export's walk does. A lock
  wait on an `RWMutex` names, as its class, the kind of work of the writer
  whose release let it in (`WriteLockAs`, `LockWait`): for the graph lock,
  `lookup`, `publication`, `restore` (a set file's part's merge), `merge`,
  `export`, `offer`, `part` (fetching, installing or settling parts),
  `teach`, `dependency`, `evaluation`, `upkeep` (a session's release, a
  prune, a measurement or a save), `hold` (the service's holds on
  entries), `remote` (the service's writes and collections of engines'
  holdings and stored parts that take the lock themselves), `body`
  (installing stored bodies), `other` (a writer that named no kind) or
  `readers` (no writer let it in).
  wcprof-report's `waits` view shows it as `dagql.egraph behind merge`.
  The kinds are kept whether or not anything records: a waited
  acquisition returns its wait and that kind, and the cache counts its
  lookups' waits by kind for the engine's stop event
  (`dagql.Cache.LookupLockWaits`). An acquisition that doesn't wait pays
  nothing more, and a writer's release one load of the lock's waiting
  count, and a store only while someone waits; an acquisition that waits
  pays two clock reads and two updates of that count.
- `engine/server/resolver`, registry I/O: an `io` op per image pull
  (`image.pull`), resolve (`image.resolve`) and push (`image.push`), with the
  ref as ident and external work type. Under a pull, an `image.fetch` op
  per blob downloaded (its digest and the bytes read); under
  a push, an `image.push.blob` op per blob (its digest, and its size when it
  was sent rather than already in the registry).
- `engine/snapshots` layer imports (remote-cache installs and image pulls):
  per layer, an `io` op `snapshot.import.fetch[<source>]` (`download`,
  `builtin` or `present`) and `snapshot.import.apply`, with the layer's
  digest as ident and its size in bytes, and a lock wait on
  `snapshots.importLayer`. A layer whose blob the import awaits from another
  source (a chain's `Await`) is an `io` wait on `snapshots.awaitLayer:<digest>`
  for as long as it waits. A listing that waits for the content blobs its
  chain carries directly before it, to apply without reading them out of it
  first, is an `io` wait on `snapshots.carriedBlob`. Each metadata write
  transaction the snapshot manager makes, as when it attaches a lease to a
  snapshot and its parents, is an `internal` op `snapshot.metadata.write`,
  like a containerd snapshotter call's, from asking for the database's single
  writer to the commit's end.
- `engine/snapshots` owner leases: `AttachLease` and `RemoveLease` record a
  lock wait on `snapshots.snapshotManager.mu` when another holder blocks the
  manager's lock (`wcprof.Lock`), as do a chain import's index lookups, its layer reuse
  and record, `GetBySnapshotID`, `New` and a mutable snapshot's `Commit`. An
  install's prefetcher bookkeeping records a lock wait on
  `dagql.partPrefetcher.mu`.
- `dagql/cache.go runLazyEvalBody`: the bookkeeping after a lazy body, each
  step that has work an `internal` op of the lazy op's: `lazyBody.cleanup`,
  `lazyBody.ownerSync` (the owner lease sync), `lazyBody.releaseProtections`,
  `lazyBody.afterOwnerSync`, `lazyBody.settle` (the parts installed),
  `lazyBody.releaseOperationLease` and `lazyBody.teachContentIdentity`, and a
  `lazy` wait on `dagql.lazyBody.ownerSyncReady` when the owner sync isn't
  ready yet.
- Remote-cache installs (`dagql/cache_part_content.go`): one `remote_cache`
  op `remotecache.install` per attempt to install an offered part, with the
  part key as ident, the receiving result, and the bytes downloaded; a `part`
  link with the part's size (its whole chain's); the layers' import ops,
  `remotecache.renew` (fresh content addresses) and
  `remotecache.install.commit` as children. The commit's steps are
  `internal` ops under it: `remotecache.install.prepare` (with `.probe`,
  `.pin` and `.store` under it) and `remotecache.install.publish`, and its
  graph lock acquisitions are `dagql.egraph` lock waits. A part demand's
  acquire task (`acquire:…`) records each step of its passes as an
  `internal` op: `part.demand.probe`, `.select` (its source scan's graph lock
  acquisitions `dagql.egraph` lock waits), `.decide`, `.call` (running
  again the call of a value whose part nothing supplies and no operation
  makes), `.join` and `.open`. Outcomes are `ok`, `refused`,
  `superseded`, `canceled` or `error` (with an `install.content` fact when
  the source's bytes were bad). A part that no source could supply and that
  is computed locally gets a `part.no_source` fact. Lazy ops name their task
  (`lazy:…`, `acquire:…`, `obtain:…`) as ident. These read the same
  measurement points as the install's log line and span attributes.
- Remote-cache exports (`engine/remotecache/session.go`,
  `engine/server/remote_cache_protocol.go`, `dagql/cache_value_capture.go`):
  one root `remote_cache` op `remotecache.export` per export the service
  asks for, named by its export ID, with the bytes uploaded, an
  `export.root` fact about each root the service asked for, and an
  `export.no_bundle` or `export.empty` fact when it sent nothing or the
  service asked for nothing. It waits on `remotecache.exportSlots` and on
  `remotecache:service-upload` (the service's upload request). Its children
  are `remotecache.export.hold`, `remotecache.export.capture` (a
  graph-lock wait on `dagql.egraph`, `.walk`, `.copy`, `.bundle` (checking
  the copied records and building the bundle of the roots it keeps) and
  `.chains`, with one `remotecache.export.chain` per exported part: the
  part key, its result and the bytes of the blobs it computed, over its
  layers' `snapshot.export.diff` ops and `snapshots.exportLayer` lock
  waits), and `remotecache.upload`, with a `remotecache.upload.blob` per
  PUT after a wait on `remotecache.uploadSlots`, then the export's
  releases: `remotecache.export.release.chains`,
  `remotecache.export.release.capture` (the capture's records) and
  `remotecache.export.release.holds` (the entries held for it). The
  capture links each output's part to its result with the part's size (its
  chain's). Merges are a `remotecache.merge` op, and each offered part a
  `remotecache.offer` op on the row its address resolved to, with an
  `offer.<outcome>` fact.
  Exports, merges and offers run on the service's connection, not a
  client's, so they are recorded when the engine records everything, not
  under `--profile`. Image exports get the `snapshot.export.diff` ops too.

## Enabling and dumping

Two scopes:

- **Per-session**: `dagger --profile <anything>` (hidden flag) sets
  `ClientMetadata.Profile`. Only that session's work is recorded — including
  its nested module/SDK clients — via a context mark applied by the session
  server and propagated to derived contexts. Caveat: if a profiled call joins
  in-flight identical work spawned by an *unprofiled* session, the join shows
  up as an unresolved wait (modeled by the analyzer as a fixed delay) since
  the other session's execution wasn't recorded.
- **Engine-global**: record everything. Enable at startup with the engine's
  `--wcprof` flag (hidden), or at runtime by POSTing to
  the debug endpoint:

  ```bash
  curl -X POST -d on  http://<engine-debug-addr>/debug/wcprof/enabled
  curl -X POST -d off http://<engine-debug-addr>/debug/wcprof/enabled
  curl http://<engine-debug-addr>/debug/wcprof/enabled   # report state
  ```

  POSTing `off` stops engine-global recording but keeps buffered events
  dumpable, lets `--profile` sessions keep recording, and lets in-flight
  recorded ops finish; `on` re-enables on the same recorder (dumps from
  before and after merge cleanly since the epoch is unchanged).

The recorder keeps up to ~12.6M events (about 1 GB); events past that are
dropped and counted in the dump header's `dropped_events`.

### eBPF programs

A recording can also ask for eBPF programs compiled into the engine
(`engine/ebpf/wcbpf`), by name. Each is loaded into the kernel and attached
only while some recording asks for it, and nothing is loaded otherwise. It
measures each profiled exec that starts while it's attached, and records what
it measured on the exec's `exec.run` op as the exec ends. An exec that started
before the program was attached isn't measured by it.

- Per-session: `dagger --profile --profile-ebpf exec_sched ...` (hidden
  flags); the programs stay attached until the session ends.
- Engine-global: the engine's `--wcprof-ebpf exec_sched` with `--wcprof`, or
  `curl -X POST -d on 'http://<engine-debug-addr>/debug/wcprof/enabled?ebpf=exec_sched'`.
  Each POST replaces the set; `off` releases it. A GET reports it as `ebpf`.

An unknown name is an error. A program that can't be loaded (a kernel without
BTF, say) is skipped, and the dump header's `ebpf` list names every program
asked for, with the error for any that couldn't be attached.

The programs:

- `exec_sched` (`engine/ebpf/execsched`): the parts of each exec's container
  life as the kernel saw them, as `exec_phase` ops under its `exec.run` op:
  `exec_sched.containerSetup` (crun's child in the container's cgroup, up to
  its exec of `/.init`), `exec_sched.initStart` (up to the workload's exec),
  `exec_sched.workload` (up to the workload process's exit) and
  `exec_sched.initExit` (up to `/.init`'s exit). And an `exec_sched` reading:
  the time the exec's threads, workload and mount helpers, waited runnable
  for a CPU (`rqw`, µs), how many such waits ended (`rqn`), and the time they
  ran (`oncpu`, µs).

- Dump: `GET http://<engine-debug-addr>/debug/wcprof/dump` streams a JSON
  header line (string tables, open ops) followed by one JSON event per line,
  and flushes the buffer (pass `?flush=0` to keep it).
- Dump at stop: with engine-global recording on, a stopping engine writes the
  whole buffer, unflushed, to `<engine root>/wcprof/stop.ndjson.gz`
  (`wcprof.StopDumpPath`): on the stop signal (`engine.stop.signal`), when
  each stop phase starts and ends (`engine.stop.<phase>` ops under
  `engine.stop`, waiting for a running garbage collection included), when the
  server's stop ends, and when each telemetry drain after it starts and ends
  (`engine.exit.<step>`). Each write replaces the file atomically and is
  itself a `wcprof.stopDump` op, so an engine killed mid-stop leaves the last
  complete dump, with the phase it was in as an open op. Writes run in the
  background, one at a time, so the stop doesn't wait for them (a large
  recording's dump takes seconds to write): requests made during a write
  become one more write, from the state at its start. The dump on disk lags
  the stop by at most the write in progress and one more; as it exits, the
  engine waits for one last write, so a stop that finishes leaves its whole
  record. The write that produced a dump is open in it too, as a
  `wcprof.stopDump` op, since it snapshots the recorder before it ends. So
  after a fully drained stop, the dump an engine leaves has that write as its
  only open op; a phase still running when the stop gave up on it (its
  deadline passed) stays open beside it. In a dump taken mid-stop, the work
  running at the snapshot is open as well: the stop and its current phase. An
  open op alone doesn't prove the work was cut off.

Typical dev-engine workflow:

```bash
./hack/dev   # build + start dagger-engine.dev (publishes debug port 6060)
./hack/with-dev ./bin/dagger --profile call engine-dev container sync
curl -s http://localhost:6060/debug/wcprof/dump > /tmp/wcprof.dump
```

Dumps are NDJSON: a `DumpHeader` line (with the interned `strings` table that
`class`/`ident`/`client` indexes point into), then one `DumpEvent` per line.
An event's `b` is a byte count: what an op moved, or a `part` link's size.
Read them with `wcprof.ReadDump`.

## Capturing a run that goes far too long

A session watch captures what the engine was doing when a session runs far
longer than it should, whether or not anything is profiled, so a timed run
with recording off still leaves evidence of a stall:

```bash
curl -X POST -d 60s http://<engine-debug-addr>/debug/wcprof/watch   # on, with a threshold
curl -X POST -d off http://<engine-debug-addr>/debug/wcprof/watch   # off
curl http://<engine-debug-addr>/debug/wcprof/captures               # the last 4 captures, JSON
```

While it's on, every session that starts gets a timer. A session that runs
past the threshold gets one capture: every goroutine's stack, a 15 s CPU
profile, and every goroutine's stack again, with the sessions running at the
time and how long each had run. One capture runs at a time; when Go's CPU
profiler is already in use (an armed phase profile or a `/debug/pprof/profile`
pull), the capture keeps the stacks and records why it has no profile. A
session keeps the threshold it started under when the threshold changes;
switching the watch off stops every capture that hasn't started. With the
watch off, a session's start costs one atomic load.

## Analysis

This package is only the recorder; analysis tooling lives outside this repo.
The offline what-if analyzer (`cmd/wcprof-analyze`, `engine/wcprof/wcanalyze`:
replay-based what-if rankings, blocking chains, dead air) was moved out
in #13588.

For agent-driven debugging, the engine-lab dev module
(`.dagger/modules/engine-lab`) has `wcprofEnable`, `wcprofCapture` and
`wcprofReport` tools: capture a dump from a from-source engine, then report
per-class self time, per-parent child breakdowns, per-client activity, op
subtrees, or name-resolved events through jq. Its `wcprof-report` helper is
built against this package at tool-call time, so it tracks the dump format.
See the engine-lab skill for the workflow.

## Status / caveats

This is a prototype for validating the approach:

- there is one engine-wide recorder and event buffer; per-session enablement
  scopes what gets *recorded*, but all enabled sessions share the buffer and
  dumps (the analyzer can group by client/root, but the dump endpoint has no
  per-session filter).
- events are kept until dumped; long sessions can hit the event cap (the
  dump and the analyzer both surface the drop count loudly).
- some leaf I/O (filesync, HTTP fetches, module loading) is not yet
  instrumented; it shows up as self-time of its calling op, and the
  "dead air" / unexplained-self-time reports are the guide for where to add
  hooks next.
