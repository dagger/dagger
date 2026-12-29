package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/sockets"
	enginetelemetry "github.com/dagger/dagger/engine/telemetry"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/vektah/gqlparser/v2/ast"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/metadata"
)

// SSHAgentAuthorization is an owner's approval to lend its SSH agent to a
// caller without one of its own (Server.AuthorizeSSHAgent).
type SSHAgentAuthorization struct {
	// Owner is the client whose SSH agent is lent.
	Owner *engine.ClientMetadata
	// Remote is what the agent authenticates to, for an owner without
	// SSH_AUTH_SOCK to prepare one for: the caller's, or else the SSH origin
	// of the owner's checkout; "" when neither is known.
	Remote string
}

type SocketKind string

const (
	SocketKindHostProvider SocketKind = "host_provider"
	SocketKindModule       SocketKind = "module"
	SocketKindNative       SocketKind = "native"
	SocketKindSSHHandle    SocketKind = "ssh_handle"
	SocketKindUnixOpaque   SocketKind = "unix_opaque"
	SocketKindHostIP       SocketKind = "host_ip"

	// SocketKindServiceTCP is a TCP port of a service.
	SocketKindServiceTCP SocketKind = "service_tcp"
	// SocketKindServiceUnix is a unix socket in the container of a service.
	SocketKindServiceUnix SocketKind = "service_unix"
	// SocketKindStdioServer starts a process for each connection. The
	// connection is the stdin and the stdout of the process.
	SocketKindStdioServer SocketKind = "stdio_server"
)

type Socket struct {
	// Native is present only in the session binding. A persisted handle
	// cannot reconnect to a process in another session.
	Native         *sockets.Binding
	Server         dagql.ObjectResult[*ModuleObject]
	Kind           SocketKind
	Handle         dagql.SessionResourceHandle
	URLVal         string
	PortForwardVal PortForward
	SourceClientID string

	// Service runs the server of a service_tcp, service_unix or stdio_server
	// socket.
	Service dagql.ObjectResult[*Service]
	// Owner is the composite service from which a client selected this
	// socket. Its lifetime is separate from that of the backend above.
	Owner dagql.ObjectResult[*Service]
	// Port is the port of a service_tcp socket.
	Port int
	// Path is the path of a service_unix socket, in the service's container.
	Path string
}

func (*Socket) Type() *ast.Type {
	return &ast.Type{
		NamedType: "Socket",
		NonNull:   true,
	}
}

func (*Socket) TypeDefinition(view call.View) *ast.Definition {
	description := "A Unix or TCP/IP socket that can be mounted into a container."
	if AfterVersion(engine.ServiceEndpointsVersion).Contains(view) {
		description = "A Unix or TCP/IP socket that can be mounted into a container, or that a client can connect to."
	}
	return &ast.Definition{Kind: ast.Object, Name: "Socket", Description: description}
}

func HostUnixSocketHandle(ctx context.Context, query *Query, path string) (dagql.SessionResourceHandle, error) {
	accessor, err := GetClientResourceAccessor(ctx, query, path)
	if err != nil {
		return "", err
	}
	return dagql.SessionResourceHandle(hashutil.HashStrings(accessor)), nil
}

type persistedSocketPayload struct {
	Kind        SocketKind                  `json:"kind,omitempty"`
	Handle      dagql.SessionResourceHandle `json:"handle,omitempty"`
	PortForward PortForward                 `json:"portForward,omitempty"`

	ServiceResultID uint64 `json:"serviceResultID,omitempty"`
	ServerResultID  uint64 `json:"serverResultID,omitempty"`
	OwnerResultID   uint64 `json:"ownerResultID,omitempty"`
	Port            int    `json:"port,omitempty"`
	Path            string `json:"path,omitempty"`

	// A host socket of Host.service, as persistedServiceHostSocket keeps it.
	URL            string `json:"url,omitempty"`
	SourceClientID string `json:"sourceClientID,omitempty"`
}

func (socket *Socket) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	payload, err := encodeSocketPayload(enc, socket)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func encodeSocketPayload(enc *dagql.PersistEncodeContext, socket *Socket) (persistedSocketPayload, error) {
	payload := persistedSocketPayload{}
	if socket != nil {
		payload.Kind = socket.Kind
		if socket.Server.Self() != nil {
			var err error
			payload.ServerResultID, err = encodePersistedObjectRef(enc, socket.Server, "socket server")
			if err != nil {
				return persistedSocketPayload{}, err
			}
		}
		payload.Handle = socket.Handle
		if socket.Kind == SocketKindHostIP {
			payload.PortForward = socket.PortForwardVal
			payload.URL = socket.URLVal
			payload.SourceClientID = socket.SourceClientID
		}
		if socket.Service.Self() != nil {
			var err error
			payload.ServiceResultID, err = encodePersistedObjectRef(enc, socket.Service, "socket service")
			if err != nil {
				return persistedSocketPayload{}, err
			}
		}
		if socket.Owner.Self() != nil {
			var err error
			payload.OwnerResultID, err = encodePersistedObjectRef(enc, socket.Owner, "socket owner")
			if err != nil {
				return persistedSocketPayload{}, err
			}
		}
		payload.Port = socket.Port
		payload.Path = socket.Path
	}
	return payload, nil
}

func (*Socket) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedSocketPayload
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &persisted); err != nil {
			return nil, fmt.Errorf("decode persisted socket payload: %w", err)
		}
	}
	return decodeSocketPayload(ctx, dec, persisted)
}

func decodeSocketPayload(ctx context.Context, dec *dagql.PersistDecodeContext, persisted persistedSocketPayload) (*Socket, error) {
	server, err := loadPersistedObjectResultByResultID[*ModuleObject](ctx, dec, persisted.ServerResultID, "socket server")
	if err != nil {
		return nil, err
	}
	svc, err := loadPersistedObjectResultByResultID[*Service](ctx, dec, persisted.ServiceResultID, "socket service")
	if err != nil {
		return nil, err
	}
	owner, err := loadPersistedObjectResultByResultID[*Service](ctx, dec, persisted.OwnerResultID, "socket owner")
	if err != nil {
		return nil, err
	}
	return &Socket{
		Owner:          owner,
		Server:         server,
		Kind:           persisted.Kind,
		Handle:         persisted.Handle,
		PortForwardVal: persisted.PortForward,
		URLVal:         persisted.URL,
		SourceClientID: persisted.SourceClientID,
		Service:        svc,
		Port:           persisted.Port,
		Path:           persisted.Path,
	}, nil
}

func (socket *Socket) AttachDependencyResults(
	_ context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if socket == nil {
		return nil, nil
	}
	var deps []dagql.AnyResult
	if socket.Server.Self() != nil {
		server, err := attach(socket.Server)
		if err != nil {
			return nil, fmt.Errorf("attach socket server: %w", err)
		}
		socket.Server = server.(dagql.ObjectResult[*ModuleObject])
		deps = append(deps, server)
	}
	for _, ref := range []*dagql.ObjectResult[*Service]{&socket.Service, &socket.Owner} {
		if ref.Self() == nil {
			continue
		}
		svc, err := attachServiceResult(attach, *ref, "attach socket service")
		if err != nil {
			return nil, err
		}
		*ref = svc
		deps = append(deps, svc)
	}
	return deps, nil
}

//nolint:dupl // symmetric with resolveSessionSecret; sharing hides Socket vs Secret semantics
func ResolveSessionSocket(ctx context.Context, socket *Socket) (*Socket, error) {
	if socket == nil {
		return nil, nil
	}
	if socket.Handle == "" {
		return socket, nil
	}

	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve session socket %q: current client metadata: %w", socket.Handle, err)
	}
	if clientMetadata.SessionID == "" {
		return nil, fmt.Errorf("resolve session socket %q: empty session ID", socket.Handle)
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve session socket %q: current dagql cache: %w", socket.Handle, err)
	}
	resolvedAny, err := cache.ResolveSessionResource(ctx, clientMetadata.SessionID, clientMetadata.ClientID, socket.Handle)
	if err != nil {
		return nil, err
	}
	resolved, ok := resolvedAny.(*Socket)
	if !ok {
		return nil, fmt.Errorf("resolve session socket %q: bound value is %T", socket.Handle, resolvedAny)
	}
	if resolved.Handle != "" {
		return nil, fmt.Errorf("resolve session socket %q: bound socket is still a handle", socket.Handle)
	}
	return resolved, nil
}

func (socket *Socket) URL(ctx context.Context) (string, error) {
	resolved, err := ResolveSessionSocket(ctx, socket)
	if err != nil {
		return "", err
	}
	if resolved == nil {
		return "", nil
	}
	return resolved.URLVal, nil
}

func (socket *Socket) PortForward(ctx context.Context) (PortForward, error) {
	resolved, err := ResolveSessionSocket(ctx, socket)
	if err != nil {
		return PortForward{}, err
	}
	if resolved == nil {
		return PortForward{}, nil
	}
	return resolved.PortForwardVal, nil
}

func (socket *Socket) ForwardAgentClient(ctx context.Context) (sshforward.SSH_ForwardAgentClient, error) {
	return socket.openHostStream(ctx, func(ctx context.Context, client sshforward.SSHClient) (sshforward.SSH_ForwardAgentClient, error) {
		return client.ForwardAgent(ctx)
	})
}

type openHostStreamFunc func(context.Context, sshforward.SSHClient) (sshforward.SSH_ForwardAgentClient, error)

func (socket *Socket) openHostStream(ctx context.Context, open openHostStreamFunc) (sshforward.SSH_ForwardAgentClient, error) {
	if socket == nil {
		return nil, errors.New("socket is nil")
	}
	if socket.Handle == "" {
		return socket.forwardAgentClient(ctx, open)
	}

	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve session socket %q: current client metadata: %w", socket.Handle, err)
	}
	if clientMetadata.SessionID == "" {
		return nil, fmt.Errorf("resolve session socket %q: empty session ID", socket.Handle)
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve session socket %q: current dagql cache: %w", socket.Handle, err)
	}
	// Session-wide in-flight dedupe can make this call run under a client whose
	// attachables disconnect before other waiters finish. Try each same-session
	// binding so another live client can still provide the socket.
	candidates, err := cache.ResolveSessionResourceCandidates(ctx, clientMetadata.SessionID, clientMetadata.ClientID, socket.Handle)
	if err != nil {
		return nil, err
	}

	var errs error
	for _, candidate := range candidates {
		resolved, ok := candidate.Value.(*Socket)
		if !ok {
			return nil, fmt.Errorf("resolve session socket %q: bound value for client %q is %T", socket.Handle, candidate.ClientID, candidate.Value)
		}
		stream, retry, err := resolved.forwardAgentClientFromSessionResourceCandidate(ctx, open)
		if err == nil {
			return stream, nil
		}
		if !retry {
			return nil, err
		}
		errs = errors.Join(errs, fmt.Errorf("client %q: %w", candidate.ClientID, err))
	}

	if errs != nil {
		return nil, fmt.Errorf("resolve session socket %q: no available client binding: %w", socket.Handle, errs)
	}
	return nil, fmt.Errorf("resolve session socket %q: no available client binding", socket.Handle)
}

func (socket *Socket) forwardAgentClient(ctx context.Context, open openHostStreamFunc) (sshforward.SSH_ForwardAgentClient, error) {
	if socket == nil {
		return nil, errors.New("socket is nil")
	}
	if socket.URLVal == "" {
		return nil, fmt.Errorf("socket has no URL")
	}
	if socket.SourceClientID == "" {
		return nil, fmt.Errorf("socket %q: missing source client ID", socket.URLVal)
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	conn, _, err := query.SpecificClientAttachableConn(ctx, socket.SourceClientID, SpecificClientAttachableConnOpts{})
	if err != nil {
		return nil, err
	}
	outgoingMD, _ := metadata.FromOutgoingContext(ctx)
	outgoingMD = outgoingMD.Copy()
	outgoingMD.Set(engine.SocketURLEncodedKey, socket.URLVal)
	stream, err := open(metadata.NewOutgoingContext(ctx, outgoingMD), sshforward.NewSSHClient(conn))
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func (socket *Socket) forwardAgentClientFromSessionResourceCandidate(ctx context.Context, open openHostStreamFunc) (sshforward.SSH_ForwardAgentClient, bool, error) {
	if socket == nil {
		return nil, false, errors.New("socket is nil")
	}
	if socket.URLVal == "" {
		return nil, false, fmt.Errorf("socket has no URL")
	}
	if socket.SourceClientID == "" {
		return nil, false, fmt.Errorf("socket %q: missing source client ID", socket.URLVal)
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, false, err
	}
	conn, ok, err := query.SpecificClientAttachableConn(ctx, socket.SourceClientID, SpecificClientAttachableConnOpts{
		IfAvailable: true,
	})
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, true, fmt.Errorf("no active session attachables for client %q", socket.SourceClientID)
	}
	outgoingMD, _ := metadata.FromOutgoingContext(ctx)
	outgoingMD = outgoingMD.Copy()
	outgoingMD.Set(engine.SocketURLEncodedKey, socket.URLVal)
	stream, err := open(metadata.NewOutgoingContext(ctx, outgoingMD), sshforward.NewSSHClient(conn))
	if err != nil {
		_, active, lookupErr := query.SpecificClientAttachableConn(ctx, socket.SourceClientID, SpecificClientAttachableConnOpts{
			IfAvailable: true,
		})
		if lookupErr != nil {
			return nil, false, lookupErr
		}
		if !active || isRetryableSessionAttachableErr(ctx, err) {
			return nil, true, err
		}
		return nil, false, err
	}
	return stream, false, nil
}

// checkForwardable fails when no client binding of socket could ever forward
// it: each fails outright (e.g. a client without a host of its own is denied
// its attachables). The mount forwards lazily, per connection, so without
// this an exec would start, and its connections be dropped without a word.
// A binding whose client is not available yet may be later: that is left to
// the forward.
func (socket *Socket) checkForwardable(ctx context.Context) error {
	if socket == nil {
		return errors.New("socket is nil")
	}
	sources := []*Socket{socket}
	if socket.Handle != "" {
		clientMetadata, err := engine.ClientMetadataFromContext(ctx)
		if err != nil {
			return fmt.Errorf("resolve session socket %q: current client metadata: %w", socket.Handle, err)
		}
		cache, err := dagql.EngineCache(ctx)
		if err != nil {
			return fmt.Errorf("resolve session socket %q: current dagql cache: %w", socket.Handle, err)
		}
		candidates, err := cache.ResolveSessionResourceCandidates(ctx, clientMetadata.SessionID, clientMetadata.ClientID, socket.Handle)
		if err != nil {
			return err
		}
		sources = sources[:0]
		for _, candidate := range candidates {
			resolved, ok := candidate.Value.(*Socket)
			if !ok {
				return fmt.Errorf("resolve session socket %q: bound value for client %q is %T", socket.Handle, candidate.ClientID, candidate.Value)
			}
			sources = append(sources, resolved)
		}
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	var errs error
	for _, source := range sources {
		if source.SourceClientID == "" {
			// Not forwarded through a client: nothing to check here.
			return nil
		}
		_, _, err := query.SpecificClientAttachableConn(ctx, source.SourceClientID, SpecificClientAttachableConnOpts{IfAvailable: true})
		if err == nil {
			return nil
		}
		errs = errors.Join(errs, err)
	}
	return fmt.Errorf("socket cannot be forwarded: %w", errs)
}

func (socket *Socket) MountSSHAgent(ctx context.Context) (string, func() error, error) {
	if err := socket.checkForwardable(ctx); err != nil {
		return "", nil, err
	}
	ctx, err := withSocketNetworkRecording(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("create socket network recorders: %w", err)
	}
	dir, err := os.MkdirTemp("", ".dagger-ssh-sock")
	if err != nil {
		return "", nil, fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()

	if err := os.Chmod(dir, 0o711); err != nil {
		return "", nil, fmt.Errorf("failed to chmod temp dir: %w", err)
	}
	sockPath := filepath.Join(dir, "ssh_auth_sock")
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		return "", nil, fmt.Errorf("failed to listen on unix socket: %w", err)
	}

	eg, egCtx := errgroup.WithContext(ctx)
	egCtx, cancel := context.WithCancelCause(egCtx)
	eg.Go(func() error {
		defer l.Close()
		<-egCtx.Done()
		return nil
	})
	eg.Go(func() (rerr error) {
		defer func() {
			if rerr != nil {
				cancel(fmt.Errorf("failed to forward ssh agent: %w", rerr))
			} else {
				cancel(nil)
			}
		}()
		if socket.Kind == SocketKindModule || socket.Kind == SocketKindNative || socket.Service.Self() != nil || socket.Owner.Self() != nil {
			return ServeSocket(egCtx, l, socket)
		}
		for {
			conn, err := l.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return nil
				}
				return fmt.Errorf("failed to accept connection: %w", err)
			}
			stream, err := socket.ForwardAgentClient(egCtx)
			if err != nil {
				_ = conn.Close()
				return fmt.Errorf("failed to connect to socket: %w", err)
			}
			go sshforward.Copy(egCtx, conn, stream, stream.CloseSend)
		}
	})

	return sockPath, func() error {
		cancel(errors.New("cleanup socket mount"))
		err := eg.Wait()
		_ = os.RemoveAll(dir)
		return err
	}, nil
}

func withSocketNetworkRecording(ctx context.Context) (context.Context, error) {
	return enginetelemetry.WithNetworkRecording(ctx)
}

const sshAgentIdentityTimeout = 5 * time.Second

func (socket *Socket) AgentFingerprints(ctx context.Context) ([]string, error) {
	sockPath, cleanup, err := socket.MountSSHAgent(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cleanup() }()

	keys, err := listSSHAgentIdentities(ctx, sockPath)
	if err != nil {
		return nil, err
	}

	seen := map[string]struct{}{}
	fingerprints := make([]string, 0, len(keys))
	for _, key := range keys {
		if key == nil {
			continue
		}
		pub, err := ssh.ParsePublicKey(key.Blob)
		if err != nil {
			sum := sha256.Sum256(key.Blob)
			fp := "sha256:" + hex.EncodeToString(sum[:])
			if _, ok := seen[fp]; ok {
				continue
			}
			seen[fp] = struct{}{}
			fingerprints = append(fingerprints, fp)
			continue
		}
		fp := ssh.FingerprintSHA256(pub)
		if _, ok := seen[fp]; ok {
			continue
		}
		seen[fp] = struct{}{}
		fingerprints = append(fingerprints, fp)
	}
	slices.Sort(fingerprints)
	return fingerprints, nil
}

// listSSHAgentIdentities gives the agent sshAgentIdentityTimeout to answer, from
// when the engine connects to the mounted socket: the engine's own setup before
// that can stall on a loaded engine, and isn't the agent's to answer for. It
// closes the connection on cancellation because the SSH agent protocol client
// does not accept a context. Closing it also releases the client's reader
// goroutine and any pending identity request.
func listSSHAgentIdentities(ctx context.Context, sockPath string) ([]*agent.Key, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to mounted SSH socket: %w", err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, sshAgentIdentityTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	keys, err := agent.NewClient(conn).List()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("failed to list SSH agent identities: %w", err)
	}
	return keys, nil
}
