package dagql

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Calls made together from one request, whose first resolver declines reuse
// once they have all joined it, release the callers that joined, which make
// the call again. As calls that don't decline do
// (TestCallsMadeTogetherFromOneRequestDoNotWriteIt), none writes what it
// learns into the request, and what the resolvers read still ends the
// function's chance of a record.
func TestCallsThatDeclineReuseMadeTogetherFromOneRequestDoNotWriteIt(t *testing.T) {
	t.Parallel()
	const callers = 6
	for _, tc := range []struct {
		name  string
		fails bool
	}{
		{name: "a call that returns"},
		{name: "a call that fails", fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			hook := newReadHook("fn", ws)

			req := sessionKeyed(h.request("shared", ws))
			req.ConcurrencyKey = "shared"
			before := fmt.Sprintf("%#v", req)

			// joined is whether every caller has joined the call
			joined := func() error {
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

			var runs atomic.Int32
			reports := make([]*CallReport, callers)
			_, decision := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
				var wg sync.WaitGroup
				errs := make(chan error, callers)
				for i := range callers {
					reports[i] = NewCallReport()
					wg.Add(1)
					go func() {
						defer wg.Done()
						_, err := h.callWith(ContextWithCallReport(ctx, reports[i]), req, func(ctx context.Context) (AnyResult, error) {
							MarkAmbientRevision(ctx)
							// the first to run waits for the others to join it,
							// and releases them by declining
							if runs.Add(1) == 1 {
								if err := joined(); err != nil {
									return nil, err
								}
							}
							DeclineReuse(ctx)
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
			for i, report := range reports {
				require.True(t, report.ReuseDeclined(), "caller %d learns its call declined reuse", i)
			}
			require.EqualValues(t, callers, runs.Load(), "every caller ran the call: the first, and each that was released")
			require.NotEmpty(t, decision.ReadUnrecorded, "the function has no record")
			plans, _ := h.plans(hook.base)
			require.Empty(t, plans)
		})
	}
}
