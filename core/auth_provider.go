package core

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/vektah/gqlparser/v2/ast"
)

// GitHTTPAuthProvider carries the server identity. Never persist credentials.
type GitHTTPAuthProvider struct{ ProviderSocket }

func (*GitHTTPAuthProvider) Type() *ast.Type {
	return &ast.Type{NamedType: "GitHTTPAuthProvider", NonNull: true}
}

func (*GitHTTPAuthProvider) TypeDescription() string {
	return "A server that supplies credentials for an HTTP or HTTPS Git remote."
}

// ContainerRegistryAuthProvider answers registry challenges for one pull or push.
type ContainerRegistryAuthProvider struct{ ProviderSocket }

// ProviderSocket retains the socket, including its session dependencies.
type ProviderSocket struct{ Socket dagql.ObjectResult[*Socket] }

func (*ContainerRegistryAuthProvider) Type() *ast.Type {
	return &ast.Type{NamedType: "ContainerRegistryAuthProvider", NonNull: true}
}
func (*ContainerRegistryAuthProvider) TypeDescription() string {
	return "A server that supplies credentials for container registries."
}

type persistedProviderPayload struct {
	SocketResultID uint64 `json:"socketResultID,omitempty"`
}

var _ dagql.PersistedObject = (*GitHTTPAuthProvider)(nil)
var _ dagql.PersistedObjectDecoder = (*GitHTTPAuthProvider)(nil)
var _ dagql.HasDependencyResults = (*GitHTTPAuthProvider)(nil)

func (p *ProviderSocket) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	id, err := encodePersistedObjectRef(enc, p.Socket, "provider socket")
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(persistedProviderPayload{SocketResultID: id})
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

func decodeProviderSocket(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (ProviderSocket, error) {
	var persisted persistedProviderPayload
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return ProviderSocket{}, fmt.Errorf("decode persisted provider payload: %w", err)
	}
	sock, err := loadPersistedObjectResultByResultID[*Socket](ctx, dec, persisted.SocketResultID, "provider socket")
	return ProviderSocket{Socket: sock}, err
}

func (p *ProviderSocket) AttachDependencyResults(ctx context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	if p == nil || p.Socket.Self() == nil {
		return nil, nil
	}
	sock, err := attachSocketResult(attach, p.Socket, "attach provider socket")
	if err != nil {
		return nil, err
	}
	p.Socket = sock
	return []dagql.AnyResult{sock}, nil
}
