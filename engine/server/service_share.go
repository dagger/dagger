package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/schema"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/shareauth"
	"github.com/dagger/dagger/util/hashutil"
)

var errShareUnavailable = errors.New("shared service unavailable")

type shareKey struct{ owner, name string }

type serviceShares struct {
	mu   sync.Mutex
	live map[shareKey]*serviceShare
}

type serviceShare struct {
	generation string
	ctx        context.Context
	policy     *shareauth.Policy
	endpoints  []core.NamedEndpoint
	active     sync.WaitGroup
}

// Only the client that proved possession of the key may grant or import.
// A module or nested client must never inherit that authority.
func (client *clientRuntime) sharingPeer() (*sessionAttachableCaller, error) {
	sess := client.daggerSession
	if client.clientID == sess.mainClientCallerID {
		caller, ok := sess.attachables.Lookup(client.clientID)
		if peer, valid := caller.(*sessionAttachableCaller); ok && valid && peer.verifiedIdentity != "" {
			return peer, nil
		}
	}
	return nil, errors.New("service sharing requires a verified top-level client identity")
}

func (s *serviceShares) publish(key shareKey, share *serviceShare) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live == nil {
		s.live = make(map[shareKey]*serviceShare)
	}
	if s.live[key] != nil {
		return nil, fmt.Errorf("already sharing %q", key.name)
	}
	share.generation = rand.Text()
	s.live[key] = share
	return func() {
		s.mu.Lock()
		delete(s.live, key)
		s.mu.Unlock()
		share.active.Wait()
	}, nil
}

func (srv *Server) serveServiceShare(w http.ResponseWriter, r *http.Request, client *clientRuntime) error {
	if r.Method != http.MethodPost {
		return httpErr(errors.New("expected POST"), http.StatusMethodNotAllowed)
	}
	owner, err := client.sharingPeer()
	if err != nil {
		return httpErr(err, http.StatusForbidden)
	}
	var req engine.ShareServiceRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		return httpErr(err, http.StatusBadRequest)
	}
	if err := core.ValidateEndpointName(req.Name); err != nil {
		return httpErr(err, http.StatusBadRequest)
	}
	policy, err := shareauth.New(owner.verifiedIdentity, req.Name, req.Allow, strings.Split(os.Getenv("DAGGER_GITLAB_HOSTS"), ","))
	if err != nil {
		return httpErr(err, http.StatusBadRequest)
	}
	ctx, cancel := context.WithCancel(client.daggerSession.withClosingCancel(r.Context()))
	defer cancel()
	stop := context.AfterFunc(owner.ctx, cancel)
	defer stop()
	ctx = srv.clientRequestContext(ctx, client)
	schema, err := client.servedMods.Schema(ctx)
	if err != nil {
		return err
	}
	ctx = dagql.ContextWithServer(ctx, schema)
	var id call.ID
	if err := id.Decode(req.ServiceID); err != nil {
		return httpErr(err, http.StatusBadRequest)
	}
	svc, err := dagql.NewID[*core.Service](&id).Load(ctx, schema)
	if err != nil {
		return err
	}
	eps, err := core.ServiceEndpoints(ctx, svc)
	if err != nil {
		return err
	}
	eps, err = sharedEndpoints(eps, req.Endpoints)
	if err != nil {
		return httpErr(err, http.StatusBadRequest)
	}
	svcs, err := srv.Services(ctx)
	if err != nil {
		return err
	}
	running, err := svcs.StartResult(ctx, svc, false)
	if err != nil {
		return err
	}
	defer svcs.Detach(context.WithoutCancel(ctx), running)
	share := &serviceShare{ctx: ctx, policy: policy, endpoints: eps}
	unpublish, err := srv.sharedServices.publish(shareKey{owner.verifiedIdentity, req.Name}, share)
	if err != nil {
		return httpErr(err, http.StatusConflict)
	}
	defer func() {
		// Close active connections before releasing the owner's request scope.
		cancel()
		unpublish()
	}()
	var names []string
	var tunnel bool
	for _, ep := range eps {
		names = append(names, ep.Name)
		tunnel = tunnel || ep.Endpoint.EffectiveTCPPort() != nil
	}
	if !sendShareResponse(w, engine.ServiceShare{Owner: owner.verifiedIdentity, Endpoints: names, Tunnel: tunnel}) {
		return nil
	}
	_ = running.Wait(ctx)
	return nil
}

// After the response starts, a failed write ends the watch. Returning an
// error to the HTTP handler would append a second response to this stream.
func sendShareResponse(w http.ResponseWriter, value any) bool {
	return json.NewEncoder(w).Encode(value) == nil && http.NewResponseController(w).Flush() == nil
}

func sharedEndpoints(eps []core.NamedEndpoint, names []string) ([]core.NamedEndpoint, error) {
	var selected []core.NamedEndpoint
	for _, ep := range eps {
		if len(names) > 0 && !slices.Contains(names, ep.Name) {
			continue
		}
		if ep.Endpoint.ForwardLevel == core.ForwardLevelIP || ep.Endpoint.IsUDP() {
			return nil, fmt.Errorf("endpoint %q requires IP forwarding", ep.Name)
		}
		if ep.Endpoint.Socket.Kind == core.SocketKindShared {
			return nil, fmt.Errorf("cannot share imported endpoint %q", ep.Name)
		}
		if len(names) == 0 && ep.Endpoint.EffectiveTCPPort() == nil {
			return nil, fmt.Errorf("endpoint %q has no TCP binding: select the endpoints to share with --only-endpoint", ep.Name)
		}
		selected = append(selected, ep)
	}
	if len(names) > 0 && len(selected) != len(names) {
		return nil, errors.New("unknown or repeated service endpoint")
	}
	if len(selected) == 0 {
		return nil, errors.New("no service endpoints to share")
	}
	return selected, nil
}

// serveServiceImport uses the core schema directly. A provider may be
// importing a socket while the workspace schema itself is being loaded.
func (srv *Server) serveServiceImport(w http.ResponseWriter, r *http.Request, client *clientRuntime) error {
	if r.Method != http.MethodPost {
		return httpErr(errors.New("expected POST"), http.StatusMethodNotAllowed)
	}
	var req engine.ImportServiceRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		return httpErr(err, http.StatusBadRequest)
	}
	ctx := client.daggerSession.withClosingCancel(r.Context())
	// Import may be the session's first call, before the attachables
	// handshake has finished. Wait only for this client's own channel.
	if client.clientID == client.daggerSession.mainClientCallerID {
		if _, err := client.daggerSession.getClientCaller(ctx, client.clientID); err != nil {
			return httpErr(errShareUnavailable, http.StatusForbidden)
		}
	}
	peer, err := client.sharingPeer()
	if err != nil {
		return httpErr(err, http.StatusForbidden)
	}
	grant, err := srv.sharedServices.lookup(ctx, shareKey{req.Owner, req.Name}, peer, req.IdentityTokens)
	if err != nil {
		return httpErr(err, http.StatusNotFound)
	}
	ctx = srv.clientRequestContext(ctx, client)
	imported, err := grant.attach(ctx, client.dag)
	if err != nil {
		return err
	}
	if !sendShareResponse(w, imported) {
		return nil
	}
	// The stream only watches this grant. The recipient can close it
	// immediately and still use the sockets in later requests.
	select {
	case <-grant.done:
	case <-peer.ctx.Done():
	case <-ctx.Done():
	}
	return nil
}

type serviceGrant struct {
	endpoints []core.NamedEndpoint
	dial      func(context.Context, string) (core.SocketConn, error)
	done      <-chan struct{}
}

func (grant *serviceGrant) attach(ctx context.Context, dag *dagql.Server) (_ *engine.ImportedService, rerr error) {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	handle := dagql.SessionResourceHandle(hashutil.HashStrings("shared-service", rand.Text()))
	for _, ep := range grant.endpoints {
		ep.Endpoint.Socket = &core.Socket{Kind: core.SocketKindShared, Handle: handle, Path: ep.Name}
	}
	bound := &core.Socket{Kind: core.SocketKindShared, SharedDial: grant.dial}
	if err := cache.BindSessionResource(ctx, md.SessionID, md.ClientID, handle, bound); err != nil {
		return nil, err
	}
	defer func() {
		if rerr != nil {
			cache.ReleaseSessionResource(md.SessionID, md.ClientID, handle)
		}
	}()
	svc, err := schema.SelectSharedService(ctx, dag, core.WithServiceEndpoints(&core.Service{}, grant.endpoints), handle)
	if err != nil {
		return nil, err
	}
	id, err := encodeSharedID(svc)
	if err != nil {
		return nil, err
	}
	result := &engine.ImportedService{ServiceID: id, Sockets: make(map[string]string, len(grant.endpoints))}
	for _, ep := range grant.endpoints {
		var socket dagql.ObjectResult[*core.Socket]
		if err := dag.Select(ctx, svc, &socket,
			dagql.Selector{Field: "endpointByName", Args: []dagql.NamedInput{{Name: "name", Value: dagql.String(ep.Name)}}},
			dagql.Selector{Field: "socket"},
		); err != nil {
			return nil, err
		}
		result.Sockets[ep.Name], err = encodeSharedID(socket)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func encodeSharedID(obj dagql.IDable) (string, error) {
	id, err := obj.ID()
	if err != nil {
		return "", err
	}
	return id.Encode()
}

func (s *serviceShares) lookup(ctx context.Context, key shareKey, peer *sessionAttachableCaller, tokens []string) (*serviceGrant, error) {
	s.mu.Lock()
	share := s.live[key]
	s.mu.Unlock()
	// An issuer key fetch must not block publishing or revoking other services.
	if share == nil || !peer.active() || !share.policy.Allows(ctx, peer.verifiedIdentity, tokens) {
		return nil, errShareUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if share != s.live[key] || share.ctx.Err() != nil || !peer.active() {
		return nil, errShareUnavailable
	}
	eps := make([]core.NamedEndpoint, len(share.endpoints))
	for i, ep := range share.endpoints {
		eps[i] = core.NamedEndpoint{Name: ep.Name, Endpoint: ep.Endpoint.Clone()}
	}
	// Keep a token instead of retaining the owner's session after revocation.
	generation := share.generation
	dial := func(ctx context.Context, name string) (core.SocketConn, error) {
		s.mu.Lock()
		// An imported socket must never follow a later grant under the same name.
		share := s.live[key]
		if share == nil || share.generation != generation || share.ctx.Err() != nil || !peer.active() {
			s.mu.Unlock()
			return nil, errShareUnavailable
		}
		share.active.Add(1)
		s.mu.Unlock()
		return share.connect(ctx, peer.ctx, name)
	}
	return &serviceGrant{endpoints: eps, dial: dial, done: share.ctx.Done()}, nil
}

func (share *serviceShare) connect(ctx, peer context.Context, name string) (core.SocketConn, error) {
	// Only cancellation crosses into the owner's request scope.
	owner, cancel := context.WithCancel(share.ctx)
	stopClient := context.AfterFunc(ctx, cancel)
	stopPeer := context.AfterFunc(peer, cancel)
	release := func() { stopClient(); stopPeer(); cancel(); share.active.Done() }
	for _, ep := range share.endpoints {
		if ep.Name != name {
			continue
		}
		conn, err := ep.Endpoint.Socket.Connect(owner)
		if err != nil {
			break
		}
		result := &sharedConn{SocketConn: conn}
		result.close = sync.OnceValue(func() error { defer release(); return conn.Close() })
		context.AfterFunc(owner, func() { _ = result.Close() })
		return result, nil
	}
	release()
	return nil, errShareUnavailable
}

type sharedConn struct {
	core.SocketConn
	close func() error
}

func (c *sharedConn) Close() error { return c.close() }
