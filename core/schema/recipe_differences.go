package schema

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/recipediff"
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
// It reads the calls the cache holds for the results and never evaluates
// anything. The two IDs of a pair must be handles to results the caller's
// session can load; they are loaded as any other ID is. The handles it returns
// for the objects inside the recipes are not loaded or claimed: loading one
// goes through the same checks when the caller does it.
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
	walker := recipediff.NewWalker(&recipeSource{cache: cache, srv: srv, moduleTypes: map[string]bool{}, stored: map[uint64]*recipediff.Stored{}})
	out := make([]recipePair, len(args.A))
	for i := range args.A {
		diff, err := s.compareRecipes(ctx, srv, walker, args.A[i], args.B[i])
		if err != nil {
			out[i].Error = err.Error()
			continue
		}
		out[i].Diff = diff
	}
	enc, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return core.JSON(enc), nil
}

func (s *querySchema) compareRecipes(ctx context.Context, srv *dagql.Server, walker *recipediff.Walker, a, b dagql.AnyID) (*recipediff.Diff, error) {
	resultIDs := [2]uint64{}
	for i, any := range []dagql.AnyID{a, b} {
		id, err := any.ID()
		if err != nil {
			return nil, err
		}
		res, err := srv.LoadType(ctx, id)
		if err != nil {
			return nil, err
		}
		loaded, err := res.ID()
		if err != nil {
			return nil, err
		}
		resultIDs[i] = loaded.EngineResultID()
	}
	return walker.Compare(resultIDs[0], resultIDs[1])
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
	if obj, ok := dagql.UnwrapAs[*core.ModuleObject](view.Value); ok && res.Module && res.Content {
		res.Stored = func() *recipediff.Stored {
			if stored, done := s.stored[id]; done {
				return stored
			}
			stored := storedOf(obj)
			s.stored[id] = stored
			return stored
		}
	}
	return res, true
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
