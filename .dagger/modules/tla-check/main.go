package main

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"dagger.io/dagger/core"
	"dagger/tla-check/internal/dagger"
)

const (
	// Pinned tlx release. dagql/tla/README.md documents the same binary and
	// command, so local and module runs give the same results.
	tlxVersion = "0.3.3"
	baseImage  = "debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979"
)

// tlxReleases names tlx's release archive for each engine architecture.
var tlxReleases = map[string]struct{ target, sha256 string }{
	"amd64": {"x86_64-unknown-linux-gnu", "7fefbd27f02f45eb0508eb647a7bad41bd5771b633c289b1286c5f8c21cd164a"},
	"arm64": {"aarch64-unknown-linux-gnu", "5978c40729e151b88e8caa03f36270f75e523dd2ebc67a6c37863be9d3451f3b"},
}

// expectedOutcome maps every configuration to what tlx must report: ""
// means the run must complete with no error found; any other value names the
// one invariant, action property or temporal property that must be violated.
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
	"snapshot_prefetch_await_ignoresindex": "AwaitEnds",
	"snapshot_prefetch_await_nogiveup":     "AwaitEnds",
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

	// green: mixed runs. A row whose value took another row's run keeps
	// that row, unless keeping it would close a circle of owners; a row
	// whose parts would mix runs closes, with every row above it; a closed
	// row takes no retention edge and stays closed across a restart. Each
	// mutation drops one rule; each probe must reach its witness. See the
	// config headers.
	"mixed_keeps":                       "",
	"mixed_keeps_circle":                "",
	"mixed_keeps_expiry":                "",
	"mixed_closing":                     "",
	"mixed_closing_above":               "",
	"mixed_closing_restart":             "",
	"mixed_restart":                     "",
	"mixed_keeps_no_circle_check":       "NoOwnerCircle",
	"mixed_keeps_no_give_way":           "NoOwnerCircle",
	"mixed_keeps_keeper_holds":          "OwnershipExact",
	"mixed_closing_not_above":           "RequiredExact",
	"mixed_closing_retains":             "ClosedNotRetained",
	"mixed_closing_forgotten":           "ClosedNeverServedAfterRestart",
	"mixed_closing_claim_no_handle":     "HolderHasHandle",
	"probe_mixed_keeps_give_way":        "NoKeepGivesWayAndCollects",
	"probe_mixed_keeps_expiry_replaced": "NoKeeperReplaced",
}

var clientExpectedOutcome = map[string]string{
	"core":                  "",
	"shared_work":           "",
	"child":                 "",
	"children":              "",
	"grandchild":            "",
	"teardown":              "",
	"blocking_registration": "TeardownEventuallyCompletes",
}

// TLA+ model checking for the dagql cache spec (dagql/tla).
//
// Runs every configuration of CacheLifecycle.tla with tlx. Green configurations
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

// tlxContainer returns a container with the checksum-verified tlx binary.
func tlxContainer() *dagger.Container {
	release := tlxReleases[runtime.GOARCH]
	archive := core.HTTP(
		fmt.Sprintf("https://github.com/tlaplus-x/tlx/releases/download/v%s/tlx-%s-v%s.tar.gz",
			tlxVersion, release.target, tlxVersion),
		core.HTTPOpts{Checksum: "sha256:" + release.sha256})
	return core.NewContainer().
		From(baseImage).
		WithMountedFile("/tlx.tar.gz", archive).
		WithExec([]string{"tar", "-xzf", "/tlx.tar.gz", "-C", "/usr/local/bin",
			"--strip-components=1", "--wildcards", "*/tlx"})
}

// tlxScript exits 0 when tlx reports a pass (status 0) or a violation (10 to
// 14). Any other status fails the exec, so Dagger doesn't cache it: a run
// that is killed for memory (137) is never cached as a pass.
//
// -tlc gives TLC's verdicts and state counts. -maxmem is a soft limit, fixed
// because an exec can't see the memory limit around it. No checkpoints:
// nothing would resume from one.
const tlxScript = `exec 2>&1
tlx check "$1" -config "$2" -workers "$3" -deadlock -tlc -checkpoint 0 -maxmem 4000
status=$?
case $status in 0|1[0-4]) ;; *) exit "$status" ;; esac`

// runTLX checks the model and configuration files in /spec and returns tlx's
// output.
func runTLX(ctx context.Context, ctr *dagger.Container, model, cfg, workers string) (string, error) {
	out, err := ctr.
		WithWorkdir("/spec").
		WithExec([]string{"sh", "-c", tlxScript, "sh", model, cfg, workers}).
		Stdout(ctx)
	var execErr *dagger.ExecError
	if errors.As(err, &execErr) {
		return "", fmt.Errorf("%w\n%s", err, execErr.Stdout)
	}
	return out, err
}

// quickConfigs lists the CacheLifecycle and SnapshotChain configurations that
// take at most 20 seconds on one dedicated core. Quick runs them along with
// all of ClientLifecycle's, and every run gives each of them one worker. Keep
// the list in sync when configurations are added or their costs change
// materially.
var quickConfigs = []string{
	"attach_error",
	"attach_error_restart",
	"drain_nested_call",
	"drain_orphan",
	"flush_closure",
	"flush_drained",
	"flush_inflight",
	"flush_roundtrip",
	"lazy_liveness",
	"lazy_parts_liveness",
	"lazy_release",
	"lazy_stale_cancel",
	"liveness",
	"liveness_release",
	"lost_cancel",
	"mixed_closing_claim_no_handle",
	"mixed_closing_forgotten",
	"mixed_closing_not_above",
	"mixed_closing_retains",
	"mixed_keeps_keeper_holds",
	"mixed_keeps_no_circle_check",
	"mixed_keeps_no_give_way",
	"orphan_edges",
	"orphaned_lease",
	"part_sources_imported_predicate",
	"part_sources_late_offer_over_native",
	"part_sources_merge",
	"part_sources_not_sticky",
	"part_sources_running_guard_off",
	"persist_decline_adopt",
	"persist_decline_flush",
	"persist_decline_hitguard",
	"persist_decline_restart",
	"persist_decline_retire",
	"probe_mixed_keeps_expiry_replaced",
	"probe_part_sources_armed_managed",
	"probe_part_sources_armed_native",
	"probe_part_sources_late_offer",
	"probe_part_sources_shell",
	"probe_shared_runs_attach_held",
	"probe_shared_runs_bind_excluded",
	"probe_shared_runs_borrow_excluded",
	"probe_shared_runs_closing_own_run",
	"probe_shared_runs_closing_served",
	"probe_shared_runs_hit",
	"probe_shared_runs_live_served",
	"probe_shared_runs_not_found",
	"probe_shared_runs_own_run",
	"probe_shared_runs_producer_left",
	"probe_shared_runs_publish_after_release",
	"probe_shared_runs_served",
	"probe_shared_runs_served_during_cleanup",
	"recipe_adopt_filter",
	"recipe_adopt_liveness",
	"recipe_expiry_restart",
	"release_claim_race",
	"release_inflight",
	"release_wait",
	"shared_claims_prune_stale_edge",
	"shared_claims_stale_edge",
	"shared_runs",
	"shared_runs_attach_nohold",
	"shared_runs_bind",
	"shared_runs_bind_keeps",
	"shared_runs_borrow",
	"shared_runs_closing_joins",
	"shared_runs_closing_live",
	"shared_runs_decide_ignores",
	"shared_runs_decide_under_producer",
	"shared_runs_expire",
	"shared_runs_fail",
	"shared_runs_join_unchecked",
	"shared_runs_live",
	"shared_runs_live_release",
	"shared_runs_served_no_persist",
	"shared_runs_takes_failure",
	"snapshot_apart",
	"snapshot_apart_export",
	"snapshot_apart_keeplater",
	"snapshot_apart_nolock",
	"snapshot_apart_skipreuse",
	"snapshot_apart_window",
	"snapshot_download_aheadreuse",
	"snapshot_download_droppin",
	"snapshot_download_leaveearly",
	"snapshot_download_ownretry",
	"snapshot_download_window_keepahead",
	"snapshot_import",
	"snapshot_prefetch_await_ignoresindex",
	"snapshot_prefetch_await_liveness",
	"snapshot_prefetch_await_nogiveup",
	"snapshot_prefetch_await_underlock",
	"snapshot_prefetch_closedropped",
	"snapshot_prefetch_keptgone",
	"snapshot_prefetch_leaveearly",
}

// CacheLifecycle model-checks every configuration of the dagql cache and
// snapshot chain specs and verifies each outcome against its expectation.
//
// The full run takes hours, and it doesn't run in CI. Run it once when a model
// change is finished. While iterating, use Quick, Some (chosen configurations
// with their expectations enforced), or One (a single configuration, raw
// output, optional probe injection).
// +check
func (m *TlaCheck) CacheLifecycle(ctx context.Context) error {
	configs := make([]modelConfig, 0, len(expectedOutcome))
	for name := range expectedOutcome {
		configs = append(configs, m.cacheConfig(name))
	}
	return runConfigs(ctx, "cache", configs)
}

// Quick model-checks the configurations that finish in seconds, from all
// three specs, with their expectations enforced. It finishes in about three
// minutes and is the right default while iterating; it does not replace the
// full CacheLifecycle run.
// +check
func (m *TlaCheck) Quick(ctx context.Context) error {
	configs := m.clientConfigs()
	for _, name := range quickConfigs {
		configs = append(configs, m.cacheConfig(name))
	}
	return runConfigs(ctx, "quick", configs)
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
	var (
		named   []modelConfig
		unknown []string
	)
	for _, name := range configs {
		if _, ok := expectedOutcome[name]; !ok {
			unknown = append(unknown, name)
			continue
		}
		named = append(named, m.cacheConfig(name))
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("some: unknown configurations %s (see expectedOutcome in this module)", strings.Join(unknown, ", "))
	}
	return runConfigs(ctx, "cache", named)
}

// ClientLifecycle model-checks client runtime reclamation, typed leases,
// nested-client ownership, authoritative session teardown, and the final
// telemetry barrier.
// +check
func (m *TlaCheck) ClientLifecycle(ctx context.Context) error {
	return runConfigs(ctx, "client lifecycle", m.clientConfigs())
}

// One runs a single tlx configuration and returns the raw tlx output,
// using the same pinned binary and command as the CacheLifecycle check.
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
	model, cfgPath := modelFiles(config)
	ctr := tlxContainer().
		WithFile("/spec/"+model, m.Source.File(model)).
		WithFile("/spec/"+cfgPath, m.Source.File(cfgPath))

	if define != "" {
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
		cfg = strings.Join(kept, "\n")
		if define != "" {
			// A probe may read SnapshotChain's seen, which is recorded only
			// on request.
			cfg = strings.Replace(cfg, "RecordProbes = FALSE", "RecordProbes = TRUE", 1)
		}
		ctr = ctr.WithNewFile("/spec/"+cfgPath, cfg)
	}

	return runTLX(ctx, ctr, model, cfgPath, "auto")
}

// modelConfig is one configuration to check.
type modelConfig struct {
	// name is what failures report.
	name string
	// source holds the model and the .cfg file.
	source     *dagger.Directory
	model, cfg string
	// expect is the property that must be violated, or "" for a pass.
	expect string
	// small configurations run side by side, with one worker each.
	small bool
}

// cacheConfig is a configuration from expectedOutcome.
func (m *TlaCheck) cacheConfig(name string) modelConfig {
	model, cfg := modelFiles(name)
	return modelConfig{
		name:   name,
		source: m.Source,
		model:  model,
		cfg:    cfg,
		expect: expectedOutcome[name],
		small:  slices.Contains(quickConfigs, name),
	}
}

// clientConfigs is every ClientLifecycle configuration; all of them are small.
func (m *TlaCheck) clientConfigs() []modelConfig {
	configs := make([]modelConfig, 0, len(clientExpectedOutcome))
	for name, expect := range clientExpectedOutcome {
		configs = append(configs, modelConfig{
			name:   "lifecycle/" + name,
			source: m.ClientSource,
			model:  "ClientLifecycle.tla",
			cfg:    "ClientLifecycle_" + name + ".cfg",
			expect: expect,
			small:  true,
		})
	}
	return configs
}

// runConfigs checks every configuration against its expected outcome. The
// small ones run first, one per core with one worker each. Each of the others
// then runs alone with every core.
func runConfigs(ctx context.Context, what string, configs []modelConfig) error {
	sort.Slice(configs, func(i, j int) bool { return configs[i].name < configs[j].name })
	base := tlxContainer()

	var (
		mu       sync.Mutex
		failures []runFailure
		wg       sync.WaitGroup
		sem      = make(chan struct{}, runtime.NumCPU())
	)
	run := func(c modelConfig, workers string) {
		if failure := runOne(ctx, base, c, workers); failure != nil {
			mu.Lock()
			defer mu.Unlock()
			failures = append(failures, *failure)
		}
	}
	for _, c := range configs {
		if c.small {
			wg.Go(func() {
				sem <- struct{}{}
				defer func() { <-sem }()
				run(c, "1")
			})
		}
	}
	wg.Wait()
	for _, c := range configs {
		if !c.small {
			run(c, "auto")
		}
	}

	return reportFailures(what, failures, len(configs))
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

// runOne checks one configuration and returns nil on the expected outcome, or
// detailed diagnostics for reportFailures to print.
func runOne(ctx context.Context, base *dagger.Container, c modelConfig, workers string) *runFailure {
	// The container holds only this model and its .cfg, so Dagger keeps the
	// result until one of the two changes.
	ctr := base.
		WithFile("/spec/"+c.model, c.source.File(c.model)).
		WithFile("/spec/"+c.cfg, c.source.File(c.cfg))
	out, err := runTLX(ctx, ctr, c.model, c.cfg, workers)
	if err != nil {
		return &runFailure{name: c.name, summary: "could not run tlx", detail: err.Error()}
	}

	clean := strings.Contains(out, "No error has been found")
	violated := ""
	for _, line := range strings.Split(out, "\n") {
		// tlx names every temporal property that one behavior violates, as
		// in "Error: Temporal properties P and Q were violated."
		if names, ok := strings.CutPrefix(line, "Error: Temporal properties "); ok {
			violated = strings.TrimSpace(strings.TrimSuffix(names, "were violated."))
			break
		}
		// Otherwise the name is the first word; the rest is " is violated."
		// or similar.
		rest, ok := strings.CutPrefix(line, "Error: Invariant ")
		if !ok {
			rest, ok = strings.CutPrefix(line, "Error: Action property ")
		}
		if !ok {
			rest, ok = strings.CutPrefix(line, "Error: Temporal property ")
		}
		if ok {
			violated = strings.Fields(rest)[0]
			break
		}
	}

	switch {
	case c.expect == "" && clean:
		return nil
	case c.expect == "" && violated != "":
		return &runFailure{
			name:    c.name,
			summary: fmt.Sprintf("expected a clean pass, but %s was violated — a regression in the modeled behavior or the spec", violated),
			detail:  out,
		}
	case c.expect != "" && violated == c.expect:
		return nil
	case c.expect != "" && clean:
		return &runFailure{
			name:    c.name,
			summary: fmt.Sprintf("expected %s to be violated, but the run came up clean — the model or config no longer reproduces it", c.expect),
			detail:  out,
		}
	case c.expect != "" && violated != "":
		return &runFailure{
			name:    c.name,
			summary: fmt.Sprintf("expected %s to be violated, but %s was violated instead — the configuration drifted", c.expect, violated),
			detail:  out,
		}
	default:
		return &runFailure{
			name:    c.name,
			summary: "unrecognized tlx outcome (no clean pass and no violated property)",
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
