package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/archive"
	"github.com/dagger/dagger/engine/client/secretprovider"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/session/hostkey"
	"github.com/dagger/dagger/engine/session/hostshare"
	"github.com/dagger/dagger/engine/slog"
)

// Host sharing (prototype): see hack/designs/host-share.md.
//
// The holder offers resources through Query.shareHost. The guest selects
// which resources to use. Both sides must agree before the session starts.
// The session can outlive its main client. It ends with shutdown or when
// the holder stops sharing.
//
// The engine sends the events of each guest session to the clients that
// watch it (hostshare.Watcher): the holder, and the other guest clients
// of the same host.

const (
	// guestSessionEventBuffer is the number of guest session events that
	// can wait for their watchers.
	guestSessionEventBuffer = 256
	// guestSessionEventTimeout limits the time that a watcher takes to
	// receive one event.
	guestSessionEventTimeout = 10 * time.Second
)

// hostShare is one share of a holder's host.
type hostShare struct {
	// id is the holder's host ID, which the holder proved.
	id string
	// holder is the main client of the session that shares, and holderMD
	// its metadata at the time of the share.
	holder   *clientRecord
	holderMD *engine.ClientMetadata
	// parts are the parts of the holder's host that the share lends: names
	// of engine.HostParts and of secret providers. Nil lends every part.
	parts engine.HostResources

	mu     sync.Mutex
	guests map[string]*guestSession // by session ID
	ended  bool
	// events are the guest session events for the watchers, in order. The
	// channel closes when the share ends.
	events chan *hostshare.GuestSessionEvent
}

// guestSession is a session that runs on a shared host.
type guestSession struct {
	sess           *daggerSession
	routes         engine.HostResources
	userConfigPath string
	// hostID is the stable host ID that the session's client declared. The
	// session's own metadata can carry the holder's instead.
	hostID    string
	hostname  string
	command   string
	startedAt time.Time

	// proofMu protects proved: the guest's client proved hostID.
	proofMu sync.Mutex
	proved  bool
}

// prove asks the guest's own client to prove its host ID, one time.
func (guest *guestSession) prove(ctx context.Context, host *sharedHost) error {
	guest.proofMu.Lock()
	defer guest.proofMu.Unlock()
	if guest.proved {
		return nil
	}
	caller, err := host.guestCaller(ctx)
	if err != nil {
		return fmt.Errorf("prove host ID: %w", err)
	}
	if err := proveHostID(ctx, caller, guest.hostID); err != nil {
		return err
	}
	guest.proved = true
	return nil
}

// proveHostID asks a client to prove that hostID is its host ID.
func proveHostID(ctx context.Context, caller engineutil.SessionCaller, hostID string) error {
	if !caller.Supports("/dagger.hostkey.HostKey/Prove") {
		return errors.New("prove host ID: the client has no host key")
	}
	return hostkey.Prove(ctx, caller.Conn(), hostID)
}

// isProved reports whether the guest's client proved its host ID.
func (guest *guestSession) isProved() bool {
	guest.proofMu.Lock()
	defer guest.proofMu.Unlock()
	return guest.proved
}

// errHostShareEnded is the cause of host requests that a guest session
// makes after its share ended.
var errHostShareEnded = errors.New("the host is no longer shared: its holder disconnected")

// holderCaller returns the attachables of the holder.
func (sc *hostShare) holderCaller() (engineutil.SessionCaller, error) {
	sc.mu.Lock()
	ended := sc.ended
	sc.mu.Unlock()
	if !ended {
		if caller, ok := sc.holder.daggerSession.attachables.Lookup(sc.holder.clientID); ok {
			return caller, nil
		}
	}
	return nil, fmt.Errorf("shared host %s: %w", sc.id, errHostShareEnded)
}

// notify queues a guest session event for its watchers.
func (sc *hostShare) notify(kind hostshare.GuestSessionEvent_Kind, guest *guestSession) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.ended {
		return
	}
	select {
	case sc.events <- &hostshare.GuestSessionEvent{
		Kind:      kind,
		SessionId: guest.sess.sessionID,
		Host:      guest.hostname,
		HostId:    guest.hostID,
		Command:   guest.command,
	}:
	default:
		slog.Warn("guest session event dropped: its watchers do not receive them", "hostShare", sc.id,
			"sessionID", guest.sess.sessionID, "event", kind.String())
	}
}

// sendEvents sends the guest session events to their watchers until the
// share ends.
func (sc *hostShare) sendEvents() {
	for ev := range sc.events {
		for _, caller := range sc.watchers(ev) {
			ctx, cancel := context.WithTimeout(context.Background(), guestSessionEventTimeout)
			_, err := hostshare.NewWatcherClient(caller.Conn()).GuestSession(ctx, ev)
			cancel()
			if err != nil {
				slog.Warn("guest session event not received", "hostShare", sc.id,
					"sessionID", ev.SessionId, "event", ev.Kind.String(), "error", err)
			}
		}
	}
}

// watchers returns the clients that receive an event: the holder, and the
// guest clients of the same host, other than the session's own. Only the
// clients that serve hostshare.Watcher receive events. The holder does
// not receive IDLE.
func (sc *hostShare) watchers(ev *hostshare.GuestSessionEvent) []engineutil.SessionCaller {
	var callers []engineutil.SessionCaller
	if ev.Kind != hostshare.IDLE {
		if caller, err := sc.holderCaller(); err == nil {
			callers = append(callers, caller)
		}
	}
	if ev.HostId != "" {
		sc.mu.Lock()
		for _, guest := range sc.guests {
			if guest.hostID != ev.HostId || guest.sess.sessionID == ev.SessionId || !guest.isProved() {
				continue
			}
			if caller, ok := guest.sess.attachables.Lookup(guest.sess.mainClientCallerID); ok {
				callers = append(callers, caller)
			}
		}
		sc.mu.Unlock()
	}
	return slices.DeleteFunc(callers, func(caller engineutil.SessionCaller) bool {
		return !caller.Supports("/dagger.hostshare.Watcher/GuestSession")
	})
}

// notifyIdle tells the watchers of a guest session that it has no more
// requests in progress.
func (sess *daggerSession) notifyIdle() {
	sc := sess.guestOf()
	if sc == nil {
		return
	}
	sc.mu.Lock()
	guest := sc.guests[sess.sessionID]
	sc.mu.Unlock()
	if guest != nil {
		sc.notify(hostshare.IDLE, guest)
	}
}

// checkRoute checks the requested route before using any provider metadata.
// The host ID is still a claim here. sharedHost.route requires proof before
// it forwards a call. A failed match must never fall back to local resources.
func (sc *hostShare) checkRoute(id string, parts engine.HostResources) error {
	if !hostkey.IsID(id) {
		return errors.New("a host route requires a guest host ID")
	}
	if len(parts) == 0 {
		return errors.New("a host route must select at least one resource")
	}
	for _, name := range parts {
		part, provider := name, ""
		if !slices.Contains(engine.HostParts, name) {
			if !slices.Contains(secretprovider.Schemes(), name) {
				return fmt.Errorf("unknown host resource %q", name)
			}
			part, provider = engine.HostPartSecrets, name
		}
		if (sc.parts != nil && !sc.parts.Allows(part, provider)) ||
			(sc.holderMD.HostAccess != nil && !sc.holderMD.HostAccess[id].Allows(part, provider)) {
			return fmt.Errorf("host %s does not share %q with host %s", sc.id, name, id)
		}
	}
	return nil
}

// guestOf returns the share that the session runs on, or nil.
func (sess *daggerSession) guestOf() *hostShare {
	if host := sess.sharedHost.Load(); host != nil {
		return host.sc
	}
	return nil
}

// sharedHostFor returns the host of the given client when the session is a
// guest, or nil. The shared host stands in for the session's main client
// only, so it also serves the nested clients that use the main client's
// attachables.
func (sess *daggerSession) sharedHostFor(attachablesClientID string) *sharedHost {
	if attachablesClientID != sess.mainClientCallerID {
		return nil
	}
	return sess.sharedHost.Load()
}

// ShareHost implements Query.shareHost. A nil only lends every part of
// the host.
func (srv *Server) ShareHost(ctx context.Context, only []string) (string, error) {
	record, err := srv.clientRecordFromContext(ctx)
	if err != nil {
		return "", err
	}
	sess := record.daggerSession
	if record.clientID != sess.mainClientCallerID {
		return "", errors.New("only a session's main client can share its host")
	}
	if sess.guestOf() != nil {
		return "", errors.New("a client that runs on a shared host cannot share it again")
	}
	holderMD, err := sess.clientMetadataSnapshot(record)
	if err != nil {
		return "", err
	}
	// The ID of the share is the holder's host ID. The holder proves it.
	caller, ok := sess.attachables.Lookup(record.clientID)
	if !ok {
		return "", errors.New("the client is not connected")
	}
	if err := proveHostID(ctx, caller, holderMD.ClientStableID); err != nil {
		return "", fmt.Errorf("this client cannot prove its host ID: %w", err)
	}
	sc := &hostShare{
		id:       holderMD.ClientStableID,
		holder:   record,
		holderMD: holderMD,
		parts:    slices.Clone(only),
		guests:   map[string]*guestSession{},
		events:   make(chan *hostshare.GuestSessionEvent, guestSessionEventBuffer),
	}

	srv.hostSharesMu.Lock()
	defer srv.hostSharesMu.Unlock()
	if existing := sess.heldShare.Load(); existing != nil {
		return "", fmt.Errorf("this client already shares its host, as %s", existing.id)
	}
	if _, taken := srv.hostShares[sc.id]; taken {
		return "", fmt.Errorf("host %s is already shared on this engine, by another client", sc.id)
	}
	sess.heldShare.Store(sc)
	srv.hostShares[sc.id] = sc
	go sc.sendEvents()

	slog.Info("host shared", "hostShare", sc.id, "only", only,
		"sessionID", sess.sessionID, "clientID", record.clientID)
	return sc.id, nil
}

// lookupHostShare returns the live share with the given ID.
func (srv *Server) lookupHostShare(id string) (*hostShare, error) {
	if !hostkey.IsID(id) {
		return nil, fmt.Errorf("%q is not the ID of a shared host", id)
	}
	srv.hostSharesMu.RLock()
	sc := srv.hostShares[id]
	srv.hostSharesMu.RUnlock()
	if sc == nil {
		return nil, fmt.Errorf("shared host %s does not exist on this engine: the share ended, or it is on another engine", id)
	}
	return sc, nil
}

// applyHostShare prepares the metadata of a root client that asks to run
// on a shared host: it replaces the host-located fields with the holder's,
// for the parts of the host that the holder serves. It returns the stable
// host ID that the client declared, which identifies the guest's own host.
//
// It runs for every request of the client, before the metadata is merged, so
// that every request declares the same values.
func (srv *Server) applyHostShare(md *engine.ClientMetadata) (guestHostID string, _ error) {
	sc, err := srv.lookupHostShare(md.SharedHost)
	if err != nil {
		// The share ended. Its sessions still take their clients' requests,
		// so that a client can shut its session down.
		srv.daggerSessionsMu.RLock()
		sess := srv.daggerSessions[md.SessionID]
		srv.daggerSessionsMu.RUnlock()
		if sess != nil {
			sc = sess.guestOf()
		}
		if sc == nil || sc.id != md.SharedHost {
			return "", err
		}
	}

	guestHostID = md.ClientStableID
	if err := sc.checkRoute(guestHostID, md.SharedHostParts); err != nil {
		return "", err
	}
	if md.SharedHostParts.Allows(engine.HostPartFiles, "") {
		// The stable ID keys what the engine keeps of a host's files.
		md.ClientStableID = sc.holderMD.ClientStableID
		// The engine refreshes Cloud credentials through the client's host.
		// The path is the guest's, and the host is not.
		md.CredentialsPath = ""
		md.CloudTelemetryPublisher = ""
	}
	if md.SharedHostParts.Allows(engine.HostPartNetwork, "") {
		md.SSHAuthSocketPath = sc.holderMD.SSHAuthSocketPath
	}
	return guestHostID, nil
}

// bindGuestSession binds a new session to the shared host that its main
// client asks for. It requires sess.lifecycleMu, before the session is
// initialized. The returned func undoes the binding.
func (srv *Server) bindGuestSession(sess *daggerSession, md *engine.ClientMetadata, guestHostID string) (func(), error) {
	sc, err := srv.lookupHostShare(md.SharedHost)
	if err != nil {
		return nil, err
	}
	// The holder could have restarted with different permissions since
	// applyHostShare. Check the share that will serve this session.
	if err := sc.checkRoute(guestHostID, md.SharedHostParts); err != nil {
		return nil, err
	}
	// The holder prints what the guest declares about itself.
	guest := &guestSession{
		sess:           sess,
		routes:         slices.Clone(md.SharedHostParts),
		userConfigPath: md.UserConfigPath,
		hostID:         guestHostID,
		hostname:       archive.SanitizeTitle(md.ClientHostname),
		command:        archive.SanitizeTitle(md.Command),
		startedAt:      time.Now(),
	}
	host, err := newSharedHost(sess, sc, guest)
	if err != nil {
		return nil, err
	}
	sc.mu.Lock()
	if sc.ended {
		sc.mu.Unlock()
		host.conn.Close()
		return nil, fmt.Errorf("shared host %s: %w", sc.id, errHostShareEnded)
	}
	sc.guests[sess.sessionID] = guest
	sc.mu.Unlock()
	sess.sharedHost.Store(host)
	sc.notify(hostshare.START, guest)

	slog.Info("session bound to shared host", "hostShare", sc.id,
		"sessionID", sess.sessionID, "clientID", sess.mainClientCallerID)
	return sess.leaveHostShare, nil
}

// leaveHostShare removes a guest session from its share.
func (sess *daggerSession) leaveHostShare() {
	host := sess.sharedHost.Load()
	if host == nil {
		return
	}
	sc := host.sc
	sc.mu.Lock()
	guest := sc.guests[sess.sessionID]
	delete(sc.guests, sess.sessionID)
	sc.mu.Unlock()
	host.conn.Close()
	if guest != nil {
		sc.notify(hostshare.END, guest)
	}
}

// detachGuest runs when the last connection of a session's main client
// closes. A guest session in a live share continues, unless the client shut
// it down: the holder still serves the parts of the host that it lends. It
// reports whether the session continues.
func (sess *daggerSession) detachGuest(mainClient *clientRuntime) bool {
	sc := sess.guestOf()
	if sc == nil || sess.shutDown(mainClient) {
		return false
	}
	sc.mu.Lock()
	guest := sc.guests[sess.sessionID]
	ended := sc.ended
	sc.mu.Unlock()
	if ended || guest == nil {
		return false
	}
	sc.notify(hostshare.DETACH, guest)
	return true
}

// shutDown reports whether the session's main client asked for a shutdown.
func (sess *daggerSession) shutDown(mainClient *clientRuntime) bool {
	sess.scopeMu.Lock()
	defer sess.scopeMu.Unlock()
	return !mainClient.shutdownAt.IsZero()
}

// releaseHostShares ends the session's part in host shares when the
// session is removed: a guest session leaves its share, and a share that the
// session holds ends, with its guest sessions.
func (srv *Server) releaseHostShares(ctx context.Context, sess *daggerSession) {
	sess.leaveHostShare()

	sc := sess.heldShare.Load()
	if sc == nil {
		return
	}
	for _, guest := range srv.endHostShare(sc) {
		guest.sess.beginClosing()
		guest.sess.clientMu.RLock()
		mainClient := guest.sess.clientRuntimes[guest.sess.mainClientCallerID]
		guest.sess.clientMu.RUnlock()
		if mainClient != nil {
			// A detached session has no client to end it.
			go srv.reapDaggerSession(context.WithoutCancel(ctx), guest.sess, mainClient)
		}
	}
}

// endHostShare ends a share: its ID stops working, and its holder serves
// no more host requests. It returns the guest sessions.
func (srv *Server) endHostShare(sc *hostShare) []*guestSession {
	srv.hostSharesMu.Lock()
	delete(srv.hostShares, sc.id)
	srv.hostSharesMu.Unlock()

	sc.mu.Lock()
	if !sc.ended {
		sc.ended = true
		close(sc.events)
	}
	guests := make([]*guestSession, 0, len(sc.guests))
	for _, guest := range sc.guests {
		guests = append(guests, guest)
	}
	sc.mu.Unlock()
	slog.Info("host share ended", "hostShare", sc.id, "guestSessions", len(guests))
	return guests
}

// GuestSessions implements Query.guestSessions.
func (srv *Server) GuestSessions(ctx context.Context) ([]core.GuestSession, error) {
	record, err := srv.clientRecordFromContext(ctx)
	if err != nil {
		return nil, err
	}
	sess := record.daggerSession
	if record.clientID != sess.mainClientCallerID {
		return nil, errors.New("only a session's main client can list guest sessions")
	}

	sc := sess.heldShare.Load()
	holder := sc != nil
	if !holder {
		sc = sess.guestOf()
	}
	if sc == nil {
		return nil, errors.New("this client does not share its host and does not run on a shared host")
	}

	// A guest sees the sessions of its own host. It proves its host ID first.
	var hostID string
	if !holder {
		sc.mu.Lock()
		self := sc.guests[sess.sessionID]
		sc.mu.Unlock()
		if self != nil {
			if err := self.prove(ctx, sess.sharedHost.Load()); err != nil {
				return nil, err
			}
			hostID = self.hostID
		}
	}

	sc.mu.Lock()
	guests := make([]*guestSession, 0, len(sc.guests))
	for _, guest := range sc.guests {
		switch {
		case guest.sess == sess:
			// The calling session lists the others.
		case holder, hostID != "" && guest.hostID == hostID && guest.isProved():
			guests = append(guests, guest)
		}
	}
	sc.mu.Unlock()
	sort.Slice(guests, func(i, j int) bool { return guests[i].startedAt.Before(guests[j].startedAt) })

	sessions := make([]core.GuestSession, 0, len(guests))
	for _, guest := range guests {
		guest.sess.clientMu.RLock()
		mainClient := guest.sess.clientRuntimes[guest.sess.mainClientCallerID]
		guest.sess.clientMu.RUnlock()
		// A session that ends is not in the list.
		if guest.sess.state.Load() != sessionStateInitialized || mainClient == nil || guest.sess.shutDown(mainClient) {
			continue
		}
		_, attached := guest.sess.attachables.Lookup(guest.sess.mainClientCallerID)
		guest.sess.dagqlMu.Lock()
		running := guest.sess.dagqlInFlight > 0
		guest.sess.dagqlMu.Unlock()
		sessions = append(sessions, core.GuestSession{
			SessionID: guest.sess.sessionID,
			ClientID:  guest.sess.mainClientCallerID,
			Command:   guest.command,
			Hostname:  guest.hostname,
			StartedAt: guest.startedAt.UTC().Format(time.RFC3339),
			Attached:  attached,
			Running:   running,
		})
	}
	return sessions, nil
}
