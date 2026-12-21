package core

import (
	"context"
	"errors"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/stretchr/testify/require"
)

type failedMacObservationServer struct {
	*mockServer
	err error
}

func (s *failedMacObservationServer) EnclosingFunctionCall(context.Context) (*FunctionCall, error) {
	return nil, s.err
}

func TestMacObservationsReachEnclosingModule(t *testing.T) {
	call := &FunctionCall{macObservations: &functionCallMacObservations{}}
	ctx := ContextWithQuery(t.Context(), NewRoot(&mockServer{functionCall: call}))

	// The cache callback passes observations even if the nested module
	// returned from cache or failed.
	require.False(t, call.macObservations.hasObservations())
	nested := dagql.ObservedInput{Selector: "mac:nested", Identity: "nested"}
	private := dagql.ObservedInput{Selector: "mac:private"}
	require.NoError(t, noteMacObservations(ctx, []dagql.ObservedInput{nested, private, nested}))

	require.True(t, call.macObservations.hasObservations())
	require.Equal(t, []dagql.ObservedInput{nested, private}, call.macObservations.snapshot())
}

func TestMacContainerReadsObserveMaterializedActionChain(t *testing.T) {
	srv, err := dagql.NewServer(t.Context(), &Query{})
	require.NoError(t, err)
	dagql.Fields[*Directory]{}.Install(srv)
	newAction := func(name string, inputs []dagql.ObservedInput, previous dagql.ObjectResult[*Directory]) dagql.ObjectResult[*Directory] {
		lazy := &MacWorkspaceLazy{LazyState: NewLazyState(), PreviousAction: previous}
		lazy.actionObservations.Store(&inputs)
		action, err := dagql.NewObjectResultForCall(&Directory{Lazy: lazy}, srv, &dagql.ResultCall{Field: name})
		require.NoError(t, err)
		return action
	}
	saved := dagql.ObservedInput{Selector: "saved-checkpoint", Identity: "same-host"}
	latest := dagql.ObservedInput{Selector: "latest-action", Identity: "same-host"}
	first := newAction("first", []dagql.ObservedInput{saved}, dagql.ObjectResult[*Directory]{})
	last := newAction("last", []dagql.ObservedInput{latest}, first)
	container := &MacContainer{LastAction: last, SystemState: first}

	for range 2 {
		recorder := &functionCallMacObservations{}
		ctx := context.WithValue(t.Context(), macObservationRecorderKey{}, recorder)
		require.NoError(t, ObserveMacContainerOutputs(ctx, container))
		require.ElementsMatch(t, []dagql.ObservedInput{saved, latest}, recorder.snapshot())
	}
}

func TestMacContainerRejectsRestoredActionWithoutObservations(t *testing.T) {
	ctx := t.Context()
	srv, err := dagql.NewServer(ctx, &Query{})
	require.NoError(t, err)
	dagql.Fields[*Directory]{}.Install(srv)
	dir := &Directory{Lazy: &DirectoryRestoreLazy{LazyState: NewLazyState()}}
	action, err := dagql.NewObjectResultForCall(dir, srv, &dagql.ResultCall{Field: "__macContainerAction"})
	require.NoError(t, err)
	container := &MacContainer{LastAction: action}

	require.ErrorContains(t, ObserveMacContainerOutputs(ctx, container), "earlier engine session")
	require.ErrorContains(t, EvaluateMacContainer(ctx, container), "earlier engine session")
	_, err = MacContainerMachine(ctx, container)
	require.ErrorContains(t, err, "earlier engine session")
}

func TestMacObservationRequiresEnclosingFunctionLookup(t *testing.T) {
	lookupErr := errors.New("client lookup failed")
	ctx := ContextWithQuery(t.Context(), NewRoot(&failedMacObservationServer{err: lookupErr}))
	require.ErrorIs(t, ObserveMacBase(ctx, nil), lookupErr)
	require.ErrorIs(t, ObservePrivateMac(ctx), lookupErr)
	require.NoError(t, ObserveMacBase(t.Context(), nil))
	require.NoError(t, ObservePrivateMac(t.Context()))
}

type observingModuleReturn struct {
	ModType
	err error
}

func (r observingModuleReturn) ConvertFromSDKResult(ctx context.Context, _ any) (dagql.AnyResult, error) {
	if err := ObservePrivateMac(ctx); err != nil {
		return nil, err
	}
	if r.err != nil {
		return nil, r.err
	}
	return dagql.NewResultForCurrentCall(ctx, dagql.String("converted"))
}

func TestMacObservationsRecordedThroughModuleReturn(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "success"},
		{name: "error", err: errors.New("conversion failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newModuleOwnershipTest(t)
			ctx := f.session("observe-module-return")
			parent := &functionCallMacObservations{}
			ctx = context.WithValue(ctx, macObservationRecorderKey{}, parent)
			mod := f.module(ctx, "example", moduleOwnershipModuleOpts{})
			fn := &ModuleFunction{
				mod:        mod,
				metadata:   &Function{OriginalName: "check"},
				returnType: observingModuleReturn{err: tc.err},
			}
			req := &dagql.CallRequest{
				ResultCall:            moduleObjectTestSyntheticCall("module-return", dagql.String("")),
				ResolveObservedInputs: ResolveObservedMacInputs,
			}
			result, err := f.cache.GetOrInitCall(ctx, "observe-module-return", f.dag, req, func(ctx context.Context) (dagql.AnyResult, error) {
				return fn.Call(ctx, &CallOpts{})
			})
			if tc.err == nil {
				require.NoError(t, err)
				require.Equal(t, dagql.String("converted"), result.Unwrap())
			} else {
				require.ErrorIs(t, err, tc.err)
			}
			require.Equal(t, []dagql.ObservedInput{{Selector: privateMacCacheSelector}}, req.ObservedInputs)
			require.Empty(t, parent.snapshot())
		})
	}
}
