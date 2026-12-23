package server

import (
	"context"
	"testing"

	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

// A session that begins closing raises the closing signal of its scope
// authority, so work that detached from the session but needs its client, such
// as a module function's process, learns of it, and so does the cache, which
// takes no more joins to a run of the session.
func TestBeginClosingRaisesTheScopeAuthority(t *testing.T) {
	t.Parallel()

	sess, request, _ := sharedWorkTestSession(t, "closing")
	sess.closingCtx, sess.cancelClosing = context.WithCancelCause(context.Background())
	lease := request.Lease()
	require.False(t, lease.SessionClosing())

	sess.beginClosing()
	sess.beginClosing()
	require.True(t, lease.SessionClosing())
	require.ErrorIs(t, context.Cause(sess.closingCtx), engine.ErrSessionClosing)
	require.False(t, lease.SessionClosed(), "closing is not removal")
}

// The removal of a session begins its closing too.
func TestRemovedSessionIsClosing(t *testing.T) {
	t.Parallel()

	sess, request, _ := sharedWorkTestSession(t, "removed")
	lease := request.Lease()
	require.False(t, lease.SessionClosing())

	sess.markSessionRemoved()
	require.True(t, lease.SessionClosed())
	require.True(t, lease.SessionClosing())
}
