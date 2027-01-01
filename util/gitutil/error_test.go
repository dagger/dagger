package gitutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTranslateErrorSHAFetch(t *testing.T) {
	for _, tc := range []struct {
		stderr string
		want   error
	}{
		// a protocol v0 server that serves no unadvertised object, refused by the client
		{"error: Server does not allow request for unadvertised object 0123456789", ErrSHAFetchUnsupported},
		{"fatal: couldn't find remote ref 0123456789", ErrSHAFetchUnsupported},
		// the server's reply for a missing commit, as GitHub, GitLab and git itself send it
		{"fatal: remote error: upload-pack: not our ref 0123456789", ErrCommitNotFound},
		{"fatal: git upload-pack: not our ref 0123456789", ErrCommitNotFound},
		{"fatal: expected 'packfile', received 'ERR upload-pack: not our ref 0123456789'", ErrCommitNotFound},
	} {
		t.Run(tc.stderr, func(t *testing.T) {
			require.ErrorIs(t, translateError(errors.New("exit status 128"), tc.stderr), tc.want)
		})
	}
}

func TestTranslateErrorPriority(t *testing.T) {
	err := translateError(errors.New("exit status 128"), "fatal: authentication failed and not our ref")
	require.ErrorIs(t, err, ErrGitAuthFailed, "auth classification should take precedence")
}

func TestTranslateErrorContextPassthrough(t *testing.T) {
	err := translateError(context.Canceled, "")
	require.ErrorIs(t, err, context.Canceled)
}

func TestTranslateErrorRemoteAccess(t *testing.T) {
	for _, tc := range []struct {
		stderr string
		want   error
	}{
		{"git@github.com: Permission denied (publickey).", ErrGitAuthFailed},
		{"fatal: Could not resolve host: git.example.test", ErrGitHostNotFound},
		{"ssh: Could not resolve hostname git.example.test", ErrGitHostNotFound},
		{"fatal: Failed to connect to localhost port 1: Could not connect to server", ErrGitConnectionFailed},
		{"ssh: connect to host localhost port 1: Connection refused", ErrGitConnectionFailed},
		{"ssh: connect to host localhost port 22: Connection timed out", ErrGitConnectionFailed},
	} {
		require.ErrorIs(t, translateError(errors.New("exit status 128"), tc.stderr), tc.want)
	}
}

// Failures to reach the remote's host, from the engine's resolver refusing
// connections to a host resetting the connection, are connection errors
// whether they were classified from Git's stderr or not.
func TestIsConnectionError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"dns error", &net.DNSError{Err: "no such host", Name: "github.com"}, true},
		{"wrapped dns error", fmt.Errorf("lookup: %w", &net.DNSError{Err: "connection refused", Name: "github.com"}), true},
		{"resolver connection refused", errors.New(`dial tcp: lookup github.com on 10.87.0.1:53: read udp 10.87.0.1:58247->10.87.0.1:53: read: connection refused`), true},
		{"tls handshake timeout", errors.New(`Get "https://github.com/dagger/go/info/refs?service=git-upload-pack": net/http: TLS handshake timeout`), true},
		{"recv failure", errors.New(`fatal: unable to access 'https://github.com/dagger/go-sdk/': Recv failure: Connection reset by peer`), true},
		{"classified connection failed", ErrGitConnectionFailed, true},
		{"classified host not found", ErrGitHostNotFound, true},
		{"auth failure", ErrGitAuthFailed, false},
		{"deadline", context.DeadlineExceeded, false},
		{"commit not found", ErrCommitNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, IsConnectionError(tc.err))
		})
	}
}

func TestTranslateErrorNewConnectionMessages(t *testing.T) {
	for _, stderr := range []string{
		`fatal: unable to access 'https://github.com/dagger/go-sdk/': Recv failure: Connection reset by peer`,
		`fatal: unable to access 'https://github.com/dagger/go-sdk/': SSL connection timeout`,
		`Get "https://github.com/dagger/go/info/refs?service=git-upload-pack": net/http: TLS handshake timeout`,
	} {
		err := translateError(errors.New("exit status 128"), stderr)
		require.True(t, IsConnectionError(err), stderr)
	}
}
