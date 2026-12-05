package daggercmd

import (
	"context"
	"errors"
	"testing"

	"github.com/dagger/dagger/engine/client"
	"github.com/stretchr/testify/require"
)

// The session's host services keep the context it was opened with, so it
// must outlive the connection attempt, and the asker's own context.
func TestCommandEngineConnectKeepsSessionContext(t *testing.T) {
	var sessCtx context.Context
	eng := &commandEngine{
		ctx: t.Context(),
		open: func(ctx context.Context, _ client.Params, _ engineSessionOpts) (*engineSession, error) {
			sessCtx = ctx
			return &engineSession{}, nil
		},
	}
	askCtx, cancel := context.WithCancel(t.Context())
	_, err := eng.Connect(askCtx)
	require.NoError(t, err)
	require.NoError(t, sessCtx.Err())
	cancel()
	require.NoError(t, sessCtx.Err())
}

// The asker bounds the connection attempt.
func TestCommandEngineConnectCanceledByAsker(t *testing.T) {
	cause := errors.New("asker gave up")
	askCtx, cancel := context.WithCancelCause(t.Context())
	eng := &commandEngine{
		ctx: t.Context(),
		open: func(ctx context.Context, _ client.Params, _ engineSessionOpts) (*engineSession, error) {
			cancel(cause)
			<-ctx.Done()
			return nil, context.Cause(ctx)
		},
	}
	_, err := eng.Connect(askCtx)
	require.ErrorIs(t, err, cause)
	require.Nil(t, eng.sess)
}
