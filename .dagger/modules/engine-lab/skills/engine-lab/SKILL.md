---
name: engine-lab
description: Build and debug the Dagger engine from the workspace source with the EngineLab tools — the sandbox equivalent of the ./hack/dev + ./hack/with-dev loop. Read before using the engine-lab tools to run commands against a live from-source engine, poke its debug/pprof endpoints, profile wall-clock time with wcprof, run engine tests, or re-run repros after editing engine code.
---

# Engine Lab

You can build and debug the Dagger engine from the workspace source with the
EngineLab tools — the sandbox equivalent of the `./hack/dev` + `./hack/with-dev`
loop from the `engine-debugging` skill.

Workflow:

- the engine-lab start tool builds the engine + CLI from the workspace source
  and runs the engine as a persistent service with its debug endpoints enabled.
  The first build takes a while; later tools reuse the running engine.
- `dagger(args: [...])` runs `dagger <args>` against the live engine — pass the
  subcommand WITHOUT a leading "dagger" (e.g. `["call", "test"]`). The
  from-source CLI is on PATH and your CURRENT workspace tree is mounted at /src,
  re-mounted fresh on every call so your edits are always visible — only the
  engine *binary* is pinned until `restart`. Commands that talk to Dagger
  Cloud run authenticated when the module's `cloudCredentials` setting is
  configured in dagger.toml
  (`cloudCredentials = "file://~/.config/dagger/credentials.json"`, mounted
  where the CLI's auth code looks); without it the CLI runs logged out.
- `query` sends raw GraphQL straight to the engine (no module loaded).
- `debugGet`/`debugJq` hit the engine's :6060 debug endpoints (routes in
  cmd/engine/debug.go), e.g. /debug/pprof/goroutine?debug=2 for hangs; use
  debugJq to filter big JSON like /debug/dagql/cache.
- After editing engine code, `restart` rebuilds and replaces the running
  engine; then re-run your repro with `dagger`.
- `engineTest(pkg, run)` runs engine tests with their own ephemeral engine (no
  `start` needed), e.g. pkg "./core/integration" with run "TestSuite/TestSub".
  Add `wcprofCapture: "<name>"` to profile the test engine with wcprof and
  keep its recording as a named capture (see below).
- `dumpId(file, ...)` builds and runs the repo's own `cmd/dump-id` against a
  file in your workspace — no engine session needed. `file` is a
  workspace-relative path to a base64 call ID. Modes mirror the command's
  flags: `stats` (per-field counts, chain depth, expansion/re-execution
  counts — the mode for "why did this recipe run that call N times?"), `tree`,
  `jsonOutput`, `find` (regexp over Type.field names), `diff` (structural diff
  against a second recipe file), plus `lit`/`spine`/`depth` for verbosity and
  `limit` to cap the returned lines. The binary is rebuilt from your current
  tree, so edits to cmd/dump-id take effect immediately.
- Engine logs: ListServices shows the engine service's span ids;
  ReadLogs(span, grep, limit) reads them — the equivalent of
  `docker logs dagger-engine.dev | grep`.
- the engine-lab start tool prints the engine's tcp://<host>:1234 endpoint
  (`endpoint` re-prints it). If tui-qa tools are available, pass it to their
  start tool's `engineAddress` arg to run a TUI session against THIS engine — then
  `debugGet`/`debugJq`/ReadLogs introspect the very engine the TUI is driving
  (e.g. reproduce a hang in the TUI, then pprof it live). `restart` and the
  engine-lab stop tool break attached TUI sessions; restart them after.
- the engine-lab stop tool when done.

## Wall-clock profiling (wcprof)

wcprof is the engine's native wall-clock recorder (engine/wcprof). Unlike
OTel it records every dagql call — cache hits and do-not-cache calls
included — plus waits and exec phases, so it answers "what is the engine
doing N times per refresh?" and "where does this latency go?". Recording is
engine-wide: a TUI or agent session attached to the lab engine is recorded
with no extra flags.

The loop:

1. `wcprofEnable` turns recording on (`on: false` stops it; buffered events
   stay dumpable).
2. `wcprofCapture` (flush defaults to true) to throw away what was recorded
   before the window you care about.
3. Reproduce the workload — or, for idle/background behavior, just wait a
   fixed window (e.g. 30s) so counts are comparable between runs.
4. `wcprofCapture` again: it fetches the dump ONCE into private module state
   (never into your workspace — dumps hold 100k+ ops, tens of MB) and returns
   a summary: op count, span, dropped events, call outcomes, top clients and
   classes. Captures are kept under `name` (default `"default"`; re-using a
   name replaces that capture).
5. `wcprofReport(view, ...)` slices a capture (`capture`, default the
   latest). `class` (regexp),
   `excludeClass` (regexp to leave out — RE2 has no lookahead, so this is
   "everything except X"), `client` (substring; several, separated by
   commas, match any of them) and `kind` filter every view; `limit` caps
   the lines.
   - `classes`: per kind+class count, self time total/p50/max, duration,
     duplicate executions and outcomes (hit/executed/joined/do_not_cache).
     Self time = duration minus child ops and waits; `self_tot` sums it
     across ops, concurrent ones included, so it can exceed wall time.
     Internal-kind ops (bookkeeping like `dagql.publishResult`) are left out
     of this and the summary's rankings unless you pass `kind: "internal"`.
   - `breakdown` (needs `class`): the matching ops' direct children by class,
     and "shapes" — parent ops grouped by identical child multisets with
     count and p50 duration. The view for "why is each Query.node slow?".
   - `clients`: ops per client over time buckets, and each client's top
     classes — who is generating the load, steadily or in bursts.
   - `tree`: one op's subtree (`op`, default the slowest matching op),
     `depth` levels below the root (1 = direct children), with waits.
     Children print in start order with their offset from the parent
     (`+31.2ms`); runs of a class with 4+ siblings collapse into one
     aggregate line. A call whose only content is its call_exec folds into
     one node, `(exec N)`, with the exec's children directly under it;
     `▸ N` marks N children not expanded at this depth (internal-kind ops
     such as `dagql.publishResult` not counted).
   - `children`: a flat table of one op's direct children and waits — id,
     start offset, duration, self, outcome, class — for "where did this
     op's time go?". `sortBy` start (default), dur or self. Walk down by
     re-rooting with `op`.
   - `critpath`: an estimate of the chain of work that held up an op's end —
     the view for "what would make this faster?". Walking back from the end,
     each step takes the child or wait that ran latest and recurses into it,
     following waits into shared work (singleflight joins, lazy results,
     execs) rather than the waiter's own subtree, and following a module
     function's exec into the API requests its nested client made during
     the process run. Per class it reports
     on-path own time, which sums to the roots' duration: work off the path
     gets nothing, unlike summed self time. Roots are `op`, or every
     outermost op matching the filters (e.g. `class:
     "^Workspace[.]withCommit$", kind: "call"` for all of them); the longest
     root's path prints `depth` levels deep. With `holds`, an on-path wait on
     the lock `lock` (default `dagql.egraph`, the cache's graph lock) is
     attributed to the kind of work of the holds it waited behind, and the
     path line says which.

     The walk assumes a nested client (a module function, or an exec that calls
     the engine) waits for a request's complete response before it goes on. So
     between its requests a step takes only one that had ended when the next
     began, not the one that ran latest, and the view marks `(estimated)` each
     op where that passed over a running request. Two limits remain:
     - A client whose requests signal each other through a side channel, such
       as a file in a shared cache volume or a service, can wait for part of a
       request that is still running. The path leaves that request out.
     - With many requests at once, the wrong one of several that ended close
       together can be picked.

     The requests of a CLI that a client serves to its own child processes, as
     with `dagger api with-session`, are not shown inside an op. No link is
     recorded for them, so they are outermost ops.

     The roots are walked apart and summed. For one path across ops with no
     common parent, such as one command's requests, set `chain` and filter to
     them by class: `chain: true, class: "^session[.]serveQuery$"`. Without the
     filter, the `session` op spans the requests and takes nearly the whole
     path. Nothing records which op waited for which, so each is taken to have
     waited for the one that had last ended when it began, even if the client
     was waiting for another. So:
     - When many ops run in parallel, the ops listed are often not the ones
       waited for. Don't treat an op ID on the path as the cause.
     - The split by class is the result to use, as an estimate.
     - The total is the span from the first start to the last end, whichever
       ops are picked, so it confirms nothing.
     - `chain (no op on path)` is time no op on the path covers. Something may
       still have been running in it.

     What was measured: on two `dagger check -j 32` runs of cli/cli, with 2,042
     checks that do similar work, the split by class and command label differed
     from that of the path the CLI's scheduling implies by a net 1.3% and 3.5%
     of the time (errors within a row cancel). Those figures compare only which
     requests were picked, not how time divides inside a request. One case was
     checked inside a request, in the longer run of 170.77s, against a build
     step's share of 3.7 to 3.9s, inferred from the code and the recorded
     waits. A walk that took whatever ran latest between a nested client's
     requests gave the step 12.65s; the current walk gives it 3.71s. No run
     with unlike checks was measured.
   - `holds`: what the critical paths of the matching ops (the roots
     `critpath` walks) waited behind on the lock `lock`, from the holds the
     engine records (each hold for writing, with the op and kind of work
     that took it and its stack; a capture from an engine that records
     holds). Per kind of work: the time the paths waited behind its holds,
     how many holds that was, their whole duration and the longest, beside
     all of the kind's holds; then the time behind no hold for writing (the
     lock held for reading, or changing hands). For `publication` it counts
     the `dagql.publishResult` ops, gives the hold per op (p50, p99, max),
     keeps the holds no such op took (a waiter's handoff) apart, and lists
     the calls that published; for `part`, the step that took the lock
     (install, read on demand, prefetcher, capture) and the function that
     took it; last, the stacks that kept paths waiting longest. With `from`
     and `to` (ms from the capture's start) the view reports only the time
     of those waits inside that window, to ask what the lock was doing then.
   - `waits`: who blocks on what — waits by reason, by target (op class or
     resource such as a lock) and by waiter → target, with count, total,
     p50 and max. Filters select waiters. Calls waiting on their own
     call_exec are left out (that time is the child's).
   - `jq`: name-resolved events (`{"type":"op","class":…,"client":…,
     "parent_class":…,"start_ms":…,"dur_ms":…,"self_ms":…,"outcome":…}`,
     plus waits and links) through your jq `filter`; `slurp` for
     aggregations like `group_by`. jq runs with `-c -r`: objects stay
     compact JSON and strings print raw, so end a filter in `@tsv` for
     plain tab-separated rows, e.g.
     `select(.class == "Query.node") | [.id, .dur_ms] | @tsv`.
   - `compare` (needs `against`): the capture against a baseline capture,
     per class: count, duration total and p50, and self total on each side,
     with deltas and ratios, sorted by the largest absolute change in
     duration total. The filters apply to both sides.

For a before/after comparison across engine builds, name the captures.
Captures live in module state, which survives `restart` (only the engine
is replaced), so:

1. `wcprofEnable`, `wcprofCapture` (flush), reproduce,
   `wcprofCapture(name: "before")`.
2. Edit the engine, `restart`, then `wcprofEnable` again (the new engine
   starts with recording off) and `wcprofCapture` to flush.
3. Reproduce the same workload, `wcprofCapture(name: "after")`.
4. `wcprofReport(view: "compare", capture: "after", against: "before")`,
   then drill into the classes that moved with `critpath` (did the change
   shorten what the workload waits on?), `classes`, `breakdown` or `tree`
   on either capture.

Captures are lost when the module state resets (e.g. a new session).

### Profiling one command

`wcprofProfile(args, workdir, warmup, name)` is the whole loop in one call,
for scripts: it builds a fresh engine that records from startup, runs
`dagger <args>` in `workdir` (mounted at /work; default the workspace), and
keeps the recording as a capture under `name`. `warmup`, if given, runs
first and is left out of the capture (e.g. a small call that loads the
module). No `start`/`wcprofEnable` needed, and the engine is gone afterwards. A
failing command still yields its capture: check the reported exit code and
output tail before trusting the numbers. Use the result in the same pipeline: a later statement of a `dagger -c`
script that refers to a stored result can run the profile again. To report
on one profile from several statements, export its dump with
`wcprofDump(capture)` and load it back with `wcprofLoad(dump, name)`, which
needs no engine:

    engine-lab | wcprof-profile --args "call","my-mod","build" --name before | wcprof-dump | export /tmp/before.dump
    engine-lab | wcprof-load --dump $(host | file /tmp/before.dump) --name before | wcprof-report --view critpath --class "^my-mod:" --kind call

### Profiling engine tests and benchmarks

`engineTest(pkg, run, wcprofCapture: "<name>")` runs the tests through
engine-tests' `testProfile`: the ephemeral test engine records from startup
(its `--wcprof` flag), and after `go test` exits its dump is kept as a capture
under `<name>`, alongside the ones `wcprofCapture` takes from the `start`
engine. No `start`/`wcprofEnable` needed. The result reports the test verdict
and exit code, the output tail, and the capture summary; a failing run still
yields its capture, so check the verdict before trusting the numbers.

- Benchmark-style integration tests skip unless `_DAGGER_BENCH` is set;
  profiled runs set it, so select them with `run`, e.g.
  `engineTest(pkg: "./core/integration", run: "TestLLM/TestBenchChangesetApply",
  wcprofCapture: "before")`.
- The capture holds the whole test engine's work — setup, every client the
  test opened, teardown. Root reports at the op you care about (e.g.
  `critpath`/`tree` with `class` matching the tool's or function's call op),
  or scope them with `client`.
- To compare code versions, edit the source and run `engineTest` again with
  another name (each run builds a fresh engine from the current workspace),
  then `wcprofReport(view: "compare", capture: "after", against: "before")`.
  An identical re-run in one session may be served from engine-tests' session
  cache, returning the same capture.
