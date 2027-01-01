package gitutil

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// A transient failure to reach the remote host is retried until it succeeds.
func TestRetryConnectionRetriesTransientFailure(t *testing.T) {
	attempts := 0
	err := RetryConnection(t.Context(), "github.com/dagger/go", func(context.Context) error {
		attempts++
		if attempts < 3 {
			return translateError(errors.New("exit status 128"), "fatal: unable to access 'https://github.com/dagger/go/': Recv failure: Connection reset by peer")
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 3, attempts)
}

// A failure that is not a connection error, such as an authentication
// failure, is not retried.
func TestRetryConnectionDoesNotRetryOtherFailures(t *testing.T) {
	attempts := 0
	err := RetryConnection(t.Context(), "github.com/dagger/go", func(context.Context) error {
		attempts++
		return ErrGitAuthFailed
	})
	require.ErrorIs(t, err, ErrGitAuthFailed)
	require.Equal(t, 1, attempts)
}

// The attempts are bounded, so a host that stays unreachable fails the call
// rather than retrying forever.
func TestRetryConnectionGivesUpAfterBoundedAttempts(t *testing.T) {
	attempts := 0
	err := RetryConnection(t.Context(), "github.com/dagger/go", func(context.Context) error {
		attempts++
		return ErrGitHostNotFound
	})
	require.ErrorIs(t, err, ErrGitHostNotFound)
	require.Equal(t, 4, attempts)
}

// A cancelled context stops the retries instead of waiting out the backoff.
func TestRetryConnectionStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	attempts := 0
	err := RetryConnection(ctx, "github.com/dagger/go", func(context.Context) error {
		attempts++
		cancel()
		return ErrGitConnectionFailed
	})
	require.Error(t, err)
	require.Equal(t, 1, attempts)
}
