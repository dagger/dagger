package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	"go.opentelemetry.io/otel/trace"
)

// WithHostlessClient runs fn as a fresh host-less child of the client whose
// scope ctx holds: a nested client with inert attachables, like an in-engine
// SDK client serving no module. Under it, host access (host.directory,
// host.file) is denied, and a secret, a host socket, a host service or the
// SSH agent used for an agent asks its owner first (see AuthorizeSecret,
// AuthorizeHostSocket, AuthorizeHostNetwork, AuthorizeSSHAgent), whatever the
// parent could reach itself; without an agent, those are denied too. The
// client is closed when fn returns; results evaluated under it outlive it, as
// an in-engine SDK client's do.
//
// It is how a restored agent's bindings load (see core.LoadBoundObject):
// nothing gains access by being resumed, so the client driving the restored
// loop, a CLI with a host as much as a host-less module client, lends none of
// its own.
func (srv *Server) WithHostlessClient(ctx context.Context, fn func(context.Context) error) (rerr error) {
	client, err := srv.openHostlessClient(ctx, "host-less client", dagql.ObjectResult[*core.Module]{})
	if err != nil {
		return err
	}
	defer func() {
		rerr = errors.Join(rerr, client.close())
	}()
	childCtx, err := client.install(ctx)
	if err != nil {
		return err
	}
	return fn(childCtx)
}

// OpenReplayClient opens a client for the calls that the engine makes again in place of
// a function of mod (dagql.ReadPlanCall.Client). It is what the function's own client
// would be, a child of the client whose scope ctx holds that serves mod and has the
// workspace of its parents, but host-less as WithHostlessClient's is, whichever module
// the calls are for: nothing they read may come of what the client that calls the
// function could lend them.
//
// as returns the context of a request that the client makes while ctx runs. It carries
// nothing that ctx says of the call it is of, such as that a remote is looked up afresh
// or with the credentials of the session's owner, as a function's own requests don't.
// done closes the client, and what was evaluated under it outlives it.
func (srv *Server) OpenReplayClient(ctx context.Context, mod dagql.ObjectResult[*core.Module]) (as func(context.Context) (context.Context, error), done func() error, rerr error) {
	client, err := srv.openHostlessClient(ctx, "replay client", mod)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, client.close())
		}
	}()
	as = func(ctx context.Context) (context.Context, error) {
		req := trace.ContextWithSpan(valuelessContext{ctx}, trace.SpanFromContext(ctx))
		req = bklog.WithLogger(req, bklog.G(ctx))
		req = slog.WithLogger(req, slog.FromContext(ctx))
		if wcprof.Enabled(ctx) {
			req = wcprof.ContextWithOpID(wcprof.ContextWithProfiling(req), wcprof.CurrentOpID(ctx))
		}
		if core.IsEngineWork(ctx) {
			req = core.WithEngineWork(req)
		}
		req = dagql.ContextWithCache(req, srv.engineCache)
		req, err := client.install(req)
		if err != nil {
			return nil, err
		}
		return srv.clientRequestContext(req, client.clientRuntime), nil
	}
	req, err := as(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err := srv.ensureWorkspaceLoaded(req, client.clientRuntime); err != nil {
		return nil, nil, fmt.Errorf("load the workspace of the replay client: %w", err)
	}
	return as, client.close, nil
}

// valuelessContext ends when the context it holds does, and carries none of its values.
type valuelessContext struct{ context.Context }

func (valuelessContext) Value(any) any { return nil }

// AfterFunc lets a context made from ctx end with it without a goroutine that waits.
func (ctx valuelessContext) AfterFunc(f func()) (stop func() bool) {
	return context.AfterFunc(ctx.Context, f)
}

// hostlessClient is an open client that has no host (WithHostlessClient).
type hostlessClient struct {
	*clientRuntime
	scope engine.ClientScope
	close func() error
}

// install is ctx for the calls that the client makes.
func (client *hostlessClient) install(ctx context.Context) (context.Context, error) {
	ctx, err := engine.ContextWithClientScope(engine.ContextWithClientMetadata(ctx, client.clientMetadata), client.scope)
	if err != nil {
		return nil, fmt.Errorf("install host-less client scope: %w", err)
	}
	return ctx, nil
}

// openHostlessClient opens a host-less child of the client whose scope ctx holds,
// serving mod if it has one. owner names what the client is for.
func (srv *Server) openHostlessClient(ctx context.Context, owner string, mod dagql.ObjectResult[*core.Module]) (_ *hostlessClient, rerr error) {
	parentMD, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	md := &engine.ClientMetadata{
		ClientID:          rand.Text(),
		ClientSecretToken: rand.Text(),
		SessionID:         parentMD.SessionID,
		ClientStableID:    rand.Text(),
		ClientVersion:     engine.Version,
		AllowedLLMModules: slices.Clone(parentMD.AllowedLLMModules),
	}
	parentClientID, err := engine.NestedClientParentID(ctx, md.SessionID)
	if err != nil {
		return nil, err
	}
	transport, err := srv.RegisterNestedClientTransport(ctx, md, parentClientID)
	if err != nil {
		return nil, fmt.Errorf("register %s: %w", owner, err)
	}
	client := &hostlessClient{close: func() error {
		transport.Close()
		return nil
	}}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, client.close())
		}
	}()

	var lease *engine.ClientLifecycleLease
	runtime, cleanup, err := srv.getOrInitClient(engine.ContextWithClientMetadata(ctx, md), &ClientInitOpts{
		ClientMetadata:   md,
		NestedTransport:  transport,
		ParentClientID:   parentClientID,
		InertAttachables: true,
		ModuleContext:    mod,
		requestOwner:     owner,
		requestLeaseOut:  &lease,
	})
	if err != nil {
		return nil, fmt.Errorf("initialize %s: %w", owner, err)
	}
	client.clientRuntime = runtime
	client.close = func() error {
		defer transport.Close()
		return cleanup()
	}
	if lease == nil || !lease.Held() {
		return nil, fmt.Errorf("%s %q has no lifecycle lease", owner, runtime.clientID)
	}
	client.scope, err = engine.NewClientScope(runtime.clientMetadata, lease)
	if err != nil {
		return nil, fmt.Errorf("%s scope: %w", owner, err)
	}
	return client, nil
}
