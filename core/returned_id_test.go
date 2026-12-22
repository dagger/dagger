package core

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

// returnedIDRecipeTest is a dagql server with two fields that count their
// runs, and a context to load IDs in, for the tests of what a module
// function's returned ID loads as. The recipe-form ID of either field is the
// ID a module function can write without any call to the API.
type returnedIDRecipeTest struct {
	ctx  context.Context
	dag  *dagql.Server
	runs atomic.Int32
}

// newReturnedIDRecipeTest installs the counting fields on dag, which already
// has the TypeDef class.
func newReturnedIDRecipeTest(t *testing.T, dag *dagql.Server) *returnedIDRecipeTest {
	t.Helper()
	e := &returnedIDRecipeTest{dag: dag}
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*Error]{Typed: &Error{}}))
	dagql.Fields[*Query]{
		dagql.Func("countedValue", func(context.Context, *Query, struct{}) (*TypeDef, error) {
			e.runs.Add(1)
			return &TypeDef{}, nil
		}),
		dagql.Func("countedError", func(context.Context, *Query, struct{}) (*Error, error) {
			e.runs.Add(1)
			return NewError("counted"), nil
		}),
	}.Install(dag)

	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID: "returned-id-client", SessionID: "returned-id-session",
	})
	e.ctx = dagql.ContextWithServer(ctx, dag)
	return e
}

// countedValueRecipeID is the recipe-form ID of countedValue.
func countedValueRecipeID(t *testing.T) string {
	t.Helper()
	encoded, err := call.New().Append((&TypeDef{}).Type(), "countedValue").Encode()
	require.NoError(t, err)
	return encoded
}

// An ID a module function returns as the base of a collection loads only as a
// handle to an existing result. A recipe-form ID is refused before any field in
// it runs.
func TestReturnedCollectionBaseLoadsOnlyAsHandle(t *testing.T) {
	obj, dag := collectionTestObject(t, TypeDefKindString, []any{"a", "b"})
	e := newReturnedIDRecipeTest(t, dag)
	obj.Fields = map[string]any{"Keys": []any{"a"}, collectionBaseField: countedValueRecipeID(t)}

	err := obj.restoreCollectionBase(e.ctx)

	require.ErrorContains(t, err, "expected attached result ID")
	require.Zero(t, e.runs.Load(), "the field did not run")
}

// The base of a collection nested in a private field loads as the base of a
// collection does: only as a handle to an existing result.
func TestReturnedPrivateCollectionBaseLoadsOnlyAsHandle(t *testing.T) {
	e := newReturnedIDRecipeTest(t, newTypeDefTestDag(t))

	_, err := privateCollectionSDKInput(e.ctx, map[string]any{collectionBaseField: countedValueRecipeID(t)})

	require.ErrorContains(t, err, "expected attached result ID")
	require.Zero(t, e.runs.Load(), "the field did not run")
}

// The ID of the error a module function returns loads only as a handle to an
// existing result. A recipe-form ID is refused before any field in it runs.
func TestReturnedErrorIDLoadsOnlyAsHandle(t *testing.T) {
	e := newReturnedIDRecipeTest(t, newTypeDefTestDag(t))
	recipe := call.New().Append((&Error{}).Type(), "countedError")

	_, err := functionCallReturnedError(e.ctx, dagql.NewID[*Error](recipe), nil)

	require.ErrorContains(t, err, "expected attached result ID")
	require.Zero(t, e.runs.Load(), "the field did not run")
}
