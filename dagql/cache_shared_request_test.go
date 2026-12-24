package dagql

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A request can be shared by calls that run together: of two calls that each
// wait on the other, each request is the argument of two calls
// (TestCacheRecursiveCallAcrossJoinedCalls). The cache neither copies nor
// locks a request, so a call may read it and may write no read state into
// it. What a resolver set, and what the work of a call that is not cached
// set, reach the caller of the call by the call's own return, so the function
// that makes the calls together has the same reason for no record as when it
// makes one, whether the calls end in a result or in an error, which the
// function may catch.
func TestCallsMadeTogetherFromOneRequestDoNotWriteIt(t *testing.T) {
	t.Parallel()
	const callers = 6
	for _, tc := range []struct {
		name string
		// shape makes the request the calls are made from
		shape func(*CallRequest)
		// joined is whether the calls are one call that every caller joins
		joined bool
		// fails is whether the resolver ends in an error, after it has read
		fails bool
	}{
		{
			name: "a call keyed to its session that every caller joins",
			shape: func(req *CallRequest) {
				sessionKeyed(req).ConcurrencyKey = "shared"
			},
			joined: true,
		},
		{
			name: "a call keyed to its session that every caller joins, and fails",
			shape: func(req *CallRequest) {
				sessionKeyed(req).ConcurrencyKey = "shared"
			},
			joined: true,
			fails:  true,
		},
		{
			name: "a call that is not cached",
			shape: func(req *CallRequest) {
				req.DoNotCache = true
			},
		},
		{
			name: "a call that is not cached, and fails",
			shape: func(req *CallRequest) {
				req.DoNotCache = true
			},
			fails: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			hook := newReadHook("fn", ws)

			req := h.request("shared", ws)
			tc.shape(req)
			before := fmt.Sprintf("%#v", req)

			// held is the resolver of a call that every caller joins, which
			// returns once they all have
			held := func() error {
				deadline := time.Now().Add(10 * time.Second)
				for time.Now().Before(deadline) {
					h.c.callsMu.Lock()
					waiting := 0
					for _, ongoing := range h.c.ongoingCalls {
						if ongoing.callConcurrencyKeys.concurrencyKey == "shared" {
							waiting = ongoing.waiters
						}
					}
					h.c.callsMu.Unlock()
					if waiting == callers {
						return nil
					}
					time.Sleep(time.Millisecond)
				}
				return errors.New("the callers did not all join the call")
			}

			_, decision := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
				var wg sync.WaitGroup
				errs := make(chan error, callers)
				for range callers {
					wg.Add(1)
					go func() {
						defer wg.Done()
						_, err := h.callWith(ctx, req, func(ctx context.Context) (AnyResult, error) {
							MarkAmbientRevision(ctx)
							if tc.joined {
								if err := held(); err != nil {
									return nil, err
								}
							}
							if tc.fails {
								return nil, errors.New("boom")
							}
							return cacheTestIntResult(req.ResultCall, 1), nil
						})
						errs <- err
					}()
				}
				wg.Wait()
				close(errs)
				for err := range errs {
					if tc.fails {
						require.Error(t, err)
					} else {
						require.NoError(t, err)
					}
				}
				return nil
			})

			require.Equal(t, before, fmt.Sprintf("%#v", req), "no call wrote the request")
			require.Equal(t, ReadUnrecordedAmbientRevision, decision.ReadUnrecorded, "what the resolvers read reaches the function")
			require.Equal(t, "shared", decision.ReadUnrecordedCall)
			plans, _ := h.plans(hook.base)
			require.Empty(t, plans, "the function has no record")
		})
	}
}
