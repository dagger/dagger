package schema

import (
	"context"
	"fmt"
	"runtime/debug"
	"slices"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/artifact/changereason"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/recipediff"
	"github.com/dagger/dagger/engine/slog"
)

// artifactChangesView is the first version with Artifacts.changes.
const artifactChangesView = AfterVersion("v1.0.1")

// artifactComparisonConcurrency is how many artifacts one comparison evaluates
// at once. Evaluating a value doesn't run a check or a generator. The limit is
// of each call on its own: evaluating runs module code, which can compare
// selections itself, and would wait forever for a slot its caller holds.
const artifactComparisonConcurrency = 100

type artifactChangesArgs struct {
	From dagql.ID[*core.Artifacts]
}

func (s *artifactsSchema) installChanges(srv *dagql.Server) {
	srv.InstallObject(dagql.NewClass[*core.ArtifactChanges](srv).View(artifactChangesView))
	srv.InstallObject(dagql.NewClass[*core.ArtifactChange](srv).View(artifactChangesView))
	core.ArtifactChangeKinds.Install(srv, artifactChangesView)
	dagql.Fields[*core.Artifacts]{
		// The result reads what the calling client's checkout says of the two
		// workspaces, so one client's is not another's.
		dagql.NodeFunc("changes", s.changes).View(artifactChangesView).
			WithInput(dagql.PerClientInput).
			Experimental("Artifact comparison APIs are likely to change.").
			Doc("Compare this selection against an earlier selection. An artifact is unchanged when nothing it is made from differs between the two selections. Today, checks and generators are built without running them, while other artifact types call the module functions that return them.").
			Args(dagql.Arg("from").Doc("The baseline selection to compare against.")),
	}.Install(srv)
	dagql.Fields[*core.ArtifactChanges]{
		dagql.Func("affected", func(_ context.Context, c *core.ArtifactChanges, _ struct{}) (*core.Artifacts, error) {
			return c.Affected.Clone(), nil
		}).Doc("Artifacts in this selection that are modified, added, or could not be compared. Evaluated values run in this selection's workspace."),
		dagql.Func("removed", func(_ context.Context, c *core.ArtifactChanges, _ struct{}) (*core.Artifacts, error) {
			return c.Removed.Clone(), nil
		}).Doc("Artifacts present in the baseline selection that are absent from this selection, excluding modules that failed to load in this selection."),
		dagql.Func("affectedCount", func(_ context.Context, c *core.ArtifactChanges, _ struct{}) (int, error) {
			return len(c.Affected.Entries), nil
		}).DoNotCacheRead("Only reads its comparison").Doc("Number of artifacts in this selection that are modified, added, or uncomparable."),
		dagql.Func("unchangedCount", func(_ context.Context, c *core.ArtifactChanges, _ struct{}) (int, error) {
			return c.Unchanged, nil
		}).DoNotCacheRead("Only reads its comparison").Doc("Number of artifacts in this selection whose inputs match the baseline."),
		dagql.Func("removedCount", func(_ context.Context, c *core.ArtifactChanges, _ struct{}) (int, error) {
			return len(c.Removed.Entries), nil
		}).DoNotCacheRead("Only reads its comparison").Doc("Number of artifacts removed from the baseline selection."),
		// Cached, so that each entry and its artifact have IDs.
		dagql.Func("items", func(_ context.Context, c *core.ArtifactChanges, _ struct{}) (dagql.Array[*core.ArtifactChange], error) {
			// Attaching an entry writes to its artifact, so each gets a copy of
			// the one in the selections, which the comparison owns.
			artifacts := slices.Concat(c.Affected.Entries, c.Removed.Entries)
			items := make(dagql.Array[*core.ArtifactChange], len(c.Items))
			for i, item := range c.Items {
				items[i] = &core.ArtifactChange{Kind: item.Kind, Artifact: artifacts[i].Clone(), Reason: item.Reason}
			}
			return items, nil
		}).Doc("Detailed entries for every affected and removed artifact, in selection order."),
	}.Install(srv)
	dagql.Fields[*core.ArtifactChange]{
		dagql.Func("artifact", func(_ context.Context, c *core.ArtifactChange, _ struct{}) (*core.Artifact, error) {
			return c.Artifact.Clone(), nil
		}).Doc("The artifact from this selection (for MODIFIED, ADDED, UNCOMPARABLE) or from the baseline selection (for REMOVED)."),
		dagql.Func("reason", func(ctx context.Context, c *core.ArtifactChange, _ struct{}) (string, error) {
			return c.Reason(ctx)
		}).DoNotCacheRead("Its comparison holds what it reads").Doc("A concise explanation of why this artifact is included in the comparison."),
	}.Install(srv)
}

func (s *artifactsSchema) changes(ctx context.Context, parent dagql.ObjectResult[*core.Artifacts], args artifactChangesArgs) (*core.ArtifactChanges, error) {
	// A comparison stands for evaluations that ran module code for this session,
	// and a later one can read more: no other session is served it.
	dagql.BindToSession(ctx)
	return keptExpansion(ctx, func(ctx context.Context) (*core.ArtifactChanges, error) {
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return nil, err
		}
		from, err := args.From.Load(ctx, srv)
		if err != nil {
			return nil, fmt.Errorf("load the baseline selection: %w", err)
		}
		return compareArtifacts(ctx, srv, from, parent)
	})
}

// The two sides of a comparison, as indices.
const (
	baselineSide = 0
	comparedSide = 1
)

// artifactVerdict is what a comparison says of one artifact of the compared
// selection.
type artifactVerdict struct {
	artifact *core.Artifact
	// baseline is its match, set when the two are to be evaluated.
	baseline *core.Artifact
	// kind is empty for an unchanged artifact, and until the recipes of a
	// matched pair are compared.
	kind core.ArtifactChangeKind
	// reason is set when it is known without the recipes, and diff otherwise.
	reason string
	diff   *recipediff.Diff
	values [2]artifactValue
}

// artifactValue is what evaluating one side of a pair gave.
type artifactValue struct {
	result dagql.AnyObjectResult
	// reads is what a check reads, where that is known apart from its identity.
	reads dagql.Nullable[dagql.ObjectResult[*core.Directory]]
	err   error
}

func (v *artifactVerdict) uncomparable(reason string) {
	v.kind, v.reason, v.baseline = core.ArtifactUncomparable, reason, nil
}

// compareArtifacts compares the items of parent against those of from. No
// artifact is taken as unchanged for lack of information.
func compareArtifacts(
	ctx context.Context,
	srv *dagql.Server,
	from, parent dagql.ObjectResult[*core.Artifacts],
) (*core.ArtifactChanges, error) {
	// Listing reads the workspaces too, so this comes first.
	recordWorkspaceReadBase(ctx, from.Self().Entries, parent.Self().Entries)

	view := currentCallView(ctx)
	var items [2][]*core.Artifact
	var errs [2]error
	var listing sync.WaitGroup
	for side, selection := range []dagql.ObjectResult[*core.Artifacts]{baselineSide: from, comparedSide: parent} {
		listing.Go(func() {
			errs[side] = recoverPanic(ctx, func() (err error) {
				items[side], err = listArtifactItems(ctx, srv, selection, view)
				return err
			})
		})
	}
	listing.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The error says which side could not be listed: a caller that can do
	// without the baseline takes all of this selection as affected.
	if err := errs[comparedSide]; err != nil {
		return nil, fmt.Errorf("list the artifacts of the selection: %w", err)
	}
	if err := errs[baselineSide]; err != nil {
		return nil, fmt.Errorf("list the artifacts of the baseline selection: %w", err)
	}

	verdicts, removed := matchArtifacts(items[baselineSide], items[comparedSide])
	// Many artifacts are reached through the same collections: evaluate each of
	// those once.
	evalCtx := core.WithSharedArtifactCollections(ctx)
	var evaluating errgroup.Group
	evaluating.SetLimit(artifactComparisonConcurrency)
	for _, v := range verdicts {
		if v.baseline == nil {
			continue
		}
		for side, item := range []*core.Artifact{baselineSide: v.baseline, comparedSide: v.artifact} {
			evaluating.Go(func() error {
				v.values[side].err = recoverPanic(ctx, func() (err error) {
					v.values[side].result, err = evaluateForComparison(evalCtx, item)
					return err
				})
				return nil
			})
		}
	}
	_ = evaluating.Wait()
	// An evaluation that was cut short says nothing of its artifact.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, v := range verdicts {
		if v.baseline == nil {
			continue
		}
		switch before, after := v.values[baselineSide].err, v.values[comparedSide].err; {
		case before != nil && after != nil:
			v.uncomparable(changereason.CannotCompare + ": " + changereason.FirstLine(after.Error()))
		case before != nil:
			v.uncomparable(changereason.NotLoadedBefore + ": " + changereason.FirstLine(before.Error()))
		case after != nil:
			v.uncomparable(changereason.NotLoadedWith + ": " + changereason.FirstLine(after.Error()))
		}
	}
	if err := readComparedChecks(ctx, srv, verdicts); err != nil {
		return nil, err
	}
	if err := compareArtifactRecipes(ctx, srv, verdicts); err != nil {
		return nil, err
	}

	explainer := &artifactExplainer{
		before: soleWorkspace(items[baselineSide]),
		after:  soleWorkspace(items[comparedSide]),
	}
	result := &core.ArtifactChanges{Items: []*core.ArtifactChange{}}
	var affected []*core.Artifact
	var listed []*artifactVerdict
	for _, v := range verdicts {
		if v.kind == "" {
			result.Unchanged++
			continue
		}
		affected = append(affected, v.artifact)
		listed = append(listed, v)
	}
	result.Affected = parent.Self().Subset(items[comparedSide], affected)
	result.Removed = from.Self().Subset(items[baselineSide], removed)
	for i, v := range listed {
		reason := func(context.Context) (string, error) { return v.reason, nil }
		if v.diff != nil {
			diff := v.diff
			reason = func(ctx context.Context) (string, error) { return explainer.explain(ctx, diff) }
		}
		result.Items = append(result.Items, &core.ArtifactChange{Kind: v.kind, Artifact: result.Affected.Entries[i].Clone(), Reason: reason})
	}
	for _, entry := range result.Removed.Entries {
		reason := "removed artifact"
		if entry.TypeName == "Check" {
			reason = "removed check"
		}
		result.Items = append(result.Items, &core.ArtifactChange{
			Kind:     core.ArtifactRemoved,
			Artifact: entry.Clone(),
			Reason:   func(context.Context) (string, error) { return reason, nil },
		})
	}
	return result, nil
}

// recoverPanic runs fn, a part of a comparison, giving a panic in it as its
// error. A resolver recovers what panics in it, but not what panics on another
// goroutine: that ends the engine.
func recoverPanic(ctx context.Context, fn func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.ErrorContext(ctx, "panic while comparing artifacts", "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return fn()
}

// listArtifactItems lists a selection's items as the one result its items field
// gives, so that no result is made for each item.
func listArtifactItems(ctx context.Context, srv *dagql.Server, selection dagql.ObjectResult[*core.Artifacts], view call.View) ([]*core.Artifact, error) {
	var listed dagql.AnyResult
	if err := srv.Select(ctx, selection, &listed, dagql.Selector{Field: "items", View: view}); err != nil {
		return nil, err
	}
	list, ok := listed.Unwrap().(dagql.Enumerable)
	if !ok {
		return nil, fmt.Errorf("artifact items: unexpected %T", listed.Unwrap())
	}
	items := make([]*core.Artifact, list.Len())
	for i := range items {
		item, err := list.Nth(i + 1)
		if err != nil {
			return nil, err
		}
		if items[i], ok = dagql.UnwrapAs[*core.Artifact](item); !ok {
			return nil, fmt.Errorf("artifact items: unexpected item %T", item)
		}
	}
	return items, nil
}

func artifactMatchKey(a *core.Artifact) string {
	keys := a.MatrixDimensionKeys()
	coordinates := make([]struct{ Dimension, Key string }, len(keys))
	for i, key := range keys {
		coordinates[i].Dimension, coordinates[i].Key = key.Dimension, key.Key
	}
	return artifact.MatchKey(a.ModuleName, a.Path, coordinates)
}

// matchArtifacts matches the artifacts of the two selections. It gives a verdict
// for each of the compared ones, in their order, and lists those the change
// removes, in the baseline's order. The verdict of a pair that is yet to be
// evaluated has a baseline.
//
// A module that a side could not load has a load failure in place of its
// artifacts. Its artifacts on the other side are not known to be added or gone.
func matchArtifacts(baseline, compared []*core.Artifact) ([]*artifactVerdict, []*core.Artifact) {
	unloaded := func(items []*core.Artifact) map[string]bool {
		modules := map[string]bool{}
		for _, item := range items {
			if item.LoadFailure != nil {
				modules[item.ModuleName] = true
			}
		}
		return modules
	}
	unloadedBefore, unloadedAfter := unloaded(baseline), unloaded(compared)
	before := make(map[string]*core.Artifact, len(baseline))
	for _, item := range baseline {
		before[artifactMatchKey(item)] = item
	}
	verdicts := make([]*artifactVerdict, len(compared))
	present := make(map[string]bool, len(compared))
	for i, item := range compared {
		key := artifactMatchKey(item)
		present[key] = true
		v := &artifactVerdict{artifact: item}
		verdicts[i] = v
		match := before[key]
		switch {
		case item.LoadFailure != nil:
			v.uncomparable(changereason.CannotCompare + ": " + changereason.FirstLine(item.LoadFailure.Message))
		case match == nil && unloadedBefore[item.ModuleName], match != nil && match.LoadFailure != nil:
			v.uncomparable(changereason.NotLoadedBefore)
		case match == nil:
			v.kind, v.reason = core.ArtifactAdded, "new artifact"
			if item.TypeName == "Check" {
				v.reason = "new check"
			}
		case takesConversation(item) || takesConversation(match):
			v.uncomparable(changereason.CannotCompare + ": it takes a conversation, so it has no value of its own")
		default:
			v.baseline = match
		}
	}
	var removed []*core.Artifact
	for _, item := range baseline {
		if item.LoadFailure == nil && !unloadedAfter[item.ModuleName] && !present[artifactMatchKey(item)] {
			removed = append(removed, item)
		}
	}
	return verdicts, removed
}

// takesConversation reports whether the artifact's value is made of a
// conversation, which only composing it supplies.
func takesConversation(a *core.Artifact) bool {
	return a.TypeName == "Expertise" || core.ConversationArgument(a) != ""
}

// evaluateForComparison evaluates an artifact for the recipe of its value. It
// runs no check and no generator, here or on a cloud engine, and labels the
// value for no caller.
func evaluateForComparison(ctx context.Context, item *core.Artifact) (dagql.AnyObjectResult, error) {
	// A selection that picks by a collection key holds its artifacts in a view of
	// the picked keys, which an edit changes whether or not the artifact reads
	// what was edited.
	item = item.Clone()
	item.View = nil
	var value dagql.AnyObjectResult
	if err := evaluateArtifact(ctx, item, &value); err != nil {
		return nil, err
	}
	return value, nil
}

// readComparedChecks asks the checks of each pair what they read, where both
// workspaces are the calling client's checkout: two staleness checks of an SDK
// that read the same files are the same check, though their recipes differ. A
// workspace given by a Git URL is not asked, as generation can read its Git
// metadata, which its copies don't have.
func readComparedChecks(ctx context.Context, srv *dagql.Server, verdicts []*artifactVerdict) error {
	checkouts := map[uint64]bool{}
	isCheckout := func(ws dagql.ObjectResult[*core.Workspace]) bool {
		if ws.Self() == nil {
			return false
		}
		id, err := ws.ID()
		if err != nil {
			return false
		}
		is, known := checkouts[id.EngineResultID()]
		if !known {
			checkout, err := asCheckoutWorkspace(ctx, ws)
			if err != nil {
				slog.DebugContext(ctx, "could not tell whether a workspace is the client's checkout", "error", err)
			}
			is = err == nil && checkout != nil
			checkouts[id.EngineResultID()] = is
		}
		return is
	}
	var reading errgroup.Group
	reading.SetLimit(artifactComparisonConcurrency)
	for _, v := range verdicts {
		if v.baseline == nil || !isSDKStaleCheck(v.values[baselineSide].result) || !isSDKStaleCheck(v.values[comparedSide].result) {
			continue
		}
		if !isCheckout(v.baseline.Workspace) || !isCheckout(v.artifact.Workspace) {
			continue
		}
		for side := range v.values {
			reading.Go(func() error {
				value := &v.values[side]
				if err := recoverPanic(ctx, func() error {
					return srv.Select(ctx, value.result, &value.reads, dagql.Selector{Field: "__reads"})
				}); err != nil {
					// The checks are then compared themselves.
					slog.WarnContext(ctx, "could not tell what a check reads", "error", err)
					value.reads = dagql.Null[dagql.ObjectResult[*core.Directory]]()
				}
				return nil
			})
		}
	}
	_ = reading.Wait()
	return ctx.Err()
}

func isSDKStaleCheck(value dagql.AnyObjectResult) bool {
	check, ok := dagql.UnwrapAs[*core.Check](value)
	if !ok {
		return false
	}
	_, ok = generatedSDK(check)
	return ok
}

// compareArtifactRecipes settles the pairs that were evaluated: a pair whose
// recipes the engine holds equal is unchanged.
func compareArtifactRecipes(ctx context.Context, srv *dagql.Server, verdicts []*artifactVerdict) error {
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	walker := newRecipeWalker(cache, srv)
	for _, v := range verdicts {
		if v.baseline == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		before, after := v.values[baselineSide], v.values[comparedSide]
		var a, b dagql.AnyResult = before.result, after.result
		if before.reads.Valid && after.reads.Valid {
			a, b = before.reads.Value, after.reads.Value
		}
		diff, err := compareResultRecipes(walker, a, b)
		switch {
		case err != nil:
			v.uncomparable(changereason.CannotCompare + ": " + changereason.FirstLine(err.Error()))
		case !diff.Same:
			v.kind, v.diff = core.ArtifactModified, diff
		}
	}
	return nil
}

// recordWorkspaceReadBase records for the session that filtered reads of the
// compared workspace's commit can be made from the baseline's
// (comparedReadRoot). It only saves copying, so nothing fails for it.
func recordWorkspaceReadBase(ctx context.Context, baseline, compared []*core.Artifact) {
	base, ok := commitTree(soleWorkspace(baseline))
	if !ok {
		return
	}
	tree, ok := commitTree(soleWorkspace(compared))
	if !ok {
		return
	}
	err := func() error {
		query, err := core.CurrentQuery(ctx)
		if err != nil {
			return err
		}
		bases, err := query.SessionWorkspaceReadBases(ctx)
		if err != nil || bases == nil {
			return err
		}
		baseDigest, err := dagql.ValueDigest(ctx, base)
		if err != nil {
			return err
		}
		treeDigest, err := dagql.ValueDigest(ctx, tree)
		if err != nil || treeDigest == baseDigest {
			return err
		}
		changes, err := core.NewChangeset(ctx, base, tree)
		if err != nil {
			return err
		}
		bases.Add(treeDigest, changes)
		return nil
	}()
	if err != nil {
		slog.WarnContext(ctx, "could not record the baseline's tree for workspace reads", "error", err)
	}
}

// commitTree returns the engine's checkout of the Git commit that a workspace
// reads, or that its edits are made to. Only such trees are read from one
// another: a copy takes a directory's extended attributes, which comparing two
// trees mostly doesn't look at, and Git stores none. There is none for a sparse
// workspace without edits, whose tree would have to be checked out.
func commitTree(ws dagql.ObjectResult[*core.Workspace]) (tree dagql.ObjectResult[*core.Directory], ok bool) {
	if ws.Self() == nil {
		return tree, false
	}
	if _, ofCommit := ws.Self().SourceGitRef(); !ofCommit {
		return tree, false
	}
	switch src := ws.Self().Source().(type) {
	case *core.WorkspaceSourceGitRef:
		if src.Sparse == nil {
			tree, ok = ws.Self().SourceDirectory()
		}
	case *core.WorkspaceSourceOverlay:
		if changes := src.Changes.Self(); changes != nil && changes.Before.Self() != nil {
			tree, ok = changes.Before, true
		}
	}
	return tree, ok
}

// soleWorkspace is the one workspace of the artifacts, or zero if they don't
// have just one.
func soleWorkspace(items []*core.Artifact) dagql.ObjectResult[*core.Workspace] {
	var none, sole dagql.ObjectResult[*core.Workspace]
	var soleID uint64
	for _, item := range items {
		if item.Workspace.Self() == nil {
			return none
		}
		id, err := item.Workspace.ID()
		if err != nil || soleID != 0 && id.EngineResultID() != soleID {
			return none
		}
		sole, soleID = item.Workspace, id.EngineResultID()
	}
	return sole
}

// computedOnce holds a value that is computed once, except that what a canceled
// request computes is not kept.
type computedOnce[T any] struct {
	mu    sync.Mutex
	done  bool
	value T
}

func (c *computedOnce[T]) get(ctx context.Context, compute func() T) T {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return c.value
	}
	value := compute()
	if ctx.Err() == nil {
		c.value, c.done = value, true
	}
	return value
}

// artifactExplainer says why the artifacts of one comparison are modified. It
// reads what changed only when a reason needs it, and each thing once.
type artifactExplainer struct {
	before, after dagql.ObjectResult[*core.Workspace]

	changed computedOnce[[]string]
	facts   sync.Map // [2]string handles to *computedOnce[changereason.Facts]
}

func (e *artifactExplainer) explain(ctx context.Context, diff *recipediff.Diff) (string, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return "", err
	}
	var changed []string
	if slices.ContainsFunc(diff.Differences, readsChangedPaths) {
		changed = e.changed.get(ctx, func() []string {
			paths, err := workspaceChangedPaths(ctx, srv, e.before, e.after)
			if err != nil {
				// The reason then says less.
				slog.DebugContext(ctx, "could not read what changed between two workspaces", "error", err)
			}
			return paths
		})
	}
	reason := changereason.Explain(diff.Differences, diff.Truncated, func(d recipediff.Difference) changereason.Facts {
		if d.Lazy || d.A == "" || d.B == "" {
			return changereason.Facts{}
		}
		once, _ := e.facts.LoadOrStore([2]string{d.A, d.B}, &computedOnce[changereason.Facts]{})
		return once.(*computedOnce[changereason.Facts]).get(ctx, func() changereason.Facts {
			facts, err := readDifferenceFacts(ctx, srv, d)
			if err != nil {
				slog.DebugContext(ctx, "could not read what changed", "type", d.Type, "error", err)
			}
			return facts
		})
	}, changed)
	return reason, ctx.Err()
}

// readsChangedPaths reports whether the reason of a difference names paths of
// the change.
func readsChangedPaths(d recipediff.Difference) bool {
	if d.Kind != recipediff.Objects {
		return false
	}
	switch changereason.BaseType(d.Type) {
	case "Directory", "File", "Module":
		return true
	}
	return false
}

// loadHandle loads the object a handle of a difference names.
func loadHandle(ctx context.Context, srv *dagql.Server, handle string) (dagql.AnyObjectResult, error) {
	var id call.ID
	if err := id.Decode(handle); err != nil {
		return nil, err
	}
	loaded, err := srv.LoadType(ctx, &id)
	if err != nil {
		return nil, err
	}
	object, ok := loaded.(dagql.AnyObjectResult)
	if !ok {
		return nil, fmt.Errorf("%s is not an object", id.Type().NamedType())
	}
	return object, nil
}

// moduleDependencyLevels is how far down a module's dependencies are read for
// their sources.
const moduleDependencyLevels = 3

// readDifferenceFacts reads what the two objects of a difference say: which
// paths differ between two directories, what a module is called.
func readDifferenceFacts(ctx context.Context, srv *dagql.Server, d recipediff.Difference) (changereason.Facts, error) {
	var facts changereason.Facts
	typeName := changereason.BaseType(d.Type)
	switch typeName {
	case "Directory", "File", "Module":
	default:
		return facts, nil
	}
	after, err := loadHandle(ctx, srv, d.B)
	if err != nil {
		return facts, err
	}
	switch typeName {
	case "Directory":
		before, err := loadHandle(ctx, srv, d.A)
		if err != nil {
			return facts, err
		}
		beforeID, err := before.ID()
		if err != nil {
			return facts, err
		}
		var changes dagql.ObjectResult[*core.Changeset]
		if err := srv.Select(ctx, after, &changes, dagql.Selector{
			Field: "changes",
			Args:  []dagql.NamedInput{{Name: "from", Value: dagql.NewID[*core.Directory](beforeID)}},
		}); err != nil {
			return facts, err
		}
		facts.Paths, err = changesetAllPaths(ctx, changes.Self())
		return facts, err
	case "File":
		var name dagql.String
		if err := srv.Select(ctx, after, &name, dagql.Selector{Field: "name"}); err != nil {
			return facts, err
		}
		if name != "" {
			facts.Paths = []string{string(name)}
		}
	case "Module":
		mod, ok := dagql.UnwrapAs[*core.Module](after)
		if !ok {
			return facts, fmt.Errorf("unexpected module %T", after.Unwrap())
		}
		module := moduleSources(mod, moduleDependencyLevels)
		facts.Module, facts.Sources = module.Name, module.SourceDirs()
	}
	return facts, nil
}

// moduleSources reads where a module and its dependencies, levels down, are.
func moduleSources(mod *core.Module, levels int) changereason.Module {
	result := changereason.Module{Name: mod.Name()}
	if mod.Source.Valid && mod.Source.Value.Self() != nil {
		src := mod.Source.Value.Self()
		result.Source = &changereason.ModuleSource{
			Kind:              string(src.Kind),
			SourceRootSubpath: src.SourceRootSubpath,
			SourceSubpath:     src.SourceSubpath,
			OriginalSubpath:   src.OriginalSubpath,
		}
	}
	if levels > 0 && mod.Deps != nil {
		for _, dep := range mod.Deps.Mods() {
			if loaded := dep.ModuleResult(); loaded.Self() != nil {
				result.Dependencies = append(result.Dependencies, moduleSources(loaded.Self(), levels-1))
			}
		}
	}
	return result
}

// changesetAllPaths lists the paths a changeset adds, modifies and removes. A
// directory's path ends with a slash.
func changesetAllPaths(ctx context.Context, changes *core.Changeset) ([]string, error) {
	paths, err := changes.ComputePaths(ctx)
	if err != nil {
		return nil, err
	}
	return slices.Concat(paths.Added, paths.Modified, paths.Removed), nil
}

// workspaceChangedPaths lists the paths that differ between two workspaces. It
// reads no whole workspace of a client's host.
func workspaceChangedPaths(ctx context.Context, srv *dagql.Server, before, after dagql.ObjectResult[*core.Workspace]) ([]string, error) {
	if before.Self() == nil || after.Self() == nil {
		return nil, nil
	}
	var paths []string
	addOverlays := func() error {
		for _, ws := range []*core.Workspace{before.Self(), after.Self()} {
			changes, edited := ws.OverlayChanges()
			if !edited {
				continue
			}
			more, err := changesetAllPaths(ctx, changes.Self())
			if err != nil {
				return err
			}
			paths = append(paths, more...)
		}
		return nil
	}
	beforeRef, beforeIsGit := before.Self().SourceGitRef()
	afterRef, afterIsGit := after.Self().SourceGitRef()
	switch {
	case beforeIsGit && afterIsGit:
		// Two commits, each with its own edits on top.
		committed, err := commitChangedPaths(ctx, srv, beforeRef, afterRef)
		if err != nil {
			return nil, err
		}
		paths = committed
		if err := addOverlays(); err != nil {
			return nil, err
		}
	case before.Self().ClientLocalBase() && after.Self().ClientLocalBase() &&
		before.Self().HostPath() == after.Self().HostPath() && before.Self().ClientID == after.Self().ClientID:
		// Two sets of edits on one host directory.
		if err := addOverlays(); err != nil {
			return nil, err
		}
	default:
		changes, err := (&workspaceSchema{}).workspaceChangesBetween(ctx, before, after)
		if err != nil {
			return nil, err
		}
		if paths, err = changesetAllPaths(ctx, changes.Self()); err != nil {
			return nil, err
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// commitChangedPaths lists the paths that differ between the trees of two refs.
func commitChangedPaths(ctx context.Context, srv *dagql.Server, before, after dagql.Result[*core.GitRef]) ([]string, error) {
	if before.Self().Ref != nil && after.Self().Ref != nil && before.Self().Ref.SHA == after.Self().Ref.SHA {
		return nil, nil
	}
	commit := func(ref dagql.Result[*core.GitRef]) (inst dagql.ObjectResult[*core.GitCommit], _ error) {
		id, err := ref.ID()
		if err != nil {
			return inst, err
		}
		loaded, err := dagql.NewID[*core.GitRef](id).Load(ctx, srv)
		if err != nil {
			return inst, err
		}
		err = srv.Select(ctx, loaded, &inst, dagql.Selector{Field: "targetCommit"})
		return inst, err
	}
	base, err := commit(before)
	if err != nil {
		return nil, err
	}
	head, err := commit(after)
	if err != nil {
		return nil, err
	}
	baseID, err := base.ID()
	if err != nil {
		return nil, err
	}
	var changes dagql.ObjectResult[*core.Changeset]
	if err := srv.Select(ctx, head, &changes, dagql.Selector{
		Field: "changes",
		Args:  []dagql.NamedInput{{Name: "against", Value: dagql.Opt(dagql.NewID[*core.GitCommit](baseID))}},
	}); err != nil {
		return nil, err
	}
	return changesetAllPaths(ctx, changes.Self())
}
