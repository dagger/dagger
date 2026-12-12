package daggercmd

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine/archive"
)

// TestLiveLogsDetachAttach: a session closed while the command goes on stops
// the follow; a span requested meanwhile asks for a session (demand), and
// the next session, which continues the same store under the same row IDs,
// resumes the follow from the last one's cursor -- reading the rows stored
// after it -- and catches the new span up from the start: every row once.
func TestLiveLogsDetachAttach(t *testing.T) {
	store := &fakeLogStore{}
	store.add(liveLogRow{span: 1, body: "a1"}, liveLogRow{span: 2, body: "b1"})
	out := &bodyCollector{}
	l := newLiveLogs(nil, "trace", out, true)
	var demanded atomic.Int32
	l.demand = func() { demanded.Add(1) }

	first, cancelFirst := context.WithCancel(t.Context())
	l.attach(first, store)
	l.subscribe(idtui.LogRequest{Span: liveTestSpan(1)})
	waitFollowing(t, store, 1)
	require.Eventually(t, func() bool { return slices.Equal(out.got(), []string{"a1"}) }, 5*time.Second, time.Millisecond)
	l.mu.Lock()
	cursor := l.cursor
	l.mu.Unlock()
	require.Equal(t, "2", cursor)

	l.detach(t.Context())
	cancelFirst()
	require.True(t, l.isSuspended())
	n := len(store.seen())
	// Stored before the session closed, and not read; then a request for a
	// span of the earlier session's.
	store.add(liveLogRow{span: 1, body: "a2"})
	l.subscribe(idtui.LogRequest{Span: liveTestSpan(2)})
	require.Equal(t, int32(1), demanded.Load(), "a request with no session asks for one")
	require.Never(t, func() bool { return len(store.seen()) != n }, 50*time.Millisecond, time.Millisecond, "nothing reads while detached")

	l.attach(t.Context(), store)
	t.Cleanup(l.stop)
	waitFollowing(t, store, 1, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	l.caughtUp(ctx)
	cancel()
	require.Eventually(t, func() bool { return len(out.got()) == 3 }, 5*time.Second, time.Millisecond)
	require.ElementsMatch(t, []string{"a1", "a2", "b1"}, out.got(), "every row once")
	var resumed bool
	for _, q := range store.seen()[n:] {
		if slices.Equal(querySpanIDs(q), liveTestSpanIDs(1)) && q.Cursor == "" {
			t.Fatalf("span 1 read again from the start: %+v", q)
		}
		resumed = resumed || q.Cursor == cursor
	}
	require.True(t, resumed, "the follow resumes from the last session's cursor")
	require.Equal(t, int32(1), demanded.Load())
}

// TestLiveLogsCaughtUp: caughtUp returns once the requests are read, or the
// session detaches.
func TestLiveLogsCaughtUp(t *testing.T) {
	l := newLiveLogs(nil, "trace", &bodyCollector{}, true)
	l.pending[liveTestSpan(1).String()] = archive.LogSpan{SpanID: liveTestSpan(1).String()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.caughtUp(t.Context())
	}()
	select {
	case <-done:
		t.Fatal("caught up with a request pending")
	case <-time.After(100 * time.Millisecond):
	}
	l.mu.Lock()
	l.suspended = true
	l.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("caughtUp kept waiting once detached")
	}
}
