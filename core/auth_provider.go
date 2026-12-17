package core

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/vektah/gqlparser/v2/ast"
)

// GitHTTPAuthProvider carries the server identity. Never persist credentials.
type GitHTTPAuthProvider struct{ AuthProviderSocket }

func (*GitHTTPAuthProvider) Type() *ast.Type {
	return &ast.Type{NamedType: "GitHTTPAuthProvider", NonNull: true}
}

func (*GitHTTPAuthProvider) TypeDescription() string {
	return "A server that supplies credentials for an HTTP or HTTPS Git remote."
}

// ContainerRegistryAuthProvider answers registry challenges for one pull or push.
type ContainerRegistryAuthProvider struct{ AuthProviderSocket }

// AuthProviderSocket retains the socket, including its session dependencies.
type AuthProviderSocket struct{ Socket dagql.ObjectResult[*Socket] }

func (*ContainerRegistryAuthProvider) Type() *ast.Type {
	return &ast.Type{NamedType: "ContainerRegistryAuthProvider", NonNull: true}
}
func (*ContainerRegistryAuthProvider) TypeDescription() string {
	return "A server that supplies credentials for container registries."
}

type persistedAuthProviderPayload struct {
	SocketResultID uint64 `json:"socketResultID,omitempty"`
}

var _ dagql.PersistedObject = (*GitHTTPAuthProvider)(nil)
var _ dagql.PersistedObjectDecoder = (*GitHTTPAuthProvider)(nil)
var _ dagql.HasDependencyResults = (*GitHTTPAuthProvider)(nil)

func (p *AuthProviderSocket) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	id, err := encodePersistedObjectRef(enc, p.Socket, "auth provider socket")
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(persistedAuthProviderPayload{SocketResultID: id})
}

func (*GitHTTPAuthProvider) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	sock, err := decodeProviderSocket(ctx, dec, payload)
	if err != nil {
		return nil, err
	}
	return &GitHTTPAuthProvider{sock}, nil
}

func (*ContainerRegistryAuthProvider) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	sock, err := decodeProviderSocket(ctx, dec, payload)
	if err != nil {
		return nil, err
	}
	return &ContainerRegistryAuthProvider{sock}, nil
}

func decodeProviderSocket(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (AuthProviderSocket, error) {
	var persisted persistedAuthProviderPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return AuthProviderSocket{}, fmt.Errorf("decode persisted auth provider payload: %w", err)
	}
	sock, err := loadPersistedObjectResultByResultID[*Socket](ctx, dec, persisted.SocketResultID, "auth provider socket")
	return AuthProviderSocket{Socket: sock}, err
}

func (p *AuthProviderSocket) AttachDependencyResults(ctx context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	if p == nil || p.Socket.Self() == nil {
		return nil, nil
	}
	sock, err := attachSocketResult(attach, p.Socket, "attach auth provider socket")
	if err != nil {
		return nil, err
	}
	p.Socket = sock
	return []dagql.AnyResult{sock}, nil
}
