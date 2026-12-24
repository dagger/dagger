package daggercmd

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine/slog"
	telemetry "github.com/dagger/otel-go"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

// This file is `dagger check` run on only the checks a change affects.
//
// The change is two workspaces: one as it was before the change, one with it.
// The checks of each are planned, and a check is not affected when both sides
// plan it as the same object. The checks that are affected run in the live
// workspace, as `dagger check` runs them.

const (
	uncommittedFlag = "uncommitted"
	sinceFlag       = "since"
	// changedFlag names the flag that says which paths changed.
	changedFlag = "changed"
)

var (
	checksUncommitted bool
	checksSince       string
	checksChanged     []string
)

func registerAffectedFlags(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.BoolVar(&checksUncommitted, uncommittedFlag, false, "Only the checks your uncommitted changes affect")
	flags.StringVar(&checksSince, sinceFlag, "", "Only the checks affected by the changes since the merge base of `REV` and HEAD, and by your uncommitted changes")
	flags.StringArrayVar(&checksChanged, changedFlag, nil, "Only the checks affected by `PATH`, compared with the workspace without it; a directory means everything under it (repeat to name more)")
	cmd.MarkFlagsMutuallyExclusive(uncommittedFlag, sinceFlag, changedFlag)
}

// affectedModeOf is the change the command was asked about, if it was.
func affectedModeOf(cmd *cobra.Command) (affectedMode, error) {
	switch {
	case cmd.Flags().Changed(sinceFlag):
		if strings.TrimSpace(checksSince) == "" {
			return affectedNone, fmt.Errorf("--%s needs a Git revision, such as --%s=main", sinceFlag, sinceFlag)
		}
		return affectedSince, nil
	case cmd.Flags().Changed(changedFlag):
		for _, p := range checksChanged {
			if strings.TrimSpace(p) == "" {
				return affectedNone, fmt.Errorf("--%s needs a path", changedFlag)
			}
		}
		return affectedChanged, nil
	case checksUncommitted:
		return affectedUncommitted, nil
	}
	return affectedNone, nil
}

// affectedScaleOutError is the error of a change asked for with scale-out. With
// it a check's object is made on a cloud engine, so there is nothing here to
// compare.
func affectedScaleOutError(mode affectedMode) error {
	return fmt.Errorf("--%s cannot be used with scale-out (--scale-out, or _EXPERIMENTAL_DAGGER_CHECKS_SCALE_OUT in the environment): a check's object is made on a cloud engine, so there is nothing here to compare", mode)
}

// affectedChange is what the command compares: the workspace before the
// change, with it, and what the change touches.
type affectedChange struct {
	mode          affectedMode
	before, after *core.Workspace
	// files are the paths the change touches, as paths of the workspace. A
	// path that names a directory ends with a slash.
	files []string
	// nothing is set when there is no change to compare: it says so.
	nothing string
	// paths are the paths --changed named, as paths of the workspace.
	paths []string
	// ignored says that an edit to a file Git ignores is no change here: the
	// change is read from a checkout's Git.
	ignored bool
	// everything says that the change is the whole workspace, which every check
	// depends on: there is nothing to plan.
	everything bool
	// askReads says that the checks of the sides are asked what they read. A
	// workspace given by a Git URL is not asked: generation can read its Git
	// metadata, and its sides are copies without it.
	askReads bool
	// liveSides says that the sides are edits of the live workspace, which the
	// session's --env applies to.
	liveSides bool
}

// The names of the spans that time the steps of a comparison. They are hidden
// from the progress output: a trace says by them what each step takes.
const (
	readChangeSpan  = "affected: read the change"
	planBaseSpan    = "affected: plan the base"
	planChangedSpan = "affected: plan the changed workspace"
	compareSpan     = "affected: compare"
	findChecksSpan  = "affected: find the checks to run"
	listSpan        = "affected: list"
	buildSpan       = "affected: plan: build values"
	differenceSpan  = "affected: compare: recipe differences"
	factsSpan       = "affected: compare: read object facts"
)

// affectedStep runs one step of the command under a span of its own.
func affectedStep(ctx context.Context, name string, step func(context.Context) error) (rerr error) {
	ctx, span := Tracer().Start(ctx, name, telemetry.Internal())
	defer telemetry.EndWithCause(span, &rerr)
	return step(ctx)
}

// runAffectedChecks lists or runs the checks the change affects. A failure
// ends the preparation, as for any command, by the error it returns.
//
// The checks are those of the changed side of the change: a listing is of that
// side. The live workspace is where checks run: it is listed whole only when
// every check is to run, and otherwise only the selected checks are looked up
// in it.
func runAffectedChecks(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, args []string, mode affectedMode) error {
	var change *affectedChange
	if err := affectedStep(ctx, readChangeSpan, func(ctx context.Context) error {
		// currentWorkspace makes a new workspace on each call. What is read of
		// it is read of one, so that the reads share what is discovered of it.
		id, err := ws.ID(ctx)
		if err != nil {
			return err
		}
		ws = core.Ref[*core.Workspace](core.NewQuery(dag), id)
		change, err = newAffectedChange(ctx, dag, ws, mode)
		return err
	}); err != nil {
		return err
	}
	if change.nothing != "" {
		if len(args) == 0 && len(artifactKeyFlags(cmd)) == 0 {
			// Nothing is selected by name, so nothing about a selection can be
			// wrong but a --skip that is no address, and there is nothing to
			// list.
			for _, skip := range checksSkip {
				if _, err := parseArtifactSelector(skip); err != nil {
					return err
				}
			}
			finishArtifactPreparation(ctx, nil)
			return reportNothing(ctx, cmd, change.nothing)
		}
		return reportFromLive(ctx, dag, ws, cmd, args, change, "", nil)
	}
	if change.everything {
		return reportFromLive(ctx, dag, ws, cmd, args, change, "depends on "+listPaths(change.paths), nil)
	}

	after, verdicts, notes, err := affectedVerdicts(ctx, dag, cmd, args, change)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		// Without the changed side's checks, the live ones are what there is.
		// What is wrong with a selection is found here again, and is the
		// command's error.
		slog.Debug("could not list the checks with the change", "error", err)
		_, changed, unplanned := sideNames(change)
		return reportFromLive(ctx, dag, ws, cmd, args, change, unplanned(changed), []string{unplannedNote(changed, err)})
	}
	verdicts, swapped, err := swapUnloaded(ctx, dag, ws, cmd, args, after, verdicts)
	if err != nil {
		return err
	}
	if len(verdicts) == 0 {
		return reportWithoutChange(ctx, dag, change.after, after.selection, cmd, args)
	}
	affected := affectedOnly(verdicts)
	preface := affectedPreface(change, len(affected), len(verdicts), notes)
	if checksListMode {
		// Listing ends the preparation, as it does for any listing.
		return affectedStep(ctx, listSpan, func(ctx context.Context) error {
			if absolute, _ := cmd.Flags().GetBool("absolute"); len(affected) > 0 && (absolute || swapped) {
				// An absolute address names its workspace, and the checks of a
				// module the changed side cannot load are not there: both are
				// read from the live workspace.
				selection, err := liveSelection(ctx, dag, ws, cmd, args, affected)
				if err != nil {
					return err
				}
				return listAffected(ctx, dag, cmd, selection, affected, preface)
			}
			return listAffected(ctx, dag, cmd, after.selection, affected, preface)
		})
	}
	if len(affected) == 0 {
		finishArtifactPreparation(ctx, nil)
		return reportNoneAffected(ctx, cmd, change, preface)
	}
	var items []artifactExecutionItem
	if err := affectedStep(ctx, findChecksSpan, func(ctx context.Context) (err error) {
		if len(affected) == len(verdicts) {
			items, err = findAllInLive(ctx, dag, ws, cmd, args, affected)
		} else {
			items, err = findInLive(ctx, dag, ws, cmd, args, affected)
		}
		return err
	}); err != nil {
		return err
	}
	finishArtifactPreparation(ctx, nil)
	return runSelectedChecks(ctx, dag, items, preface)
}

// listLiveChecks lists the checks of the live workspace that the command
// selects. Their objects are not built: the ones that run are built then.
func listLiveChecks(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, args []string) (*core.Artifacts, []artifactExecutionItem, error) {
	artifacts, err := commandArtifactsWithFlags(ctx, dag, ws, cmd, args, false)
	if err != nil {
		return nil, nil, err
	}
	checks, err := commandArtifactTargets(ctx, dag, ws, cmd, artifacts)
	if err != nil {
		return nil, nil, err
	}
	items, err := readKeyedItems(ctx, dag, checks, "typeName directives workspace { id }")
	if err != nil {
		return nil, nil, err
	}
	rankArtifactItems(items)
	return checks, items, nil
}

// reportFromLive is the command when its checks are those of the live
// workspace and none is compared: there is nothing to compare, the change is
// the whole workspace, or the checks of the changed side cannot be listed.
// Unless there is no change, every check is selected, for reason.
func reportFromLive(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, args []string, change *affectedChange, reason string, notes []string) error {
	checks, items, err := listLiveChecks(ctx, dag, ws, cmd, args)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return reportWithoutChange(ctx, dag, ws, checks, cmd, args)
	}
	if change.nothing != "" {
		finishArtifactPreparation(ctx, nil)
		return reportNothing(ctx, cmd, change.nothing)
	}
	verdicts := allAffected(liveChecks(items), reason)
	preface := affectedPreface(change, len(verdicts), len(verdicts), notes)
	if checksListMode {
		return listAffected(ctx, dag, cmd, checks, verdicts, preface)
	}
	finishArtifactPreparation(ctx, nil)
	return runSelectedChecks(ctx, dag, items, preface)
}

// reportWithoutChange is the command when there is nothing to narrow: it
// reports what it reports of the selection without a change.
func reportWithoutChange(ctx context.Context, dag *dagger.Client, ws *core.Workspace, checks *core.Artifacts, cmd *cobra.Command, args []string) error {
	finishArtifactPreparation(ctx, nil)
	if checksListMode {
		return listArtifactSelection(ctx, dag, checks, cmd)
	}
	return runChecks(ctx, dag, ws, checks, cmd, args)
}

// swapUnloaded puts, in place of the check that says the changed side cannot
// load a module, the checks the live workspace has of that module, where it
// loads there: nothing says they are unaffected. swapped is set when it did.
// The live workspace is listed only when there is such a module.
func swapUnloaded(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, args []string, after sideChecks, verdicts []verdict) (_ []verdict, swapped bool, _ error) {
	causes := map[string]string{}
	for _, item := range after.items {
		if item.LoadError != "" {
			causes[item.ModuleName] = item.LoadError
		}
	}
	if len(causes) == 0 {
		return verdicts, false, nil
	}
	_, live, err := listLiveChecks(ctx, dag, ws, cmd, args)
	if err != nil {
		return nil, false, err
	}
	// A module the live workspace cannot load either keeps the check that says
	// so.
	for _, item := range live {
		if item.LoadError != "" {
			delete(causes, item.ModuleName)
		}
	}
	if len(causes) == 0 {
		return verdicts, false, nil
	}
	verdicts = slices.DeleteFunc(verdicts, func(v verdict) bool {
		return v.Item.LoadError != "" && causes[v.Item.ModuleName] != ""
	})
	for _, l := range liveChecks(live) {
		if cause := causes[l.Item.ModuleName]; cause != "" {
			verdicts = append(verdicts, verdict{Item: l.Item, Key: l.Key, Affected: true, Reason: "cannot be compared: " + firstLine(cause)})
		}
	}
	return verdicts, true, nil
}

// affectedOnly are the verdicts of the checks that are affected.
func affectedOnly(verdicts []verdict) []verdict {
	var affected []verdict
	for _, v := range verdicts {
		if v.Affected {
			affected = append(affected, v)
		}
	}
	return affected
}

// affectedPreface is what the command says before the checks it lists or runs.
func affectedPreface(change *affectedChange, affected, total int, notes []string) []string {
	preface := append([]string{summary(affected, total, changeDescription(change.mode, change.files))}, notes...)
	if change.ignored {
		preface = append(preface, "Edits to files Git ignores are not changes here.")
	}
	return preface
}

// reportNoneAffected says that no check is affected.
func reportNoneAffected(ctx context.Context, cmd *cobra.Command, change *affectedChange, preface []string) error {
	// The notes are about the comparison, and hold as much when nothing is
	// affected: what it could not do, and what the change removes.
	lines := append([]string{"No checks are affected by " + changeDescription(change.mode, change.files) + "."}, preface[1:]...)
	if checksListMode {
		_, err := fmt.Fprintln(cmd.ErrOrStderr(), strings.Join(lines, "\n"))
		return err
	}
	return printToChecksSpan(ctx, lines...)
}

// sideNames says what each side of a change is called, and the reason of every
// check when a side cannot be planned at all: nothing can be told apart from it.
func sideNames(change *affectedChange) (base, changed string, unplanned func(side string) string) {
	if change.mode == affectedChanged {
		// A check that cannot be planned without a path depends on it.
		depends := "depends on " + listPaths(change.paths)
		return "workspace without the named paths", "workspace", func(string) string { return depends }
	}
	return "base", "changed workspace", func(side string) string {
		return fmt.Sprintf("the %s could not be planned", side)
	}
}

func unplannedNote(side string, err error) string {
	return fmt.Sprintf("The %s could not be planned, so every check is selected: %s", side, firstLine(err.Error()))
}

// affectedVerdicts plans the two sides of the change, both at once, and says
// what the change does to each check of the changed side. It fails when the
// checks of that side cannot be listed. The notes are lines for the reader
// about what could not be done.
func affectedVerdicts(ctx context.Context, dag *dagger.Client, cmd *cobra.Command, args []string, change *affectedChange) (sideChecks, []verdict, []string, error) {
	// Both sides read the flags that were set, and pflag sorts them on the first
	// read, which writes.
	cmd.Flags().Visit(func(*pflag.Flag) {})
	// The two sides share one limit on the requests that build one check each.
	limit := semaphore.NewWeighted(planConcurrency)
	// Nothing is compared unless both sides are planned, so when one cannot be,
	// the other is not built any further.
	baseCtx, stopBase := context.WithCancel(ctx)
	defer stopBase()
	baseFailed, failBase := context.WithCancel(context.Background())
	defer failBase()
	var before checkPlan
	var beforeErr error
	var base sync.WaitGroup
	base.Go(func() {
		beforeErr = affectedStep(baseCtx, planBaseSpan, func(ctx context.Context) error {
			side, err := listSide(ctx, dag, change.before, cmd, args)
			if err != nil {
				return err
			}
			before, err = buildSide(ctx, dag, side, limit, change.askReads)
			return err
		})
		if beforeErr != nil {
			failBase()
		}
	})
	var after sideChecks
	var afterPlan checkPlan
	err := affectedStep(ctx, planChangedSpan, func(ctx context.Context) (err error) {
		after, err = listSide(ctx, dag, change.after, cmd, args)
		if err != nil {
			return err
		}
		buildCtx, stopBuild := context.WithCancel(ctx)
		defer stopBuild()
		defer context.AfterFunc(baseFailed, stopBuild)()
		afterPlan, err = buildSide(buildCtx, dag, after, limit, change.askReads)
		if baseFailed.Err() != nil {
			// The side's checks are listed, which is all that is used of it.
			return ctx.Err()
		}
		return err
	})
	if err != nil {
		stopBase()
	}
	base.Wait()
	// A command that was canceled has not found a side that cannot be planned.
	if err := cmp.Or(ctx.Err(), err); err != nil {
		return sideChecks{}, nil, nil, err
	}
	var verdicts []verdict
	var notes []string
	_ = affectedStep(ctx, compareSpan, func(ctx context.Context) error {
		verdicts, notes = compareSides(ctx, dag, change, after.checks(), before, beforeErr, afterPlan)
		return nil
	})
	return after, verdicts, notes, nil
}

// compareSides says what the change does to each of the checks of the changed
// side, from what the two sides planned. With no base, because beforeErr says
// it could not be planned, every check is selected.
func compareSides(ctx context.Context, dag *dagger.Client, change *affectedChange, checks []liveCheck, before checkPlan, beforeErr error, after checkPlan) ([]verdict, []string) {
	if beforeErr != nil {
		slog.Debug("could not plan the checks before the change", "error", beforeErr)
		base, _, unplanned := sideNames(change)
		return allAffected(checks, unplanned(base)), []string{unplannedNote(base, beforeErr)}
	}
	onlyAfter := "new check"
	if change.mode == affectedChanged {
		// A check that is not there without a path depends on it.
		onlyAfter = "depends on " + listPaths(change.paths)
	}
	verdicts := decide(checks, before, after, onlyAfter)
	var notes []string
	if change.mode != affectedChanged {
		notAdded(verdicts, before)
		// What the change removes is not among its checks, so it selects
		// nothing: the line is for the reader.
		if removed := removedChecks(before, after, checks); len(removed) > 0 {
			notes = append(notes, removedChecksNote(ctx, dag, before, removed))
		}
	}
	pairs := pendingPairs(verdicts)
	var answers map[handlePair]recipeAnswer
	err := affectedStep(ctx, differenceSpan, func(ctx context.Context) (err error) {
		answers, err = askRecipeDifferences(ctx, dag, pairs)
		return err
	})
	if err != nil {
		// Without the engine's answer, no pair can be said to be the same.
		slog.Debug("could not compare the checks", "error", err)
		for i := range verdicts {
			if verdicts[i].pair != nil {
				verdicts[i].Reason = "cannot be compared"
				verdicts[i].pair = nil
			}
		}
		return verdicts, append(notes, "The checks could not be compared, so those that differ are selected: "+firstLine(err.Error()))
	}
	var facts map[handlePair]objectFacts
	_ = affectedStep(ctx, factsSpan, func(ctx context.Context) error {
		facts = readObjectFacts(ctx, dag, answers)
		return nil
	})
	resolve(verdicts, answers, facts, change.files)
	return verdicts, notes
}

func allAffected(live []liveCheck, reason string) []verdict {
	verdicts := make([]verdict, len(live))
	for i, l := range live {
		verdicts[i] = verdict{Item: l.Item, Key: l.Key, Affected: true, Reason: reason}
	}
	return verdicts
}

// sideChecks are the checks of one side of a change: its selection of them,
// and each by what makes its key.
type sideChecks struct {
	selection *core.Artifacts
	items     []keyedCheck
	// unpicked is, when the selection picks by a collection key, each check at
	// the paths of the picked ones as the side lists it without the pick: its
	// handle, by its key.
	unpicked map[string]string
}

// toBuild is the check as its object is to be built. A check picked by a
// collection key is made in a view of the keys picked, which an edit changes
// whether or not the check reads what was edited. So it is built as the side
// lists it without the pick, where the side has it so. Older modules run the
// checks of a collection as one batch, whose key names none of its keys: a
// batch of the picked ones is built as the batch of all of them, and is
// affected when any of them is.
func (s sideChecks) toBuild(item keyedCheck) keyedCheck {
	if id, ok := s.unpicked[item.key()]; ok {
		item.ID = id
	}
	return item
}

// checks are the side's checks with their keys.
func (s sideChecks) checks() []liveCheck {
	items := make([]artifactExecutionItem, len(s.items))
	for i, item := range s.items {
		items[i] = artifactExecutionItem{ID: core.ID(item.ID), URI: item.URI, ModuleName: item.ModuleName, Path: item.Path, Coordinates: item.Coordinates, LoadError: item.LoadError, StartRank: item.StartRank}
	}
	return liveChecks(items)
}

// listSide lists the checks of a workspace that the command selects.
func listSide(ctx context.Context, dag *dagger.Client, side *core.Workspace, cmd *cobra.Command, args []string) (sideChecks, error) {
	artifacts, err := commandArtifactsWithFlags(ctx, dag, side, cmd, args, false)
	if err != nil {
		return sideChecks{}, err
	}
	selection, err := commandArtifactTargets(ctx, dag, side, cmd, artifacts)
	if err != nil {
		return sideChecks{}, err
	}
	// Each fetch of the selection's ID evaluates it again, which can find other
	// checks: a module that did not load may load then. The side is listed and
	// built from one evaluation.
	id, err := selection.ID(artifactPreparationContext(ctx))
	if err != nil {
		return sideChecks{}, err
	}
	selection = core.Loaded[*core.Artifacts](core.NewQuery(dag), id)
	// Compare checks by their module, path and coordinates. The matrix address
	// supplies the field suffix for scheduling and the link for the report.
	items, err := readCheckKeys(ctx, dag, selection)
	if err != nil {
		return sideChecks{}, err
	}
	listed := sideChecks{selection: selection, items: items}
	picked, err := picksItemKeys(ctx, dag, side, cmd, args)
	if err != nil {
		return sideChecks{}, err
	}
	// A selection with no check has no path, and a listing at no path is of the
	// whole workspace.
	if !picked || len(items) == 0 {
		return listed, nil
	}
	paths := make([]string, len(items))
	for i, item := range items {
		paths[i] = strings.Join(item.Path, "/")
	}
	slices.Sort(paths)
	whole, err := commandArtifactsAt(ctx, dag, side, cmd, nil, slices.Compact(paths), false)
	if err != nil {
		return sideChecks{}, err
	}
	unpicked, err := readCheckKeys(ctx, dag, whole.FilterTypes([]string{"Check"}))
	if err != nil {
		return sideChecks{}, err
	}
	listed.unpicked = make(map[string]string, len(unpicked))
	for _, item := range unpicked {
		listed.unpicked[item.key()] = item.ID
	}
	return listed, nil
}

// buildSide plans the checks of a side: it builds the object of each. No check
// runs.
func buildSide(ctx context.Context, dag *dagger.Client, side sideChecks, limit *semaphore.Weighted, askReads bool) (_ checkPlan, rerr error) {
	ctx, span := Tracer().Start(ctx, buildSpan, telemetry.Internal())
	defer telemetry.EndWithCause(span, &rerr)
	// The engine builds a selection's checks in one request, which is faster
	// than a request for each. Checks picked by a collection key are built with
	// a request each, of what toBuild says, several at once.
	if side.unpicked == nil && len(side.items) > 0 {
		plan, err := buildSelection(ctx, dag, side, askReads)
		if err == nil {
			return plan, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// One check's error fails that request whole. Building each check by
		// itself keeps the error with its check.
		slog.Debug("could not build the checks of a side at once", "error", err)
	}
	plan := make(checkPlan, len(side.items))
	var mu sync.Mutex
	var group errgroup.Group
	for _, item := range side.items {
		if err := limit.Acquire(ctx, 1); err != nil {
			_ = group.Wait()
			return nil, err
		}
		group.Go(func() error {
			defer limit.Release(1)
			value := checkValueOf(ctx, dag, side.toBuild(item), askReads)
			// The engine is asked of the check as the side selected it.
			value.Item = item.ID
			mu.Lock()
			plan[item.key()] = value
			mu.Unlock()
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	// A check whose build was cut short has nothing said of it.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return plan, nil
}

// buildSelection is buildSide in one request: the engine builds the checks of
// the side's selection concurrently and gives them in the order of its items.
func buildSelection(ctx context.Context, dag *dagger.Client, side sideChecks, askReads bool) (checkPlan, error) {
	id, err := side.selection.ID(ctx)
	if err != nil {
		return nil, err
	}
	query := `query($id: ID!) { node(id: $id) { ... on Artifacts { asChecks { id } } } }`
	if askReads {
		query = `query($id: ID!) { node(id: $id) { ... on Artifacts { asChecks { id reads: __reads { id } } } } }`
	}
	var response struct {
		Node struct{ AsChecks []builtCheck }
	}
	err = dag.Do(ctx, &dagger.Request{Query: query, Variables: map[string]any{"id": id}}, &dagger.Response{Data: &response})
	if err != nil {
		return nil, err
	}
	built := response.Node.AsChecks
	if len(built) != len(side.items) {
		return nil, fmt.Errorf("asChecks gave %d checks for %d items", len(built), len(side.items))
	}
	plan := make(checkPlan, len(side.items))
	for i, item := range side.items {
		if item.LoadError != "" {
			plan[item.key()] = unloadedValue(item)
		} else {
			plan[item.key()] = built[i].value(item.ID)
		}
	}
	return plan, nil
}

// liveSelection is the checks the command selects of the live workspace,
// listed only at the paths of the selected checks of the changed side, so that
// only the modules and collections those are in are listed there.
func liveSelection(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, args []string, selected []verdict) (*core.Artifacts, error) {
	paths := make([]string, len(selected))
	for i, v := range selected {
		paths[i] = strings.Join(v.Item.Path, "/")
	}
	slices.Sort(paths)
	artifacts, err := commandArtifactsWithFlagsAt(ctx, dag, ws, cmd, args, slices.Compact(paths), false)
	if err != nil {
		return nil, err
	}
	return artifacts.FilterTypes([]string{"Check"}), nil
}

// readSelectedLive reads the checks of the live workspace that are selected
// ones. Those in the same collections are read together, at their paths and at
// their keys, so that the rest of a large collection is not listed.
func readSelectedLive(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, args []string, selected []verdict) ([]liveCheck, error) {
	groups := byCollections(selected)
	read := make([][]liveCheck, len(groups))
	reading, ctx := errgroup.WithContext(ctx)
	for i, group := range groups {
		reading.Go(func() (err error) {
			read[i], err = readGroupLive(ctx, dag, ws, cmd, args, group)
			return err
		})
	}
	if err := reading.Wait(); err != nil {
		return nil, err
	}
	return slices.Concat(read...), nil
}

// readGroupLive reads the checks of the live workspace that are those of a
// group of selected ones, which are in the same collections.
func readGroupLive(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, args []string, group []verdict) ([]liveCheck, error) {
	selection, err := liveSelection(ctx, dag, ws, cmd, args, group)
	if err != nil {
		return nil, err
	}
	if matrix := checkMatrix(group[0].Item.URI); matrix != "" {
		address := dagaddress.Address{Matrix: matrix}
		for _, filter := range collectionKeys(group) {
			for _, key := range filter.Keys {
				address.Query = append(address.Query, dagaddress.Pair{Dimension: filter.Dimension, Key: key, HasKey: true})
			}
		}
		selection = selection.FilterURI(address.String())
	}
	items, err := readKeyedItems(ctx, dag, selection, "typeName directives workspace { id }")
	if err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	for _, v := range group {
		wanted[v.Key] = true
	}
	var live []liveCheck
	for _, l := range liveChecks(items) {
		if wanted[l.Key] {
			live = append(live, l)
		}
	}
	return live, nil
}

// findInLive looks the selected checks of the changed side up in the live
// workspace, where they run: only the paths and collection keys they are at are
// listed there. Each runs under the address the changed side has for it.
func findInLive(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, args []string, selected []verdict) ([]artifactExecutionItem, error) {
	live, err := readSelectedLive(ctx, dag, ws, cmd, args, selected)
	if err != nil {
		return nil, err
	}
	items, err := matchLive(live, selected)
	if err != nil {
		return nil, err
	}
	for i := range items {
		items[i].URI = selected[i].Item.URI
	}
	return items, nil
}

// findAllInLive is findInLive when every check of the changed side is selected:
// the live workspace is listed whole, as without a change, and its checks keep
// the addresses it has for them.
func findAllInLive(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, args []string, selected []verdict) ([]artifactExecutionItem, error) {
	_, live, err := listLiveChecks(ctx, dag, ws, cmd, args)
	if err != nil {
		return nil, err
	}
	return matchLive(liveChecks(live), selected)
}

// matchLive finds each of the selected checks among those of the live workspace,
// by its key.
func matchLive(live []liveCheck, selected []verdict) ([]artifactExecutionItem, error) {
	byKey := make(map[string]artifactExecutionItem, len(live))
	for _, l := range live {
		byKey[l.Key] = l.Item
	}
	items := make([]artifactExecutionItem, len(selected))
	for i, v := range selected {
		item, ok := byKey[v.Key]
		if !ok {
			return nil, fmt.Errorf("check %q is not in this workspace", strings.Join(v.Item.Path, "/"))
		}
		// The live checks are read a collection at a time, so their own ranks
		// are each on their group's scale: each runs at the changed side's
		// rank for it, from that side's one list.
		item.StartRank = v.Item.StartRank
		items[i] = item
	}
	return items, nil
}

// readCheckKeys lists the checks of a selection by what makes their keys.
func readCheckKeys(ctx context.Context, dag *dagger.Client, checks *core.Artifacts) ([]keyedCheck, error) {
	rows, err := readKeyedItems(ctx, dag, checks, "")
	if err != nil {
		return nil, err
	}
	rankArtifactItems(rows)
	items := make([]keyedCheck, len(rows))
	for i, row := range rows {
		items[i] = keyedCheck{ID: string(row.ID), URI: row.URI, ModuleName: row.ModuleName, Path: row.Path,
			Coordinates: row.Coordinates, LoadError: row.LoadError, StartRank: row.StartRank}
	}
	return items, nil
}

// removedChecksNote is the line that says which checks a change removes: the
// addresses of the first few, read from the base's own checks.
func removedChecksNote(ctx context.Context, dag *dagger.Client, before checkPlan, removed []string) string {
	shown := removed
	if len(shown) > showPaths {
		shown = shown[:showPaths]
	}
	names := make([]string, len(shown))
	for i, key := range shown {
		names[i] = checkAddress(ctx, dag, before[key].Item, key)
	}
	return removedNote(len(removed), names)
}

// checkAddress is the address of a check, as a listing shows it. When the
// engine does not say, it is the check's path.
func checkAddress(ctx context.Context, dag *dagger.Client, item, key string) string {
	var response struct {
		Node struct{ URI string }
	}
	err := dag.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!) { node(id: $id) { ... on Artifact { uri } } }`,
		Variables: map[string]any{"id": item},
	}, &dagger.Response{Data: &response})
	if err == nil && response.Node.URI != "" {
		return response.Node.URI
	}
	slog.Debug("could not read the address of a removed check", "error", err)
	_, rest, _ := strings.Cut(key, "\x00")
	name, _, _ := strings.Cut(rest, "\x00")
	return name
}

// planConcurrency is how many checks, or objects of a difference, are read at
// once.
const planConcurrency = 16

// builtCheck is the object the engine built for a check, with what the check
// reads when that was asked.
type builtCheck struct {
	ID    string
	Reads *struct{ ID string }
}

// value is the object as the value of the check of an item.
func (b builtCheck) value(item string) checkValue {
	value := checkValue{Item: item, ID: b.ID}
	if b.Reads != nil {
		value.Reads = b.Reads.ID
	}
	return value
}

// unloadedValue is the value of a check whose module did not load: it has that
// error in place of an object.
func unloadedValue(item keyedCheck) checkValue {
	return checkValue{Item: item.ID, Error: item.LoadError, Unloaded: item.ModuleName}
}

// checkValueOf builds one check's object, and with askReads asks what the check
// reads. A check that cannot be built has an error of its own, so it does not
// fail the others.
func checkValueOf(ctx context.Context, dag *dagger.Client, item keyedCheck, askReads bool) checkValue {
	if item.LoadError != "" {
		return unloadedValue(item)
	}
	query := `query($id: ID!) { node(id: $id) { ... on Artifact { value { id } } } }`
	if askReads {
		query = `query($id: ID!) { node(id: $id) { ... on Artifact { value { id ... on Check { reads: __reads { id } } } } } }`
	}
	var response struct {
		Node struct{ Value *builtCheck }
	}
	err := dag.Do(ctx, &dagger.Request{
		Query:     query,
		Variables: map[string]any{"id": item.ID},
	}, &dagger.Response{Data: &response})
	built := response.Node.Value
	switch {
	case built != nil && built.ID != "":
		// An error beside the check's object is of what it reads, which is then
		// not known.
		if err != nil {
			slog.Debug("could not read what a check reads", "error", err)
			built.Reads = nil
		}
		return built.value(item.ID)
	case err != nil:
		return checkValue{Item: item.ID, Error: err.Error()}
	}
	return checkValue{Item: item.ID, Error: "it has no value"}
}

// askRecipeDifferences asks the engine where the objects of each pair part.
func askRecipeDifferences(ctx context.Context, dag *dagger.Client, pairs []handlePair) (map[handlePair]recipeAnswer, error) {
	answers := make(map[handlePair]recipeAnswer, len(pairs))
	if len(pairs) == 0 {
		return answers, nil
	}
	before := make([]string, len(pairs))
	after := make([]string, len(pairs))
	for i, pair := range pairs {
		before[i], after[i] = pair.before, pair.after
	}
	var response struct {
		Differences string `json:"__recipeDifferences"`
	}
	err := dag.Do(ctx, &dagger.Request{
		Query:     `query($a: [ID!]!, $b: [ID!]!) { __recipeDifferences(a: $a, b: $b) }`,
		Variables: map[string]any{"a": before, "b": after},
	}, &dagger.Response{Data: &response})
	if err != nil {
		return nil, err
	}
	var list []recipeAnswer
	if err := json.Unmarshal([]byte(response.Differences), &list); err != nil {
		return nil, fmt.Errorf("read the engine's answer: %w", err)
	}
	if len(list) != len(pairs) {
		return nil, fmt.Errorf("the engine answered for %d of %d pairs", len(list), len(pairs))
	}
	for i, pair := range pairs {
		answers[pair] = list[i]
	}
	return answers, nil
}

// readObjectFacts reads what the objects of the differences say: which paths
// differ between two directories, what a module is called. What cannot be read
// is left out, and the reason says less.
func readObjectFacts(ctx context.Context, dag *dagger.Client, answers map[handlePair]recipeAnswer) map[handlePair]objectFacts {
	types := map[handlePair]string{}
	for _, answer := range answers {
		for _, d := range answer.Differences {
			if d.Kind == "objects" && !d.Lazy && d.A != "" && d.B != "" {
				types[handlePair{before: d.A, after: d.B}] = baseType(d.Type)
			}
		}
	}
	facts := map[handlePair]objectFacts{}
	var mu sync.Mutex
	var group errgroup.Group
	group.SetLimit(planConcurrency)
	for _, pair := range objectPairs(answers) {
		typeName := types[pair]
		group.Go(func() error {
			var fact objectFacts
			var err error
			switch typeName {
			case "Directory":
				fact.Paths, err = directoryChanges(ctx, dag, pair)
			case "File":
				fact.Paths, err = fileName(ctx, dag, pair.after)
			case "Module":
				fact.Module, fact.Sources, err = moduleFacts(ctx, dag, pair.after)
			}
			if err != nil {
				slog.Debug("could not read what changed", "type", typeName, "error", err)
				return nil
			}
			mu.Lock()
			facts[pair] = fact
			mu.Unlock()
			return nil
		})
	}
	_ = group.Wait()
	return facts
}

// directoryChanges lists the paths that differ between two directories.
func directoryChanges(ctx context.Context, dag *dagger.Client, pair handlePair) ([]string, error) {
	var response struct {
		Node struct {
			Changes struct {
				AddedPaths    []string
				ModifiedPaths []string
				RemovedPaths  []string
			}
		}
	}
	err := dag.Do(ctx, &dagger.Request{
		Query: `query($after: ID!, $before: ID!) { node(id: $after) { ... on Directory {
  changes(from: $before) { addedPaths modifiedPaths removedPaths }
} } }`,
		Variables: map[string]any{"after": pair.after, "before": pair.before},
	}, &dagger.Response{Data: &response})
	if err != nil {
		return nil, err
	}
	changes := response.Node.Changes
	return slices.Concat(changes.AddedPaths, changes.ModifiedPaths, changes.RemovedPaths), nil
}

// fileName reads the name of a file that differs, as the one path that
// differs.
func fileName(ctx context.Context, dag *dagger.Client, id string) ([]string, error) {
	var response struct{ Node struct{ Name string } }
	err := dag.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!) { node(id: $id) { ... on File { name } } }`,
		Variables: map[string]any{"id": id},
	}, &dagger.Response{Data: &response})
	if err != nil || response.Node.Name == "" {
		return nil, err
	}
	return []string{response.Node.Name}, nil
}

// moduleNode is a module as moduleFacts reads it.
type moduleNode struct {
	Name   string
	Source *moduleSourceNode
	// Dependencies are the modules it depends on.
	Dependencies []moduleNode
}

// moduleSourceNode is where a module is.
type moduleSourceNode struct {
	Kind              string
	SourceRootSubpath string
	SourceSubpath     string
	OriginalSubpath   string
}

// sourceDirs lists the directories of the module and of those it depends on:
// the directory its config is in, and the one its source is in, which can be
// below it. A module read from a directory, as the sides of a change are, has
// only the directory its config is in, and a source directory only when it has
// an SDK: a module with an entrypoint has none.
//
// A module of the workspace has no Git source on the sides that are read: the
// sides of a change that reads Git are copies of a tree with no URL, and so are
// the copies of --changed on a workspace given by a URL. The copies of --changed
// on a local workspace are of the workspace itself. A Git source is a module
// from another repository, whose paths are not in the workspace and are not
// listed.
func (m moduleNode) sourceDirs() []string {
	var dirs []string
	if m.Source != nil && !strings.HasPrefix(m.Source.Kind, "GIT") {
		for _, dir := range []string{m.Source.SourceRootSubpath, m.Source.OriginalSubpath, m.Source.SourceSubpath} {
			if dir != "" {
				dirs = append(dirs, dir)
			}
		}
	}
	for _, dep := range m.Dependencies {
		dirs = append(dirs, dep.sourceDirs()...)
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

// moduleFacts reads a module's name and where the sources of the module and of
// its dependencies, as far as three levels down, are.
func moduleFacts(ctx context.Context, dag *dagger.Client, id string) (string, []string, error) {
	var response struct{ Node moduleNode }
	err := dag.Do(ctx, &dagger.Request{
		Query: `query($id: ID!) { node(id: $id) { ... on Module {
  name
  source { kind sourceRootSubpath sourceSubpath originalSubpath }
  dependencies { source { kind sourceRootSubpath sourceSubpath originalSubpath }
    dependencies { source { kind sourceRootSubpath sourceSubpath originalSubpath }
      dependencies { source { kind sourceRootSubpath sourceSubpath originalSubpath } } } }
} } }`,
		Variables: map[string]any{"id": id},
	}, &dagger.Response{Data: &response})
	if err != nil {
		return "", nil, err
	}
	dirs := response.Node.sourceDirs()
	slog.Debug("read a changed module", "name", response.Node.Name, "sources", dirs)
	return response.Node.Name, dirs, nil
}

// scopedRepository is the Git repository of the local checkout of ws, scoped
// to the trees of its HEAD and of commits. The engine reads those trees from
// the checkout and none of its history, so a partial clone fetches only their
// blobs, where the blobs of its whole history would be fetched into the
// checkout and packed. The repository has nothing of the rest of the history,
// so it serves only reads of the commits it is scoped to.
//
// commits are full commit names, sorted, without repeats, and a list that is
// not nil, so that an empty one is sent as one.
func scopedRepository(ctx context.Context, dag *dagger.Client, ws *core.Workspace, commits []string) (*core.GitRepository, error) {
	git, err := ws.Git().ID(ctx)
	if err != nil {
		return nil, err
	}
	var response struct {
		Node struct {
			Repository struct{ ID core.ID } `json:"__repository"`
		}
	}
	err = dag.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!, $commits: [String!]) { node(id: $id) { ... on WorkspaceGit { __repository(commits: $commits) { id } } } }`,
		Variables: map[string]any{"id": git, "commits": commits},
	}, &dagger.Response{Data: &response})
	if err != nil {
		return nil, err
	}
	return core.Ref[*core.GitRepository](core.NewQuery(dag), response.Node.Repository.ID), nil
}

// withoutURL is the workspace of the tree of a Git ref, with no URL. A module
// of a workspace given by a Git URL is keyed by its commit, and one of a
// repository with no URL is not. So the sides of a change to a workspace that
// is a URL are built without it, from the tree of each commit, and a module
// that did not change is the same module at both.
func withoutURL(ref *core.GitRef, cwd string) *core.Workspace {
	return ref.Tree().AsGit().Head().AsWorkspace(core.GitRefAsWorkspaceOpts{Cwd: cwd})
}

// newAffectedChange builds the two sides of the change the command was asked
// about, with the env --env names.
func newAffectedChange(ctx context.Context, dag *dagger.Client, ws *core.Workspace, mode affectedMode) (*affectedChange, error) {
	change, err := readAffectedChange(ctx, dag, ws, mode)
	if err != nil || change.before == nil || change.liveSides || workspaceEnv == "" {
		return change, err
	}
	withConfigEnv(ctx, change, workspaceEnv)
	return change, nil
}

// withConfigEnv applies env to the sides of a change that are read as values,
// which the session's --env doesn't reach. A side that doesn't define env is
// left as it is, except the side before the change when the changed one defines
// it: that one then can't be planned, and every check is selected.
func withConfigEnv(ctx context.Context, change *affectedChange, env string) {
	defines := func(side *core.Workspace) bool {
		names, err := side.EnvList(ctx)
		// A side that can't be read is given env too: planning it fails, and
		// that is reported.
		return err != nil || slices.Contains(names, env)
	}
	after := defines(change.after)
	// When the changed side defines env, the one before gets it either way, so
	// it isn't read for this.
	if after || defines(change.before) {
		change.before = change.before.WithConfigEnvironment(env)
	}
	if after {
		change.after = change.after.WithConfigEnvironment(env)
	}
}

func readAffectedChange(ctx context.Context, dag *dagger.Client, ws *core.Workspace, mode affectedMode) (*affectedChange, error) {
	switch mode {
	case affectedUncommitted:
		return uncommittedChange(ctx, dag, ws)
	case affectedSince:
		return sinceChange(ctx, dag, ws, checksSince)
	case affectedChanged:
		return pathsChange(ctx, ws, checksChanged)
	}
	return nil, fmt.Errorf("no change to compare")
}

func uncommittedChange(ctx context.Context, dag *dagger.Client, ws *core.Workspace) (*affectedChange, error) {
	git := ws.Git()
	address, err := ws.Address(ctx)
	if err != nil {
		return nil, err
	}
	head := git.Head()
	repo := head.AsRepository()
	uncommitted := git.Uncommitted()
	if root, local := localWorkspaceRoot(address); local {
		if err := rejectChangedSubmodule(ctx, "--"+uncommittedFlag, root); err != nil {
			return nil, err
		}
		// The sides are made of HEAD alone, so the engine reads only its tree
		// from the checkout, not its history.
		repo, err = scopedRepository(ctx, dag, ws, []string{})
		if err != nil {
			return nil, gitReadError("--"+uncommittedFlag, err)
		}
		head = repo.Head()
		// The changes of a checkout are read from the repository the edited side
		// is made of, so that the engine cleans its copy of the checkout once, and
		// not for each. A workspace given by a URL has none to read.
		uncommitted = repo.Uncommitted()
	}
	empty, err := uncommitted.IsEmpty(ctx)
	if err != nil {
		return nil, gitReadError("--"+uncommittedFlag, err)
	}
	if empty {
		return &affectedChange{mode: affectedUncommitted, nothing: "No uncommitted changes."}, nil
	}
	cwd, err := ws.Cwd(ctx)
	if err != nil {
		return nil, err
	}
	files, err := changesetPaths(ctx, uncommitted)
	if err != nil {
		return nil, gitReadError("--"+uncommittedFlag, err)
	}
	// The edited side is the repository's own workspace: head with the
	// uncommitted changes, whose config and lock file are those of the tree the
	// changes leave. A config they add or remove is the one it selects.
	_, local := localWorkspaceRoot(address)
	return &affectedChange{
		mode:     affectedUncommitted,
		before:   head.AsWorkspace(core.GitRefAsWorkspaceOpts{Cwd: cwd}),
		after:    repo.AsWorkspace(core.GitRepositoryAsWorkspaceOpts{Cwd: cwd}),
		files:    files,
		ignored:  true,
		askReads: local,
	}, nil
}

func sinceChange(ctx context.Context, dag *dagger.Client, ws *core.Workspace, rev string) (*affectedChange, error) {
	flag := "--" + sinceFlag
	git := ws.Git()
	cwd, err := ws.Cwd(ctx)
	if err != nil {
		return nil, err
	}
	address, err := ws.Address(ctx)
	if err != nil {
		return nil, err
	}
	head := git.Head()
	repo := head.AsRepository()

	root, local := localWorkspaceRoot(address)
	var baseWorkspace *core.Workspace
	var baseCommit *core.GitCommit
	if local {
		if err := rejectChangedSubmodule(ctx, flag, root); err != nil {
			return nil, err
		}
		// The engine's copy of a checkout does not have what the checkout knows
		// of its remotes, such as origin/main, so the merge base is found here.
		sha, err := mergeBase(ctx, root, rev)
		if err != nil {
			return nil, fmt.Errorf("%s=%s: %w", flag, rev, err)
		}
		// The sides are made of the trees of HEAD and of the merge base, so the
		// engine reads those two from the checkout, not its history.
		repo, err = scopedRepository(ctx, dag, ws, []string{sha})
		if err != nil {
			return nil, gitReadError(flag, err)
		}
		head = repo.Head()
		baseWorkspace = repo.Ref(sha).AsWorkspace(core.GitRefAsWorkspaceOpts{Cwd: cwd})
		baseCommit = repo.Commit(sha)
	} else {
		revision := repo.Ref(rev)
		if _, err := revision.CommitSHA(ctx); err != nil {
			return nil, fmt.Errorf("%s=%s: %q is not a commit, branch or tag of this repository", flag, rev, rev)
		}
		base := head.CommonAncestor(revision)
		if _, err := base.CommitSHA(ctx); err != nil {
			return nil, fmt.Errorf("%s=%s: %s and HEAD have no common ancestor in this repository (is it a shallow clone?): %s", flag, rev, rev, firstLine(err.Error()))
		}
		baseWorkspace = withoutURL(base, cwd)
		baseCommit = base.TargetCommit()
	}

	committed := head.TargetCommit().Changes(core.GitCommitChangesOpts{Against: baseCommit})
	files, err := changesetPaths(ctx, committed)
	if err != nil {
		return nil, gitReadError(flag, err)
	}
	if local {
		// A workspace given by a URL has no edits.
		more, err := changesetPaths(ctx, repo.Uncommitted())
		if err != nil {
			return nil, gitReadError(flag, err)
		}
		files = unionSorted(files, more)
	}
	if len(files) == 0 {
		return &affectedChange{mode: affectedSince, nothing: fmt.Sprintf("No changes since %s.", rev)}, nil
	}
	// The edited side of a checkout is its own workspace, as for --uncommitted. A
	// workspace given by a URL has no uncommitted changes: it is its head.
	after := repo.AsWorkspace(core.GitRepositoryAsWorkspaceOpts{Cwd: cwd})
	if !local {
		after = withoutURL(head, cwd)
	}
	return &affectedChange{
		mode:     affectedSince,
		before:   baseWorkspace,
		after:    after,
		files:    files,
		ignored:  local,
		askReads: local,
	}, nil
}

// namedPath is a path --changed named: as the flag gave it, as a path of the
// workspace, and whether it is a directory.
type namedPath struct {
	arg, root string
	dir       bool
}

// path is how the change names the path: a directory ends with a slash.
func (n namedPath) path() string {
	if n.dir {
		return n.root + "/"
	}
	return n.root
}

// pathsChange compares the live workspace with a copy of it without the named
// paths. Both sides are copies, so that what they read is read the same way.
func pathsChange(ctx context.Context, ws *core.Workspace, named []string) (*affectedChange, error) {
	cwd, err := ws.Cwd(ctx)
	if err != nil {
		return nil, err
	}
	address, err := ws.Address(ctx)
	if err != nil {
		return nil, err
	}
	// The two copies are of the workspace as it is. One given by a URL is read
	// without it, as for --since, so that its modules are keyed by their edits.
	_, local := localWorkspaceRoot(address)
	if !local {
		ws = withoutURL(ws.Git().Head(), cwd)
	}
	var paths []namedPath
	for _, p := range named {
		root, err := workspacePath(cwd, p)
		if err != nil {
			return nil, err
		}
		isDir, err := pathKind(ctx, ws, p)
		if err != nil {
			return nil, fmt.Errorf("--%s %s: %w", changedFlag, p, err)
		}
		paths = append(paths, namedPath{arg: p, root: root, dir: isDir})
	}
	before, after := ws, ws
	change := &affectedChange{mode: affectedChanged, askReads: local, liveSides: local}
	if slices.ContainsFunc(paths, func(n namedPath) bool { return n.root == "." }) {
		// Without the workspace there is no config to plan the checks from, and
		// each of them is a check of it. The engine is not asked to remove it.
		change.files = []string{workspaceDir}
		change.paths = []string{workspaceDir}
		change.everything = true
		return change, nil
	}
	for _, n := range paths {
		if n.dir {
			before = before.WithoutDirectory(n.arg)
			after = after.WithDirectory(n.arg, ws.Directory(n.arg))
		} else {
			before = before.WithoutFile(n.arg)
			after = after.WithFile(n.arg, ws.File(n.arg))
		}
		change.files = append(change.files, n.path())
		change.paths = append(change.paths, n.path())
	}
	change.before, change.after = before, after
	return change, nil
}

// pathKind says whether a path of the workspace is a directory. It fails when
// there is nothing at the path.
func pathKind(ctx context.Context, ws *core.Workspace, p string) (bool, error) {
	if _, err := ws.Directory(p).Entries(ctx); err == nil {
		return true, nil
	}
	if _, err := ws.File(p).Size(ctx); err == nil {
		return false, nil
	}
	return false, errors.New("no such file or directory")
}

// workspacePath is a path given relative to the current directory of the
// workspace, as a path from the workspace's root.
func workspacePath(cwd, p string) (string, error) {
	if path.IsAbs(p) {
		return "", fmt.Errorf("--%s %s: give the path relative to the current directory", changedFlag, p)
	}
	root := path.Join(strings.TrimPrefix(cwd, "/"), p)
	if root == ".." || strings.HasPrefix(root, "../") {
		return "", fmt.Errorf("--%s %s: the path is outside the workspace", changedFlag, p)
	}
	return root, nil
}

// localWorkspaceRoot is the directory of a workspace that is a local checkout:
// its address starts with file://, and what follows is the escaped path of the
// directory on the client's host. It is not parsed as a URL, as the path of a
// Windows checkout is not one a parser reads. A path that cannot be unescaped
// stays as it was written.
func localWorkspaceRoot(address string) (string, bool) {
	rest, ok := strings.CutPrefix(address, "file://")
	if !ok || rest == "" {
		return "", false
	}
	if root, err := url.PathUnescape(rest); err == nil {
		return root, true
	}
	return rest, true
}

// mergeBase is the commit that rev and HEAD last share, as the host's Git sees
// it.
func mergeBase(ctx context.Context, dir, rev string) (string, error) {
	if _, err := gitOutput(ctx, dir, "rev-parse", "--verify", "--quiet", rev+"^{commit}"); err != nil {
		return "", fmt.Errorf("%q is not a commit, branch or tag of this repository", rev)
	}
	sha, err := gitOutput(ctx, dir, "merge-base", rev, "HEAD")
	if err != nil || sha == "" {
		if isShallowClone(ctx, dir) {
			return "", fmt.Errorf("%s and HEAD have no common commit in this shallow clone; fetch more history, with git fetch --unshallow", rev)
		}
		return "", fmt.Errorf("%s and HEAD have no common ancestor", rev)
	}
	return sha, nil
}

// changesetPaths lists the paths a changeset touches.
func changesetPaths(ctx context.Context, changes *core.Changeset) ([]string, error) {
	added, err := changes.AddedPaths(ctx)
	if err != nil {
		return nil, err
	}
	modified, err := changes.ModifiedPaths(ctx)
	if err != nil {
		return nil, err
	}
	removed, err := changes.RemovedPaths(ctx)
	if err != nil {
		return nil, err
	}
	return unionSorted(added, modified, removed), nil
}

func unionSorted(lists ...[]string) []string {
	out := slices.Concat(lists...)
	slices.Sort(out)
	return slices.Compact(out)
}

// isShallowClone reports whether the Git history of a checkout is cut short, as
// the host's Git sees it.
func isShallowClone(ctx context.Context, dir string) bool {
	shallow, err := gitOutput(ctx, dir, "rev-parse", "--is-shallow-repository")
	return err == nil && shallow == "true"
}

// rejectChangedSubmodule refuses a checkout with a submodule that has changed.
// The engine does not see the changes inside a submodule: it reads the
// checkout without them, and says that nothing changed. So the host's Git is
// asked, when the repository has submodules. If it cannot be asked, the command
// goes on as it would without the question.
func rejectChangedSubmodule(ctx context.Context, flag, dir string) error {
	top, err := gitOutput(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil //nolint:nilerr // deliberate: Git cannot be asked
	}
	if _, err := os.Stat(filepath.Join(top, ".gitmodules")); err != nil {
		return nil //nolint:nilerr // deliberate: no submodules
	}
	status, err := gitOutput(ctx, top, "status", "--porcelain=v2", "-z", "--ignore-submodules=none", "--untracked-files=no")
	if err != nil {
		return nil //nolint:nilerr // deliberate: Git cannot be asked
	}
	if paths := changedSubmodulePaths(status); len(paths) > 0 {
		return fmt.Errorf("%s cannot read the changes of a submodule: changed submodule at %q; name paths with --%s", flag, paths[0], changedFlag)
	}
	return nil
}

// changedSubmodulePaths are the submodules that the output of `git status
// --porcelain=v2 -z` says have changed: an entry whose submodule field starts
// with S.
func changedSubmodulePaths(status string) []string {
	var paths []string
	entries := strings.Split(status, "\x00")
	for i := 0; i < len(entries); i++ {
		// The fields before the path of an ordinary entry, a renamed one and an
		// unmerged one.
		var fields int
		switch {
		case strings.HasPrefix(entries[i], "1 "):
			fields = 9
		case strings.HasPrefix(entries[i], "2 "):
			fields = 10
		case strings.HasPrefix(entries[i], "u "):
			fields = 11
		default:
			continue
		}
		parts := strings.SplitN(entries[i], " ", fields)
		if len(parts) == fields && strings.HasPrefix(parts[2], "S") {
			paths = append(paths, parts[fields-1])
		}
		if parts[0] == "2" {
			i++ // the path it was renamed from
		}
	}
	return paths
}

// gitReadError says in a sentence why the changes of a checkout cannot be
// read.
func gitReadError(flag string, err error) error {
	msg := firstLine(err.Error())
	if strings.Contains(msg, "not in a git repository") {
		return fmt.Errorf("%s needs a Git repository: %s", flag, msg)
	}
	return fmt.Errorf("%s cannot read the changes of this checkout: %s", flag, msg)
}

// reportNothing says there is nothing to do, and succeeds.
func reportNothing(ctx context.Context, cmd *cobra.Command, message string) error {
	if checksListMode {
		_, err := fmt.Fprintln(cmd.ErrOrStderr(), message)
		return err
	}
	return printToChecksSpan(ctx, message)
}

// printToChecksSpan writes lines in the span the frontend prints a run's output
// from.
func printToChecksSpan(ctx context.Context, lines ...string) error {
	ctx, span := startChecksSpan(ctx)
	defer span.End()
	stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary)
	defer stdio.Close()
	for _, line := range lines {
		if _, err := fmt.Fprintln(stdio.Stderr, line); err != nil {
			return err
		}
	}
	return nil
}

// runSelectedChecks runs the items it is given, as `dagger check` runs checks.
func runSelectedChecks(ctx context.Context, dag *dagger.Client, items []artifactExecutionItem, preface []string) error {
	ctx, zoomSpan := startChecksSpan(ctx)
	defer zoomSpan.End()
	stdio := telemetry.SpanStdio(ctx, InstrumentationLibrary)
	for _, line := range preface {
		fmt.Fprintln(stdio.Stderr, line)
	}
	stdio.Close()
	results, err := runArtifactItems(ctx, dag, items, checksFailFast, checksParallel)
	if err != nil {
		return err
	}
	if err := artifactResultErrors(results); err != nil {
		return idtui.ExitError{OriginalCode: 1, Original: err}
	}
	return nil
}

// listAffected lists the checks that are affected, each with why, in the
// formats any listing has. Checks supplies the rows of the chosen workspace.
func listAffected(ctx context.Context, dag *dagger.Client, cmd *cobra.Command, checks *core.Artifacts, affected []verdict, preface []string) (rerr error) {
	ctx = artifactPreparationContext(ctx)
	defer func() { finishArtifactPreparation(ctx, rerr) }()
	for _, line := range preface {
		if _, err := fmt.Fprintln(cmd.ErrOrStderr(), line); err != nil {
			return err
		}
	}
	if len(affected) == 0 {
		return nil
	}
	absolute, _ := cmd.Flags().GetBool("absolute")
	listed, err := readListedArtifacts(ctx, dag, checks, artifactListOptions{absolute: absolute, checkIdentity: true})
	if err != nil {
		return err
	}
	rows, err := affectedRows(listed, affected)
	if err != nil {
		return err
	}
	var names map[string]string
	if format, _ := cmd.Flags().GetString("format"); format == "table" {
		definitions, err := artifactDimensions(ctx, dag, checks)
		if err != nil {
			return err
		}
		names = artifactTableNames(cmd, definitions)
		for i := range rows {
			if rows[i].Matrix != nil {
				rows[i].Coordinates = append(rows[i].Coordinates, coordinate{Dimension: artifact.NameDimension, Key: rows[i].Matrix.Matrix})
			}
		}
	}
	finishArtifactPreparation(ctx, nil)
	ctx, span := Tracer().Start(artifactExecutionContext(ctx), "list artifacts", telemetry.Reveal())
	defer func() { telemetry.EndWithCause(span, &rerr) }()
	if err := writeArtifactList(cmd, rows, names); err != nil {
		return err
	}
	traceArtifactMatrices(ctx, listMatrices(rows, false), true)
	return nil
}
