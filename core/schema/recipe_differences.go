package schema

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/recipediff"
	"github.com/dagger/dagger/engine/slog"
)

type recipeDifferencesArgs struct {
	A dagql.ArrayInput[dagql.AnyID]
	B dagql.ArrayInput[dagql.AnyID]
}

// recipePair is the answer for one pair of IDs: the differences, or why the
// pair could not be compared.
type recipePair struct {
	*recipediff.Diff
	Error string `json:"error,omitempty"`
}

// recipeDifferences answers where the recipes that made two objects part. Each
// pair of IDs gets one answer, in the order given.
//
// It reads the calls the cache holds for the results and evaluates nothing,
// but for the observed directories two checks differ in, to tell whether a
// record of a run holds for both and which paths differ. The two IDs of a pair
// must be handles to
// results the caller's session can load; they are loaded as any other ID is.
// The handles it returns for the objects inside the recipes are not loaded or
// claimed: loading one goes through the same checks when the caller does it.
func (s *querySchema) recipeDifferences(ctx context.Context, _ *core.Query, args recipeDifferencesArgs) (core.JSON, error) {
	if len(args.A) != len(args.B) {
		return nil, fmt.Errorf("a has %d IDs and b has %d: they are compared in pairs", len(args.A), len(args.B))
	}
	for _, list := range []dagql.ArrayInput[dagql.AnyID]{args.A, args.B} {
		for _, id := range list {
			id, err := id.ID()
			if err != nil {
				return nil, err
			}
			if !id.IsHandle() {
				return nil, fmt.Errorf("an ID given to compare must be a handle to an object, as the id field returns it")
			}
		}
	}
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	walker := newRecipeWalker(cache, srv)
	out := make([]recipePair, len(args.A))
	ctx, treeDigests := core.CountTreeDigests(ctx)
	for i := range args.A {
		diff, err := s.compareRecipes(ctx, srv, walker, args.A[i], args.B[i])
		if err != nil {
			out[i].Error = err.Error()
			continue
		}
		out[i].Diff = diff
	}
	asked, ran := treeDigests()
	slog.DebugContext(ctx, "compared recipes", "pairs", len(args.A), "treeDigestsAsked", asked, "treeDigestsRan", ran)
	enc, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return core.JSON(enc), nil
}

func (s *querySchema) compareRecipes(ctx context.Context, srv *dagql.Server, walker *recipediff.Walker, a, b dagql.AnyID) (*recipediff.Diff, error) {
	results := [2]dagql.AnyResult{}
	for i, any := range []dagql.AnyID{a, b} {
		id, err := any.ID()
		if err != nil {
			return nil, err
		}
		results[i], err = srv.LoadType(ctx, id)
		if err != nil {
			return nil, err
		}
	}
	return compareResultRecipes(ctx, srv, walker, results[0], results[1])
}

// compareResultRecipes says where the recipes that made two results part.
func compareResultRecipes(ctx context.Context, srv *dagql.Server, walker *recipediff.Walker, a, b dagql.AnyResult) (*recipediff.Diff, error) {
	resultIDs := [2]uint64{}
	var objects, checks []dagql.AnyResult
	for i, res := range []dagql.AnyResult{a, b} {
		// A check's address only labels it, and the shortest one depends on the
		// other checks of its workspace. What runs is the check without it (see
		// checkSchema.sync), so that is what is compared. The label also holds
		// the workspace its caller planned the check in, and the label of a
		// generator holds just that: two callers' labels differ by their
		// workspaces, which the plan under each leaves out.
		if check, ok := dagql.UnwrapAs[*core.Check](res); ok {
			if check.Unaddressed.Self() != nil {
				res = check.Unaddressed
			}
			checks = append(checks, res)
		} else if generator, ok := dagql.UnwrapAs[*core.Generator](res); ok && generator.Unlabelled.Self() != nil {
			res = generator.Unlabelled
		}
		objects = append(objects, res)
		loaded, err := res.ID()
		if err != nil {
			return nil, err
		}
		resultIDs[i] = loaded.EngineResultID()
	}
	// The answer tells of what the observed directories under the two hold,
	// which a module that asks has then read.
	dagql.ReadAllObserved(ctx, objects...)
	// What a check's run leaves out of its identity, the cache's own lookup
	// decides, before the walk, which only explains.
	var read []dagql.ObservedReads
	// unread is set when no recorded run could be used for the first check's
	// observed directories, whether none exists, none matches them, one is not
	// one this session could take, or the comparison failed before it found
	// one. What the check reads of them is not known, which differs from a run
	// having read all of them.
	var unread bool
	if len(checks) == 2 && resultIDs[0] != resultIDs[1] {
		same, held, err := core.CompareCheckRuns(ctx, checks[0], checks[1])
		if err != nil {
			slog.WarnContext(ctx, "checks are compared by their recipes alone", "error", err)
		} else if same {
			return &recipediff.Diff{Same: true}, nil
		}
		read = held
		unread = held == nil
	}
	diff, err := walker.Compare(resultIDs[0], resultIDs[1])
	if err != nil {
		return nil, err
	}
	// The paths are this pair's, and the walk keeps what it found for others.
	diff.Differences = slices.Clone(diff.Differences)
	for i := range diff.Differences {
		d := &diff.Differences[i]
		if d.Kind != recipediff.Objects || d.A == "" || d.B == "" || strings.Trim(d.Type, "[]!") != "ObservedDirectory" {
			continue
		}
		if unread {
			// Naming every path that changed would say the check reads them.
			d.Unread = true
			continue
		}
		if d.Paths, err = core.ObservedChanges(ctx, srv, d.A, d.B, read); err != nil {
			slog.WarnContext(ctx, "observed directories that differ are not read", "error", err)
		}
	}
	return diff, nil
}

// newRecipeWalker returns a walker over the recipes the engine's cache holds. It
// compares pairs one at a time.
func newRecipeWalker(cache *dagql.Cache, srv *dagql.Server) *recipediff.Walker {
	return recipediff.NewWalker(&recipeSource{cache: cache, srv: srv, moduleTypes: map[string]bool{}, stored: map[uint64]*recipediff.Stored{}})
}

// recipeSource is the engine's cache as the walk reads it.
type recipeSource struct {
	cache *dagql.Cache
	srv   *dagql.Server
	// moduleTypes memoizes whether a type is one a module defines.
	moduleTypes map[string]bool
	// stored memoizes what a module object holds, by result.
	stored map[uint64]*recipediff.Stored
}

var _ recipediff.Source = (*recipeSource)(nil)

func (s *recipeSource) Result(id uint64) (recipediff.Result, bool) {
	view, ok := s.cache.ResultView(id)
	if !ok {
		return recipediff.Result{}, false
	}
	typeName := resultCallTypeName(view.Call.Type)
	res := recipediff.Result{
		Call:    view.Call,
		Content: view.Content != "",
		Module:  s.isModuleType(typeName),
		// Only a directory or a file is read for its content, which is when
		// reading what is still lazy runs the calls that make it.
		Lazy: view.Pending && (typeName == "Directory" || typeName == "File"),
	}
	// The content digest of most objects that a call made counts the call as
	// well, so the call's inputs say why two of them differ. What an object holds
	// can be computed from an input, and then says less than the input does.
	if obj, ok := dagql.UnwrapAs[*core.ModuleObject](view.Value); ok && res.Module && view.Call.IdentifiedByContentAlone() {
		res.Stored = func() *recipediff.Stored { return s.storedOf(id, obj) }
	}
	return res, true
}

// storedOf reads what the module object of a result holds, once for each result.
func (s *recipeSource) storedOf(id uint64, obj *core.ModuleObject) *recipediff.Stored {
	if stored, done := s.stored[id]; done {
		return stored
	}
	stored := storedOf(obj, s.moduleObject)
	s.stored[id] = stored
	return stored
}

// moduleObject reads the module object that a handle in a field of holder names,
// by its fields, as the content digest of holder takes it. It says no for a
// handle of anything else, for an object that is not holder's module's own when
// ownOnly says so, and for an object the cache does not hold as it was made. The
// module is told by how it was loaded, which reads no source, so that no module
// object is taken for its own where the content digest does not take it for one.
//
// A result that the cache holds only stored, after a restart or from a merge,
// has no value to read here. A field of a decoded holder does not name one:
// decoding a module object loads, and so decodes, every result its fields name.
func (s *recipeSource) moduleObject(holder *core.ModuleObject, id *call.ID, ownOnly bool) (recipediff.StoredValue, bool) {
	resultID := id.EngineResultID()
	view, ok := s.cache.ResultView(resultID)
	if !ok {
		return recipediff.StoredValue{}, false
	}
	obj, ok := dagql.UnwrapAs[*core.ModuleObject](view.Value)
	if !ok || obj.TypeDef == nil || ownOnly && !core.IsModuleObjectOfAsLoaded(obj, holder.Module) {
		return recipediff.StoredValue{}, false
	}
	stored := s.storedOf(resultID, obj)
	if stored == nil {
		return recipediff.StoredValue{}, false
	}
	object := recipediff.StoredValue{
		Kind:    recipediff.StoredMap,
		Result:  resultID,
		Type:    obj.TypeDef.Name,
		Entries: make(map[string]recipediff.StoredValue, len(stored.Fields)),
	}
	for _, field := range stored.Fields {
		object.Entries[field.Name] = field.Value
	}
	return object, true
}

func (s *recipeSource) EquivalentResults(a, b uint64) bool {
	return s.cache.EquivalentResults(a, b)
}

func (s *recipeSource) EquivalentCalls(a, b *dagql.ResultCall) bool {
	return s.cache.EquivalentCalls(a, b)
}

// isModuleType reports whether objects of the type are the own objects of a
// module. A type this session's schema does not have is taken to be one: core
// types are always there.
func (s *recipeSource) isModuleType(name string) bool {
	if is, ok := s.moduleTypes[name]; ok {
		return is
	}
	is := true
	if class, ok := s.srv.ObjectType(name); ok {
		_, is = class.Typed().(*core.ModuleObject)
	}
	s.moduleTypes[name] = is
	return is
}

func resultCallTypeName(t *dagql.ResultCallType) string {
	for t != nil && t.NamedType == "" {
		t = t.Elem
	}
	if t == nil {
		return ""
	}
	return t.NamedType
}
