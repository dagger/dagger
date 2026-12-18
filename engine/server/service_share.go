package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/clientidentity"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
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
	peer       string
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
	if !clientidentity.ValidFingerprint(req.AllowPeer) {
		return httpErr(errors.New("expected a peer fingerprint"), http.StatusBadRequest)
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
	share := &serviceShare{ctx: ctx, peer: req.AllowPeer, endpoints: eps}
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
	for _, ep := range eps {
		names = append(names, ep.Name)
	}
	if err := json.NewEncoder(w).Encode(engine.ServiceShare{Owner: owner.verifiedIdentity, Endpoints: names}); err != nil {
		return nil
	}
	if err := http.NewResponseController(w).Flush(); err != nil {
		return nil
	}
	_ = running.Wait(ctx)
	return nil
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

// SharedService creates a new service in the recipient's session. No object ID,
// host socket path, or client metadata crosses from the owner's session.
func (srv *Server) SharedService(ctx context.Context, owner, name string) (res dagql.Result[*core.Service], _ error) {
	client, err := srv.executableClientFromContext(ctx)
	if err != nil {
		return res, err
	}
	peer, err := client.sharingPeer()
	if err != nil {
		return res, err
	}
	eps, dial, err := srv.sharedServices.lookup(shareKey{owner, name}, peer)
	if err != nil {
		return res, err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return res, err
	}
	handle := dagql.SessionResourceHandle(hashutil.HashStrings("shared-service", rand.Text()))
	for _, ep := range eps {
		ep.Endpoint.Socket = &core.Socket{Kind: core.SocketKindShared, Handle: handle, Path: ep.Name}
	}
	bound := &core.Socket{Kind: core.SocketKindShared, SharedDial: dial}
	if err := cache.BindSessionResource(ctx, client.daggerSession.sessionID, client.clientID, handle, bound); err != nil {
		return res, err
	}
	res, err = dagql.NewResultForCurrentCall(ctx, core.WithServiceEndpoints(&core.Service{}, eps))
	if err != nil {
		return res, err
	}
	res, err = res.WithContentDigest(ctx, digest.Digest(handle))
	if err != nil {
		return res, err
	}
	return res.WithSessionResourceHandle(ctx, handle)
}

func (s *serviceShares) lookup(key shareKey, peer *sessionAttachableCaller) ([]core.NamedEndpoint, func(context.Context, string) (core.SocketConn, error), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	share := s.live[key]
	if share == nil || share.ctx.Err() != nil || !peer.active() || peer.verifiedIdentity == "" || share.peer != peer.verifiedIdentity {
		return nil, nil, errShareUnavailable
	}
	eps := make([]core.NamedEndpoint, len(share.endpoints))
	for i, ep := range share.endpoints {
		eps[i] = core.NamedEndpoint{Name: ep.Name, Endpoint: ep.Endpoint.Clone()}
	}
	// Keep a token instead of retaining the owner's session after revocation.
	generation := share.generation
	return eps, func(ctx context.Context, name string) (core.SocketConn, error) {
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
	}, nil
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
