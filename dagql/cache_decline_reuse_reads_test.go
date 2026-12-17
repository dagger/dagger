package dagql

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A function's call that joined another that declined reuse is released, and
// makes the call itself. What the resolver of that call read of the commit is
// the call's, whatever its outcome: when it fails and the function catches the
// error, the function still has no record if the call read what no plan made
// again at another commit can check. What the resolver of the call it joined
// read is not the caller's: it never took that call's outcome.
func TestAReleasedCallerKeepsWhatItsOwnCallReadAndNothingElse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// firstReads and ownReads are whether the resolver of the call that
		// declined reuse, and the one of the call the released caller makes
		// itself, read what no plan can check. fails is whether the second ends
		// in an error that the function catches.
		firstReads, ownReads, fails bool
		// recorded is whether the function has a record.
		recorded bool
	}{
		{name: "a call it made that fails", ownReads: true, fails: true},
		// What a call that returned read is on its result, which the function
		// reads it from.
		{name: "a call it made that returns", ownReads: true},
		{name: "a call it joined that read", firstReads: true, recorded: true},
		{name: "a call it joined that read, and one it made that fails", firstReads: true, fails: true, recorded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newCollectorTest(t)
			ws := h.published("ws", 1)
			hook := newReadHook("fn", ws)

			// asks is a call keyed to its session. The first to run it declines
			// reuse once the function's call has joined it. The call that is
			// released then runs it again.
			newAsks := func() *CallRequest {
				req := sessionKeyed(h.request("asks", nil))
				req.ConcurrencyKey = "asks"
				return req
			}
			var (
				runs    atomic.Int32
				started = make(chan struct{})
				joined  = make(chan struct{})
			)
			resolver := func(req *CallRequest) func(context.Context) (AnyResult, error) {
				return func(ctx context.Context) (AnyResult, error) {
					if runs.Add(1) == 1 {
						close(started)
						<-joined
						if tc.firstReads {
							MarkUncheckableRead(ctx)
						}
						DeclineReuse(ctx)
						return cacheTestIntResult(req.ResultCall, 1), nil
					}
					if tc.ownReads {
						MarkUncheckableRead(ctx)
					}
					if tc.fails {
						return nil, errors.New("the read failed")
					}
					return cacheTestIntResult(req.ResultCall, 2), nil
				}
			}

			var (
				wg       sync.WaitGroup
				firstErr error
			)
			// joined is closed once the function's call has joined the first.
			wg.Go(func() {
				defer close(joined)
				for {
					h.c.callsMu.Lock()
					waiters := 0
					for _, oc := range h.c.ongoingCalls {
						waiters = largerOf(waiters, oc.waiters)
					}
					h.c.callsMu.Unlock()
					if waiters >= 2 {
						return
					}
					select {
					case <-t.Context().Done():
						return
					case <-time.After(time.Millisecond):
					}
				}
			})
			wg.Go(func() {
				req := newAsks()
				_, firstErr = h.callWith(h.ctx, req, resolver(req))
			})
			select {
			case <-started:
			case <-time.After(20 * time.Second):
				t.Fatal("the first call didn't start")
			}

			_, decided := h.functionDecided(hook, "fn", func(ctx context.Context) AnyResult {
				req := newAsks()
				_, err := h.callWith(ctx, req, resolver(req))
				require.Equal(t, tc.fails, err != nil, "the function's call: %v", err)
				return nil
			})
			wg.Wait()

			require.NoError(t, firstErr)
			require.EqualValues(t, 2, runs.Load(), "the first call ran, and the released one ran its own")
			plans, _ := h.plans(hook.base)
			if tc.recorded {
				require.Empty(t, decided.ReadUnrecorded, "the function has a record")
				require.Len(t, plans, 1)
				return
			}
			require.Equal(t, ReadUnrecordedUncheckableRead, decided.ReadUnrecorded, "the function has no record")
			require.Equal(t, "asks", decided.ReadUnrecordedCall, "the call that ended it")
			require.Empty(t, plans)
		})
	}
}
