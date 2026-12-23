package schema

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// A module function's returned ID loads only as a handle to an existing
// result. A recipe-form ID is refused before any field in it runs.
func TestCoreModObjectReturnIDForm(t *testing.T) {
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID: "module-return-client", SessionID: "module-return-session",
	})
	server := &currentTypeDefsTestServer{}
	root := core.NewRoot(server)
	srv, err := dagql.NewServer(ctx, root)
	require.NoError(t, err)
	server.dag = srv
	ctx = core.ContextWithQuery(ctx, root)

	// Every field that counts is a run of the recipe the test loads.
	var executions atomic.Int32
	dagql.Fields[*core.GitPushResult]{
		dagql.Func("countedNext", func(context.Context, *core.GitPushResult, struct{}) (*core.GitPushResult, error) {
			executions.Add(1)
			return &core.GitPushResult{}, nil
		}),
	}.Install(srv)
	dagql.Fields[*core.Query]{
		dagql.Func("countedReceipt", func(context.Context, *core.Query, struct{}) (*core.GitPushResult, error) {
			executions.Add(1)
			return &core.GitPushResult{}, nil
		}),
		dagql.Func("plainReceipt", func(context.Context, *core.Query, struct{}) (*core.GitPushResult, error) {
			return &core.GitPushResult{}, nil
		}),
		dagql.Func("receiptFrom", func(context.Context, *core.Query, struct {
			Receipt dagql.ID[*core.GitPushResult]
		}) (*core.GitPushResult, error) {
			executions.Add(1)
			return &core.GitPushResult{}, nil
		}),
	}.Install(srv)

	obj := &CoreModObject{name: "GitPushResult"}
	receiptType := (&core.GitPushResult{}).Type()
	counted := call.New().Append(receiptType, "countedReceipt")
	for name, id := range map[string]*call.ID{
		"direct recipe":                          counted,
		"recipe with a receiver":                 counted.Append(receiptType, "countedNext"),
		"recipe with an ID argument":             call.New().Append(receiptType, "receiptFrom", call.WithArgs(call.NewArgument("receipt", call.NewLiteralID(counted), false))),
		"recipe of a field that runs nothing":    call.New().Append(receiptType, "plainReceipt"),
		"recipe whose receiver has another type": call.New().Append((&core.Directory{}).Type(), "plainReceipt").Append(receiptType, "countedNext"),
	} {
		t.Run(name, func(t *testing.T) {
			encoded, err := id.Encode()
			require.NoError(t, err)
			_, err = obj.ConvertFromSDKResult(ctx, encoded)
			require.ErrorContains(t, err, "expected attached result ID")
			require.Zero(t, executions.Load(), "no field of the recipe runs")
		})
	}

	t.Run("existing handle", func(t *testing.T) {
		var receipt dagql.ObjectResult[*core.GitPushResult]
		require.NoError(t, srv.Select(ctx, srv.Root(), &receipt, dagql.Selector{Field: "countedReceipt"}))
		before := executions.Load()
		id, err := receipt.ID()
		require.NoError(t, err)
		require.True(t, id.IsHandle())
		encoded, err := id.Encode()
		require.NoError(t, err)
		res, err := obj.ConvertFromSDKResult(ctx, encoded)
		require.NoError(t, err)
		require.Equal(t, "GitPushResult", res.Type().Name())
		require.Equal(t, before, executions.Load(), "loading a handle runs no field")
	})
}

func TestCoreModScalarSDKInputRepresentations(t *testing.T) {
	ctx := t.Context()
	srv, err := dagql.NewServer(ctx, core.NewRoot(&currentTypeDefsTestServer{}))
	require.NoError(t, err)
	srv.InstallScalar(core.Platform{})
	mod := &CoreMod{base: &CoreSchemaBase{views: map[call.View]*coreSchemaViewState{
		"": {server: srv},
	}}}
	scalar := &CoreModScalar{coreMod: mod, name: "Platform"}
	native, err := (core.Platform{}).DecodeInput("linux/arm64/v8")
	require.NoError(t, err)
	for name, value := range map[string]dagql.Typed{
		"native object field": native,
		"SDK argument":        dagql.NewScalar("Platform", dagql.String("linux/arm64/v8")),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := scalar.ConvertToSDKInput(ctx, value)
			require.NoError(t, err)
			require.Equal(t, "linux/arm64", got)
		})
	}
	_, err = scalar.ConvertToSDKInput(ctx, dagql.Int(42))
	require.Error(t, err, "the registered scalar decoder must still validate the value")
}

func TestCoreModScalarEmptyJSONSDKInput(t *testing.T) {
	ctx := t.Context()
	srv, err := dagql.NewServer(ctx, core.NewRoot(&currentTypeDefsTestServer{}))
	require.NoError(t, err)
	srv.InstallScalar(core.JSON{})
	mod := &CoreMod{base: &CoreSchemaBase{views: map[call.View]*coreSchemaViewState{
		"": {server: srv},
	}}}
	scalar := &CoreModScalar{coreMod: mod, name: "JSON"}
	for name, value := range map[string]dagql.Typed{
		"SDK argument": dagql.NewScalar("JSON", dagql.String("")),
		"native value": core.JSON(""),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := scalar.ConvertToSDKInput(ctx, value)
			require.NoError(t, err)
			require.Nil(t, got, "empty JSON must remain null at the SDK boundary")
		})
	}
}
