package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"dagger.io/dagger/core"
	"dagger/tla-check/internal/dagger"
)

const (
	// Pinned TLC release. Same jar and same invocation as documented in
	// dagql/tla/README.md, so local and CI runs are identical.
	tla2toolsURL    = "https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar"
	tla2toolsSHA256 = "936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88"
	javaBaseImage   = "eclipse-temurin:21-jre"
)

// temporalOutcome is the expected outcome of a configuration that must
// violate a temporal property. TLC does not name the violated property, so
// a liveness mutation can only be gated on the class of failure.
const temporalOutcome = "temporal"

// expectedOutcome maps every configuration to what TLC must report:
// "" means the run must complete with no error found; temporalOutcome means
// a temporal property must be violated; any other value names the one
// invariant or action property that must be violated.
var expectedOutcome = map[string]string{
	"snapshot_import": "",
	"snapshot_export": "",
	// Per-object downloads (fetching chain layers ahead, joining, retrying
	// another import's failed download). Each mutation re-breaks one
	// property; see the config headers.
	"snapshot_download":            "",
	"snapshot_download_droppin":    "JoinedBlobPresent",
	"snapshot_download_leaveearly": "ApplyHasBytes",
	"snapshot_download_ownretry":   "NoOwnRetry",
	"snapshot_download_aheadreuse": "ReuseBeforeBytes",
	// Downloads ahead over a window of later layers (parallel layer
	// downloads), and the mutation that keeps them past a failure.
	"snapshot_download_window":           "",
	"snapshot_download_window_keepahead": "CleanupComplete",
	// Layers applied apart (overlayfs): each missing layer applies into a
	// snapshot of its own under its chain-ID lock and commits in order.
	"snapshot_apart":           "",
	"snapshot_apart_window":    "",
	"snapshot_apart_export":    "",
	"snapshot_apart_keeplater": "CleanupComplete",
	"snapshot_apart_nolock":    "ChainApplyExclusive",
	"snapshot_apart_skipreuse": "ReuseBeforeBytes",
	// Background prefetch: TTL holds, the import ahead of demand, and close.
	"snapshot_prefetch":              "",
	"snapshot_prefetch_apart":        "",
	"snapshot_prefetch_leaveearly":   "PrefetchHeldPresent",
	"snapshot_prefetch_keptgone":     "AheadRefTracked",
	"snapshot_prefetch_closedropped": "PrefetchClosed",
	// The import ahead's wait for each blob (ExportChain.Await).
	"snapshot_prefetch_await_underlock":    "AwaitHoldsNoLock",
	"snapshot_prefetch_await_liveness":     "",
	"snapshot_prefetch_await_ignoresindex": temporalOutcome,
	"snapshot_prefetch_await_nogiveup":     temporalOutcome,
	// green: regression checks over the modeled cache behavior. (The
	// former core configuration is folded into resources: same bounds,
	// every core invariant, and strictly more behavior.)
	"release_prune":         "",
	"liveness":              "",
	"liveness_release":      "",
	"lazy":                  "",
	"lazy_liveness":         "",
	"lazy_stale_cancel":     "",
	"lazy_import":           "",
	"persist":               "",
	"persist_liveness":      "",
	"flush_roundtrip":       "",
	"orphan_edges":          "",
	"release_claim_race":    "",
	"drain_orphan":          "",
	"rollback":              "",
	"rollback_decode":       "",
	"lost_cancel":           "",
	"attach_error":          "",
	"attach_error_adoption": "",
	"attach_error_restart":  "",
	"flush_closure":         "",
	"release_inflight":      "",
	"drain_nested_call":     "",
	"flush_inflight":        "",
	"flush_drained":         "",
	"lazy_release":          "",
	"release_wait":          "",
	// mutation: the last canceling waiter must release a completed fn's leases
	"orphaned_lease": "SharedLeaseReleasedWhenRetired",

	// green: per-part evaluation (stage 2). Attempts are per
	// (result, group); parts map to groups; the metadata-first ordering is
	// enforced before a group's attempt exists; delegation bodies demand
	// dependency parts from inside a running body. See the config headers
	// for the recorded probe and re-break evidence.
	"lazy_parts":          "",
	"lazy_parts_prereq":   "",
	"lazy_parts_liveness": "",
	"lazy_parts_delegate": "",
	"lazy_parts_release":  "",

	// Container completion capture and independent local snapshot opening.
	"container_part_restart":  "",
	"container_sweep_restart": "",
	"container_joint_restore": "",

	// green: reader cancellation inside the persisted-decode singleflight.
	// A joiner that wakes on a departed leader's cancellation retries
	// instead of failing (persistDecodeRetry), and a post-install failure
	// leaves persistLeaseSyncPending set so the next demand retries the
	// lease sync; see the config headers.
	"decode_cancel":          "",
	"decode_cancel_liveness": "",

	// green: session-resource validation (the filter in
	// LookupHit/CanonicalPick/FnComplete, PubIndexFresh/PubAttachAddDep
	// maintenance, BindResource, RequiredExact and ReturnedResourcesBound).
	// resources_restart additionally checks the import-time accounting:
	// the dependency-first required recompute at import and the decode
	// installs leaving the stored set alone; see the config headers.
	"resources":         "",
	"resources_restart": "",
	// green: explicit retention edges on already-published results
	// (AddExplicitDependency) accept requirement-carrying deps; the
	// grown stored set cascades to the parent's ancestors and
	// RequiredExact holds the accounting exact. See the config header.
	"resources_latedep": "",

	// green: requirement growth after the lookup filter. The stored set
	// can grow after a hit was selected (an attached dep while
	// attachment is in flight, or a requirement-carrying retention edge
	// after settling); the serve re-validates by the requirement
	// generation captured at selection and converts a stale hit to a
	// miss. resources_requirement_growth covers the attachment window,
	// resources_latedep_recheck the retention-edge window and
	// resources_latedep_cascade the ancestor cascade, each from an
	// imported starting graph; see the config headers.
	"resources_requirement_growth": "",
	"resources_latedep_recheck":    "",
	"resources_latedep_cascade":    "",

	// green: a session's release can no longer manufacture a failure for
	// a live, innocent caller through the attachment machinery. The
	// publisher's own release still fails the publisher, but its barrier
	// error is classified so parked cross-session readers convert to a
	// miss and execute the call themselves; and attachment targets are
	// always pinned for the session (the claim-at-acquisition invariant,
	// with the claim running before the unlocked refresh), so no other
	// session's release can collect a target out from under its claim.
	// See the config header.
	"attach_release_reader": "",

	// green: one current entry per recipe. Publication adopts the
	// recipe's live entry (D1) when the session covers its requirements,
	// registers beside it unindexed otherwise, and waits for one still
	// attaching; an
	// expired entry is replaced in place when nothing uses it, including
	// no dependent entry, and retired otherwise (D9); a failed
	// replacement drops its retention edge; retirement and the
	// replacement count survive a restart; a live merge targets the
	// recipe's current entry. OneLiveEntryPerCall and the action property
	// NoReplaceUnderUser hold. See the config headers.
	"recipe_adopt":          "",
	"recipe_adopt_filter":   "",
	"recipe_adopt_liveness": "",
	"recipe_expiry":         "",
	"recipe_expiry_deps":    "",
	"recipe_expiry_restart": "",
	"recipe_merge":          "",
	// call records: a merged entry hit by another call of its class
	"recipe_merge_taught": "",

	// green: the egraphMu read sections split where they nest sessionMu
	// (SharedSections = "split"), so overlapping lookup hits, ID-load
	// claims, release marking and lock-free steps interleave between selection and
	// claim, and write-locked steps wait for the claim.
	"shared_claims":           "",
	"shared_claims_prune":     "",
	"shared_claims_resources": "",
	// mutation: the claim trusts the session edge read at selection, so
	// two overlapping hits of one session both add an ownership unit.
	"shared_claims_stale_edge": "OwnershipExact",
	// mutation of shared_claims_prune at its bounds, as above.
	"shared_claims_prune_stale_edge": "OwnershipExact",

	// green: declined persistence (DeclinePersistence). A value its call
	// declined to persist never gains a retention edge: not at
	// publication, not by a later persistable hit, not by a call that
	// adopts it, not by a replacement in place, and not across a restart.
	// The pass configurations are scoped (live, expiry and restart
	// scenarios); each mutation drops one guard, or Flush's saving of the
	// mark, and must break DeclinedNeverPersisted. See the config headers.
	"persist_decline_live":     "",
	"persist_decline_expiry":   "",
	"persist_decline_restart":  "",
	"persist_decline_hitguard": "DeclinedNeverPersisted",
	"persist_decline_adopt":    "DeclinedNeverPersisted",
	"persist_decline_retire":   "DeclinedNeverPersisted",
	"persist_decline_flush":    "DeclinedNeverPersisted",

	// green: shared runs (ModelSharedRuns). A call that misses can join a run
	// of another session: a foreign waiter, which the run decides for with
	// the ordinary selection and claim of a hit, never given the run's
	// failure, excluded when the run's result is not for its session, and
	// refused when its own session is released. Each mutation drops one
	// rule; each probe must reach its witness. See the config headers.
	"shared_runs":                             "",
	"shared_runs_fail":                        "",
	"shared_runs_bind":                        "",
	"shared_runs_expire":                      "",
	"shared_runs_hit":                         "",
	"shared_runs_attach":                      "",
	"shared_runs_borrow":                      "",
	"shared_runs_release":                     "",
	"shared_runs_live":                        "",
	"shared_runs_live_release":                "",
	"shared_runs_closing":                     "",
	"shared_runs_closing_live":                "",
	"shared_runs_closing_joins":               "NoJoinOnClosingRun",
	"probe_shared_runs_closing_served":        "ProbeNoServedWhileClosing",
	"probe_shared_runs_closing_own_run":       "ProbeNoOwnRunAfterClosingFail",
	"shared_runs_decide_under_producer":       "ReturnedOwned",
	"shared_runs_takes_failure":               "ForeignFailureIsOwn",
	"shared_runs_bind_keeps":                  "NoForeignWaiterOnBoundRun",
	"shared_runs_decide_ignores":              "ReturnedHitSatisfied",
	"shared_runs_served_no_persist":           "ForeignPersistIntentDurable",
	"shared_runs_attach_nohold":               "ReleaseRefusalNeverFailsSharedRun",
	"shared_runs_join_unchecked":              "ForeignWaitersHoldRequired",
	"probe_shared_runs_served":                "ProbeNoServed",
	"probe_shared_runs_live_served":           "ProbeNoServed",
	"probe_shared_runs_hit":                   "ProbeNoHitDecision",
	"probe_shared_runs_not_found":             "ProbeNoNotFound",
	"probe_shared_runs_attach_held":           "ProbeNoAttachHeld",
	"probe_shared_runs_bind_excluded":         "ProbeNoExcluded",
	"probe_shared_runs_borrow_excluded":       "ProbeNoExcluded",
	"probe_shared_runs_own_run":               "ProbeNoOwnRun",
	"probe_shared_runs_producer_left":         "ProbeNoFnCompleteAfterProducerLeft",
	"probe_shared_runs_publish_after_release": "ProbeNoPublishAfterProducerRelease",
	"probe_shared_runs_served_during_cleanup": "ProbeNoServedDuringCleanup",

	// green: part sources. A merged row with no download address
	// decodes armed and evaluates natively, as a restored row does; a row
	// with an offer, or a shell, goes managed at a demand unless a native
	// attempt is in flight, and stays managed. One writer per part. Each
	// mutation drops one rule; each probe must reach its witness. See the
	// config headers.
	"part_sources_merge":                     "",
	"part_sources_import":                    "",
	"part_sources_late_offer_over_native":    "OnePartWriter",
	"part_sources_not_sticky":                "",
	"part_sources_imported_predicate":        "ManagedOnlyWithSource",
	"probe_part_sources_armed_native":        "ProbeArmedCloudNative",
	"probe_part_sources_late_offer":          "ProbeLateOfferInstalled",
	"probe_part_sources_shell":               "ProbeShellAcquired",
	"probe_part_sources_armed_managed":       "ProbeArmedWithOfferManaged",
	"part_sources_running_guard_off":         "NativeRunStaysNative",
	"part_sources_tryacquire_guard_only_off": "",
}

var clientExpectedOutcome = map[string]string{
	"core":                  "",
	"shared_work":           "",
	"child":                 "",
	"children":              "",
	"grandchild":            "",
	"teardown":              "",
	"blocking_registration": temporalOutcome,
}

// TLA+ model checking for the dagql cache spec (dagql/tla).
//
// Runs every TLC configuration of CacheLifecycle.tla. Green configurations
// are regression checks: any violation fails the check. A configuration may
// name an expected invariant only when it deliberately mutates behavior to
// prove that the check detects the bug, or tracks an accepted model finding.
type TlaCheck struct {
	// The dagql/tla spec directory.
	Source *dagger.Directory

	// The engine/server/tla spec directory.
	ClientSource *dagger.Directory
}

func New(ws *dagger.Workspace) *TlaCheck {
	return &TlaCheck{
		Source:       ws.Directory("/dagql/tla", dagger.WorkspaceDirectoryOpts{}),
		ClientSource: ws.Directory("/engine/server/tla", dagger.WorkspaceDirectoryOpts{}),
	}
}

// base returns a container with Java, the checksum-verified TLC jar, and
// the spec directory mounted.
func (m *TlaCheck) base(source *dagger.Directory) *dagger.Container {
	jar := core.HTTP(tla2toolsURL)
	return core.NewContainer().
		From(javaBaseImage).
		WithFile("/tla2tools.jar", jar).
		WithExec([]string{"sh", "-c",
			fmt.Sprintf("echo '%s  /tla2tools.jar' | sha256sum -c -", tla2toolsSHA256)}).
		WithDirectory("/spec", source).
		WithWorkdir("/spec")
}

// quickConfigs is the curated cheap subset for Quick: every configuration
// that finishes in about half a minute or less on four cores (roughly one
// million distinct states or fewer). It catches a spec that stops parsing and
// registration drift without paying for the big state spaces. Keep it in sync
// when configurations are added or their costs change materially.
var quickConfigs = []string{
	"drain_nested_call",
	"drain_orphan",
	"flush_closure",
	"flush_drained",
	"flush_inflight",
	"flush_roundtrip",
	"lazy_liveness",
	"lazy_parts_liveness",
	"lazy_parts_release",
	"lazy_release",
	"lazy_stale_cancel",
	"liveness",
	"lost_cancel",
	"orphan_edges",
	"orphaned_lease",
	"shared_runs",
	"shared_runs_fail",
	"shared_runs_expire",
	"shared_runs_live",
	"shared_runs_decide_under_producer",
	"shared_runs_takes_failure",
	"shared_runs_bind_keeps",
	"shared_runs_decide_ignores",
	"shared_runs_served_no_persist",
	"probe_shared_runs_served",
	"probe_shared_runs_producer_left",
	"shared_runs_closing_joins",
	"probe_shared_runs_closing_served",
	"attach_error",
	"attach_error_restart",
	"release_claim_race",
}

// CacheLifecycle model-checks every configuration of the dagql cache spec
// and verifies each outcome against its expectation.
//
// WARNING: the full run is expensive - well over an hour wall with four
// TLC JVMs, and the largest configurations reach more than 110 million
// distinct states each. Run it sparingly: it is required before pushing changes
// under dagql/tla (it no longer runs in CI), but for iteration prefer
// Quick (seconds), Some (chosen configurations with their expectations
// enforced), or One (a single configuration, raw output, optional probe
// injection).
// +check
func (m *TlaCheck) CacheLifecycle(ctx context.Context) error {
	names := make([]string, 0, len(expectedOutcome))
	for name := range expectedOutcome {
		names = append(names, name)
	}
	return m.runConfigs(ctx, names)
}

// Quick model-checks only the cheap configurations (quickConfigs), with
// their expectations enforced. It finishes in about a minute and is the
// right default while iterating; it does not replace the full
// CacheLifecycle run before a push.
// +check
func (m *TlaCheck) Quick(ctx context.Context) error {
	return m.runConfigs(ctx, quickConfigs)
}

// Some model-checks the named configurations (without the CacheLifecycle_
// prefix), with their expectations enforced - the middle ground between
// the full check and One, which enforces nothing.
func (m *TlaCheck) Some(
	ctx context.Context,
	// configuration names without the CacheLifecycle_ prefix, e.g.
	// "resources,resources_latedep"
	configs []string,
) error {
	if len(configs) == 0 {
		return fmt.Errorf("some: no configurations named")
	}
	var unknown []string
	for _, name := range configs {
		if _, ok := expectedOutcome[name]; !ok {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("some: unknown configurations %s (see expectedOutcome in this module)", strings.Join(unknown, ", "))
	}
	return m.runConfigs(ctx, configs)
}

func (m *TlaCheck) runConfigs(ctx context.Context, names []string) error {
	base := m.base(m.Source)
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)

	var (
		mu       sync.Mutex
		failures []runFailure
		wg       sync.WaitGroup
		// Each configuration is a TLC JVM of several GiB; unbounded fan-out
		// over 30 configurations exhausted a 64 GiB host.
		sem = make(chan struct{}, 4)
	)
	for _, name := range sorted {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			// Snapshot configurations live in SnapshotChain.tla; every other
			// name is a CacheLifecycle configuration (see modelFiles).
			model, cfgPath := modelFiles(name)
			specName := strings.TrimSuffix(model, ".tla")
			configPrefix := specName + "_"
			cfgName := strings.TrimSuffix(strings.TrimPrefix(cfgPath, configPrefix), ".cfg")
			if failure := runOne(ctx, base, specName, configPrefix, cfgName, expectedOutcome[name]); failure != nil {
				failure.name = name
				mu.Lock()
				failures = append(failures, *failure)
				mu.Unlock()
			}
		}(name)
	}
	wg.Wait()

	return reportFailures("cache", failures, len(sorted))
}

// ClientLifecycle model-checks client runtime reclamation, typed leases,
// nested-client ownership, authoritative session teardown, and the final
// telemetry barrier.
// +check
func (m *TlaCheck) ClientLifecycle(ctx context.Context) error {
	base := m.base(m.ClientSource)

	var (
		mu       sync.Mutex
		failures []runFailure
		wg       sync.WaitGroup
		// The same JVM fan-out bound as CacheLifecycle.
		sem = make(chan struct{}, 4)
	)
	run := func(group, specName, configPrefix, name, expect string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if failure := runOne(ctx, base, specName, configPrefix, name, expect); failure != nil {
				failure.name = group + "/" + failure.name
				mu.Lock()
				failures = append(failures, *failure)
				mu.Unlock()
			}
		}()
	}

	clientNames := make([]string, 0, len(clientExpectedOutcome))
	for name := range clientExpectedOutcome {
		clientNames = append(clientNames, name)
	}
	sort.Strings(clientNames)
	for _, name := range clientNames {
		run("lifecycle", "ClientLifecycle", "ClientLifecycle_", name, clientExpectedOutcome[name])
	}

	wg.Wait()

	return reportFailures("client lifecycle", failures, len(clientNames))
}

// One runs a single TLC configuration and returns the raw TLC output,
// using the same pinned jar and invocation as the CacheLifecycle check.
// Unlike the check, it applies no expectation: violations come back in
// the output for the caller to read.
//
// With invariant set, the configuration's INVARIANTS line is replaced by
// that single invariant, the specification is forced to the safety-only
// Spec, and PROPERTY lines are dropped, so one question runs in
// isolation. With define also set, the given TLA+ operator definition is
// appended to the spec first; that runs a scratch probe invariant (for
// example a reachability probe expected to violate) without editing the
// repository.
func (m *TlaCheck) One(
	ctx context.Context,
	// configuration name without the CacheLifecycle_ prefix, e.g. "lazy"
	config string,
	// +optional
	// invariant to check instead of the configuration's INVARIANTS line
	invariant string,
	// +optional
	// TLA+ operator definition to append to the spec, e.g. "ProbeX == ..."
	define string,
) (string, error) {
	if define != "" && invariant == "" {
		return "", fmt.Errorf("define requires invariant: name which invariant to check")
	}
	ctr := m.base(m.Source)

	if define != "" {
		model, _ := modelFiles(config)
		spec, err := m.Source.File(model).Contents(ctx)
		if err != nil {
			return "", fmt.Errorf("read spec: %w", err)
		}
		// The module body ends at the last ==== line; definitions must sit
		// above it.
		term := strings.LastIndex(spec, "\n====")
		if term < 0 {
			return "", fmt.Errorf("spec terminator not found")
		}
		spec = spec[:term] + "\n" + define + "\n" + spec[term:]
		ctr = ctr.WithNewFile("/spec/"+model, spec)
	}

	model, cfgPath := modelFiles(config)
	if invariant != "" {
		cfg, err := m.Source.File(cfgPath).Contents(ctx)
		if err != nil {
			return "", fmt.Errorf("read config %s: %w", cfgPath, err)
		}
		lines := strings.Split(cfg, "\n")
		kept := lines[:0]
		for _, line := range lines {
			switch {
			case strings.HasPrefix(line, "SPECIFICATION"):
				kept = append(kept, "SPECIFICATION Spec")
			case strings.HasPrefix(line, "INVARIANTS"):
				kept = append(kept, "INVARIANTS "+invariant)
			case strings.HasPrefix(line, "PROPERTY"):
				// dropped: a lone invariant is a safety question
			default:
				kept = append(kept, line)
			}
		}
		ctr = ctr.WithNewFile("/spec/"+cfgPath, strings.Join(kept, "\n"))
	}

	// -Xmx8g: the JVM's default heap is a quarter of host memory, so four
	// concurrent configurations could still overcommit a 64 GiB host.
	cmd := fmt.Sprintf(
		"java -Xmx8g -XX:+UseParallelGC -cp /tla2tools.jar tlc2.TLC -workers auto -deadlock -config %s %s 2>&1; true",
		cfgPath, model)
	return ctr.WithExec([]string{"sh", "-c", cmd}).Stdout(ctx)
}

type runFailure struct {
	name    string
	summary string
	detail  string
}

// reportFailures prints the detailed diagnostics and returns a short error
// suitable for propagation through the check API.
func reportFailures(model string, failures []runFailure, total int) error {
	if len(failures) == 0 {
		return nil
	}

	sort.Slice(failures, func(i, j int) bool {
		return failures[i].name < failures[j].name
	})

	fmt.Printf("TLA+ %s model check failures:\n", model)
	for _, failure := range failures {
		fmt.Printf("- %s: %s\n", failure.name, failure.summary)
	}
	for _, failure := range failures {
		if failure.detail == "" {
			continue
		}
		fmt.Printf("\n--- details for %s ---\n%s", failure.name, failure.detail)
		if !strings.HasSuffix(failure.detail, "\n") {
			fmt.Println()
		}
		fmt.Printf("--- end details for %s ---\n\n", failure.name)
	}

	return fmt.Errorf("TLA+ %s model check failed: %d of %d configurations failed", model, len(failures), total)
}

// runOne executes one TLC configuration and returns nil on the expected
// outcome, or detailed diagnostics for reportFailures to print. TLC exits
// nonzero on violations, so the exec swallows the exit code and the output is
// parsed instead.
func runOne(
	ctx context.Context,
	base *dagger.Container,
	specName,
	configPrefix,
	name,
	expect string,
) *runFailure {
	// -Xmx8g: the JVM's default heap is a quarter of host memory, so four
	// concurrent configurations could still overcommit a 64 GiB host.
	cmd := fmt.Sprintf(
		"java -Xmx8g -XX:+UseParallelGC -cp /tla2tools.jar tlc2.TLC -workers auto -deadlock -config %s%s.cfg %s.tla 2>&1; true",
		configPrefix, name, specName)
	out, err := base.WithExec([]string{"sh", "-c", cmd}).Stdout(ctx)
	if err != nil {
		return &runFailure{name: name, summary: "could not run TLC", detail: err.Error()}
	}

	clean := strings.Contains(out, "No error has been found")
	violated := ""
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(line, "Error: Invariant "); ok {
			// The invariant name is the first word; the rest is either
			// " is violated." or " is violated by the initial state:".
			violated = strings.Fields(rest)[0]
			break
		}
		if rest, ok := strings.CutPrefix(line, "Error: Action property "); ok {
			// An action property ([][A]_vars) is named like an invariant:
			// " is violated."
			violated = strings.Fields(rest)[0]
			break
		}
		if strings.HasPrefix(line, "Error: Temporal properties were violated") {
			violated = temporalOutcome
			break
		}
	}

	describe := func(outcome string) string {
		if outcome == temporalOutcome {
			return "a temporal property"
		}
		return outcome
	}

	switch {
	case expect == "" && clean:
		return nil
	case expect == "" && violated != "":
		return &runFailure{
			name:    name,
			summary: fmt.Sprintf("expected a clean pass, but %s was violated — a regression in the modeled behavior or the spec", describe(violated)),
			detail:  out,
		}
	case expect != "" && violated == expect:
		return nil
	case expect != "" && clean:
		return &runFailure{
			name:    name,
			summary: fmt.Sprintf("expected %s to be violated, but the run came up clean — the model or config no longer reproduces it", describe(expect)),
			detail:  out,
		}
	case expect != "" && violated != "":
		return &runFailure{
			name:    name,
			summary: fmt.Sprintf("expected %s to be violated, but %s was violated instead — the configuration drifted", describe(expect), describe(violated)),
			detail:  out,
		}
	default:
		return &runFailure{
			name:    name,
			summary: "unrecognized TLC outcome (no clean pass, invariant violation, or temporal violation)",
			detail:  out,
		}
	}
}

// modelFiles preserves the existing short names and adds the snapshot
// component: snapshot_<name> is SnapshotChain_<name>.cfg.
func modelFiles(name string) (string, string) {
	if rest, ok := strings.CutPrefix(name, "snapshot_"); ok {
		return "SnapshotChain.tla", fmt.Sprintf("SnapshotChain_%s.cfg", rest)
	}
	return "CacheLifecycle.tla", fmt.Sprintf("CacheLifecycle_%s.cfg", name)
}
