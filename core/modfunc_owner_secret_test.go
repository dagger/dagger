package core

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// A function call that read its owner's secret for an agent keeps its own
// result from being reused, but never expires a result the cache already
// holds for everyone, such as a build it returns.
func TestDeclineOwnerSecretReuse(t *testing.T) {
	ctx, srv := declineReuseTestServer(t)

	marked := newFunctionCall(FunctionCall{})
	marked.MarkOwnerSecretRead()
	runs := map[string]int{}
	object := func(ctx context.Context, name string) (dagql.ObjectResult[*Agent], error) {
		runs[name]++
		return dagql.NewObjectResultForCurrentCall(ctx, srv, &Agent{Handle: fmt.Sprintf("%s-%d", name, runs[name])})
	}
	dagql.Fields[*Query]{
		// build stands for a Container another call built, held by the cache.
		dagql.NodeFunc("build", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (dagql.ObjectResult[*Agent], error) {
			return object(ctx, "build")
		}),
		// returnsBuild read the owner's secret and returns build.
		dagql.NodeFunc("returnsBuild", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (dagql.ObjectResult[*Agent], error) {
			runs["returnsBuild"]++
			var built dagql.ObjectResult[*Agent]
			if err := srv.Select(ctx, srv.Root(), &built, dagql.Selector{Field: "build"}); err != nil {
				return built, err
			}
			declineOwnerSecretReuse(ctx, marked, built)
			return built, nil
		}),
		// derived read the owner's secret and returns a value of its own.
		dagql.NodeFunc("derived", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (dagql.ObjectResult[*Agent], error) {
			res, err := object(ctx, "derived")
			if err == nil {
				declineOwnerSecretReuse(ctx, marked, res)
			}
			return res, err
		}),
		// unmarked read nothing of its owner's.
		dagql.NodeFunc("unmarked", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (dagql.ObjectResult[*Agent], error) {
			res, err := object(ctx, "unmarked")
			if err == nil {
				declineOwnerSecretReuse(ctx, newFunctionCall(FunctionCall{}), res)
			}
			return res, err
		}),
	}.Install(srv)
	selectTwice := func(field string) {
		for range 2 {
			var res dagql.ObjectResult[*Agent]
			require.NoError(t, srv.Select(ctx, srv.Root(), &res, dagql.Selector{Field: field}))
		}
	}

	selectTwice("build")
	selectTwice("returnsBuild")
	selectTwice("build")
	require.Equal(t, 1, runs["build"], "returning a held build must not expire it for everyone")

	selectTwice("derived")
	require.Equal(t, 2, runs["derived"], "a result derived from the owner's secret is not reused")
	selectTwice("unmarked")
	require.Equal(t, 1, runs["unmarked"])

	// A call that asked the user is never reused, even returning a held
	// build: the build itself may encode the answer.
	prompted := newFunctionCall(FunctionCall{})
	prompted.MarkPrompted()
	dagql.Fields[*Query]{
		dagql.NodeFunc("askedBuild", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (dagql.ObjectResult[*Agent], error) {
			runs["askedBuild"]++
			var built dagql.ObjectResult[*Agent]
			if err := srv.Select(ctx, srv.Root(), &built, dagql.Selector{Field: "build"}); err != nil {
				return built, err
			}
			declineOwnerSecretReuse(ctx, prompted, built)
			return built, nil
		}),
	}.Install(srv)
	selectTwice("askedBuild")
	require.Equal(t, 1, runs["returnsBuild"], "a held build read with an owner's secret is reused")
	require.Equal(t, 2, runs["askedBuild"], "a call that asked the user is not reused")
}

// declineReuseTestServer is a server with a cache and a session, and the Agent
// class, for tests of the function calls that decline reuse of their results.
func declineReuseTestServer(t *testing.T) (context.Context, *dagql.Server) {
	t.Helper()
	var newLease func(engine.ClientLeaseKind, string) *engine.ClientLifecycleLease
	newLease = func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
		return engine.NewClientLifecycleLease(kind, owner, nil, func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
			return newLease(kind, owner), nil
		})
	}
	lease := newLease(engine.ClientLeaseRequest, "test")
	t.Cleanup(lease.Release)
	scope, err := engine.NewClientScope(&engine.ClientMetadata{ClientID: "client", SessionID: "session"}, lease)
	require.NoError(t, err)
	ctx, err := engine.ContextWithClientScope(t.Context(), scope)
	require.NoError(t, err)
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx = dagql.ContextWithCache(ctx, cache)
	srv, err := dagql.NewServer(ctx, &Query{})
	require.NoError(t, err)
	srv.InstallObject(dagql.NewClass[*Agent](srv))
	return ctx, srv
}

// A function call that asks the user declines reuse of its result when it
// asks, before the answer comes: a caller that arrives while the user is
// asked makes the call itself, to ask the user itself, rather than joining the
// call and being given its answer. A call that doesn't ask is joined.
func TestPromptedFunctionCallDeclinesReuseWhenItAsks(t *testing.T) {
	for _, asks := range []bool{true, false} {
		t.Run(fmt.Sprintf("asks=%t", asks), func(t *testing.T) {
			ctx, srv := declineReuseTestServer(t)
			var (
				runs     atomic.Int64
				handles  sync.Map
				answered = make(chan struct{})
				started  = make(chan *FunctionCall, 2)
			)
			t.Cleanup(func() {
				select {
				case <-answered:
				default:
					close(answered)
				}
			})
			dagql.Fields[*Query]{
				dagql.NodeFunc("call", func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (dagql.ObjectResult[*Agent], error) {
					n := runs.Add(1)
					// What ModuleFunction.Call does for the function it runs.
					fnCall := newFunctionCall(FunctionCall{})
					fnCall.declineReuseWhenPrompted(ctx)
					started <- fnCall
					if n == 1 {
						<-answered
					}
					res, err := dagql.NewObjectResultForCurrentCall(ctx, srv, &Agent{Handle: fmt.Sprintf("call-%d", n)})
					if err == nil {
						declineOwnerSecretReuse(ctx, fnCall, res)
					}
					return res, err
				}),
			}.Install(srv)
			call := func(wg *sync.WaitGroup) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					var res dagql.ObjectResult[*Agent]
					if err := srv.Select(ctx, srv.Root(), &res, dagql.Selector{Field: "call"}); err != nil {
						t.Error(err)
						return
					}
					handles.Store(res.Self().Handle, true)
				}()
			}

			var wg sync.WaitGroup
			call(&wg)
			first := <-started
			require.EqualValues(t, 1, runs.Load())
			if asks {
				// The user is asked: the call declines reuse here, though it
				// hasn't returned.
				first.MarkPrompted()
			}
			call(&wg)
			if asks {
				require.Eventually(t, func() bool { return runs.Load() == 2 }, 20*time.Second, time.Millisecond,
					"a call that arrives while the user is asked makes the call itself")
			} else {
				require.Never(t, func() bool { return runs.Load() > 1 }, 300*time.Millisecond, 5*time.Millisecond,
					"a call that arrives while the function runs joins it")
			}
			close(answered)
			wg.Wait()
			var got []string
			handles.Range(func(handle, _ any) bool {
				got = append(got, handle.(string))
				return true
			})
			if asks {
				require.ElementsMatch(t, []string{"call-1", "call-2"}, got, "each call has its own result")
			} else {
				require.Equal(t, []string{"call-1"}, got, "the calls share one result")
			}
		})
	}
}

// A function call that fails after it asked the user, or read a secret through
// its owner's host, declines reuse as one that succeeded does: the error may
// say what it read, and the caller that catches it must learn that the call
// stands alone. A call that did neither says nothing.
func TestFailedFunctionCallDeclinesReuseAsASuccessfulOneDoes(t *testing.T) {
	ctx, srv := declineReuseTestServer(t)
	for i, tc := range []struct {
		name     string
		mark     func(*FunctionCall)
		declined bool
	}{
		{"asked", (*FunctionCall).MarkPrompted, true},
		{"read the owner's secret", (*FunctionCall).MarkOwnerSecretRead, true},
		{"neither", func(*FunctionCall) {}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			field := fmt.Sprintf("fails%d", i)
			dagql.Fields[*Query]{
				dagql.NodeFunc(field, func(ctx context.Context, _ dagql.ObjectResult[*Query], _ struct{}) (res dagql.ObjectResult[*Agent], err error) {
					fnCall := newFunctionCall(FunctionCall{})
					tc.mark(fnCall)
					// What ModuleFunction.Call defers.
					defer func() { declineReuseOfFailedCall(ctx, fnCall, err) }()
					return res, errors.New("the function failed")
				}),
			}.Install(srv)
			report := dagql.NewCallReport()
			var res dagql.ObjectResult[*Agent]
			require.Error(t, srv.Select(dagql.ContextWithCallReport(ctx, report), srv.Root(), &res, dagql.Selector{Field: field}))
			require.Equal(t, tc.declined, report.ReuseDeclined())
		})
	}
}

// The call's mark of having asked is shared by its copies, and the call
// declines reuse once, whoever marks it, however often and at once.
func TestFunctionCallPromptedMarkIsSharedByCopies(t *testing.T) {
	fnCall := newFunctionCall(FunctionCall{})
	var declined atomic.Int64
	decline := func() { declined.Add(1) }
	fnCall.prompted.onFirst.Store(&decline)
	copied := *fnCall
	require.False(t, fnCall.Prompted())

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() { defer wg.Done(); fnCall.MarkPrompted() }()
		go func() { defer wg.Done(); copied.MarkPrompted() }()
	}
	wg.Wait()
	require.True(t, fnCall.Prompted())
	require.True(t, copied.Prompted(), "a copy of the call is marked with it")
	require.EqualValues(t, 1, declined.Load(), "the call declines reuse once")

	require.NotPanics(t, func() { (*FunctionCall)(nil).MarkPrompted() })
}

// The same module call made by two agents, or by an agent and by no agent,
// never shares one execution: each may get a different answer from the owner.
func TestAgentConcurrencyKey(t *testing.T) {
	key := func(ctx context.Context) string {
		req := &dagql.CallRequest{ResultCall: &dagql.ResultCall{}, ConcurrencyKey: "session"}
		agentConcurrencyKey(ctx, req)
		return req.ConcurrencyKey
	}
	ctx := t.Context()
	require.Equal(t, "session", key(ctx), "a call no agent makes keeps the session's key")
	first := key(testAgentContext(t, ctx, "agent-1", "worker"))
	second := key(testAgentContext(t, ctx, "agent-2", "worker"))
	require.NotEqual(t, "session", first)
	require.NotEqual(t, first, second, "agents named alike are still apart")
	require.Equal(t, first, key(testAgentContext(t, ctx, "agent-1", "worker")), "one agent's calls still join")
	require.Equal(t, "session", key(WithComposingAgent(ctx, "agent-1")), "composing is not calling")

	none := &dagql.CallRequest{ResultCall: &dagql.ResultCall{}}
	agentConcurrencyKey(testAgentContext(t, ctx, "agent-1", "worker"), none)
	require.Empty(t, none.ConcurrencyKey, "a call that never joins stays so")
}
