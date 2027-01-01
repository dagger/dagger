package core

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql"
)

// The API's result of Query.currentFunctionCall is cached for the session. The
// engine's own call holds the run that serves it, so the cached result is a
// view that holds none of the run, and through which a module still returns
// its function's result to the call.
func TestFunctionCallAPIView(t *testing.T) {
	ctx, srv := declineReuseTestServer(t)
	var work dagql.RunContext
	dagql.Fields[*Query]{
		dagql.NodeFunc("runsAFunction", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (res dagql.ObjectResult[*Agent], err error) {
			work = dagql.CurrentRunContext(ctx)
			return res, errors.New("the function ended")
		}),
	}.Install(srv)
	var res dagql.ObjectResult[*Agent]
	require.Error(t, srv.Select(ctx, srv.Root(), &res, dagql.Selector{Field: "runsAFunction"}))
	require.False(t, work.WithoutWork() == work, "the work of a cached call is a run")

	// A call that holds a run, as ModuleFunction.Call makes it.
	fnCall := newFunctionCall(FunctionCall{
		Name:       "build",
		ParentName: "Example",
		Parent:     JSON(`{"a":1}`),
		InputArgs:  []*FunctionCallArgValue{{Name: "x", Value: JSON(`2`)}},
	})
	fnCall.runContext = work
	fnCall.trackBorrowing(func(dagql.AnyResult) {})
	fnCall.declineReuseWhenPrompted(ctx)
	fnCall.processSpan = trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}})
	fnCall.engineWork = true
	fnCall.cacheTTLSeconds = 5
	fnCall.processCallDigest = "xxh3:process"
	fnCall.moduleProcess = true

	view := fnCall.APIView()

	t.Run("it has the fields of the API's type", func(t *testing.T) {
		require.NotSame(t, fnCall, view)
		require.Equal(t, fnCall.Name, view.Name)
		require.Equal(t, fnCall.ParentName, view.ParentName)
		require.Equal(t, fnCall.Parent, view.Parent)
		require.Equal(t, fnCall.InputArgs, view.InputArgs)
		// A field that the type gains is one the view must give, so the view
		// is made again to give it.
		var exposed []string
		typ := reflect.TypeFor[FunctionCall]()
		for i := range typ.NumField() {
			if field := typ.Field(i); field.Tag.Get("field") == "true" {
				exposed = append(exposed, field.Name)
			}
		}
		require.Equal(t, []string{"Name", "ParentName", "Parent", "InputArgs"}, exposed)
	})

	t.Run("it holds nothing of the run", func(t *testing.T) {
		// The call this is made from does hold it, so what follows is not
		// true of every call.
		require.True(t, fnCall.runContext == work)
		require.NotNil(t, fnCall.borrowed)
		require.NotNil(t, fnCall.prompted.onFirst.Load())
		require.NotNil(t, fnCall.ownerSecretRead)

		kept := map[string]bool{"Name": true, "ParentName": true, "Parent": true, "InputArgs": true, "returnState": true}
		typ := reflect.TypeFor[FunctionCall]()
		for i := range typ.NumField() {
			name := typ.Field(i).Name
			if kept[name] {
				continue
			}
			require.True(t, reflect.ValueOf(view).Elem().Field(i).IsZero(), "the view holds %s", name)
		}
	})

	t.Run("a return through it reaches the call", func(t *testing.T) {
		require.NoError(t, view.ReturnValue(ctx, JSON(`42`)))
		returned, set, err := fnCall.returnResult()
		require.NoError(t, err)
		require.True(t, set)
		require.False(t, returned.HasError)
		require.Equal(t, json.Number("42"), returned.Value)
		require.Error(t, fnCall.ReturnValue(ctx, JSON(`43`)), "the call's own return is the second")
	})

	t.Run("an error returned through it reaches the call", func(t *testing.T) {
		failing := newFunctionCall(FunctionCall{Name: "build"})
		require.NoError(t, failing.APIView().ReturnError(ctx, dagql.ID[*Error]{}))
		returned, set, err := failing.returnResult()
		require.NoError(t, err)
		require.True(t, set)
		require.True(t, returned.HasError)
		require.Error(t, failing.APIView().ReturnValue(ctx, JSON(`1`)), "a second view returns to the same call")
	})

	t.Run("a call that is none has no view", func(t *testing.T) {
		require.Nil(t, (*FunctionCall)(nil).APIView())
	})
}
