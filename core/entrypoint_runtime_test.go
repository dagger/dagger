package core

import (
	"context"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// The evaluation of an entrypoint's runtime is the work of the cached call
// that keeps its container: the requests it makes are made under that call, for
// the agent that made it. The container isn't reused when what the user or a
// secret's owner answered may be in it, and neither is the result of the
// function call that runs on it, though that call's client isn't an ancestor of
// the evaluation's. The function call declines reuse as soon as the evaluation
// asks, before the answer comes.
func TestEntrypointRuntimeEvalIsTheWorkOfItsResolver(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mark     func(*FunctionCall)
		marked   func(*FunctionCall) bool
		declines bool
	}{
		{"asks nothing", func(*FunctionCall) {}, func(fnCall *FunctionCall) bool { return !fnCall.Prompted() && !fnCall.OwnerSecretRead() }, false},
		{"asks the user", (*FunctionCall).MarkPrompted, (*FunctionCall).Prompted, true},
		{"reads its owner's secret", (*FunctionCall).MarkOwnerSecretRead, (*FunctionCall).OwnerSecretRead, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, srv := declineReuseTestServer(t)
			ctx = testAgentContext(t, ctx, "agent-1", "worker")
			ctx = dagql.ContextWithCallerRecipe(ctx, "xxh3:caller")
			var function *FunctionCall
			var runtimeRuns int
			dagql.Fields[*Query]{
				dagql.NodeFunc("runtime", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (res dagql.ObjectResult[*Agent], _ error) {
					runtimeRuns++
					_, declared, err := EvalEntrypointRuntime(ctx, "runtime", func(_ context.Context, fnCall *FunctionCall) (ctr dagql.ObjectResult[*Container], _ bool, _ error) {
						request := fnCall.ContextForRequests(t.Context())
						require.NotEmpty(t, dagql.CallerRecipe(request))
						require.Equal(t, dagql.CallerRecipe(ctx), dagql.CallerRecipe(request))
						require.True(t, dagql.CurrentReadScope(ctx) == dagql.CurrentReadScope(request))
						require.False(t, dagql.CurrentWaitNode(request).IsZero())
						require.True(t, dagql.CurrentWaitNode(ctx) == dagql.CurrentWaitNode(request))
						require.True(t, fnCall.TracksBorrowing())
						agent, ok := fnCall.CallerAgent()
						require.True(t, ok)
						require.Equal(t, "agent-1", agent.Self().Handle)
						tc.mark(fnCall)
						require.True(t, tc.marked(function), "the function is marked while the runtime is built")
						return ctr, true, nil
					})
					if err != nil {
						return res, err
					}
					require.True(t, declared)
					return dagql.NewObjectResultForCurrentCall(ctx, srv, &Agent{Handle: "runtime"})
				}),
				dagql.NodeFunc("function", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (res dagql.ObjectResult[*Agent], _ error) {
					// What ModuleFunction.Call and ModuleEntrypointRuntime do.
					function = newFunctionCall(FunctionCall{Name: "function"})
					function.runUnder(ctx)
					if err := srv.Select(context.WithValue(ctx, entrypointRuntimeCallKey{}, function), srv.Root(), &res, dagql.Selector{Field: "runtime"}); err != nil {
						return res, err
					}
					res, err := dagql.NewObjectResultForCurrentCall(ctx, srv, &Agent{Handle: "function"})
					if err == nil {
						declineOwnerSecretReuse(ctx, function, res)
					}
					return res, err
				}),
			}.Install(srv)
			report := dagql.NewCallReport()
			var res dagql.ObjectResult[*Agent]
			require.NoError(t, srv.Select(dagql.ContextWithCallReport(ctx, report), srv.Root(), &res, dagql.Selector{Field: "function"}))
			require.Equal(t, tc.declines, report.ReuseDeclined(), "the function's result")

			report = dagql.NewCallReport()
			runtimeCtx := dagql.ContextWithCallReport(context.WithValue(ctx, entrypointRuntimeCallKey{}, function), report)
			require.NoError(t, srv.Select(runtimeCtx, srv.Root(), &res, dagql.Selector{Field: "runtime"}))
			require.Equal(t, tc.declines, report.ReuseDeclined(), "the runtime")
			if tc.declines {
				require.Equal(t, 2, runtimeRuns)
			} else {
				require.Equal(t, 1, runtimeRuns)
			}
		})
	}
}

// The evaluation stops when the session it works through begins closing, as a
// function's run does: another session that waits for the container would
// otherwise wait for work that can't finish.
func TestEntrypointRuntimeEvalStopsWhenItsSessionBeginsClosing(t *testing.T) {
	authority := engine.NewClientScopeAuthority()
	ctx := newModuleOwnershipTest(t).scopedSession("caller", authority)
	_, _, err := EvalEntrypointRuntime(ctx, "runtime", func(ctx context.Context, _ *FunctionCall) (ctr dagql.ObjectResult[*Container], _ bool, _ error) {
		authority.BeginClosing()
		select {
		case <-ctx.Done():
			return ctr, false, context.Cause(ctx)
		case <-time.After(10 * time.Second):
			return ctr, true, nil
		}
	})
	require.ErrorIs(t, err, engine.ErrSessionClosing)
}

// A check of what an evaluation reads (dagql.WithStaticReadCheck) puts its
// collector in the context of the evaluation. The requests the entrypoint makes
// carry it, as they carry a function's, and the engine's own work to evaluate
// the entrypoint does not: loading the container the entrypoint returned is no
// read of it.
func TestEntrypointRuntimeEvalGivesItsRequestsTheCollectorAndItsOwnWorkNone(t *testing.T) {
	ctx := newModuleOwnershipTest(t).scopedSession("caller", engine.NewClientScopeAuthority())
	ctx, _ = dagql.WithStaticReadCheck(ctx, "runtime")
	collector := dagql.CurrentReadCollector(ctx)
	require.NotNil(t, collector)
	_, declared, err := EvalEntrypointRuntime(ctx, "runtime", func(evalCtx context.Context, fnCall *FunctionCall) (ctr dagql.ObjectResult[*Container], _ bool, _ error) {
		require.Nil(t, dagql.CurrentReadCollector(evalCtx), "the engine's own work is collected by none")
		require.Same(t, collector, fnCall.ReadCollector())
		require.Same(t, collector, dagql.CurrentReadCollector(fnCall.ContextForRequests(t.Context())), "the entrypoint's requests are")
		return ctr, true, nil
	})
	require.NoError(t, err)
	require.True(t, declared)
}
