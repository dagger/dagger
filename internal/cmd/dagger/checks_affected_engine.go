package daggercmd

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/artifact/changereason"
	"github.com/dagger/dagger/engine/slog"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// This file asks the engine what a change does to the checks, by
// Artifacts.changes.

// affectedPlan is what a change does to the checks of its changed side.
type affectedPlan struct {
	// selection is the changed side's selection of checks.
	selection *core.Artifacts
	// affected are the checks the change affects, and unchanged is how many
	// others the selection has.
	affected  []verdict
	unchanged int
	// listed are the listing rows of the affected checks, when the comparison
	// read them. A listing of selection then has no need to read it.
	listed []listedArtifact
	// notes are lines for the reader about the comparison.
	notes []string
}

// planAffected says what the change does to the checks of the changed side. It
// fails when the checks of that side cannot be listed.
func planAffected(ctx context.Context, dag *dagger.Client, cmd *cobra.Command, args []string, change *affectedChange) (affectedPlan, error) {
	// Both sides read the flags that were set, and pflag sorts them on the first
	// read, which writes.
	cmd.Flags().Visit(func(*pflag.Flag) {})
	plan, err := compareByEngine(ctx, dag, cmd, args, change)
	if !isWithoutArtifactChanges(err) {
		return plan, err
	}
	return compareHere(ctx, dag, cmd, args, change)
}

// isWithoutArtifactChanges reports whether the engine predates
// Artifacts.changes.
func isWithoutArtifactChanges(err error) bool {
	return err != nil && strings.Contains(err.Error(), `Cannot query field "changes" on type "Artifacts"`)
}

// compareByEngine selects the checks of the two sides of the change, both at
// once, and has the engine compare the selections.
func compareByEngine(ctx context.Context, dag *dagger.Client, cmd *cobra.Command, args []string, change *affectedChange) (affectedPlan, error) {
	var before *core.Artifacts
	var beforeErr error
	var base sync.WaitGroup
	base.Go(func() {
		beforeErr = affectedStep(ctx, planBaseSpan, func(ctx context.Context) (err error) {
			before, err = selectChecks(ctx, dag, change.before, cmd, args)
			return err
		})
	})
	var after *core.Artifacts
	err := affectedStep(ctx, planChangedSpan, func(ctx context.Context) (err error) {
		after, err = selectChecks(ctx, dag, change.after, cmd, args)
		return err
	})
	base.Wait()
	if err := cmp.Or(ctx.Err(), err); err != nil {
		return affectedPlan{}, err
	}
	var answer changesAnswer
	if beforeErr == nil {
		beforeErr = affectedStep(ctx, compareSpan, func(ctx context.Context) (err error) {
			answer, err = askArtifactChanges(ctx, dag, before, after, checksListMode)
			return err
		})
		if isWithoutArtifactChanges(beforeErr) {
			return affectedPlan{}, beforeErr
		}
		if err := ctx.Err(); err != nil {
			return affectedPlan{}, err
		}
	}
	if beforeErr == nil {
		return answer.plan(change, after, checksListMode), nil
	}
	// Without the base, nothing can be told apart from it: every check of the
	// changed side is selected. When those cannot be listed either, it is the
	// changed side that failed.
	slog.Debug("could not compare the checks with those before the change", "error", beforeErr)
	items, err := readCheckKeys(ctx, dag, after)
	if err != nil {
		return affectedPlan{}, err
	}
	side, _, unplanned := sideNames(change)
	return affectedPlan{
		selection: after,
		affected:  allAffected(sideChecks{items: items}.checks(), unplanned(side)),
		notes:     []string{unplannedNote(side, beforeErr)},
	}, nil
}

// selectChecks is the checks of a workspace that the command selects.
func selectChecks(ctx context.Context, dag *dagger.Client, ws *core.Workspace, cmd *cobra.Command, args []string) (*core.Artifacts, error) {
	artifacts, err := commandArtifactsWithFlags(ctx, dag, ws, cmd, args, false)
	if err != nil {
		return nil, err
	}
	return commandArtifactTargets(ctx, dag, ws, cmd, artifacts)
}

// changesAnswer is what Artifacts.changes is asked for. A run asks which
// checks are affected and removed. A listing asks for each of those as a row of
// it, with why.
type changesAnswer struct {
	UnchangedCount    int
	Affected, Removed struct{ Items []artifactExecutionItem }
	Items             []struct {
		Kind     string
		Reason   string
		Artifact listedArtifact
	}
}

// changedArtifactFields is what is read of an artifact that changed. Its
// dimension keys are read from its address, as readKeyedItems reads them.
const changedArtifactFields = "uri path loadError moduleName"

func askArtifactChanges(ctx context.Context, dag *dagger.Client, before, after *core.Artifacts, reasons bool) (changesAnswer, error) {
	ctx = artifactPreparationContext(ctx)
	beforeID, err := before.ID(ctx)
	if err != nil {
		return changesAnswer{}, err
	}
	afterID, err := after.ID(ctx)
	if err != nil {
		return changesAnswer{}, err
	}
	fields := "affected { items { " + changedArtifactFields + " } } removed { items { " + changedArtifactFields + " } }"
	if reasons {
		fields = "items { kind reason artifact { uri typeName " + checkIdentityFields + " } }"
	}
	// What is affected has its address in this selection, and what is removed
	// in the one before.
	var response struct {
		After struct {
			DimensionDefinitions artifact.Dimensions
			Changes              changesAnswer
		}
		Before struct{ DimensionDefinitions artifact.Dimensions }
	}
	err = dag.Do(ctx, &dagger.Request{
		Query: `query($after: ID!, $before: ID!) {
			after: node(id: $after) { ... on Artifacts {
				` + addressDimensionFields + `
				changes(from: $before) { unchangedCount ` + fields + ` }
			} }
			before: node(id: $before) { ... on Artifacts { ` + addressDimensionFields + ` } }
		}`,
		Variables: map[string]any{"after": afterID, "before": beforeID},
	}, &dagger.Response{Data: &response})
	if err != nil {
		return changesAnswer{}, err
	}
	changes := response.After.Changes
	if err := setItemCoordinates(changes.Affected.Items, response.After.DimensionDefinitions); err != nil {
		return changesAnswer{}, err
	}
	if err := setItemCoordinates(changes.Removed.Items, response.Before.DimensionDefinitions); err != nil {
		return changesAnswer{}, err
	}
	for i := range changes.Items {
		item := &changes.Items[i]
		addr, err := setListedAddress(&item.Artifact)
		if err != nil {
			return changesAnswer{}, err
		}
		defs := response.After.DimensionDefinitions
		if item.Kind == "REMOVED" {
			defs = response.Before.DimensionDefinitions
		}
		if item.Artifact.Coordinates, err = addressCoordinates(defs, addr); err != nil {
			return changesAnswer{}, err
		}
	}
	return changes, nil
}

// plan is the answer as the command reads it. reasons says which of the two
// was asked for.
func (a changesAnswer) plan(change *affectedChange, after *core.Artifacts, reasons bool) affectedPlan {
	affected, removed := a.Affected.Items, a.Removed.Items
	var why []string
	var listed []listedArtifact
	if reasons {
		for _, item := range a.Items {
			artifact := item.Artifact.executionItem()
			if item.Kind == "REMOVED" {
				removed = append(removed, artifact)
				continue
			}
			reason := item.Reason
			if change.mode == affectedChanged && (item.Kind == "ADDED" || reason == changereason.NotLoadedBefore) {
				// A check that is not there without a path depends on it.
				reason = "depends on " + changereason.ListPaths(change.paths)
			}
			affected = append(affected, artifact)
			listed = append(listed, item.Artifact)
			why = append(why, reason)
		}
	}
	rankArtifactItems(affected)
	plan := affectedPlan{selection: after, affected: make([]verdict, len(affected)), unchanged: a.UnchangedCount, listed: listed}
	for i, l := range liveChecks(affected) {
		plan.affected[i] = verdict{Item: l.Item, Key: l.Key, Affected: true}
		if reasons {
			plan.affected[i].Reason = why[i]
		}
	}
	// What the change removes is not among its checks, so it selects nothing:
	// the line is for the reader.
	if change.mode != affectedChanged && len(removed) > 0 {
		plan.notes = []string{removedArtifactsNote(removed)}
	}
	return plan
}

// removedArtifactsNote is the line that says which checks a change removes,
// with the addresses of the first few.
func removedArtifactsNote(removed []artifactExecutionItem) string {
	sorted := liveChecks(removed)
	slices.SortFunc(sorted, func(a, b liveCheck) int { return strings.Compare(a.Key, b.Key) })
	var shown []string
	for _, l := range sorted[:min(len(sorted), changereason.ShowPaths)] {
		shown = append(shown, l.Item.URI)
	}
	return removedNote(len(removed), shown)
}
