package client

import (
	"context"
	"errors"
	"slices"
	"strings"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/engine/client/secretprovider"
	"github.com/dagger/dagger/engine/session/sockets"
	"github.com/dagger/dagger/internal/buildkit/session/secrets"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The owner grants exact 1Password references. Never expose the session's
// unrestricted GetSecret RPC: it also implements cmd://, file:// and env://.
type sharedSecrets struct {
	streams.UnimplementedSecretProviderServer
	allowed []string
}

func ValidateSharedSecrets(refs []string) error {
	for _, ref := range refs {
		key, ok := strings.CutPrefix(ref, "op://")
		if !ok || key == "" || strings.ContainsAny(key, "\x00\r\n?#") {
			return errors.New("--allow-secret requires an exact op:// reference without query parameters")
		}
	}
	return nil
}

func (p sharedSecrets) GetSecret(ctx context.Context, r *streams.SecretRequest) (*streams.SecretValue, error) {
	ref := r.GetUri()
	if !strings.HasPrefix(ref, "op://") || !slices.Contains(p.allowed, ref) {
		return nil, status.Error(codes.PermissionDenied, "secret not shared")
	}
	value, err := secretprovider.NewSecretProvider().GetSecret(ctx, &secrets.GetSecretRequest{ID: ref})
	if err != nil {
		return nil, status.Error(codes.Unavailable, "secret unavailable")
	}
	return &streams.SecretValue{Data: value.Data}, nil
}

// Only the selected scheme leaves this client. A denial must not fall back
// to a local resolver.
type routedSecrets struct {
	scheme string
	dial   providerDialer
}

func (c *Client) secretProvider() SessionAttachable {
	scheme, addr, ok := strings.Cut(c.DefaultProviders.Secret, "=")
	if !ok {
		return secretprovider.NewSecretProvider()
	}
	return routedSecrets{scheme: scheme, dial: c.providerDialer(addr, sockets.Secrets)}
}

func (p routedSecrets) Register(s *grpc.Server) { secrets.RegisterSecretsServer(s, p) }
func (p routedSecrets) GetSecret(ctx context.Context, req *secrets.GetSecretRequest) (*secrets.GetSecretResponse, error) {
	if !strings.HasPrefix(req.ID, p.scheme+"://") {
		return secretprovider.NewSecretProvider().GetSecret(ctx, req)
	}
	conn, err := p.dial.connect()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	value, err := streams.NewSecretProviderClient(conn).GetSecret(ctx, &streams.SecretRequest{Uri: req.ID})
	if err != nil {
		// An unavailable provider is not a lost session. Do not retry this
		// lookup with a different client's binding.
		return nil, status.Error(codes.FailedPrecondition, "secret provider lookup failed")
	}
	return &secrets.GetSecretResponse{Data: value.Data}, nil
}
