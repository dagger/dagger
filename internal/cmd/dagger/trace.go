package daggercmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine/archive"
	"github.com/dagger/dagger/engine/slog"
	enginetel "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/engine/telemetryattrs"
	cloud "github.com/dagger/dagger/internal/cloud"
	"github.com/dagger/dagger/internal/cloud/auth"
	"github.com/dagger/dagger/internal/tracesource"
	"github.com/dagger/dagger/util/cleanups"
	"github.com/pkg/browser"
	"github.com/spf13/cobra"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// traceViewOptions are the flags of 'dagger cloud traces view', of its hidden
// alias 'dagger cloud logs', and of 'dagger trace'.
type traceViewOptions struct {
	sel     spanSelector
	last    bool
	log     bool
	output  string
	timeout time.Duration
	// work shows the trace's new, repeat and cached work, which Dagger Cloud
	// computes on request.
	work bool
	// engine reads a trace the engine still retains before falling back to
	// Dagger Cloud. Only 'dagger trace' sets it: the 'dagger cloud' commands
	// read Cloud alone and never connect to an engine.
	engine bool
}

var cloudTracesViewCmd = newTraceViewCmd("view [trace]", false, false)

// traceCmd views a trace like 'dagger cloud traces view', but reads a trace
// the engine still retains from its local archive before falling back to
// Dagger Cloud.
var traceCmd = func() *cobra.Command {
	cmd := newTraceViewCmd("trace [trace]", false, true)
	cmd.Hidden = true
	cmd.Aliases = []string{"t", "analyze", "diagnose"}
	return cmd
}()

// cloudLogsCmd is a hidden alias for 'dagger cloud traces view --log'.
var cloudLogsCmd = func() *cobra.Command {
	cmd := newTraceViewCmd("logs [trace]", true, false)
	cmd.Hidden = true
	return cmd
}()

func init() {
	cloudCmd.AddCommand(cloudLogsCmd)
}

// newTraceViewCmd makes a 'view' command. With log set, the command always
// shows logs, for the 'dagger cloud logs' alias. With engine set, it reads the
// engine's retained archive before Dagger Cloud, for 'dagger trace'.
func newTraceViewCmd(use string, log, engine bool) *cobra.Command {
	o := &traceViewOptions{log: log, engine: engine}
	var workHelp, workExample string
	if !log {
		workHelp = `

Use --work to show which operations did new work, and which repeated work
your organization already ran in the last 30 days: the cache reused it, or it
ran again. Each span that did work is marked NEW or REPEAT, and a WORK section
ends the report with the share of the trace's CPU time of new, uncached repeat
and cached work, cached work counting the CPU time it saved (an estimate). Dagger
Cloud computes the work when you ask for it, from the work of Dagger Cloud
Engines, once the trace has ended.`
		workExample = "\ndagger cloud traces view --last --work"
	}
	short := "View a Dagger Cloud trace"
	what := `View a Dagger Cloud trace: the overall result, the commands that caused a
failure, check results and failed tests, each with the end of its logs, and the
full call tree with arguments and timing.`
	if engine {
		short = "View a trace from the engine or Dagger Cloud"
		what = `View a trace: the overall result, the commands that caused a failure, check
results and failed tests, each with the end of its logs, and the full call tree
with arguments and timing. A trace the engine still retains is read from its
local archive; otherwise it is fetched from Dagger Cloud.`
	}
	cmd := &cobra.Command{
		Use:  use,
		Args: cobra.MaximumNArgs(1),
		Annotations: map[string]string{
			showFinalProgressKey: "true",
		},
		Short: short,
		Long: what + `

The trace is a trace ID or a https://dagger.cloud/<org>/traces/<id> URL. Use
--last for your most recent trace.

Use --span, --check or --test to show one span, check or test.

Use --log to show the full logs instead of the tree. In a terminal, the logs
open in a pager: press esc to go to the tree, and L to go back to the logs.
When the output is not a terminal, or with --output, the command writes the
raw logs.

Use --web (-w) to open the trace in the Dagger Cloud web UI.` + workHelp,
		Example: `dagger cloud traces view 2f123ba77bf7bd2d4db2f70ed20613e8
dagger cloud traces view --last --check build:lint
dagger cloud traces view --last --log --test TestFoo
dagger cloud traces view https://dagger.cloud/acme/traces/2f123ba77bf7bd2d4db2f70ed20613e8 -w
dagger cloud traces view --last --log --check build:lint -o lint.log` + workExample,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTraceView(cmd, args, o)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&o.sel.span, "span", "", "Show only this span, by span ID")
	flags.StringVar(&o.sel.check, "check", "", "Show only this check, by name")
	flags.StringVar(&o.sel.test, "test", "", "Show only this test, by name")
	flags.BoolVar(&o.last, "last", false, "View your most recent trace")
	if !log {
		flags.BoolVar(&o.log, "log", false, "Show the full logs instead of the tree")
	}
	flags.BoolVar(&o.sel.descendants, "descendants", false, "With --log and --span, include the logs of the span's descendants")
	flags.StringVarP(&o.output, "output", "o", "", "With --log, write the logs to this file")
	flags.DurationVar(&o.timeout, "timeout", 2*time.Minute, "With --log, the maximum time to write logs, when the command does not open a pager")
	if !log {
		flags.BoolVar(&o.work, "work", false, "Show the new, repeat and cached work of the trace")
	}
	return cmd
}

func runTraceView(cmd *cobra.Command, args []string, o *traceViewOptions) error {
	if !o.log && (o.sel.descendants || o.output != "") {
		return fmt.Errorf("--descendants and --output need --log")
	}
	if o.log && o.work {
		return fmt.Errorf("--work shows the trace, not its logs: use it without --log")
	}
	ref, err := resolveTraceViewArg(cmd.Context(), args, o.last)
	if err != nil {
		return err
	}
	sel := o.sel
	if ref.SpanID != "" && !sel.isSet() {
		sel.span = ref.SpanID
	}
	if err := sel.validate(); err != nil {
		return err
	}

	if web {
		return openTraceWeb(cmd, ref, sel)
	}
	if o.log {
		// Page the logs only when a person reads them: with stdout redirected,
		// write them there.
		tf, _ := Frontend.(idtui.TraceFrontend)
		if o.output == "" && stdoutIsTTY && tf != nil && tf.Live() {
			// The pager is interactive: keep the TUI open until the user
			// quits.
			opts.NoExit = true
			return traceRun(cmd, ref.TraceID, sel, o)
		}
		return cloudCLI.writeTraceLogs(cmd, ref.TraceID, sel, o)
	}
	return traceRun(cmd, ref.TraceID, sel, o)
}

// resolveTraceViewArg returns the trace to view: the argument, or with last
// the user's most recent trace, with the org that --last used.
func resolveTraceViewArg(ctx context.Context, args []string, last bool) (cloud.TraceRef, error) {
	if !last {
		if len(args) != 1 {
			return cloud.TraceRef{}, fmt.Errorf("give a trace ID or URL, or use --last")
		}
		return cloud.ParseTraceRef(args[0])
	}
	if len(args) > 0 {
		return cloud.TraceRef{}, fmt.Errorf("give a trace or --last, not both")
	}
	client, cloudAuth, err := cloudCLI.cloudClient(ctx)
	if err != nil {
		return cloud.TraceRef{}, err
	}
	org, err := cloudCLI.resolveCloudOrg(ctx, client, cloudAuth)
	if err != nil {
		return cloud.TraceRef{}, err
	}
	traceID, err := client.LastUserTraceID(ctx, org.Name)
	if err != nil {
		return cloud.TraceRef{}, fmt.Errorf("find your last trace: %w", err)
	}
	if traceID == "" {
		return cloud.TraceRef{}, fmt.Errorf("you have no traces in org %q", org.Name)
	}
	return cloud.TraceRef{TraceID: traceID, Org: org.Name}, nil
}

// openTraceWeb opens the trace, or the selected span in it, in the web UI.
func openTraceWeb(cmd *cobra.Command, ref cloud.TraceRef, sel spanSelector) error {
	ctx := cmd.Context()
	orgName, err := traceWebOrg(ref.Org)
	if err != nil {
		return err
	}
	u := cloudTraceURL(orgName, ref.TraceID)
	if sel.isSet() {
		client, err := cloudCLI.cloudOTLPClient(ctx)
		if err != nil {
			return err
		}
		spanID, _, err := sel.resolveSpan(ctx, client, ref.TraceID)
		if err != nil {
			return err
		}
		u += "?span=" + url.QueryEscape(spanID)
	}
	if err := browser.OpenURL(u); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Cannot open a web browser. Open this URL:\n")
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), u)
	return err
}

// traceWebOrg picks the org for a web link: --org, else the org that the
// trace URL or --last gave, else the credential's org.
func traceWebOrg(orgName string) (string, error) {
	if cloudOrgFlag != "" {
		return cloudOrgFlag, nil
	}
	if orgName != "" {
		return orgName, nil
	}
	if name, err := auth.CurrentOrgName(); err == nil && name != "" {
		return name, nil
	}
	return "", fmt.Errorf("no org specified; use --org or run 'dagger login <org>'")
}

// traceRun selects a source before importing any records -- Dagger Cloud's
// binary OTLP endpoints (internal/cloud/otlp.go), or for 'dagger trace' the
// engine's retained archive first, else Cloud -- then drives the same
// incremental loader for either into the frontend's own exporters, and zooms
// the view to any --span/--check/--test selection. With --log in a live
// frontend, it also opens the selected span's full logs in the pager. The
// source and any engine connection live until the frontend exits, including
// interactive (-E) reads.
//
// Cloud's endpoints are addressed by trace ID and token alone, which is what
// lets this command run without an org. Both sources take the same selection
// the Cloud web UI's subscriptions do, so loading stays incremental: the
// priority spans first, a span's children when it's expanded, a span's logs
// when they're shown.
func traceRun(cmd *cobra.Command, traceID string, sel spanSelector, o *traceViewOptions) error {
	// The trace capabilities (lazy loading, zooming, surfaced-failure
	// prefetch) are one optional interface; tf is nil for the plain/dots/logs
	// frontends, which get the whole trace as an OTLP span/log stream instead.
	tf, _ := Frontend.(idtui.TraceFrontend)

	// statsClient hands the Cloud client to the --debug stats read below. The
	// run closure executes on the frontend's goroutine, which a force-quit
	// abandons without joining, so a plain shared variable would race.
	var statsClient atomic.Pointer[cloud.OTLPClient]
	// heldCleanup closes the trace source once the frontend itself exits,
	// not when the run returns: an interactive frontend (the TUI, or the HTTP
	// console) keeps browsing the trace after the initial load, and every
	// later expand or zoom reads through the source and its engine
	// connection. Atomic for the same reason as statsClient.
	var heldCleanup atomic.Pointer[cleanups.CleanupF]
	// work hands the trace's work to a frontend that cannot show it, which
	// gets it printed after the run. Atomic for the same reason as
	// statsClient.
	var work atomic.Pointer[cloud.TraceWork]
	runErr := Frontend.Run(cmd.Context(), opts, func(ctx context.Context) (cleanups.CleanupF, error) {
		cleanup, err := traceRunSource(ctx, tf, traceID, sel, o, &statsClient, &work)
		if cleanup != nil {
			heldCleanup.Store(&cleanup)
		}
		return nil, err
	})
	if cleanup := heldCleanup.Load(); cleanup != nil {
		runErr = errors.Join(runErr, (*cleanup)())
	}

	// A frontend that cannot show the work gets it after its output.
	if w := work.Load(); w != nil && runErr == nil {
		if _, ok := Frontend.(idtui.WorkFrontend); !ok {
			out := idtui.NewOutput(cmd.ErrOrStderr())
			fmt.Fprintln(cmd.ErrOrStderr())
			for _, line := range idtui.WorkReportLines(out, idtui.RunningInAgent(), w, "") {
				fmt.Fprintln(cmd.ErrOrStderr(), line)
			}
		}
	}

	// With --debug, report how much data the run pulled from Cloud so expensive
	// fetches are visible.
	if opts.Debug {
		if client := statsClient.Load(); client != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), client.StatsSummary())
		}
	}
	return runErr
}

// traceRunSource is traceRun's work within the frontend's run. Its cleanup
// closes the selected source.
func traceRunSource(ctx context.Context, tf idtui.TraceFrontend, traceID string, sel spanSelector, o *traceViewOptions, statsClient *atomic.Pointer[cloud.OTLPClient], work *atomic.Pointer[cloud.TraceWork]) (cleanups.CleanupF, error) {
	ctx, cancel := context.WithCancel(ctx)
	var cloudAuth *auth.Cloud
	source, closeSource, err := openTraceSource(ctx, o.engine,
		func(ctx context.Context) (tracesource.Source, func() error, error) {
			return openEngineTrace(ctx, traceID)
		},
		func(ctx context.Context) (tracesource.Source, func() error, error) {
			var err error
			cloudAuth, err = auth.GetCloudAuth(ctx)
			if err != nil {
				return nil, nil, fmt.Errorf("cloud auth: %w", err)
			}
			client, err := cloud.NewOTLPClient(ctx, cloudAuth)
			if err != nil {
				return nil, nil, fmt.Errorf("cloud client: %w", err)
			}
			statsClient.Store(client)
			return client, nil, nil
		})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("open trace %s: %w", traceID, err)
	}
	var logFg fetchGroup
	// streamFg tracks the --log pager stream, which the source must
	// outlive; it is not a pre-report drain.
	var streamFg fetchGroup
	loader := newTraceLoader(ctx, source, traceID)
	cleanup := func() error {
		cancel()
		_ = loader.wait()
		_ = logFg.Wait()
		_ = streamFg.Wait()
		if closeSource != nil {
			return closeSource()
		}
		return nil
	}

	if bootstrap, ok := source.(interface {
		FetchBootstrap(context.Context, cloud.TraceImportSink) error
	}); ok {
		if err := bootstrap.FetchBootstrap(ctx, loader.sink()); err != nil {
			return cleanup, fmt.Errorf("load trace bootstrap: %w", err)
		}
	}

	// Let the frontend point surfaced failure logs and drill-in suggestions
	// at the command that reads this trace from where it was found.
	if tf != nil {
		tf.SetTraceID(traceID, traceViewCommand(source))
	}

	// Fetch the trace's source commit / CI change so the report can
	// suggest commit-scoped re-run commands. Runs beside the fetch; only
	// the final report reads the result, and the pre-report drain below
	// orders it.
	if cloudAuth != nil {
		logFg.Go(func() error {
			setTraceCIContext(ctx, tf, cloudAuth, traceID)
			return nil
		})
	}

	// --work: ask Cloud for the trace's work. Cloud computes it on request,
	// which takes seconds for a large trace, so a trace frontend gets it
	// beside the fetch: the pre-report drain below waits for it, and its
	// final render shows it. The plain, dots and logs frontends print each span
	// as the stream reaches it, so they get the work before the spans. A
	// failure fails the command.
	if o.work {
		fetchWork := func() error {
			w, err := fetchTraceWork(ctx, statsClient.Load(), traceID)
			if err != nil {
				return fmt.Errorf("work of trace %s: %w", traceID, err)
			}
			work.Store(w)
			if wf, ok := Frontend.(idtui.WorkFrontend); ok {
				wf.SetTraceWork(w)
			}
			return nil
		}
		if tf != nil {
			logFg.Go(fetchWork)
		} else if err := fetchWork(); err != nil {
			return cleanup, err
		}
	}

	// Fetch spans incrementally, mirroring the Cloud web UI: stream the
	// priority (root) spans first, then fetch a span's children on demand
	// when the user expands it, and its logs when they're shown. The
	// loader uses the outer ctx so lazy fetches keep working while the
	// TUI is interactive (-E).
	//
	// ...unless the whole tree is going to be shown and expanded anyway
	// (--debug, --expand, or a verbosity that expands completed spans), or
	// the frontend can't expand lazily at all (plain/dots/logs): then
	// fetch the entire trace up front. Incremental loading only pays off
	// when most of the tree stays collapsed; once everything expands it
	// just leaves spans unfetched (report mode renders once, with no lazy
	// expand) or costs a round-trip per expand. This mirrors IsExpanded's
	// own always-expand gate (dagql/dagui/types.go).
	full := tf == nil || opts.Debug || opts.ExpandCompleted ||
		opts.Verbosity >= dagui.ExpandCompletedVerbosity
	if full {
		if err := source.FetchTrace(ctx, traceID, loader.sink()); err != nil {
			return cleanup, fmt.Errorf("fetch trace %s: %w", traceID, err)
		}
	} else {
		tf.SetLogProvider(func(id dagui.SpanID, descendants bool) {
			loader.fetchLogs(&logFg, id, descendants)
		})
		setLogCache(tf, dagui.TraceID{}, loader, source, traceID)
		tf.SetSpanProvider(loader.listen)
		tf.SetSupportProvider(loader.fetchSupport)

		// Initial load: the trace's priority spans. For a small enough
		// trace the server returns the whole thing here; for a large one
		// it returns just the priority set and marks it partial, leaving
		// deeper spans to be fetched lazily on expand (or by --span
		// below).
		if err := loader.loadInitial(ctx); err != nil {
			return cleanup, fmt.Errorf("stream trace: %w", err)
		}
	}

	// --span/--check/--test: fetch the target span's subtree and zoom the
	// view to it, mirroring the web UI's ?span= deep link. --check/--test
	// resolve a name against the spans loaded so far -- checks and tests
	// are priority spans, so they're present without the whole trace.
	var target dagui.SpanID
	var descendants bool
	if tf != nil && sel.isSet() {
		var err error
		target, descendants, err = resolveTraceTarget(tf, sel, traceID)
		if err != nil {
			return cleanup, err
		}
		loader.listen(target)
		// Request the zoom target's logs with the resolved roll-up
		// decision BEFORE zooming: setExpanded's lazy request would
		// otherwise latch a descendants=false fetch for a passing/non-leaf
		// test (losing the rolled-up subtree logs the zoomed report
		// renders), or skip a not-yet-loaded --span target entirely, with
		// no later request in report mode.
		tf.RequestZoomLogs(target, descendants)
		tf.ZoomToSpan(target)
	}

	// --log (runTraceView only asks for it with a live frontend): page the
	// selected span's full logs, or the whole trace's.
	if o.log {
		if err := openTraceLogPager(ctx, tf, source, traceID, sel, target, descendants, &streamFg); err != nil {
			return cleanup, err
		}
	}

	// Fetch the subtrees of surfaced failed checks so their cause and
	// logs are loaded for the report's inline detail. A failed check's
	// cause is often a deep descendant the priority window doesn't
	// include (e.g. the withExec a check links to), so neither the
	// initial load nor the link CTE reaches it. Bounded to the failed
	// leaf checks -- unlike the web UI, which keeps fetching until the
	// whole trace is loaded.
	if tf != nil {
		loader.listenAll(tf.SurfacedFailedCheckSpans())
	}

	// Drain the span fetches (--span + failed-check subtrees) before
	// surfacing logs, so the newly-loaded cause spans are present when
	// the frontend picks its failures and requests their logs. A failed
	// backfill fails the command rather than rendering a silently
	// incomplete report.
	if err := loader.wait(); err != nil {
		return cleanup, fmt.Errorf("stream trace: %w", err)
	}

	// Fetch the spans the rows' time breakdowns draw on that the load left
	// out, such as what a row waited on, and in turn theirs, so a row that
	// waited reads as waiting rather than as working the whole time. Report
	// mode renders once, so drain them first. Each round loads what the last
	// one named: the next hop of a wait chain, or its next ancestor.
	if tf != nil && !full {
		for range breakdownFetchRounds {
			if !tf.RequestBreakdownSpans() {
				break
			}
			if err := loader.wait(); err != nil {
				return cleanup, fmt.Errorf("stream trace: %w", err)
			}
		}
	}

	// Now that the priority spans (and surfaced failures' subtrees) are
	// loaded, ask the frontend to surface its failures and request their
	// logs. This matters most for non-interactive 'report' mode, which
	// renders only once: we trigger the requests here, then drain them
	// below, so the single final render includes the failure detail.
	if tf != nil {
		tf.RequestSurfacedLogs()
	}

	// Drain the eager log fetches, so the final report isn't missing
	// detail it surfaced -- a failed fetch fails the command instead of
	// exiting 0 with the detail quietly absent. In interactive (-E) mode
	// further expands keep fetching on the outer ctx after this returns.
	if err := logFg.Wait(); err != nil {
		return cleanup, fmt.Errorf("stream trace: %w", err)
	}

	// Let the console block on in-flight lazy fetches so a single HTTP
	// request reflects a zoom/expand's results instead of returning
	// before the network round-trip lands. Errors are ignored here:
	// lazy-expand failures already warn, and only the pre-report drains
	// above turn them into a command failure.
	if tf != nil {
		tf.SetFetchWaiter(func() {
			_ = loader.wait()
			_ = logFg.Wait()
		})
	}

	return cleanup, nil
}

// fetchTraceWork asks Dagger Cloud for the trace's work, through the client
// that read the trace, or a new one when the trace came from the engine.
func fetchTraceWork(ctx context.Context, client *cloud.OTLPClient, traceID string) (*cloud.TraceWork, error) {
	if client == nil {
		cloudAuth, err := auth.GetCloudAuth(ctx)
		if err != nil {
			return nil, fmt.Errorf("cloud auth: %w", err)
		}
		if client, err = cloud.NewOTLPClient(ctx, cloudAuth); err != nil {
			return nil, fmt.Errorf("cloud client: %w", err)
		}
	}
	return client.FetchWork(ctx, traceID)
}

// openTraceLogPager opens the frontend's pager on target's full logs, or on
// the whole trace's when no span was selected, streaming them on fg.
func openTraceLogPager(ctx context.Context, tf idtui.TraceFrontend, source tracesource.Source, traceID string, sel spanSelector, target dagui.SpanID, descendants bool, fg *fetchGroup) error {
	if !target.IsValid() {
		root, _, err := sel.resolveSpan(ctx, source, traceID)
		if err != nil {
			return err
		}
		if target, err = parseSpanID(root); err != nil {
			return err
		}
		descendants = true
	}
	w := tf.OpenLogStream(target, sel.title(traceID))
	fg.Go(func() error {
		_, err := streamTraceLogText(ctx, source, traceID, target.String(), descendants, func(body string) error {
			_, err := io.WriteString(w, body)
			return err
		})
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(w, "\nError: cannot stream the logs: %v\n", err)
		}
		return nil
	})
	return nil
}

// resolveTraceTarget turns a --span/--check/--test selection into the span to
// zoom to, plus whether the zoomed report rolls up its descendants' logs. A
// raw --span needs no lookup and stands alone (just that span, which may not
// be loaded yet); --check/--test resolve by name against the loaded trace and
// roll up their subtree.
func resolveTraceTarget(tf idtui.TraceFrontend, sel spanSelector, traceID string) (dagui.SpanID, bool, error) {
	if sel.span != "" {
		id, err := parseSpanID(sel.span)
		return id, sel.descendants, err
	}
	id, found := tf.ResolveSpanTarget(sel.check, sel.test)
	if !found {
		if sel.check != "" {
			return dagui.SpanID{}, false, fmt.Errorf("no check named %q in trace %s", sel.check, traceID)
		}
		return dagui.SpanID{}, false, fmt.Errorf("no test named %q in trace %s", sel.test, traceID)
	}
	return id, true, nil
}

// setTraceCIContext fetches the trace's source commit / CI change and feeds it
// to the frontend so the report can suggest commit-scoped re-run commands
// ('dagger cloud rerun').
//
// Best-effort, and the one org-scoped call left in this command: the metadata
// query is GraphQL and takes an org, so it only runs when one is at hand --
// --org, or the login's default org -- and a missing org, a frontend that
// doesn't accept CI context, or a failed/empty query all just mean the report
// falls back to a local 'dagger check' suggestion. It never gates the trace
// itself, which the OTLP fetch pulls by ID alone.
func setTraceCIContext(ctx context.Context, tf idtui.TraceFrontend, cloudAuth *auth.Cloud, traceID string) {
	if tf == nil {
		return
	}
	client, err := cloud.NewClient(ctx, cloudAuth)
	if err != nil {
		slog.Debug("skipping re-run suggestions", "err", err)
		return
	}
	orgID, err := resolveOrgID(ctx, client, cloudAuth)
	if err != nil {
		slog.Debug("skipping re-run suggestions", "err", err)
		return
	}
	meta, err := client.TraceMetadata(ctx, orgID, traceID)
	if err != nil {
		slog.Warn("failed to fetch trace metadata for re-run suggestions", "err", err)
		return
	}
	if meta == nil {
		return
	}
	var commit string
	var isNativeCI bool
	if meta.Git != nil {
		commit = meta.Git.Ref
	}
	if meta.CI != nil {
		isNativeCI = meta.CI.IsNativeCI
		if commit == "" && meta.CI.Change != nil {
			commit = meta.CI.Change.HeadSHA
		}
	}
	tf.SetCIContext(commit, isNativeCI)
}

// resolveOrgID picks the org for Cloud's org-scoped GraphQL calls: --org,
// else the login's current org.
func resolveOrgID(ctx context.Context, client *cloud.Client, cloudAuth *auth.Cloud) (string, error) {
	orgName := cloudOrgFlag
	if orgName != "" {
		// Resolve org name to ID via GraphQL
		org, err := client.OrgByName(ctx, orgName)
		if err != nil {
			return "", fmt.Errorf("resolve org %q: %w", orgName, err)
		}
		return org.ID, nil
	}

	// Fall back to current org from auth
	if cloudAuth != nil && cloudAuth.Org != nil && cloudAuth.Org.ID != "" {
		return cloudAuth.Org.ID, nil
	}

	return "", fmt.Errorf("no org specified; use --org or run 'dagger login' to set a default org")
}

// breakdownFetchRounds bounds the rounds of fetching spans for the rows' time
// breakdowns. A span fetched by ID comes without its ancestors, so each hop
// of a wait chain costs a round for the operation waited on and one for each
// of its ancestors up to one the view draws: a chain of six lazy steps forced
// across two modules took 18. dagui resolves a chain at most 8 hops deep.
const breakdownFetchRounds = 32

// fetchGroup tracks in-flight background fetches. Unlike errgroup.Group /
// sync.WaitGroup it tolerates Go racing Wait -- the TUI event loop spawns
// fetches (expand, surfaced failures) while the run goroutine drains them,
// which for a WaitGroup is documented misuse (Add concurrent with Wait when
// the counter may be zero) -- and it collects every error rather than just
// the first. Context cancellation (the user interrupting) is not treated as
// a fetch failure.
type fetchGroup struct {
	mu   sync.Mutex
	n    int
	done chan struct{} // non-nil while n > 0; closed when n hits 0
	errs []error
}

func (g *fetchGroup) Go(f func() error) {
	g.mu.Lock()
	g.n++
	if g.done == nil {
		g.done = make(chan struct{})
	}
	g.mu.Unlock()
	go func() {
		err := f()
		g.mu.Lock()
		if err != nil && !errors.Is(err, context.Canceled) {
			g.errs = append(g.errs, err)
		}
		g.n--
		if g.n == 0 {
			close(g.done)
			g.done = nil
		}
		g.mu.Unlock()
	}()
}

// Wait blocks until no fetches are in flight and returns the errors collected
// so far. Fetches started after Wait observes an idle group are not waited
// for; callers drain at known quiesce points.
func (g *fetchGroup) Wait() error {
	for {
		g.mu.Lock()
		if g.n == 0 {
			err := errors.Join(g.errs...)
			g.mu.Unlock()
			return err
		}
		done := g.done
		g.mu.Unlock()
		<-done
	}
}

// traceLoader fetches a trace's spans and logs from Dagger Cloud's OTLP
// stream endpoints, incrementally, mirroring the Cloud web UI: it streams the
// priority (root) spans first, then backfills a span's children on demand when
// the user expands it, and a span's logs when they're shown. Spans reach the
// frontend through a TraceImporter (which applies the "degrade, never panic"
// guards and seals whatever the capture left running), with the
// dagger.io/ui.* attributes Cloud's dagui view stamps on them carrying the
// child count and has-logs flag the lazy-expand affordance needs.
type traceLoader struct {
	ctx     context.Context
	client  tracesource.Source
	traceID string

	// importer folds spans and logs into the frontend's exporters. The
	// imported trace is the whole session, so its root stays a real root.
	importer *enginetel.TraceImporter

	mu sync.Mutex
	// filter holds the spans whose subtrees have been requested (or whose
	// children arrived with the initial load), so each is fetched once.
	filter map[dagui.SpanID]bool
	// spanUpdateTime is the newest Cloud-side update time seen, sent back as
	// the `before` bound of a backfill so it's bounded rather than live.
	spanUpdateTime *time.Time
	// partial is whether the initial load was priority-only, i.e. whether
	// there is anything left to backfill; when the whole trace came down
	// expanding is purely local.
	partial       bool
	initialLoaded bool
	pending       []dagui.SpanID
	primarySet    bool

	// support holds the spans fetched (or deferred) for the frontend's time
	// breakdowns, so each is fetched once; pendingSupport the ones asked for
	// before the initial load decided whether anything is left to fetch.
	support        map[dagui.SpanID]bool
	pendingSupport []dagui.SpanID

	// logReq dedups per-span log fetches across the log provider and the
	// zoom request: the fetch that owns each span's records (see fullTree).
	logReq    map[string]uint64
	logFetchN uint64
	logSem    chan struct{}
	// logGen counts the frontend's releases (forgetLogs); logReleased maps
	// each span it dropped while fetches were in flight to the release that
	// dropped it, so a fetch that started before imports nothing more for
	// it. logInflight counts the fetches in flight.
	logGen      uint64
	logReleased map[string]uint64
	logInflight int

	// fullTree is set when the whole span tree is loaded (a restored
	// session's history): a roll-up imports its descendants' records of
	// every class under their own span IDs, so the frontend routes each to
	// its span and a prefixed copy to the roll-up, as in a live run. The
	// spans whose records a fetch imports are owned by it, so their own
	// later requests, or overlapping roll-ups, import nothing twice.
	fullTree bool

	// keepPrimary leaves the frontend's primary span alone instead of
	// pointing it at the imported trace's root, for a restore whose live
	// session root stays primary.
	keepPrimary bool
	// ownLogsOnly fetches only a roll-up span's own logs, not its
	// subtree's: the subtree's output loads as its spans are expanded and
	// shown, for a view that must not pull a whole trace's output just by
	// rendering its roll-ups.
	ownLogsOnly bool
	// importedOnly makes listen fetch only the children of spans this
	// loader imported (imported), for a frontend that also holds spans of
	// another trace -- a resumed session's own live spans -- whose children
	// the source does not have.
	importedOnly bool
	imported     map[dagui.SpanID]bool

	// background backfills (lazy child loads) run on the command's ctx so
	// they keep working while the TUI is interactive (-E).
	sem chan struct{}
	fg  fetchGroup
}

func newTraceLoader(ctx context.Context, client tracesource.Source, traceID string) *traceLoader {
	return newTraceLoaderFor(ctx, client, traceID, Frontend)
}

// newTraceLoaderFor is newTraceLoader importing into fe.
func newTraceLoaderFor(ctx context.Context, client tracesource.Source, traceID string, fe idtui.Frontend) *traceLoader {
	importer := enginetel.NewTraceImporter(enginetel.TraceImportSinks{
		Spans:   fe.SpanExporter(),
		Logs:    fe.LogExporter(),
		Metrics: fe.MetricExporter(),
	})
	// This trace is the whole session: its root is the primary span, not a
	// second root to render through.
	importer.KeepRoots = true
	return &traceLoader{
		ctx:         ctx,
		client:      client,
		traceID:     traceID,
		importer:    importer,
		filter:      map[dagui.SpanID]bool{{}: true}, // subscribe to roots first
		support:     map[dagui.SpanID]bool{},
		logReq:      map[string]uint64{},
		logSem:      make(chan struct{}, 8),
		logReleased: map[string]uint64{},
		imported:    map[dagui.SpanID]bool{},
		sem:         make(chan struct{}, 8),
	}
}

// sink is the loader as a whole-trace import sink, for the full fetch: spans
// pass through ingest (which zooms to the root as it arrives), and logs,
// metrics and the seal go straight to the importer.
func (l *traceLoader) sink() cloud.TraceImportSink {
	return loaderSink{l}
}

type loaderSink struct{ *traceLoader }

func (s loaderSink) ImportSpans(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) error {
	return s.ingest(ctx, req)
}

func (s loaderSink) ImportLogs(ctx context.Context, req *collogspb.ExportLogsServiceRequest) error {
	return s.importer.ImportLogs(ctx, req)
}

func (s loaderSink) ImportMetrics(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) error {
	return s.importer.ImportMetrics(ctx, req)
}

func (s loaderSink) Seal(ctx context.Context) error {
	return s.seal(ctx)
}

func (l *traceLoader) seal(ctx context.Context) error {
	// A sealed archive knows when its capture ended; other sources infer it.
	if source, ok := l.client.(interface{ SealTime() time.Time }); ok && !source.SealTime().IsZero() {
		return l.importer.SealAt(ctx, source.SealTime())
	}
	return l.importer.Seal(ctx)
}

// loadInitial streams the trace's priority (root) spans and blocks until the
// stream completes. For a completed trace this returns once everything the
// server sends for the priority set is in; deeper spans (if the trace is
// marked partial) are fetched lazily afterward.
func (l *traceLoader) loadInitial(ctx context.Context) error {
	if err := l.client.FetchSpans(ctx, l.traceID, cloud.SpanSelection{
		Incremental: true,
		DagUIView:   true,
	}, l.ingest); err != nil {
		return err
	}
	// The stream ended, so the trace is over: whatever it shows still
	// running never ended.
	if err := l.seal(ctx); err != nil {
		return fmt.Errorf("seal trace: %w", err)
	}
	// Partial is now known; fire the listens that arrived mid-load.
	l.mu.Lock()
	l.initialLoaded = true
	pending := l.pending
	l.pending = nil
	pendingSupport := l.pendingSupport
	l.pendingSupport = nil
	l.mu.Unlock()
	l.listenAll(pending)
	l.fetchSupport(pendingSupport)
	return nil
}

// abandonInitial ends an initial load that failed for good: the view is taken
// as partial, so a later expand still fetches, and the listens parked behind
// the load are fired.
func (l *traceLoader) abandonInitial() {
	l.mu.Lock()
	if l.initialLoaded {
		l.mu.Unlock()
		return
	}
	l.initialLoaded = true
	l.partial = true
	pending := l.pending
	l.pending = nil
	pendingSupport := l.pendingSupport
	l.pendingSupport = nil
	l.mu.Unlock()
	l.listenAll(pending)
	l.fetchSupport(pendingSupport)
}

// loadWholeTree switches a conversation-only view to the whole trace, whose
// spans are being imported after all (an in-session backfill): a roll-up's
// logs are its subtree's again, imported under their own spans. A roll-up
// whose own logs were already fetched keeps just those until the frontend
// lets go of them.
func (l *traceLoader) loadWholeTree() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fullTree = true
	l.ownLogsOnly = false
}

// treeLoaded marks every span of the trace loaded, so expanding a span is
// local from here on.
func (l *traceLoader) treeLoaded() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.partial = false
}

// listen fetches a span's children on demand, mirroring the web UI's "listen"
// message. It's registered as the frontend's span provider and fired when a
// span is expanded (or zoomed via --span). When the tree is partial it
// backfills the span's historical children (root:false, before the last
// update we saw); when the whole trace is already loaded, expanding is purely
// local and this is a no-op.
func (l *traceLoader) listen(id dagui.SpanID) {
	l.listenAll([]dagui.SpanID{id})
}

// listenAll backfills several spans' subtrees through one request -- the
// server's listen argument takes a list, so a batch (e.g. the
// surfaced-failure prefetch: each failed check plus its error origins and
// links) costs one round trip instead of one per span.
func (l *traceLoader) listenAll(ids []dagui.SpanID) {
	if l.ctx.Err() != nil {
		return
	}
	l.mu.Lock()
	fetch := make([]string, 0, len(ids))
	for _, id := range ids {
		if !id.IsValid() || l.filter[id] {
			continue
		}
		if l.importedOnly && !l.imported[id] {
			continue
		}
		if !l.initialLoaded {
			// Whether the tree is partial isn't known until the initial
			// stream completes. Deciding "fully loaded, no-op" now would
			// permanently swallow an expand racing the load (the id latches
			// in l.filter), so defer it; loadInitial replays pending listens
			// once partial is known.
			l.pending = append(l.pending, id)
			continue
		}
		l.filter[id] = true
		fetch = append(fetch, id.String())
	}
	partial := l.partial
	before := l.spanUpdateTime
	l.mu.Unlock()

	if !partial || len(fetch) == 0 {
		return
	}

	l.fg.Go(func() error {
		select {
		case l.sem <- struct{}{}:
		case <-l.ctx.Done():
			return l.ctx.Err()
		}
		defer func() { <-l.sem }()
		if err := l.client.FetchSpans(l.ctx, l.traceID, cloud.SpanSelection{
			NoRoot:      true,
			Listen:      fetch,
			Incremental: true,
			Before:      before,
			DagUIView:   true,
		}, l.ingest); err != nil {
			// Warn for interactive mode, where post-drain lazy expands have
			// no one waiting on the error; the pre-report drain also
			// collects it.
			slog.Warn("error backfilling span children", "spans", strings.Join(fetch, ","), "err", err)
			return fmt.Errorf("backfill %d span(s): %w", len(fetch), err)
		}
		// The trace is over (the initial load ended); a backfilled span the
		// capture shows running never ended either.
		if err := l.seal(l.ctx); err != nil {
			return fmt.Errorf("seal backfilled span(s): %w", err)
		}
		return nil
	})
}

// fetchSupport fetches spans the frontend holds only references to that its
// rows' time breakdowns draw on: what a row waited on, which the priority
// window and a listened level leave out. It's registered as the frontend's
// support provider, mirroring the web UI's exact support selection. Without
// them a row that waited reads as working the whole time, which is all a
// failed fetch costs, so a failure is logged rather than failing the command.
func (l *traceLoader) fetchSupport(ids []dagui.SpanID) {
	if l.ctx.Err() != nil || len(ids) == 0 {
		return
	}
	l.mu.Lock()
	var fetch []string
	for _, id := range ids {
		if !id.IsValid() || l.support[id] {
			continue
		}
		if !l.initialLoaded {
			// As listenAll: whether there is anything left to fetch isn't
			// known until the initial stream completes.
			l.pendingSupport = append(l.pendingSupport, id)
			continue
		}
		l.support[id] = true
		fetch = append(fetch, id.String())
	}
	partial := l.partial
	before := l.spanUpdateTime
	l.mu.Unlock()

	if !partial || len(fetch) == 0 {
		return
	}

	l.fg.Go(func() error {
		select {
		case l.sem <- struct{}{}:
		case <-l.ctx.Done():
			return nil
		}
		defer func() { <-l.sem }()
		for len(fetch) > 0 {
			chunk := fetch[:min(len(fetch), archive.MaxListenSpans)]
			fetch = fetch[len(chunk):]
			if err := l.client.FetchSpans(l.ctx, l.traceID, cloud.SpanSelection{
				NoRoot:      true,
				Exact:       chunk,
				Incremental: true,
				Before:      before,
				DagUIView:   true,
			}, l.ingest); err != nil {
				if l.ctx.Err() == nil {
					slog.Warn("error fetching spans for time breakdowns", "spans", len(chunk), "err", err)
				}
				return nil
			}
		}
		// The trace is over (the initial load ended); a fetched span the
		// capture shows running never ended either.
		if err := l.seal(l.ctx); err != nil && l.ctx.Err() == nil {
			slog.Warn("error sealing spans fetched for time breakdowns", "err", err)
		}
		return nil
	})
}

// fetchLogs fetches one span's logs, once, on the given fetch group. It's the
// frontend's log provider: fired lazily when the user expands a span, and
// eagerly for the failed spans it surfaces. descendants mirrors the span's
// RollUpLogs -- a check or test whose real output lives in a sub-operation
// rolls that up; everything else shows just its own logs.
func (l *traceLoader) fetchLogs(fg *fetchGroup, id dagui.SpanID, descendants bool) {
	if l.ctx.Err() != nil {
		return
	}
	spanHex := id.String()
	l.mu.Lock()
	if l.ownLogsOnly {
		descendants = false
	}
	if !id.IsValid() || l.logReq[spanHex] != 0 {
		l.mu.Unlock()
		return
	}
	l.logFetchN++
	fetch := l.logFetchN
	l.logReq[spanHex] = fetch
	start := l.logGen
	l.logInflight++
	// Without the whole tree, a rolled-up span's descendants aren't loaded
	// (the priority window doesn't include them), so their records would
	// route to orphan buffers nothing renders: re-key them to the span.
	rekey := descendants && !l.fullTree
	l.mu.Unlock()
	fg.Go(func() error {
		defer l.endLogFetch()
		select {
		case l.logSem <- struct{}{}:
		case <-l.ctx.Done():
			return l.ctx.Err()
		}
		defer func() { <-l.logSem }()
		sel := cloud.LogSelection{SpanID: spanHex, Descendants: descendants}
		if rekey {
			// Ask for text output only -- the semantic records riding the
			// log channel (span names, progress, agent state) are per-span
			// facts that must not be re-attributed -- and attribute it to
			// the span we fetched it for, like the summary's flat roll-up,
			// so e.g. a failed test shows its sub-operation's output.
			sel.Records = cloud.LogRecordsLogs
		}
		// A transient failure before anything was imported is retried, as
		// the bulk history import does; a retry after a partial import
		// would import its records twice.
		imported := false
		var err error
		for attempt := 0; ; attempt++ {
			err = l.client.FetchLogs(l.ctx, l.traceID, sel, func(ctx context.Context, req *collogspb.ExportLogsServiceRequest) error {
				imported = true
				switch {
				case rekey:
					l.dropReleasedLogs(req, id, start)
					rekeyLogRecords(req, id)
				case descendants:
					l.dropReleasedLogs(req, dagui.SpanID{}, start)
					l.claimLogRecords(req, fetch)
				default:
					l.dropReleasedLogs(req, dagui.SpanID{}, start)
				}
				return l.importer.ImportLogs(ctx, req)
			})
			if err == nil || imported || attempt >= 2 || l.ctx.Err() != nil || !errors.Is(err, archive.ErrTransient) {
				break
			}
			select {
			case <-l.ctx.Done():
			case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
			}
		}
		if err != nil {
			if !imported {
				// Nothing landed, so nothing this fetch owns may block a
				// later request or an enclosing roll-up from fetching it.
				l.releaseLogs(fetch)
			}
			if l.ctx.Err() != nil {
				// Exiting: not a failure worth reporting.
				return l.ctx.Err()
			}
			// Warn for interactive mode, where post-drain lazy expands have
			// no one waiting on the error; the pre-report drain also
			// collects it, failing the command rather than rendering a
			// silently incomplete report.
			slog.Warn("error streaming span logs", "span", spanHex, "err", err)
			return fmt.Errorf("stream span %s logs: %w", spanHex, err)
		}
		if !rekey {
			// Every record class came with the records: call payloads too.
			return nil
		}
		// The text-only class above left out the subtree's call payloads,
		// which the loaded spans beneath the roll-up (its listened children)
		// need to render their calls. Payloads are keyed by digest, not
		// span, so they land as-is: no re-keying, no orphaning.
		if err := l.client.FetchLogs(l.ctx, l.traceID, cloud.LogSelection{
			SpanID:      spanHex,
			Descendants: true,
			Records:     cloud.LogRecordsCallPayloads,
		}, l.importer.ImportLogs); err != nil {
			if l.ctx.Err() != nil {
				return l.ctx.Err()
			}
			slog.Warn("error streaming span call payloads", "span", spanHex, "err", err)
			return fmt.Errorf("stream span %s call payloads: %w", spanHex, err)
		}
		return nil
	})
}

// releaseLogs forgets the spans a fetch owns, so they can be fetched again.
func (l *traceLoader) releaseLogs(fetch uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for span, owner := range l.logReq {
		if owner == fetch {
			delete(l.logReq, span)
		}
	}
}

// setLogCache lets the frontend let go of the logs loader fetched for it
// (traceID as in idtui.LogCacheFrontend), and search the source for what it
// does not hold when the source can: an engine store can, Cloud cannot, so
// a search of a Cloud trace covers what is loaded.
func setLogCache(fe any, traceID dagui.TraceID, loader *traceLoader, source any, traceHex string) {
	cf, ok := fe.(idtui.LogCacheFrontend)
	if !ok {
		return
	}
	cf.SetLogRelease(traceID, loader.forgetLogs)
	if searcher, ok := source.(tracesource.LogSearcher); ok {
		cf.SetLogSearch(traceID, logSearchFunc(func(ctx context.Context, search archive.LogSearch) (archive.LogSearchResult, error) {
			return searcher.SearchLogs(ctx, traceHex, search)
		}))
	}
}

// forgetLogs is the frontend letting go of logs it no longer shows
// (idtui.LogCacheFrontend.SetLogRelease): the spans it dropped are fetched
// again on their next request, and the fetches in flight import nothing
// more for them. Fetches are one-shot, so there is nothing to unsubscribe.
// It runs on the frontend's event loop, so it only takes the lock.
func (l *traceLoader) forgetLogs(r idtui.LogRelease) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(r.Dropped) == 0 {
		return
	}
	l.logGen++
	for _, id := range r.Dropped {
		spanHex := id.String()
		delete(l.logReq, spanHex)
		if l.logInflight > 0 {
			l.logReleased[spanHex] = l.logGen
		}
	}
}

// endLogFetch ends a fetch; once none is in flight, the spans released
// during them no longer matter.
func (l *traceLoader) endLogFetch() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logInflight--; l.logInflight == 0 {
		clear(l.logReleased)
	}
}

// dropReleasedLogs drops the records of the spans the frontend dropped since
// a fetch started (at release generation start); with a target, the records
// are all its, re-keyed onto it.
func (l *traceLoader) dropReleasedLogs(req *collogspb.ExportLogsServiceRequest, target dagui.SpanID, start uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.logReleased) == 0 {
		return
	}
	for _, rl := range req.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			sl.LogRecords = slices.DeleteFunc(sl.LogRecords, func(record *logspb.LogRecord) bool {
				id := target
				if !id.IsValid() {
					copy(id.SpanID[:], record.GetSpanId())
				}
				return l.logReleased[id.String()] > start
			})
		}
	}
}

// claimLogRecords drops the records of spans another fetch owns (a span's own
// fetch, or an overlapping roll-up), and makes fetch the owner of the rest, so
// each span's records are imported once however its fetches overlap, and an
// owned span's own later request is a no-op.
func (l *traceLoader) claimLogRecords(req *collogspb.ExportLogsServiceRequest, fetch uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, rl := range req.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			kept := sl.LogRecords[:0]
			for _, record := range sl.GetLogRecords() {
				var id dagui.SpanID
				copy(id.SpanID[:], record.GetSpanId())
				if id.IsValid() {
					spanHex := id.String()
					if owner := l.logReq[spanHex]; owner != 0 && owner != fetch {
						continue
					}
					l.logReq[spanHex] = fetch
				}
				kept = append(kept, record)
			}
			sl.LogRecords = kept
		}
	}
}

// rekeyLogRecords attributes every record in req to id.
func rekeyLogRecords(req *collogspb.ExportLogsServiceRequest, id dagui.SpanID) {
	for _, rl := range req.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			for _, record := range sl.GetLogRecords() {
				record.SpanId = id.SpanID[:]
			}
		}
	}
}

// wait blocks for the in-flight backfills to finish. Used by report mode to
// ensure --span / surfaced-failure fetches land before the single final
// render.
func (l *traceLoader) wait() error {
	return l.fg.Wait()
}

// ingest folds a batch of spans into the frontend and updates the loader's
// incremental-fetch bookkeeping from the dagger.io/ui.* attributes Cloud's
// dagui view stamps on them (partial flag, latest update time), zooming the
// frontend to the root as soon as it arrives so the interactive view is
// scoped while the rest of a large trace is still streaming. The first
// parentless span is the root; a capture can hold more than one (a trace
// whose real root never reached Cloud).
func (l *traceLoader) ingest(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) error {
	l.mu.Lock()
	var primary dagui.SpanID
	for _, rs := range req.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			for _, span := range ss.GetSpans() {
				if l.importedOnly {
					var id dagui.SpanID
					copy(id.SpanID[:], span.GetSpanId())
					l.imported[id] = true
				}
				partial, updated := traceViewAttrs(span)
				if partial {
					l.partial = true
				}
				if updated > 0 {
					t := time.Unix(0, updated)
					if l.spanUpdateTime == nil || t.After(*l.spanUpdateTime) {
						l.spanUpdateTime = &t
					}
				}
				if len(span.GetParentSpanId()) == 0 && !l.primarySet {
					var id dagui.SpanID
					copy(id.SpanID[:], span.GetSpanId())
					if id.IsValid() {
						primary = id
						l.primarySet = true
						l.filter[id] = true
					}
				}
			}
		}
	}
	l.mu.Unlock()

	if primary.IsValid() && !l.keepPrimary {
		Frontend.SetPrimary(primary)
	}
	return l.importer.ImportSpans(ctx, req)
}

// traceViewAttrs reads the loader's bookkeeping off a span from Cloud's dagui
// view: whether it came from a partial (priority-only) selection, and its
// Cloud-side update time in Unix nanoseconds (0 when absent).
func traceViewAttrs(span *tracepb.Span) (partial bool, updatedUnixNano int64) {
	for _, attr := range span.GetAttributes() {
		switch attr.GetKey() {
		case telemetryattrs.UIPartialAttr:
			partial = attr.GetValue().GetBoolValue()
		case telemetryattrs.UIUpdateTimeUnixNanoAttr:
			updatedUnixNano = anyValueInt(attr.GetValue())
		}
	}
	return partial, updatedUnixNano
}

// anyValueInt reads an integer attribute, tolerating the encodings a
// timestamp survives a round trip in.
func anyValueInt(v *commonpb.AnyValue) int64 {
	switch val := v.GetValue().(type) {
	case *commonpb.AnyValue_IntValue:
		return val.IntValue
	case *commonpb.AnyValue_DoubleValue:
		return int64(val.DoubleValue)
	case *commonpb.AnyValue_StringValue:
		n, _ := strconv.ParseInt(val.StringValue, 10, 64)
		return n
	}
	return 0
}
