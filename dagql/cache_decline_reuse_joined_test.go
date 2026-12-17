package dagql

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type joinedCallOutcome struct {
	res    AnyResult
	req    *CallRequest
	report *CallReport
	err    error
}

// joinedCallers makes callers calls of one field at once, in one session, so
// that the first starts the call and the others join it, and every caller's
// resolver answers "answer N" with N its start's place in the order. The first
// resolver waits until every caller has joined the call, then decides: it
// declines reuse of its result when decline is set. A resolver then waits for
// the test to let it return, unless finishAtOnce is set.
//
// check runs once every caller has joined and the first resolver may go on. It
// returns the callers' outcomes, and how many resolvers ran in all.
func (s *declineReuseTest) joinedCallers(t *testing.T, callers int, decline, finishAtOnce bool, check func(runs *atomic.Int64)) ([]joinedCallOutcome, int64) {
	t.Helper()
	var (
		runs      atomic.Int64
		allJoined = make(chan struct{})
		finish    = make(chan struct{})
		once      sync.Once
		wg        sync.WaitGroup
		outcomes  = make([]joinedCallOutcome, callers)
	)
	release := func() { once.Do(func() { close(finish) }) }
	t.Cleanup(release)
	if finishAtOnce {
		release()
	}
	joined := func() int {
		s.c.callsMu.Lock()
		defer s.c.callsMu.Unlock()
		for _, oc := range s.c.ongoingCalls {
			return oc.waiters
		}
		return 0
	}
	start := func(i int) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			frame := s.frame("prompt")
			req := &CallRequest{ResultCall: frame, ConcurrencyKey: "session-1", IsPersistable: true, CacheEvidence: &CacheDecision{}}
			report := NewCallReport()
			res, err := s.c.GetOrInitCall(ContextWithCallReport(s.session("session-1"), report), "session-1", s.srv, req, func(ctx context.Context) (AnyResult, error) {
				n := runs.Add(1)
				if n == 1 {
					<-allJoined
				}
				if decline {
					DeclineReuse(ctx)
				}
				<-finish
				return NewResultForCall(String(fmt.Sprintf("answer %d", n)), frame)
			})
			outcomes[i] = joinedCallOutcome{res, req, report, err}
		}()
	}

	start(0)
	require.Eventually(t, func() bool { return runs.Load() == 1 }, 20*time.Second, time.Millisecond, "the first call starts")
	for i := 1; i < callers; i++ {
		start(i)
	}
	require.Eventually(t, func() bool { return joined() == callers }, 20*time.Second, time.Millisecond, "every caller joins the call")
	close(allJoined)
	check(&runs)
	release()
	wg.Wait()
	for i, out := range outcomes {
		require.NoError(t, out.err, "caller %d", i)
	}
	return outcomes, runs.Load()
}

// The callers that joined a call whose resolver declines reuse are released
// when it declines, and each runs the call itself, so each answers with a
// result of its own: a prompt every caller must answer isn't answered once for
// all. Callers that join a call that doesn't decline still share its result.
func TestDeclineReuseReleasesTheCallersThatJoined(t *testing.T) {
	const callers = 5
	for _, tc := range []struct {
		name         string
		finishAtOnce bool
	}{
		{"while the resolver waits for an answer", false},
		{"when the resolver returns at once", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDeclineReuseTest(t)
			outcomes, _ := s.joinedCallers(t, callers, true, tc.finishAtOnce, func(runs *atomic.Int64) {
				if tc.finishAtOnce {
					return
				}
				// No resolver has returned yet: each caller was released by the
				// first resolver's decision, not by its result.
				require.Eventually(t, func() bool { return runs.Load() == callers }, 20*time.Second, time.Millisecond,
					"every caller runs its own resolver while the first still waits")
			})
			answers := map[any]bool{}
			ids := map[sharedResultID]bool{}
			for i, out := range outcomes {
				answers[out.res.Unwrap()] = true
				ids[out.res.cacheSharedResult().id] = true
				require.True(t, out.report.ReuseDeclined(), "caller %d learns the call declined reuse", i)
				require.Equal(t, CacheOutcomeExecuted, out.req.CacheEvidence.Outcome, "caller %d ran the call, it didn't join it", i)
				require.False(t, out.res.HitCache(), "caller %d", i)
			}
			require.Len(t, answers, callers, "every caller has its own answer")
			require.Len(t, ids, callers, "every caller has its own result")
		})
	}

	t.Run("a call that doesn't decline is shared", func(t *testing.T) {
		s := newDeclineReuseTest(t)
		outcomes, runs := s.joinedCallers(t, callers, false, false, func(*atomic.Int64) {})
		require.EqualValues(t, 1, runs, "one resolver runs for every caller")
		ids := map[sharedResultID]bool{}
		for i, out := range outcomes {
			ids[out.res.cacheSharedResult().id] = true
			require.Equal(t, String("answer 1"), out.res.Unwrap(), "caller %d", i)
			require.False(t, out.report.ReuseDeclined())
		}
		require.Len(t, ids, 1, "every caller has the one result")
	})
}
