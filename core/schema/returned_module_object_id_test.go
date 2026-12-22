package schema

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
)

// returnedModuleObjectEngine is a returnedIDSecretEngine with the field
// Query.countedReceipt, which counts its runs, so that a test can tell whether
// the recipe of a returned ID ran.
type returnedModuleObjectEngine struct {
	*returnedIDSecretEngine
	receiptRuns atomic.Int32
}

func newReturnedModuleObjectEngine(t *testing.T) *returnedModuleObjectEngine {
	t.Helper()
	e := &returnedModuleObjectEngine{returnedIDSecretEngine: newReturnedIDSecretEngine(t)}
	dagql.Fields[*core.Query]{
		dagql.Func("countedReceipt", func(context.Context, *core.Query, struct{}) (*core.GitPushResult, error) {
			e.receiptRuns.Add(1)
			return &core.GitPushResult{}, nil
		}),
	}.Install(e.dag)
	return e
}

// countedReceiptRecipeID is the recipe-form ID of countedReceipt, which a
// module function can write without any call to the API.
func countedReceiptRecipeID(t *testing.T) string {
	t.Helper()
	encoded, err := call.New().Append((&core.GitPushResult{}).Type(), "countedReceipt").Encode()
	require.NoError(t, err)
	return encoded
}

// moduleObjectType is the type a module function returns when it returns an
// object of its module: the ModuleObjectType of a module with one object,
// found the way the engine finds it (core.Module's ModTypeFor).
func (e *returnedModuleObjectEngine) moduleObjectType(t *testing.T, ctx context.Context) *core.ModuleObjectType {
	t.Helper()
	var object dagql.ObjectResult[*core.TypeDef]
	require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &object,
		dagql.Selector{Field: "typeDef"},
		dagql.Selector{Field: "withObject", Args: []dagql.NamedInput{{Name: "name", Value: dagql.String("ReturnedIDMine")}}}))
	mod := objectResult(t, e.dag, "returned-id-module", &core.Module{
		NameField:    "returned-id-mine",
		OriginalName: "returned-id-mine",
		ObjectDefs:   dagql.ObjectResultArray[*core.TypeDef]{object},
	})
	modType, ok, err := core.NewUserMod(mod).ModTypeFor(ctx, object.Self(), false)
	require.NoError(t, err)
	require.True(t, ok, "the module has the object type")
	objectType, isObject := modType.(*core.ModuleObjectType)
	require.True(t, isObject, "the type of a module's object is a %T", modType)
	return objectType
}

// An ID a module function returns loads only as a handle to an existing
// result, whether the type is a core type (CoreModObject.ConvertFromSDKResult)
// or an object of the module (ModuleObjectType.ConvertFromSDKResult). A module
// function that returns an object of its own module returns its ID as a string,
// and the engine loads it in the caller's context. A recipe-form ID is refused
// before any field in it runs.
//
// Each subtest has an engine of its own, so that no result an earlier one made
// is served to a later one. The caller is a main client, as in
// TestReturnedIDWithSetSecretLoadsOnlyAsHandle.
func TestReturnedModuleObjectIDLoadsOnlyAsHandle(t *testing.T) {
	t.Parallel()

	t.Run("a core type's recipe is refused", func(t *testing.T) {
		e := newReturnedModuleObjectEngine(t)
		caller := e.session(t, "caller")

		_, err := (&CoreModObject{name: "GitPushResult"}).ConvertFromSDKResult(caller, countedReceiptRecipeID(t))

		require.ErrorContains(t, err, "expected attached result ID")
		require.Zero(t, e.receiptRuns.Load(), "the field did not run")
	})

	t.Run("a module object's recipe is refused", func(t *testing.T) {
		e := newReturnedModuleObjectEngine(t)
		caller := e.session(t, "caller")
		objectType := e.moduleObjectType(t, caller)

		_, err := objectType.ConvertFromSDKResult(caller, countedReceiptRecipeID(t))

		require.ErrorContains(t, err, "expected attached result ID")
		require.Zero(t, e.receiptRuns.Load(), "the field did not run")
	})

	t.Run("a module object's recipe that holds secret(uri:) is refused", func(t *testing.T) {
		e := newReturnedModuleObjectEngine(t)
		caller, service := e.callerSession(t, "caller", "caller-plaintext")
		objectType := e.moduleObjectType(t, caller)

		_, err := objectType.ConvertFromSDKResult(caller, secretHeadOverSecretURIRecipeID(t))

		require.ErrorContains(t, err, "expected attached result ID")
		assert.Zero(t, secretReads(service), "no secret was read through the client of the call")
		assert.Empty(t, e.plaintexts(), "secretHead did not run")
	})
}
