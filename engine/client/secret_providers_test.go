package client

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/internal/buildkit/session/secrets"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSharedSecretProviderGrants(t *testing.T) {
	const ref = "op://team/ci/token"
	require.NoError(t, ValidateSharedSecrets([]string{ref}))
	for _, uri := range []string{"", "op://", "cmd://true", "file:///etc/hosts", "env://PATH", ref + "?ttl=1m", ref + "#field", ref + "\n"} {
		require.Error(t, ValidateSharedSecrets([]string{ref, uri}))
	}
	for _, p := range []sharedSecrets{{}, {allowed: []string{ref}}} {
		for _, uri := range []string{"env://PATH", "cmd://true", "file:///etc/hosts", "op://team/ci", ref + "/other", ref + "?ttl=1m"} {
			_, err := p.GetSecret(t.Context(), &streams.SecretRequest{Uri: uri})
			require.Equal(t, codes.PermissionDenied, status.Code(err))
		}
	}
	_, err := sharedSecrets{}.GetSecret(t.Context(), &streams.SecretRequest{Uri: ref})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = Connect(t.Context(), Params{HostPolicy: &HostPolicy{}, SharedSecrets: []string{ref}})
	require.ErrorContains(t, err, "host policy does not allow provider sockets")
}

func TestSecretProviderAddress(t *testing.T) {
	p := DefaultProviders{Secret: "op=sha256:feG6zZ-fmjaIgD2LEq9ONTb-IXaBkNtZSw2WyZODxUg::vault"}
	require.NoError(t, p.Validate())
	require.True(t, p.shared())
	for _, setting := range []string{"op", "op=", "op=untrusted", "unknown=unix:///tmp/provider", "tcp://vault:5000"} {
		require.Error(t, DefaultProviders{Secret: setting}.Validate())
	}
}

func TestSecretProviderOutage(t *testing.T) {
	p := routedSecrets{scheme: "op", dial: func(context.Context, string) (net.Conn, error) {
		return nil, errors.New("private provider diagnostic")
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := p.GetSecret(ctx, &secrets.GetSecretRequest{ID: "op://team/ci/token"})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.NotContains(t, err.Error(), "private provider diagnostic")
}
