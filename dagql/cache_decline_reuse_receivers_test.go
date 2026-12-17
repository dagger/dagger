package dagql

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Two results that declined reuse at one request are receivers of calls of the
// same field that never join: each receiver has a recipe of its own, so the
// calls on them have recipes of their own, and the second call doesn't wait for
// the first and return its value, as calls on two receivers of one recipe would.
func TestDeclineReuseReceiversOfOneRequestDoNotJoinTheirCalls(t *testing.T) {
	s := newDeclineReuseTest(t)
	s1 := s.session("session-1")
	var asks atomic.Int64
	first, _ := s.ask(s1, "session-1", "ask", &asks)
	second, _ := s.ask(s1, "session-1", "ask", &asks)

	started := make(chan string, 2)
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	results := make(chan AnyResult, 2)
	read := func(parent AnyResult, label string) {
		shared := parent.cacheSharedResult()
		frame := s.frame("child")
		frame.Receiver = &ResultCallRef{ResultID: uint64(shared.id), shared: shared}
		req := &CallRequest{ResultCall: frame, ConcurrencyKey: "session-1", IsPersistable: true}
		go func() {
			res, err := s.c.GetOrInitCall(s1, "session-1", s.srv, req, func(context.Context) (AnyResult, error) {
				started <- label
				<-release
				return NewResultForCall(String(label), frame)
			})
			if err != nil {
				t.Error(err)
				results <- nil
				return
			}
			results <- res
		}()
	}

	read(first, "one")
	require.Equal(t, "one", <-started)
	// The first call is blocked in its resolver. The same field on the other
	// receiver runs its own resolver, and doesn't join the call.
	read(second, "two")
	select {
	case label := <-started:
		require.Equal(t, "two", label)
	case <-time.After(20 * time.Second):
		t.Fatal("the call on the second receiver joined the call on the first")
	}
	close(release)
	got := map[any]bool{}
	for range 2 {
		res := <-results
		require.NotNil(t, res)
		got[res.Unwrap()] = true
	}
	require.Equal(t, map[any]bool{String("one"): true, String("two"): true}, got, "each receiver has its own call's value")
}
