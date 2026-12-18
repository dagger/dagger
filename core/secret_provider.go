package core

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"dagger.io/dagger/engineconn/streams"
	"github.com/dagger/dagger/dagql"
	"github.com/vektah/gqlparser/v2/ast"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// SecretProvider retains only its socket. Resolved values stay in the session.
type SecretProvider struct{ ProviderSocket }

func (*SecretProvider) Type() *ast.Type         { return &ast.Type{NamedType: "SecretProvider", NonNull: true} }
func (*SecretProvider) TypeDescription() string { return "A server that resolves secret URIs." }

func (*SecretProvider) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	sock, err := decodeProviderSocket(ctx, dec, payload)
	if err != nil {
		return nil, err
	}
	return &SecretProvider{sock}, nil
}

func (p *SecretProvider) Resolve(ctx context.Context, uri string) ([]byte, error) {
	var value *streams.SecretValue
	ctx, cancel := context.WithTimeout(metadata.NewOutgoingContext(ctx, nil), 30*time.Second)
	defer cancel()
	err := lookupOnSocket(ctx, p.Socket.Self(), func(ctx context.Context, cc grpc.ClientConnInterface) error {
		var err error
		value, err = streams.NewSecretProviderClient(cc).GetSecret(ctx, &streams.SecretRequest{Uri: uri})
		return err
	})
	if err != nil {
		// The provider's error text may contain the value.
		return nil, fmt.Errorf("secret provider lookup failed (%s)", status.Code(err))
	}
	return value.GetData(), nil
}
