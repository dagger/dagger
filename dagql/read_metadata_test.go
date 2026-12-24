package dagql_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

func argNames(args []*dagql.ResultCallArg) []string {
	var names []string
	for _, arg := range args {
		names = append(names, arg.Name)
	}
	return names
}

// A request carries what its field declares about reads, and the arguments the
// caller gave, as they were before the field's hook added or removed any: a
// read that is recorded from the request replays with those, and the hook
// runs again at replay.
func TestRequestCarriesReadMetadataAndAuthoredArgs(t *testing.T) {
	t.Parallel()
	srv := newExternalDagqlServerForTest(t, Query{})
	cache := newCache(t)

	var added, pruned, plain *dagql.CallRequest
	dagql.Fields[Query]{
		dagql.NodeFuncWithDynamicInputs("added", func(context.Context, dagql.ObjectResult[Query], struct {
			Name  string
			Added string `default:""`
		}) (string, error) {
			return "added", nil
		}, func(ctx context.Context, _ dagql.ObjectResult[Query], _ struct {
			Name  string
			Added string `default:""`
		}, req *dagql.CallRequest) error {
			added = req
			return req.SetArgInput(ctx, "added", dagql.NewString("by-hook"), false)
		}).PinCaller(),
		dagql.NodeFuncWithDynamicInputs("pruned", func(context.Context, dagql.ObjectResult[Query], struct {
			Name string `default:""`
		}) (string, error) {
			return "pruned", nil
		}, func(_ context.Context, _ dagql.ObjectResult[Query], _ struct {
			Name string `default:""`
		}, req *dagql.CallRequest) error {
			pruned = req
			req.DeleteArg("name")
			return nil
		}),
		dagql.NodeFuncWithDynamicInputs("plain", func(context.Context, dagql.ObjectResult[Query], struct{}) (string, error) {
			return "plain", nil
		}, func(_ context.Context, _ dagql.ObjectResult[Query], _ struct{}, req *dagql.CallRequest) error {
			plain = req
			return nil
		}),
	}.Install(srv)

	ctx := engine.ContextWithClientMetadata(context.Background(), &engine.ClientMetadata{ClientID: "client-a", SessionID: "read-metadata"})
	ctx = dagql.ContextWithCache(ctx, cache)

	var out string
	require.NoError(t, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "added", Args: []dagql.NamedInput{{Name: "name", Value: dagql.NewString("x")}}}))
	require.True(t, added.ReadMetadata.PinCaller, "the field's declaration reaches its request")
	require.Equal(t, []string{"name"}, argNames(added.AuthoredArgs), "the hook's argument is not an authored one")
	require.ElementsMatch(t, []string{"name", "added"}, argNames(added.Args), "the request's own arguments have it")

	require.NoError(t, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "pruned", Args: []dagql.NamedInput{{Name: "name", Value: dagql.NewString("x")}}}))
	require.Equal(t, []string{"name"}, argNames(pruned.AuthoredArgs), "an argument the hook removed is still an authored one")
	require.Empty(t, argNames(pruned.Args))

	require.NoError(t, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "plain"}))
	require.False(t, plain.ReadMetadata.PinCaller, "a field that declares nothing has nothing")
	require.Empty(t, plain.AuthoredArgs)

	cloned := added.Clone()
	require.True(t, cloned.ReadMetadata.PinCaller)
	require.Equal(t, []string{"name"}, argNames(cloned.AuthoredArgs))
	cloned.AuthoredArgs[0] = nil
	require.Equal(t, []string{"name"}, argNames(added.AuthoredArgs), "a clone does not share the authored arguments")
}

// The authored arguments are a copy of the caller's, so a hook that edits the
// request's arguments in place changes only the request's: one that removes
// the first of two arguments shifts the rest down the array the request's
// arguments share with the authored ones if they are not copied, and one that
// sets an argument the caller gave overwrites the caller's value there.
func TestAuthoredArgsAreACopyTheHookCannotEdit(t *testing.T) {
	t.Parallel()
	srv := newExternalDagqlServerForTest(t, Query{})
	cache := newCache(t)

	type twoArgs struct {
		First  string `default:""`
		Second string `default:""`
	}
	var shifted, replaced *dagql.CallRequest
	dagql.Fields[Query]{
		dagql.NodeFuncWithDynamicInputs("shifted", func(context.Context, dagql.ObjectResult[Query], twoArgs) (string, error) {
			return "shifted", nil
		}, func(_ context.Context, _ dagql.ObjectResult[Query], _ twoArgs, req *dagql.CallRequest) error {
			shifted = req
			req.DeleteArg("first")
			return nil
		}),
		dagql.NodeFuncWithDynamicInputs("replaced", func(context.Context, dagql.ObjectResult[Query], twoArgs) (string, error) {
			return "replaced", nil
		}, func(ctx context.Context, _ dagql.ObjectResult[Query], _ twoArgs, req *dagql.CallRequest) error {
			replaced = req
			return req.SetArgInput(ctx, "first", dagql.NewString("by-hook"), false)
		}),
	}.Install(srv)

	ctx := engine.ContextWithClientMetadata(context.Background(), &engine.ClientMetadata{ClientID: "client-a", SessionID: "authored-copy"})
	ctx = dagql.ContextWithCache(ctx, cache)
	args := []dagql.NamedInput{
		{Name: "first", Value: dagql.NewString("one")},
		{Name: "second", Value: dagql.NewString("two")},
	}
	values := func(args []*dagql.ResultCallArg) []string {
		var out []string
		for _, arg := range args {
			out = append(out, arg.Name+"="+arg.Value.StringValue)
		}
		return out
	}

	var out string
	require.NoError(t, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "shifted", Args: args}))
	require.Equal(t, []string{"second=two"}, values(shifted.Args), "the hook removed the first argument from the request")
	require.Equal(t, []string{"first=one", "second=two"}, values(shifted.AuthoredArgs), "and the authored arguments are as the caller gave them")

	require.NoError(t, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "replaced", Args: args}))
	require.Equal(t, []string{"first=by-hook", "second=two"}, values(replaced.Args), "the hook replaced the first argument in the request")
	require.Equal(t, []string{"first=one", "second=two"}, values(replaced.AuthoredArgs), "and the authored arguments are as the caller gave them")
}

// A selector asks for a call to be answered from the cache alone, and the ask
// is on that one call's request, which a clone of it carries too. A call the
// cache does not hold runs nothing when it is asked this way, so the calls it
// would have made are not made.
func TestSelectorReadVerifyNoExecIsOnItsRequestOnly(t *testing.T) {
	t.Parallel()
	srv := newExternalDagqlServerForTest(t, Query{})
	cache := newCache(t)

	var inner *dagql.CallRequest
	dagql.Fields[Query]{
		dagql.NodeFuncWithDynamicInputs("inner", func(context.Context, dagql.ObjectResult[Query], struct{}) (string, error) {
			return "inner", nil
		}, func(_ context.Context, _ dagql.ObjectResult[Query], _ struct{}, req *dagql.CallRequest) error {
			inner = req
			return nil
		}),
		dagql.NodeFunc("outer", func(ctx context.Context, _ dagql.ObjectResult[Query], _ struct{}) (string, error) {
			var out string
			if err := srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "inner"}); err != nil {
				return "", err
			}
			return out, nil
		}),
	}.Install(srv)

	ctx := engine.ContextWithClientMetadata(context.Background(), &engine.ClientMetadata{ClientID: "client-a", SessionID: "read-verify"})
	ctx = dagql.ContextWithCache(ctx, cache)

	var out string
	require.NoError(t, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "inner"}))
	require.False(t, inner.ReadVerifyNoExec, "a selector that doesn't ask for it doesn't get it")

	require.NoError(t, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "inner", ReadVerifyNoExec: true}))
	require.True(t, inner.ReadVerifyNoExec, "the selector's ask reaches its request")
	require.True(t, inner.Clone().ReadVerifyNoExec, "and a clone of it")

	inner = nil
	require.Error(t, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "outer", ReadVerifyNoExec: true}),
		"the cache does not hold outer, so nothing answers it")
	require.Nil(t, inner, "and the call it would have made was not made")

	require.NoError(t, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "outer"}))
	require.NotNil(t, inner, "the call outer made ran")
}

// The builders of a field set what the field declares of what a call of it
// reads, and no more.
func TestFieldBuildersSetWhatTheFieldDeclaresOfWhatItReads(t *testing.T) {
	t.Parallel()
	field := func() dagql.Field[Query] {
		return dagql.Func("field", func(context.Context, Query, struct{}) (string, error) { return "", nil })
	}
	for _, tc := range []struct {
		name  string
		field dagql.Field[Query]
		want  dagql.ReadMetadata
	}{
		{"none", field(), dagql.ReadMetadata{}},
		{"a handle to the commit", field().AmbientHandle(), dagql.ReadMetadata{AmbientHandle: true, PassthroughHandle: true}},
		{"a field the implementation fixes", field().StaticImplementationField(), dagql.ReadMetadata{StaticImplementationField: true}},
		{"what the call's key fixes", field().CallIdentity(), dagql.ReadMetadata{CallIdentity: true}},
		{"a field that runs module functions", field().PinCaller(), dagql.ReadMetadata{PinCaller: true}},
		{"a call that changes what the client is served", field().ClientEffect(), dagql.ReadMetadata{ClientEffect: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, tc.field.Spec.ReadMetadata)
		})
	}
}

// The fields that load a result from its ID, which dagql installs itself,
// declare that they hand a handle through.
func TestTheFieldsDagqlInstallsToLoadByIDHandAHandleThrough(t *testing.T) {
	t.Parallel()
	srv := newExternalDagqlServerForTest(t, Query{})
	for _, tc := range []struct {
		object dagql.ObjectType
		field  string
	}{
		{srv.Root().ObjectType(), "node"},
		{srv.Root().ObjectType(), "id"},
	} {
		spec, ok := tc.object.FieldSpec(tc.field, "")
		require.True(t, ok, tc.field)
		require.True(t, spec.ReadMetadata.HandleIdentity, tc.field)
		require.False(t, spec.ReadMetadata.CallIdentity, tc.field)
	}
}
