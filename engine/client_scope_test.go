package engine

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A context keeps its lease for as long as it lives, so a released lease lets
// go of the session behind its callbacks. A clone or delegation that races the
// release gets a lease or an error, never a panic.
func TestReleasedLeaseLetsGoOfItsSession(t *testing.T) {
	t.Parallel()
	type session struct {
		mu       sync.Mutex
		released int
	}
	release := func() (ClientScope, weak.Pointer[session]) {
		sess := &session{}
		onRelease := func() {
			sess.mu.Lock()
			defer sess.mu.Unlock()
			sess.released++
		}
		derived := func() *ClientLifecycleLease {
			return NewClientLifecycleLease(ClientLeaseSharedWork, "derived", onRelease, nil)
		}
		scope, err := NewClientScope(
			&ClientMetadata{SessionID: "session", ClientID: "client"},
			NewClientLifecycleLeaseWithDelegation(ClientLeaseRequest, "test", onRelease,
				func(ClientLeaseKind, string) (*ClientLifecycleLease, error) { return derived(), nil },
				func(string, string, ClientLeaseKind, string) (*ClientLifecycleLease, error) { return derived(), nil },
				nil))
		require.NoError(t, err)

		var wg sync.WaitGroup
		for range 4 {
			for _, derive := range []func(ClientLeaseKind, string) (ClientScope, error){scope.Clone, scope.Delegate} {
				wg.Go(func() {
					for range 100 {
						if derived, err := derive(ClientLeaseSharedWork, "derived"); err == nil {
							derived.Lease().Release()
						}
					}
				})
			}
			wg.Go(scope.Lease().Release)
		}
		wg.Wait()
		require.Positive(t, sess.released)
		return scope, weak.Make(sess)
	}
	scope, sess := release()
	require.Eventually(t, func() bool {
		runtime.GC()
		return sess.Value() == nil
	}, 10*time.Second, 10*time.Millisecond, "a released lease still reaches its session")

	require.False(t, scope.Lease().Held())
	_, err := scope.Clone(ClientLeaseSharedWork, "late")
	require.Error(t, err)
	_, err = scope.Delegate(ClientLeaseSharedWork, "late")
	require.Error(t, err)
	scope.Lease().Release()
}

// A nested client's transport is closed before it releases the client, which it
// does once however many callers close it, and it then lets go of the session
// behind its callback.
func TestClosedNestedTransportLetsGoOfItsSession(t *testing.T) {
	t.Parallel()
	type session struct{ released []string }
	closeAll := func() (*NestedClientTransport, weak.Pointer[session]) {
		sess := &session{}
		var transport *NestedClientTransport
		transport = NewNestedClientTransport(func() {
			assert.True(t, transport.Closed(), "the client was released before its transport was closed")
			sess.released = append(sess.released, "client")
		})
		require.False(t, transport.Closed())

		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				transport.Closed()
				transport.Close()
				// Close returns once the client is released, whoever released it.
				assert.Len(t, sess.released, 1)
			})
		}
		wg.Wait()
		return transport, weak.Make(sess)
	}
	transport, sess := closeAll()
	require.Eventually(t, func() bool {
		runtime.GC()
		return sess.Value() == nil
	}, 10*time.Second, 10*time.Millisecond, "a closed transport still reaches its session")

	require.True(t, transport.Closed())
	transport.Close()
}

func closingTestLease(authority *ClientScopeAuthority) *ClientLifecycleLease {
	return NewClientLifecycleLeaseWithDelegation(ClientLeaseRequest, "test", func() {}, nil, nil, authority)
}

func closingTestContext(t *testing.T, ctx context.Context, authority *ClientScopeAuthority) context.Context {
	t.Helper()
	lease := closingTestLease(authority)
	t.Cleanup(lease.Release)
	scope, err := NewClientScope(&ClientMetadata{SessionID: "session", ClientID: "client"}, lease)
	require.NoError(t, err)
	scoped, err := ContextWithClientScope(ctx, scope)
	require.NoError(t, err)
	return scoped
}

func receiveWithin(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestClientScopeAuthorityBeginClosing(t *testing.T) {
	t.Parallel()

	authority := NewClientScopeAuthority()
	lease := closingTestLease(authority)
	defer lease.Release()
	require.False(t, lease.SessionClosing())
	select {
	case <-lease.Closing():
		t.Fatal("a session that has not begun closing is closing")
	default:
	}

	authority.BeginClosing()
	authority.BeginClosing()
	require.True(t, lease.SessionClosing())
	receiveWithin(t, lease.Closing(), "the lease's closing signal")
	require.False(t, lease.SessionClosed(), "closing is not removal")
	require.False(t, authority.Closed())
}

func TestClientScopeAuthorityCloseBeginsClosing(t *testing.T) {
	t.Parallel()

	authority := NewClientScopeAuthority()
	lease := closingTestLease(authority)
	defer lease.Release()
	authority.Close()
	require.True(t, lease.SessionClosed())
	require.True(t, lease.SessionClosing(), "a removed session is closing")
	receiveWithin(t, authority.Closing(), "the authority's closing signal")
}

func TestClientScopeWithoutAuthorityNeverCloses(t *testing.T) {
	t.Parallel()

	var authority *ClientScopeAuthority
	authority.BeginClosing()
	require.Nil(t, authority.Closing())

	lease := NewClientLifecycleLease(ClientLeaseRequest, "test", func() {}, nil)
	defer lease.Release()
	require.False(t, lease.SessionClosing())
	require.Nil(t, lease.Closing())
	var none *ClientLifecycleLease
	require.False(t, none.SessionClosing())
	require.Nil(t, none.Closing())
}

func TestStopWhenSessionCloses(t *testing.T) {
	t.Parallel()

	t.Run("the session begins closing", func(t *testing.T) {
		t.Parallel()
		authority := NewClientScopeAuthority()
		ctx, stop := StopWhenSessionCloses(closingTestContext(t, t.Context(), authority))
		defer stop()
		require.NoError(t, ctx.Err(), "work stops only when the session begins closing")

		authority.BeginClosing()
		receiveWithin(t, ctx.Done(), "the work to stop")
		require.ErrorIs(t, context.Cause(ctx), ErrSessionClosing)
	})

	t.Run("the session was closing before the work began", func(t *testing.T) {
		t.Parallel()
		authority := NewClientScopeAuthority()
		authority.BeginClosing()
		ctx, stop := StopWhenSessionCloses(closingTestContext(t, t.Context(), authority))
		defer stop()
		require.Error(t, ctx.Err(), "the work is stopped before it starts")
		require.ErrorIs(t, context.Cause(ctx), ErrSessionClosing)
	})

	t.Run("the work ends first", func(t *testing.T) {
		t.Parallel()
		authority := NewClientScopeAuthority()
		ctx, stop := StopWhenSessionCloses(closingTestContext(t, t.Context(), authority))
		stop()
		receiveWithin(t, ctx.Done(), "the context to end with the work")
		require.NotErrorIs(t, context.Cause(ctx), ErrSessionClosing)
	})

	t.Run("the caller is canceled first", func(t *testing.T) {
		t.Parallel()
		authority := NewClientScopeAuthority()
		parent, cancel := context.WithCancelCause(closingTestContext(t, t.Context(), authority))
		ctx, stop := StopWhenSessionCloses(parent)
		defer stop()
		cancel(context.DeadlineExceeded)
		receiveWithin(t, ctx.Done(), "the work to see its caller's cancellation")
		require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
	})

	t.Run("no scope", func(t *testing.T) {
		t.Parallel()
		ctx, stop := StopWhenSessionCloses(t.Context())
		require.NoError(t, ctx.Err())
		stop()
		require.Error(t, ctx.Err())
	})

	t.Run("a scope without an authority", func(t *testing.T) {
		t.Parallel()
		ctx, stop := StopWhenSessionCloses(closingTestContext(t, t.Context(), nil))
		defer stop()
		require.NoError(t, ctx.Err())
	})
}
