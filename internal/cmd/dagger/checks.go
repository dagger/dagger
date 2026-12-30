package daggercmd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"dagger.io/dagger/core"

	"github.com/spf13/cobra"

	"dagger.io/dagger"
	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/slog"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/trace"
)

var (
	checksListMode  bool
	checksFailFast  bool
	checksGenerated bool
	checksSkip      []string
	checksScaleOut  bool
	checksParallel  int
)

// checksParallelEnv sets the default for 'dagger check --parallel'.
const checksParallelEnv = "DAGGER_CHECK_PARALLEL"

func init() {
	registerCommandArtifactFlags(checksCmd)
	registerAffectedFlags(checksCmd)
	checksCmd.Flags().BoolVarP(&checksListMode, "list", "l", false, "List available checks")
	checksCmd.Flags().BoolVar(&checksFailFast, "fail-fast", false, "Cancel remaining checks on first failure")
	checksCmd.Flags().BoolVar(&checksGenerated, "generated", true, "Include staleness checks for 'dagger generate'")
	checksCmd.Flags().StringArrayVar(&checksSkip, "skip", nil, "Exclude checks that match this `selector`")
	checksCmd.Flags().BoolVar(&checksScaleOut, "scale-out", false, "Enable scale-out to cloud engines for each check executed")
	checksCmd.Flags().Lookup("scale-out").Hidden = true
	checksCmd.Flags().IntVarP(&checksParallel, "parallel", "j", 0, "Run at most this many checks at once; 0 means no limit. Defaults to $"+checksParallelEnv)
}

var checksCmd = &cobra.Command{
	Use:   "check [--fail-fast] [MATRIX | LINK]... [OPTIONS]",
	Short: "Verify your project — tests, linters, type checks, security scans, etc.",
	Args:  cobra.ArbitraryArgs,
	RunE:  runChecksCommand,
}

func runChecksCommand(cmd *cobra.Command, args []string) error {
	if !cmd.Flags().Changed("parallel") {
		if value := os.Getenv(checksParallelEnv); value != "" {
			n, err := strconv.Atoi(value)
			if err != nil {
				return fmt.Errorf("%s: %w", checksParallelEnv, err)
			}
			checksParallel = n
		}
	}
	if err := validateParallel(checksParallel); err != nil {
		return err
	}
	affected, err := affectedModeOf(cmd)
	if err != nil {
		return err
	}
	params, err := checksClientParams(args)
	if err != nil {
		return err
	}
	return withArtifactEngine(
		cmd.Context(),
		params,
		func(ctx context.Context, engineClient *client.Client) error {
			dag := engineClient.Dagger()
			ws := core.NewQuery(dag).CurrentWorkspace()
			if affected != affectedNone {
				// What the client ended up with says it, whether the flag or the
				// environment asked for scale-out.
				if engineClient.EnableCloudScaleOut {
					return affectedScaleOutError(affected)
				}
				return runAffectedChecks(ctx, dag, ws, cmd, args, affected)
			}
			artifacts, err := commandArtifactsWithFlags(ctx, dag, ws, cmd, args, false)
			if err != nil {
				return err
			}
			checks, err := commandArtifactTargets(ctx, dag, ws, cmd, artifacts)
			if err != nil {
				return err
			}
			if checksListMode {
				return listArtifactSelection(ctx, dag, checks, cmd)
			}
			if autoApply && engineClient.EnableCloudScaleOut {
				return errAutoApplyScaleOut
			}
			return runChecks(ctx, dag, ws, checks, cmd, args)
		},
	)
}

// errAutoApplyScaleOut refuses to drop the files of checks that run on cloud engines.
var errAutoApplyScaleOut = errors.New("--auto-apply cannot be used with scale-out (--scale-out, or _EXPERIMENTAL_DAGGER_CHECKS_SCALE_OUT in the environment): a check that runs on a cloud engine gives no files to write")

func checksClientParams(args []string) (client.Params, error) {
	return artifactClientParams(client.Params{
		EnableCloudScaleOut:  checksScaleOut,
		SkipWorkspaceModules: true,
		// Send the whole command line, so that Dagger Cloud can identify
		// the run and size its engine.
		ExecCmd: os.Args[1:],
	}, args)
}

// startChecksSpan opens the span a run of checks is reported under. It is the
// primary span: the frontend prints what is written to it, and what is logged
// goes to it.
func startChecksSpan(ctx context.Context) (context.Context, trace.Span) {
	ctx = artifactExecutionContext(ctx)
	ctx, span := Tracer().Start(ctx, "checks", telemetry.Passthrough())
	Frontend.SetPrimary(dagui.SpanID{SpanID: span.SpanContext().SpanID()})
	slog.SetDefault(slog.SpanLogger(ctx, InstrumentationLibrary))
	return ctx, span
}

func runChecks(ctx context.Context, dag *dagger.Client, ws *core.Workspace, checks *core.Artifacts, cmd *cobra.Command, include []string) error {
	ctx, zoomSpan := startChecksSpan(ctx)
	defer zoomSpan.End()
	// We don't actually use the API for rendering results
	// Instead, we rely on telemetry
	// FIXME: this feels a little weird. Can we move the relevant telemetry collection in the API?
	results, err := evaluateArtifacts(ctx, dag, checks, checksFailFast, checksParallel)
	if err != nil {
		return err
	}
	if len(results) == 0 {
		keyed, err := selectsItemKeys(ctx, dag, ws, cmd, include)
		if err != nil {
			return err
		}
		if !keyed {
			types, err := checks.Types(ctx)
			if err != nil {
				return err
			}
			if len(types) > 0 {
				stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary)
				defer stdio.Close()
				if len(include) == 1 {
					fmt.Fprintf(stdio.Stderr, "check %q has no items to check\n", include[0])
				} else {
					fmt.Fprintln(stdio.Stderr, "no items to check")
				}
				return nil
			}
		}
	}
	if err := validateCheckSelection(include, len(results)); err != nil {
		return err
	}
	return finishChecks(ctx, dag, results)
}

// finishChecks applies the changes that the checks gave, if asked to, and fails
// if a check or this step did.
func finishChecks(ctx context.Context, dag *dagger.Client, results []artifactValueResult) error {
	err := errors.Join(artifactResultErrors(results), applyCheckChanges(ctx, dag, results, autoApply))
	if err != nil {
		return idtui.ExitError{OriginalCode: 1, Original: err}
	}
	return nil
}

// applyCheckChanges writes the files that the checks gave, all or none, or says
// that there are some.
func applyCheckChanges(ctx context.Context, dag *dagger.Client, results []artifactValueResult, apply bool) (rerr error) {
	results = slices.DeleteFunc(slices.Clone(results), func(result artifactValueResult) bool { return result.Changes == "" })
	if len(results) == 0 {
		return nil
	}
	stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary)
	defer stdio.Close()
	if !apply {
		fmt.Fprintln(stdio.Stderr, "Some checks gave files to write: pass -y/--auto-apply to write them.")
		return nil
	}
	defer func() {
		if rerr != nil {
			// No check failed on this, so no check shows it.
			rerr = fmt.Errorf("write the files that the checks gave: %w", rerr)
			fmt.Fprintln(stdio.Stderr, rerr)
		}
	}()
	changes := make([]*core.Changeset, 0, len(results))
	for _, result := range results {
		changes = append(changes, core.Ref[*core.Changeset](core.NewQuery(dag), result.Changes))
	}
	changes, err := workspaceRootChanges(ctx, dag, results, changes)
	if err != nil {
		return err
	}
	merged := core.NewQuery(dag).Changeset().WithChangesets(changes, core.ChangesetWithChangesetsOpts{OnConflict: core.ChangesetsMergeConflictFail})
	if _, err := merged.Sync(ctx); err != nil {
		return checkConflictError(ctx, results, changes, err)
	}
	ws := core.NewQuery(dag).CurrentWorkspace()
	applied, err := handleWorkspaceResponseWithDisposition(ctx, dag, ws, ws.WithChanges(merged), changesetDispositionApply, nil)
	if err != nil {
		return err
	}
	if applied {
		fmt.Fprintln(stdio.Stderr, "Wrote the files that the checks gave.")
	}
	return nil
}

// checkConflictError names the files that several checks gave, and these checks.
func checkConflictError(ctx context.Context, results []artifactValueResult, changes []*core.Changeset, conflict error) error {
	givers := map[string][]string{}
	for i, changeset := range changes {
		for _, list := range []func(context.Context) ([]string, error){changeset.AddedPaths, changeset.ModifiedPaths, changeset.RemovedPaths} {
			paths, err := list(ctx)
			if err != nil {
				return conflict
			}
			for _, path := range paths {
				if !strings.HasSuffix(path, "/") {
					givers[path] = append(givers[path], results[i].Artifact.URI)
				}
			}
		}
	}
	var shared []string
	for _, path := range slices.Sorted(maps.Keys(givers)) {
		if len(givers[path]) > 1 {
			shared = append(shared, fmt.Sprintf("%s: %s", path, strings.Join(givers[path], ", ")))
		}
	}
	if len(shared) == 0 {
		return conflict
	}
	return fmt.Errorf("some checks change the same files in different ways, so nothing is written. Files that several checks change:\n%s", strings.Join(shared, "\n"))
}

func validateParallel(n int) error {
	if n < 0 {
		return fmt.Errorf("--parallel must not be negative: %d", n)
	}
	return nil
}

func validateCheckSelection(include []string, selected int) error {
	if selected > 0 {
		return nil
	}
	if len(include) == 0 {
		return fmt.Errorf("no checks selected; use 'dagger check -l' to list available checks")
	}
	if len(include) == 1 {
		return fmt.Errorf("no checks matched pattern %q", include[0])
	}

	patterns := make([]string, 0, len(include))
	for _, pattern := range include {
		patterns = append(patterns, fmt.Sprintf("%q", pattern))
	}
	return fmt.Errorf("no checks matched any of the patterns: %s", strings.Join(patterns, ", "))
}

// selectsItemKeys reports whether an address, a dimension flag or a --skip
// names a collection key, or a skip excludes items only as they are expanded.
func selectsItemKeys(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, addresses []string) (bool, error) {
	picked, err := picksItemKeys(ctx, dag, ws, cmd, addresses)
	if err != nil || picked {
		return picked, err
	}
	var skipped []dagaddress.Pair
	for _, skip := range checksSkip {
		address, err := parseArtifactSelector(skip)
		if err != nil {
			return false, err
		}
		skipped = append(skipped, address.Query...)
	}
	// Only a type key removes schema paths. Other keyed skips, module keys
	// included, exclude items as collections expand (Artifacts.withoutUri).
	return namesKeyOutside(ctx, dag, ws, cmd, addresses, skipped, func(id string) bool {
		return strings.HasPrefix(id, "type:")
	})
}

// picksItemKeys reports whether an address or a dimension flag picks items by a
// collection key.
func picksItemKeys(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, addresses []string) (bool, error) {
	parsed, err := parseArtifactAddresses(addresses)
	if err != nil {
		return false, err
	}
	selected := artifactKeyFlags(cmd)
	for _, address := range parsed {
		selected = append(selected, address.Query...)
	}
	return namesKeyOutside(ctx, dag, ws, cmd, addresses, selected, artifact.IsStaticDimension)
}

// namesKeyOutside reports whether one of the pairs names a key in a dimension
// that within does not accept. A key that doesn't resolve here counts, so the
// run keeps its error.
func namesKeyOutside(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, addresses []string, pairs []dagaddress.Pair, within func(dimension string) bool) (bool, error) {
	pairs = slices.DeleteFunc(pairs, func(pair dagaddress.Pair) bool { return !pair.HasKey })
	if len(pairs) == 0 {
		return false, nil
	}
	parsed, err := parseArtifactAddresses(addresses)
	if err != nil {
		return false, err
	}
	defs, err := artifactDimensions(ctx, dag, ws.Artifacts(core.WorkspaceArtifactsOpts{Include: artifactPaths(parsed, artifactKeyFlags(cmd)...)}))
	if err != nil {
		return false, err
	}
	for _, pair := range pairs {
		id, err := defs.Resolve(pair.Dimension)
		if err != nil || !within(id) {
			return true, nil //nolint:nilerr // an unresolved key leaves the run to report its error
		}
	}
	return false, nil
}
