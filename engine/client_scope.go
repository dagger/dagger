package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

// ClientLeaseKind identifies why executable client state is retained. These
// lifecycle leases are intentionally unrelated to BuildKit or DagQL operation
// leases, which protect snapshots and other operation resources.
type ClientLeaseKind string

const (
	ClientLeaseTransport      ClientLeaseKind = "transport"
	ClientLeaseRequest        ClientLeaseKind = "request"
	ClientLeaseAgent          ClientLeaseKind = "agent"
	ClientLeaseAgentTombstone ClientLeaseKind = "agent-tombstone"
	ClientLeaseService        ClientLeaseKind = "service"
	ClientLeaseSharedWork     ClientLeaseKind = "shared-work"
	ClientLeaseChild          ClientLeaseKind = "child"
)

// ErrSessionClosing is why work stops when the session it runs for begins
// closing.
var ErrSessionClosing = errors.New("session is closing")

// ClientScopeAuthority is an opaque session identity used for strict
// capability delegation. It also records when the session begins closing and
// when it is removed, so work running under one of its scopes can tell that the
// session is going away or has gone.
type ClientScopeAuthority struct {
	closed      atomic.Bool
	closing     chan struct{}
	closingOnce sync.Once
}

// NewClientScopeAuthority creates an unforgeable-by-identity session token used
// to reject scopes retained from an older session record with reused string IDs.
func NewClientScopeAuthority() *ClientScopeAuthority {
	return &ClientScopeAuthority{closing: make(chan struct{})}
}

// BeginClosing records that the owning session has begun to close: its main
// client is shutting down, or the session is being removed. Work that depends
// on the session's client, such as a module function's process, stops here. It
// is safe to call more than once.
func (authority *ClientScopeAuthority) BeginClosing() {
	if authority != nil && authority.closing != nil {
		authority.closingOnce.Do(func() { close(authority.closing) })
	}
}

// Closing returns a channel that is closed once the owning session begins
// closing, and nil, which is never ready, for an authority that has none.
func (authority *ClientScopeAuthority) Closing() <-chan struct{} {
	if authority == nil {
		return nil
	}
	return authority.closing
}

// Close records that the owning session has been removed. The session calls it
// before tearing anything down, so any failure teardown causes is observed
// after Closed reports true. A removed session is closing too.
func (authority *ClientScopeAuthority) Close() {
	if authority != nil {
		authority.closed.Store(true)
		authority.BeginClosing()
	}
}

// Closed reports whether the owning session has been removed.
func (authority *ClientScopeAuthority) Closed() bool {
	return authority != nil && authority.closed.Load()
}

// ClientLifecycleLease is an idempotent handle retaining one client runtime for
// a specific owner and reason.
type ClientLifecycleLease struct {
	kind      ClientLeaseKind
	ownerID   string
	held      atomic.Bool
	once      sync.Once
	callbacks atomic.Pointer[clientLeaseCallbacks]
	authority *ClientScopeAuthority
}

// clientLeaseCallbacks are a held lease's edges to its owning session. A
// context keeps its lease for as long as the context lives, which can be long
// after the session is gone, so Release drops them: a released lease reaches
// no session.
type clientLeaseCallbacks struct {
	release  func()
	clone    func(ClientLeaseKind, string) (*ClientLifecycleLease, error)
	delegate func(string, string, ClientLeaseKind, string) (*ClientLifecycleLease, error)
}

// NewClientLifecycleLease constructs a lifecycle lease. The release and clone
// callbacks are supplied by the owning session, which serializes both against
// client closing and session teardown.
func NewClientLifecycleLease(
	kind ClientLeaseKind,
	ownerID string,
	release func(),
	clone func(ClientLeaseKind, string) (*ClientLifecycleLease, error),
) *ClientLifecycleLease {
	return newClientLifecycleLease(kind, ownerID, release, clone, nil)
}

// NewClientLifecycleLeaseWithDelegation constructs a lifecycle lease bound to
// one session-owned client record. delegate must atomically validate the source
// identity and ownership before cloning it; unlike Clone, Delegate never accepts
// an unbound or synthetic lease.
func NewClientLifecycleLeaseWithDelegation(
	kind ClientLeaseKind,
	ownerID string,
	release func(),
	clone func(ClientLeaseKind, string) (*ClientLifecycleLease, error),
	delegate func(string, string, ClientLeaseKind, string) (*ClientLifecycleLease, error),
	authority *ClientScopeAuthority,
) *ClientLifecycleLease {
	lease := newClientLifecycleLease(kind, ownerID, release, clone, delegate)
	lease.authority = authority
	return lease
}

func newClientLifecycleLease(
	kind ClientLeaseKind,
	ownerID string,
	release func(),
	clone func(ClientLeaseKind, string) (*ClientLifecycleLease, error),
	delegate func(string, string, ClientLeaseKind, string) (*ClientLifecycleLease, error),
) *ClientLifecycleLease {
	lease := &ClientLifecycleLease{
		kind:    kind,
		ownerID: ownerID,
	}
	lease.callbacks.Store(&clientLeaseCallbacks{
		release:  release,
		clone:    clone,
		delegate: delegate,
	})
	lease.held.Store(true)
	return lease
}

// heldCallbacks returns the lease's callbacks while it is held, and nil once
// it is released. One loaded just before a release stays safe to call: the
// owning session validates the source lease itself.
func (lease *ClientLifecycleLease) heldCallbacks() *clientLeaseCallbacks {
	if !lease.Held() {
		return nil
	}
	return lease.callbacks.Load()
}

func (lease *ClientLifecycleLease) Kind() ClientLeaseKind {
	if lease == nil {
		return ""
	}
	return lease.kind
}

func (lease *ClientLifecycleLease) OwnerID() string {
	if lease == nil {
		return ""
	}
	return lease.ownerID
}

func (lease *ClientLifecycleLease) Held() bool {
	return lease != nil && lease.held.Load()
}

// SessionClosed reports whether the session that issued the lease has been
// removed. Work running under the lease can no longer rely on that session's
// services, attachables or cache state. Leases issued without a session
// authority never report closed.
func (lease *ClientLifecycleLease) SessionClosed() bool {
	return lease != nil && lease.authority.Closed()
}

// SessionClosing reports whether the session that issued the lease has begun
// to close, or has been removed.
func (lease *ClientLifecycleLease) SessionClosing() bool {
	if lease == nil {
		return false
	}
	select {
	case <-lease.authority.Closing():
		return true
	default:
		return false
	}
}

// Closing returns a channel that is closed once the session that issued the
// lease begins closing. It is nil, and never ready, for a lease issued without
// a session authority.
func (lease *ClientLifecycleLease) Closing() <-chan struct{} {
	if lease == nil {
		return nil
	}
	return lease.authority.Closing()
}

// Release relinquishes the lease exactly once, along with everything it held
// of its session, and is safe to call concurrently.
func (lease *ClientLifecycleLease) Release() {
	if lease == nil {
		return
	}
	lease.once.Do(func() {
		lease.held.Store(false)
		callbacks := lease.callbacks.Swap(nil)
		if callbacks != nil && callbacks.release != nil {
			callbacks.release()
		}
	})
}

// ClientScope is an immutable client identity and metadata snapshot paired
// with one held lifecycle lease. Copies are safe: they refer to the same
// idempotent lease, while Clone acquires independent ownership. The metadata
// snapshot is never modified, so clones share it.
type ClientScope struct {
	sessionID             string
	clientID              string
	metadata              []byte
	useRecipeIDsByDefault bool
	sdkEntrypoint         bool
	// Like the two fields above, InertAttachables is not on the wire, so the
	// JSON snapshot drops it: without this, every request of a host-inert
	// client would see metadata claiming it has a host.
	inertAttachables bool
	// callerAgent is ClientMetadata.CallerAgent, also off the wire: shared,
	// not copied, as the agent result is immutable.
	callerAgent any
	// lineageAgent is ClientMetadata.LineageAgent, also off the wire.
	lineageAgent string
	// noSecretPlaintext is ClientMetadata.NoSecretPlaintext, also off the
	// wire.
	noSecretPlaintext bool
	lease             *ClientLifecycleLease
}

// NewClientScope snapshots metadata so later bootstrap mutations cannot change
// work that has already detached from the request that launched it.
func NewClientScope(metadata *ClientMetadata, lease *ClientLifecycleLease) (ClientScope, error) {
	if metadata == nil {
		return ClientScope{}, errors.New("client scope metadata is nil")
	}
	if metadata.SessionID == "" || metadata.ClientID == "" {
		return ClientScope{}, errors.New("client scope metadata is missing session or client ID")
	}
	if lease == nil || !lease.Held() {
		return ClientScope{}, errors.New("client scope requires a held lifecycle lease")
	}
	snapshot, err := json.Marshal(metadata)
	if err != nil {
		return ClientScope{}, fmt.Errorf("snapshot client scope metadata: %w", err)
	}
	return ClientScope{
		sessionID:             metadata.SessionID,
		clientID:              metadata.ClientID,
		metadata:              snapshot,
		useRecipeIDsByDefault: metadata.UseRecipeIDsByDefault,
		sdkEntrypoint:         metadata.SDKEntrypoint,
		inertAttachables:      metadata.InertAttachables,
		callerAgent:           metadata.CallerAgent,
		lineageAgent:          metadata.LineageAgent,
		noSecretPlaintext:     metadata.NoSecretPlaintext,
		lease:                 lease,
	}, nil
}

func (scope ClientScope) SessionID() string { return scope.sessionID }
func (scope ClientScope) ClientID() string  { return scope.clientID }

// CallerAgent is the agent the scope's client acts for
// (ClientMetadata.CallerAgent), or nil. It is the scope's, not its
// metadata's: operations that route their metadata to another client, such
// as a Workspace owner, keep the scope of the client that runs them.
func (scope ClientScope) CallerAgent() any { return scope.callerAgent }

func (scope ClientScope) Lease() *ClientLifecycleLease { return scope.lease }

// Metadata returns an independent copy of the scope's sealed metadata.
func (scope ClientScope) Metadata() (*ClientMetadata, error) {
	if len(scope.metadata) == 0 {
		return nil, errors.New("client scope has no metadata snapshot")
	}
	var metadata ClientMetadata
	if err := json.Unmarshal(scope.metadata, &metadata); err != nil {
		return nil, fmt.Errorf("restore client scope metadata: %w", err)
	}
	metadata.UseRecipeIDsByDefault = scope.useRecipeIDsByDefault
	metadata.SDKEntrypoint = scope.sdkEntrypoint
	metadata.InertAttachables = scope.inertAttachables
	metadata.CallerAgent = scope.callerAgent
	metadata.LineageAgent = scope.lineageAgent
	metadata.NoSecretPlaintext = scope.noSecretPlaintext
	return &metadata, nil
}

// Clone acquires an independent lease from an already-held scope. The owning
// session validates the source lease under its lifecycle serialization point,
// so cloning remains valid while the client is closing but loses the race to a
// source release or session teardown.
func (scope ClientScope) Clone(kind ClientLeaseKind, ownerID string) (ClientScope, error) {
	callbacks := scope.lease.heldCallbacks()
	if callbacks == nil || callbacks.clone == nil {
		return ClientScope{}, errors.New("client scope lease is not held")
	}
	lease, err := callbacks.clone(kind, ownerID)
	if err != nil {
		return ClientScope{}, err
	}
	return ClientScope{
		sessionID:             scope.sessionID,
		clientID:              scope.clientID,
		metadata:              scope.metadata,
		useRecipeIDsByDefault: scope.useRecipeIDsByDefault,
		sdkEntrypoint:         scope.sdkEntrypoint,
		inertAttachables:      scope.inertAttachables,
		callerAgent:           scope.callerAgent,
		lineageAgent:          scope.lineageAgent,
		lease:                 lease,
	}, nil
}

// CanDelegateTo reports whether this scope belongs to the exact live session
// authority, not merely a record with equal session and client ID strings.
func (scope ClientScope) CanDelegateTo(authority *ClientScopeAuthority) bool {
	return authority != nil && scope.lease != nil && scope.lease.Held() && scope.lease.authority == authority
}

// Delegate clones a scope through its owning session's strict capability
// boundary. It rejects synthetic, stale, released, or identity-mismatched
// scopes instead of treating their IDs as authority.
func (scope ClientScope) Delegate(kind ClientLeaseKind, ownerID string) (ClientScope, error) {
	callbacks := scope.lease.heldCallbacks()
	if callbacks == nil || callbacks.delegate == nil {
		return ClientScope{}, errors.New("client scope is not a held delegation capability")
	}
	lease, err := callbacks.delegate(scope.sessionID, scope.clientID, kind, ownerID)
	if err != nil {
		return ClientScope{}, err
	}
	return ClientScope{
		sessionID:             scope.sessionID,
		clientID:              scope.clientID,
		metadata:              scope.metadata,
		useRecipeIDsByDefault: scope.useRecipeIDsByDefault,
		sdkEntrypoint:         scope.sdkEntrypoint,
		inertAttachables:      scope.inertAttachables,
		callerAgent:           scope.callerAgent,
		lineageAgent:          scope.lineageAgent,
		lease:                 lease,
	}, nil
}

type NestedClientTransport struct {
	closed atomic.Bool
	once   sync.Once
	// close is only used within once, which drops it.
	close func()
}

// NewNestedClientTransport constructs the opaque ownership handle returned by
// nested transport registration. Callers can only close or inspect it; the
// registering server keeps the associated client identity private.
func NewNestedClientTransport(close func()) *NestedClientTransport {
	return &NestedClientTransport{close: close}
}

// Close first marks nested reachability closed so proxy-side admission stops
// monotonically, then serializes transport ownership release with the server.
// It is safe to call concurrently and is also used by /shutdown. A request that
// already won the server's acceptance serialization may finish; every later
// admission observes either the closed handle or the closed record.
func (transport *NestedClientTransport) Close() {
	if transport == nil {
		return
	}
	transport.once.Do(func() {
		transport.closed.Store(true)
		// The callback reaches the session, and whoever serves the nested
		// client may keep its closed transport long after the session is gone.
		closeTransport := transport.close
		transport.close = nil
		if closeTransport != nil {
			closeTransport()
		}
	})
}

func (transport *NestedClientTransport) Closed() bool {
	return transport == nil || transport.closed.Load()
}

type clientScopeContextKey struct{}

// contextWithClientScope installs execution authority without changing the
// context's effective client metadata. The metadata may deliberately route
// host/resource access to a different client, such as a Workspace owner.
func contextWithClientScope(ctx context.Context, scope ClientScope) context.Context {
	return context.WithValue(ctx, clientScopeContextKey{}, scope)
}

// ContextWithClientScope installs the immutable scope and its metadata
// snapshot. Existing metadata values are replaced by the sealed snapshot.
func ContextWithClientScope(ctx context.Context, scope ClientScope) (context.Context, error) {
	metadata, err := scope.Metadata()
	if err != nil {
		return nil, err
	}
	ctx = contextWithClientScope(ctx, scope)
	return ContextWithClientMetadata(ctx, metadata), nil
}

// NestedClientParentID returns the client that may create a nested client
// from this context: the one whose scope it holds. Client metadata may name a
// workspace-owning ancestor while the held scope names the client actually
// executing the operation, and only the held scope is authority to create a
// child; deriving the parent from metadata would let cache or workspace
// metadata choose the transport's parent.
func NestedClientParentID(ctx context.Context, sessionID string) (string, error) {
	parentScope, ok := ClientScopeFromContext(ctx)
	if !ok {
		return "", errors.New("nested client setup requires a held parent client scope")
	}
	if parentScope.SessionID() != sessionID {
		return "", fmt.Errorf(
			"nested client parent scope session %q does not match nested session %q",
			parentScope.SessionID(),
			sessionID,
		)
	}
	return parentScope.ClientID(), nil
}

// StopWhenSessionCloses returns a context that is canceled, with the cause
// ErrSessionClosing, once the session that ctx runs for begins closing. The
// returned function ends the watch and cancels the context, and the caller
// calls it when the work ends. A context without a client scope, or whose scope
// has no session authority, is never canceled by a session's closing.
func StopWhenSessionCloses(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := func() { cancel(context.Canceled) }
	scope, ok := ClientScopeFromContext(ctx)
	if !ok {
		return ctx, stop
	}
	closing := scope.Lease().Closing()
	if closing == nil {
		return ctx, stop
	}
	select {
	case <-closing:
		// The session began closing before the work began: it never starts.
		cancel(ErrSessionClosing)
		return ctx, stop
	default:
	}
	go func() {
		select {
		case <-closing:
			cancel(ErrSessionClosing)
		case <-ctx.Done():
		}
	}()
	return ctx, stop
}

func ClientScopeFromContext(ctx context.Context) (ClientScope, bool) {
	scope, ok := ctx.Value(clientScopeContextKey{}).(ClientScope)
	return scope, ok
}

// DetachClientScope explicitly clones lifecycle ownership before removing the
// caller's cancellation. It replaces only execution authority, preserving the
// effective client metadata used for host/resource routing. Contexts without a
// scope are supported for standalone DagQL/core use and return no lease; engine
// request contexts always carry one.
func DetachClientScope(ctx context.Context, kind ClientLeaseKind, ownerID string) (context.Context, *ClientLifecycleLease, error) {
	scope, ok := ClientScopeFromContext(ctx)
	if !ok {
		return context.WithoutCancel(ctx), nil, nil
	}
	cloned, err := scope.Clone(kind, ownerID)
	if err != nil {
		return nil, nil, err
	}
	detached := contextWithClientScope(context.WithoutCancel(ctx), cloned)
	return detached, cloned.Lease(), nil
}
