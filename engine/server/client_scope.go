package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
)

type clientLifecycleLeaseRecord struct {
	kind    engine.ClientLeaseKind
	ownerID string
}

// RegisterNestedClientTransport delegates one unique nested transport from the
// creating request's held scope. The descriptor and both lifecycle leases are
// published together before the proxy can serve its first request.
func (srv *Server) RegisterNestedClientTransport(
	ctx context.Context,
	metadata *engine.ClientMetadata,
	parentClientID string,
) (*engine.NestedClientTransport, error) {
	return srv.registerNestedClientTransport(ctx, metadata, parentClientID, "", false, false)
}

// RegisterNestedClientTransportForExec additionally binds a logical nested
// client to the exact bootstrap attachables channel created by the same exec.
// The binding is internal proxy state and cannot come from request metadata.
// fromExecHelper says that the exec's session helper registers the
// attachables (see ExpectNestedExecAttachables).
func (srv *Server) RegisterNestedClientTransportForExec(
	ctx context.Context,
	metadata *engine.ClientMetadata,
	parentClientID string,
	attachablesClientID string,
	fromExecHelper bool,
) (*engine.NestedClientTransport, error) {
	if attachablesClientID == "" {
		return nil, errors.New("nested exec transport is missing its attachables client ID")
	}
	return srv.registerNestedClientTransport(ctx, metadata, parentClientID, attachablesClientID, fromExecHelper, false)
}

// RegisterNestedCLITransportForExec registers a nested client of an exec that
// serves its own attachables rather than the exec bootstrap's: an interactive
// CLI, whose first request registered them, so that it can answer prompts.
// It owns the host they serve (the exec's container), so it is the owner its
// own requests, and those of the modules and agents it runs, are made on
// behalf of (see gitPushOwner): it is asked, and what it approves uses its
// host. The executor decides this from how a fresh identity first connects,
// never from its metadata: any process in the exec may opt in, which only
// ever gives it authority over its own container.
func (srv *Server) RegisterNestedCLITransportForExec(
	ctx context.Context,
	metadata *engine.ClientMetadata,
	parentClientID string,
) (*engine.NestedClientTransport, error) {
	if metadata == nil {
		return nil, errors.New("nested client metadata is nil")
	}
	return srv.registerNestedClientTransportWith(ctx, metadata, parentClientID, nestedClientRegistration{
		attachablesClientID: metadata.ClientID,
		ownsAttachables:     true,
	})
}

// ExpectNestedExecAttachables records that a nested exec's session helper
// will register attachablesClientID's attachables, starting alongside the
// exec's command. Queries then wait for them as long as the exec runs instead
// of a fixed timeout. fail reports that the helper will not register them, and
// done that the exec has ended. The exec's clients must be registered with
// fromExecHelper set, which keeps their waits failing at once after done.
func (srv *Server) ExpectNestedExecAttachables(sessionID, attachablesClientID string) (fail func(error), done func(), _ error) {
	srv.daggerSessionsMu.RLock()
	sess := srv.daggerSessions[sessionID]
	srv.daggerSessionsMu.RUnlock()
	if sess == nil {
		return nil, nil, fmt.Errorf("session %q not found", sessionID)
	}
	if sess.attachables == nil {
		return func(error) {}, func() {}, nil
	}
	fail, done = sess.attachables.Expect(attachablesClientID)
	return fail, done, nil
}

// nestedClientRegistration is how a nested client reaches the host.
type nestedClientRegistration struct {
	// attachablesClientID is the client whose attachables serve it.
	attachablesClientID string
	// fromExecHelper says that the exec's session helper registers them.
	fromExecHelper bool
	// hostFromParent says that the client reaches the host the way its parent
	// does, through the parent's attachables, instead of through
	// attachablesClientID.
	hostFromParent bool
	// ownsAttachables says that the client itself registers its attachables,
	// and owns the host they serve (see RegisterNestedCLITransportForExec).
	ownsAttachables bool
}

// registerNestedClientTransport registers a nested client of the client whose
// scope ctx holds. With hostFromParent, the client reaches the host the way
// its parent does, through the parent's attachables, instead of through
// attachablesClientID.
func (srv *Server) registerNestedClientTransport(
	ctx context.Context,
	metadata *engine.ClientMetadata,
	parentClientID string,
	attachablesClientID string,
	fromExecHelper bool,
	hostFromParent bool,
) (*engine.NestedClientTransport, error) {
	return srv.registerNestedClientTransportWith(ctx, metadata, parentClientID, nestedClientRegistration{
		attachablesClientID: attachablesClientID,
		fromExecHelper:      fromExecHelper,
		hostFromParent:      hostFromParent,
	})
}

// nestedRegistrationScope validates a nested client registration's metadata
// against its parent, and returns the parent client scope ctx holds.
func nestedRegistrationScope(ctx context.Context, metadata *engine.ClientMetadata, parentClientID string) (engine.ClientScope, error) {
	var none engine.ClientScope
	if metadata == nil {
		return none, errors.New("nested client metadata is nil")
	}
	if metadata.SessionID == "" || metadata.ClientID == "" {
		return none, errors.New("nested client metadata is missing session or client ID")
	}
	if parentClientID == "" {
		return none, errors.New("nested client transport is missing parent client ID")
	}
	scope, ok := engine.ClientScopeFromContext(ctx)
	if !ok {
		return none, errors.New("nested client transport requires a held parent client scope")
	}
	if scope.SessionID() != metadata.SessionID || scope.ClientID() != parentClientID {
		return none, fmt.Errorf(
			"parent client scope %q/%q does not match nested registration %q/%q",
			scope.SessionID(), scope.ClientID(), metadata.SessionID, parentClientID,
		)
	}
	if metadata.ClientID == parentClientID {
		return none, fmt.Errorf("client ancestry cycle: client %q cannot be its own parent", metadata.ClientID)
	}
	return scope, nil
}

// registerNestedClientTransportWith registers a nested client of the client
// whose scope ctx holds, reaching the host as reg says.
func (srv *Server) registerNestedClientTransportWith(
	ctx context.Context,
	metadata *engine.ClientMetadata,
	parentClientID string,
	reg nestedClientRegistration,
) (_ *engine.NestedClientTransport, rerr error) {
	attachablesClientID, fromExecHelper, hostFromParent := reg.attachablesClientID, reg.fromExecHelper, reg.hostFromParent
	scope, err := nestedRegistrationScope(ctx, metadata, parentClientID)
	if err != nil {
		return nil, err
	}
	telemetryUnread := nestedTelemetryUnread(metadata.ClientID, reg)

	srv.daggerSessionsMu.RLock()
	sess := srv.daggerSessions[metadata.SessionID]
	srv.daggerSessionsMu.RUnlock()
	if sess == nil {
		return nil, fmt.Errorf("session %q not found", metadata.SessionID)
	}

	// Registration serializes against session teardown under scopeMu, the
	// same point used by markSessionRemoved and lease acquisition. It must
	// never take lifecycleMu: removeDaggerSession holds that lock for its
	// whole duration while it waits for every client scope lease to release,
	// and the caller here is an exec whose own cleanup can be one of those
	// lease owners. Blocking here would make that wait cyclic.
	sess.scopeMu.Lock()
	state := sess.state.Load()
	authority := sess.scopeAuthority
	sess.scopeMu.Unlock()
	if state != sessionStateInitialized {
		return nil, fmt.Errorf("session %q is not initialized", metadata.SessionID)
	}
	if !scope.CanDelegateTo(authority) {
		return nil, fmt.Errorf("parent client scope does not belong to the current session %q", metadata.SessionID)
	}
	// A logical client is bound to its exec's bootstrap client, whose session
	// helper starts alongside the exec's command: wait for the helper to
	// connect, as queries do.
	if fromExecHelper && attachablesClientID != metadata.ClientID && sess.attachables != nil {
		if _, err := sess.attachables.Wait(ctx, attachablesClientID, true); err != nil {
			return nil, fmt.Errorf("attachables client %q for nested client %q: %w", attachablesClientID, metadata.ClientID, err)
		}
	}

	sess.clientMu.RLock()
	_, recordExists := sess.clientRecords[metadata.ClientID]
	_, runtimeExists := sess.clientRuntimes[metadata.ClientID]
	parentRecord := sess.clientRecords[parentClientID]
	parent := sess.clientRuntimes[parentClientID]
	sess.clientMu.RUnlock()
	if recordExists || runtimeExists {
		return nil, fmt.Errorf("nested client %q transport is already registered or permanently closed", metadata.ClientID)
	}
	if parentRecord == nil || parent == nil || parent.clientRecord != parentRecord {
		return nil, fmt.Errorf("parent client %q not found for nested client %q", parentClientID, metadata.ClientID)
	}
	parentIDs, err := sess.parentClientIDsForRegistration(metadata.ClientID, parentClientID, false)
	if err != nil {
		return nil, fmt.Errorf("validate client ancestry: %w", err)
	}
	var inertAttachables bool
	var hostServiceProxyClientID string
	if hostFromParent {
		sess.scopeMu.Lock()
		attachablesClientID = cmp.Or(parentRecord.attachablesClientID, parentRecord.clientID)
		fromExecHelper = parentRecord.attachablesFromExecHelper
		inertAttachables = parentRecord.inertAttachables
		hostServiceProxyClientID = parentRecord.hostServiceProxyClientID
		sess.scopeMu.Unlock()
	} else {
		attachablesClientID, err = sess.validateNestedTransportAttachables(metadata, parentIDs, attachablesClientID)
		if err != nil {
			return nil, err
		}
	}
	if reg.ownsAttachables {
		// The client registers its own attachables, not the exec's session
		// helper: wait for them as for any client's, not until the exec ends.
		fromExecHelper = false
	}

	parentScope, err := scope.Delegate(engine.ClientLeaseChild, metadata.ClientID)
	if err != nil {
		return nil, fmt.Errorf("delegate parent client scope: %w", err)
	}
	defer func() {
		if rerr != nil {
			parentScope.Lease().Release()
		}
	}()

	metadataSnapshot, err := cloneClientMetadata(metadata)
	if err != nil {
		return nil, err
	}
	record := &clientRecord{
		daggerSession:             sess,
		clientID:                  metadata.ClientID,
		clientVersion:             metadata.ClientVersion,
		secretToken:               metadata.ClientSecretToken,
		shutdownCh:                make(chan struct{}),
		clientMetadata:            metadataSnapshot,
		parentClientIDs:           parentIDs,
		attachablesClientID:       attachablesClientID,
		attachablesFromExecHelper: fromExecHelper,
		hostServiceProxyClientID:  hostServiceProxyClientID,
		inertAttachables:          inertAttachables,
		ownsAttachables:           reg.ownsAttachables,
		accepting:                 true,
		telemetryUnread:           telemetryUnread,
	}
	client := &clientRuntime{
		clientRecord:           record,
		state:                  clientStateUninitialized,
		lifecycleLeases:        make(map[uint64]clientLifecycleLeaseRecord),
		parentClientScopeLease: parentScope.Lease(),
	}
	transport := engine.NewNestedClientTransport(func() {
		sess.closeNestedClientTransport(record)
	})
	client.nestedTransport = transport

	// Publish under scopeMu with the session state re-checked so that teardown
	// either observes the published child and closes it, or this registration
	// observes the removed session and backs out. The delegated parent lease
	// is released by the deferred error handler in the latter case.
	sess.scopeMu.Lock()
	if sess.state.Load() != sessionStateInitialized {
		sess.scopeMu.Unlock()
		return nil, fmt.Errorf("session %q is not initialized", metadata.SessionID)
	}
	sess.clientMu.Lock()
	_, duplicateRecord := sess.clientRecords[metadata.ClientID]
	_, duplicateRuntime := sess.clientRuntimes[metadata.ClientID]
	if duplicateRecord || duplicateRuntime {
		sess.clientMu.Unlock()
		sess.scopeMu.Unlock()
		return nil, fmt.Errorf("nested client %q transport was concurrently registered", metadata.ClientID)
	}
	client.transportLease = sess.newClientLifecycleLeaseLocked(client, engine.ClientLeaseTransport, metadata.ClientID)
	sess.clientRecords[metadata.ClientID] = record
	sess.clientRuntimes[metadata.ClientID] = client
	sess.clientMu.Unlock()
	sess.scopeMu.Unlock()
	return transport, nil
}

// nestedTelemetryUnread reports whether nothing will read a nested client's
// telemetry store (see clientRecord.telemetryUnread). A child client, or an
// exec's client registered under an identity other than the exec's own, is a
// CLI that may subscribe to its telemetry, as is an exec's client serving its
// own attachables (an interactive CLI, see RegisterNestedCLITransportForExec).
// Everything else registered as a nested client never does.
func nestedTelemetryUnread(clientID string, reg nestedClientRegistration) bool {
	return !reg.hostFromParent && !reg.ownsAttachables &&
		(reg.attachablesClientID == "" || reg.attachablesClientID == clientID)
}

// childClient is a nested client that a client serves to its own child
// processes, such as a CLI run under `dagger api with-session`.
type childClient struct {
	transport *engine.NestedClientTransport
	metadata  *engine.ClientMetadata
}

// childClient returns parent's child with clientID, registering it on its
// first request; ctx holds parent's request scope and header the child's own
// metadata. Its session, token and host access are parent's, as an exec's
// clients' are the exec's. Like theirs, its version, labels and what it loads
// are what it declares on each request.
func (srv *Server) childClient(ctx context.Context, parent *clientRuntime, clientID string, header http.Header) (*childClient, error) {
	parent.childrenMu.Lock()
	defer parent.childrenMu.Unlock()
	if child, ok := parent.children[clientID]; ok {
		return child, nil
	}
	if parent.childrenClosed {
		return nil, fmt.Errorf("client %q is closed", parent.clientID)
	}
	parentMetadata, err := parent.daggerSession.clientMetadataSnapshot(parent.clientRecord)
	if err != nil {
		return nil, err
	}
	metadata := nestedClientMetadataForRequest(header, parentMetadata)
	metadata.ClientID = clientID
	transport, err := srv.registerNestedClientTransport(ctx, metadata, parent.clientID, "", false, true)
	if err != nil {
		return nil, err
	}
	child := &childClient{transport: transport, metadata: metadata}
	if parent.children == nil {
		parent.children = map[string]*childClient{}
	}
	parent.children[clientID] = child
	return child, nil
}

// closeChildren closes the clients that record serves to its child processes,
// which reach the engine only through it, and refuses new ones. It must run
// without the session's locks held, since closing a child takes them.
func (record *clientRecord) closeChildren() {
	record.childrenMu.Lock()
	record.childrenClosed = true
	children := slices.Collect(maps.Values(record.children))
	record.childrenMu.Unlock()
	for _, child := range children {
		child.transport.Close()
	}
}

// validateNestedTransportAttachables seals a logical nested client to the
// bootstrap attachables channel created by the same exec. An ordinary nested
// client owns its own channel and therefore needs no cross-record validation.
func (sess *daggerSession) validateNestedTransportAttachables(
	metadata *engine.ClientMetadata,
	parentIDs []string,
	attachablesClientID string,
) (string, error) {
	if attachablesClientID == "" {
		return metadata.ClientID, nil
	}
	if attachablesClientID == metadata.ClientID {
		return attachablesClientID, nil
	}

	sess.clientMu.RLock()
	attachablesRecord := sess.clientRecords[attachablesClientID]
	sess.clientMu.RUnlock()
	if attachablesRecord == nil {
		return "", fmt.Errorf("attachables client %q not found for nested client %q", attachablesClientID, metadata.ClientID)
	}
	if attachablesRecord.nestedTransport == nil || attachablesRecord.nestedTransport.Closed() {
		return "", fmt.Errorf("attachables client %q is closed for nested client %q", attachablesClientID, metadata.ClientID)
	}
	if attachablesRecord.attachablesClientID != "" && attachablesRecord.attachablesClientID != attachablesRecord.clientID {
		return "", fmt.Errorf("attachables client %q is not an exec bootstrap client", attachablesClientID)
	}
	if attachablesRecord.secretToken != metadata.ClientSecretToken {
		return "", fmt.Errorf("attachables client %q has a different secret token", attachablesClientID)
	}
	if !slices.Equal(attachablesRecord.parentClientIDs, parentIDs) {
		return "", fmt.Errorf("attachables client %q is outside nested client %q's exec scope", attachablesClientID, metadata.ClientID)
	}
	return attachablesClientID, nil
}

func cloneClientMetadata(metadata *engine.ClientMetadata) (*engine.ClientMetadata, error) {
	if metadata == nil {
		return nil, errors.New("client metadata is nil")
	}
	// ClientMetadata is a wire declaration, so a JSON round trip provides a
	// simple exhaustive deep clone of every exported map, slice, pointer, cache,
	// module, and workspace declaration. Restore the intentionally non-wire,
	// engine-internal fields explicitly.
	snapshot, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("snapshot client metadata: %w", err)
	}
	var cloned engine.ClientMetadata
	if err := json.Unmarshal(snapshot, &cloned); err != nil {
		return nil, fmt.Errorf("restore client metadata: %w", err)
	}
	cloned.UseRecipeIDsByDefault = metadata.UseRecipeIDsByDefault
	cloned.SDKEntrypoint = metadata.SDKEntrypoint
	cloned.LineageAgent = metadata.LineageAgent
	cloned.ClientVersionDeclared = metadata.ClientVersionDeclared
	// Shared, not copied: the schema is immutable once built.
	cloned.ServedDeps = metadata.ServedDeps
	cloned.CallerAgent = metadata.CallerAgent
	cloned.InertAttachables = metadata.InertAttachables
	cloned.NoSecretPlaintext = metadata.NoSecretPlaintext
	return &cloned, nil
}

// mergeClientMetadataLocked monotonically completes a client's bootstrap
// metadata. sess.scopeMu is the serialization point: it also protects sealing,
// root scope acquisition, transport close, and session teardown.
func (sess *daggerSession) mergeClientMetadataLocked(record *clientRecord, incoming *engine.ClientMetadata) error {
	if incoming == nil {
		return errors.New("client metadata is nil")
	}
	if record.clientMetadata == nil {
		if record.metadataSealed {
			return fmt.Errorf("client %q has sealed empty metadata", record.clientID)
		}
		candidate, err := cloneClientMetadata(incoming)
		if err != nil {
			return err
		}
		record.clientMetadata = candidate
		return nil
	}

	// Every request of a known client merges its metadata, which almost always
	// matches what is stored. So the incoming metadata is only compared, and is
	// cloned only once a field must be completed from it: the record never
	// shares a value with the caller.
	stored := reflect.ValueOf(record.clientMetadata).Elem()
	update := reflect.ValueOf(incoming).Elem()
	cloned := false
	typeOfMetadata := stored.Type()
	for i := 0; i < stored.NumField(); i++ {
		incomingField := update.Field(i)
		if incomingField.IsZero() {
			continue
		}
		storedField := stored.Field(i)
		fieldName := typeOfMetadata.Field(i).Name
		if storedField.IsZero() {
			if record.metadataSealed {
				return fmt.Errorf("client %q metadata is sealed; field %s cannot be completed", record.clientID, fieldName)
			}
			if !cloned {
				candidate, err := cloneClientMetadata(incoming)
				if err != nil {
					return err
				}
				update = reflect.ValueOf(candidate).Elem()
				incomingField = update.Field(i)
				cloned = true
			}
			storedField.Set(incomingField)
			continue
		}
		if !reflect.DeepEqual(storedField.Interface(), incomingField.Interface()) {
			return fmt.Errorf("client %q metadata field %s conflicts with bootstrap value", record.clientID, fieldName)
		}
	}
	return nil
}

// sealClientMetadataLocked freezes one authoritative snapshot. Re-cloning at
// the boundary ensures no alias retained by an earlier bootstrap caller can
// mutate the value later. sess.scopeMu must be held.
func (sess *daggerSession) sealClientMetadataLocked(record *clientRecord) error {
	if record.metadataSealed {
		return nil
	}
	if record.clientMetadata == nil {
		return fmt.Errorf("client %q has no metadata to seal", record.clientID)
	}
	if !record.accepting {
		return fmt.Errorf("client %q is closed", record.clientID)
	}
	if record.nestedTransport != nil && record.nestedTransport.Closed() {
		return fmt.Errorf("nested client %q transport is closed", record.clientID)
	}
	snapshot, err := cloneClientMetadata(record.clientMetadata)
	if err != nil {
		return err
	}
	// The record is what the server enforces; the metadata says so too, for
	// operations that must know there is no host to ask (a client nested
	// under an inert one inherits the record flag without declaring it).
	if record.inertAttachables {
		snapshot.InertAttachables = true
	}
	record.clientMetadata = snapshot
	record.clientVersion = snapshot.ClientVersion
	record.secretToken = snapshot.ClientSecretToken
	record.metadataSealed = true
	return nil
}

// clientMetadataSnapshot returns an independent copy of sealed metadata for
// lookups outside the runtime. Callers can mutate it without changing future
// scopes or lookups.
func (sess *daggerSession) clientMetadataSnapshot(record *clientRecord) (*engine.ClientMetadata, error) {
	sess.scopeMu.Lock()
	defer sess.scopeMu.Unlock()
	if !record.metadataSealed {
		return nil, fmt.Errorf("client %q metadata is not sealed", record.clientID)
	}
	return cloneClientMetadata(record.clientMetadata)
}

func (sess *daggerSession) closeNestedClientTransport(record *clientRecord) {
	var transport *engine.ClientLifecycleLease
	sess.scopeMu.Lock()
	sess.markClientClosedLocked(record)
	sess.clientMu.RLock()
	client := sess.clientRuntimes[record.clientID]
	sess.clientMu.RUnlock()
	if client != nil && client.clientRecord == record {
		transport = client.transportLease
		client.transportLease = nil
	}
	reclamation := sess.maybeBeginClientRuntimeReclamationLocked(client)
	sess.scopeMu.Unlock()

	record.closeChildren()
	transport.Release()
	sess.finishClientRuntimeReclamation(reclamation)
}

// markClientClosedLocked performs the monotonic reachability transition. The
// session scope lock is the acceptance serialization point.
func (sess *daggerSession) markClientClosedLocked(record *clientRecord) {
	if record == nil || !record.accepting {
		return
	}
	record.accepting = false
	record.closedAt = time.Now()
}

type clientRuntimeReclamation struct {
	runtime *clientRuntime
}

// maybeBeginClientRuntimeReclamationLocked starts one serialized quiescent transition.
// sess.scopeMu must be held. The closed runtime remains published but cannot
// admit or execute work while its metric provider performs its final drain.
func (sess *daggerSession) maybeBeginClientRuntimeReclamationLocked(client *clientRuntime) clientRuntimeReclamation {
	if client == nil || sess.state.Load() != sessionStateInitialized || client.accepting || len(client.lifecycleLeases) != 0 || client.reclaiming {
		return clientRuntimeReclamation{}
	}

	sess.clientMu.RLock()
	if sess.clientRuntimes[client.clientID] != client {
		sess.clientMu.RUnlock()
		return clientRuntimeReclamation{}
	}
	sess.clientMu.RUnlock()
	client.reclaiming = true

	return clientRuntimeReclamation{runtime: client}
}

// finishClientRuntimeReclamation runs outside session locks. Heavy state is
// unpublished only after metrics finish draining, then dropped before releasing
// the parent's child lease; that release may recursively reclaim a closed parent.
func (sess *daggerSession) finishClientRuntimeReclamation(reclamation clientRuntimeReclamation) {
	if reclamation.runtime == nil {
		return
	}
	metricsCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	if err := reclamation.runtime.shutdownMetrics(metricsCtx); err != nil {
		slog.Error("error shutting down quiescent client metrics",
			"sessionID", sess.sessionID,
			"clientID", reclamation.runtime.clientID,
			"error", err)
	}
	cancel()

	sess.scopeMu.Lock()
	sess.clientMu.Lock()
	if sess.clientRuntimes[reclamation.runtime.clientID] == reclamation.runtime {
		delete(sess.clientRuntimes, reclamation.runtime.clientID)
		reclamation.runtime.quiescentAt = time.Now()
	}
	parentLease := reclamation.runtime.parentClientScopeLease
	reclamation.runtime.parentClientScopeLease = nil
	sess.clientMu.Unlock()
	sess.scopeMu.Unlock()

	reclamation.runtime.stateMu.RLock()
	fnCall, resultOwnerScope := reclamation.runtime.fnCall, reclamation.runtime.resultOwnerScope
	reclamation.runtime.stateMu.RUnlock()

	reclamation.runtime.releaseHeavyState()
	sess.releaseClientResults(fnCall, resultOwnerScope)
	parentLease.Release()
}

// SetScopedResultRelease turns core.ScopedResultRelease on or off for the
// clients initialized, and the agent steps started, from now on, and returns
// what it was.
func SetScopedResultRelease(enabled bool) bool {
	return core.SetScopedResultRelease(enabled)
}

// ScopedResultRelease reports whether core.ScopedResultRelease is on: a
// client that runs a module function call then holds what it obtains from
// the dagql cache under an owner scope of its own, released when its runtime
// is reclaimed, rather than under the session.
func ScopedResultRelease() bool {
	return core.ScopedResultRelease()
}

// SetConversationDetach turns core.ConversationDetach on or off for the
// agent conversations committed from now on, and returns what it was.
func SetConversationDetach(enabled bool) bool {
	return core.SetConversationDetach(enabled)
}

// ConversationDetach reports whether core.ConversationDetach is on: an
// agent's committed conversation then lets go of the ones it came from.
func ConversationDetach() bool {
	return core.ConversationDetach()
}

// clientResultOwnerScope is the dagql owner scope client's requests claim
// results under: its own, named by its ID, when it runs a module function
// call whose caller takes hold of what the call returns, and the session's
// otherwise.
//
// A function call's client is the one kind of client whose results can go
// when it does. A long session makes one for every call, most of what such
// a client touches is of no use once the call has returned, and the one
// thing that outlives the call, its return, goes through the engine: the
// caller holds what the return names before the client's results are
// released (core.FunctionCall.AfterCallerHolds). Any other client may hand a
// result's ID to another client by means the engine never sees, such as its
// output or a file, and a CLI's client is such a client's parent as often as
// not. Their results stay the session's.
func clientResultOwnerScope(client *clientRuntime) string {
	if !core.ScopedResultRelease() || len(client.parentClientIDs) == 0 || !client.fnCall.HandsOffReturn() {
		return ""
	}
	return client.clientID
}

// releaseClientResults releases what a reclaimed client held in the dagql
// cache under its own owner scope, once the caller of the function call it
// ran holds what the call returned: before then, only the client's hold
// keeps those results. A runtime is reclaimed when no request, service,
// lazy callback, agent loop or descendant client can run as it anymore, so
// nothing can claim under the scope again.
func (sess *daggerSession) releaseClientResults(fnCall *core.FunctionCall, scope string) {
	if scope == "" || sess.releaseResultOwnerScope == nil {
		return
	}
	fnCall.AfterCallerHolds(func() { sess.releaseResultOwnerScope(scope) })
}

// acquireRootClientScope acquires work directly from a reachable client. Root
// acquisition is rejected after client close or session teardown; background
// work must clone an already-held scope instead.
func (sess *daggerSession) acquireRootClientScope(
	client *clientRuntime,
	kind engine.ClientLeaseKind,
	ownerID string,
) (engine.ClientScope, error) {
	sess.scopeMu.Lock()
	defer sess.scopeMu.Unlock()

	if sess.state.Load() != sessionStateInitialized {
		return engine.ClientScope{}, fmt.Errorf("session %q is not initialized", sess.sessionID)
	}
	sess.clientMu.RLock()
	published := sess.clientRuntimes[client.clientID] == client
	sess.clientMu.RUnlock()
	if !published {
		return engine.ClientScope{}, fmt.Errorf("client runtime %q is not retained", client.clientID)
	}
	if !client.accepting {
		return engine.ClientScope{}, fmt.Errorf("client %q is closed", client.clientID)
	}
	if !client.metadataSealed {
		return engine.ClientScope{}, fmt.Errorf("client %q metadata is not sealed", client.clientID)
	}
	lease := sess.newClientLifecycleLeaseLocked(client, kind, ownerID)
	scope, err := engine.NewClientScope(client.clientMetadata, lease)
	if err != nil {
		delete(client.lifecycleLeases, sess.nextScopeID)
		return engine.ClientScope{}, err
	}
	return scope, nil
}

// newClientLifecycleLeaseLocked publishes one lease. sess.scopeMu must be held.
func (sess *daggerSession) newClientLifecycleLeaseLocked(
	client *clientRuntime,
	kind engine.ClientLeaseKind,
	ownerID string,
) *engine.ClientLifecycleLease {
	if sess.scopeAuthority == nil {
		sess.scopeAuthority = engine.NewClientScopeAuthority()
	}
	sess.nextScopeID++
	leaseID := sess.nextScopeID
	if client.lifecycleLeases == nil {
		client.lifecycleLeases = make(map[uint64]clientLifecycleLeaseRecord)
	}
	client.lifecycleLeases[leaseID] = clientLifecycleLeaseRecord{kind: kind, ownerID: ownerID}
	return engine.NewClientLifecycleLeaseWithDelegation(
		kind,
		ownerID,
		func() { sess.releaseClientLifecycleLease(client, leaseID) },
		func(cloneKind engine.ClientLeaseKind, cloneOwnerID string) (*engine.ClientLifecycleLease, error) {
			return sess.cloneClientLifecycleLease(client, leaseID, cloneKind, cloneOwnerID)
		},
		func(sessionID, clientID string, cloneKind engine.ClientLeaseKind, cloneOwnerID string) (*engine.ClientLifecycleLease, error) {
			return sess.delegateClientLifecycleLease(client, leaseID, sessionID, clientID, cloneKind, cloneOwnerID)
		},
		sess.scopeAuthority,
	)
}

func (sess *daggerSession) cloneClientLifecycleLease(
	client *clientRuntime,
	sourceID uint64,
	kind engine.ClientLeaseKind,
	ownerID string,
) (*engine.ClientLifecycleLease, error) {
	sess.scopeMu.Lock()
	defer sess.scopeMu.Unlock()
	if sess.state.Load() == sessionStateRemoved {
		return nil, fmt.Errorf("session %q is closed", sess.sessionID)
	}
	if _, ok := client.lifecycleLeases[sourceID]; !ok {
		return nil, fmt.Errorf("client %q scope is no longer held", client.clientID)
	}
	return sess.newClientLifecycleLeaseLocked(client, kind, ownerID), nil
}

func (sess *daggerSession) delegateClientLifecycleLease(
	client *clientRuntime,
	sourceID uint64,
	sessionID, clientID string,
	kind engine.ClientLeaseKind,
	ownerID string,
) (*engine.ClientLifecycleLease, error) {
	sess.scopeMu.Lock()
	defer sess.scopeMu.Unlock()
	if sess.state.Load() == sessionStateRemoved {
		return nil, fmt.Errorf("session %q is closed", sess.sessionID)
	}
	if sessionID != sess.sessionID || clientID != client.clientID {
		return nil, fmt.Errorf("client scope identity %q/%q does not match %q/%q", sessionID, clientID, sess.sessionID, client.clientID)
	}
	if _, ok := client.lifecycleLeases[sourceID]; !ok {
		return nil, fmt.Errorf("client %q scope is no longer held", client.clientID)
	}
	return sess.newClientLifecycleLeaseLocked(client, kind, ownerID), nil
}

func (sess *daggerSession) releaseClientLifecycleLease(client *clientRuntime, leaseID uint64) {
	sess.scopeMu.Lock()
	delete(client.lifecycleLeases, leaseID)
	reclamation := sess.maybeBeginClientRuntimeReclamationLocked(client)
	sess.signalClientScopeWaiterLocked()
	sess.scopeMu.Unlock()
	sess.finishClientRuntimeReclamation(reclamation)
}

func (sess *daggerSession) signalClientScopeWaiterLocked() {
	if sess.scopeWaitCh != nil {
		close(sess.scopeWaitCh)
		sess.scopeWaitCh = nil
	}
}

// clientScopesDrainedLocked reports whether session teardown has observed the
// terminal transition of every executable client scope. sess.scopeMu must be
// held; the lock order matches maybeBeginClientRuntimeReclamationLocked.
func (sess *daggerSession) clientScopesDrainedLocked() bool {
	sess.clientMu.RLock()
	defer sess.clientMu.RUnlock()
	for _, client := range sess.clientRuntimes {
		if len(client.lifecycleLeases) != 0 {
			return false
		}
	}
	return true
}

// waitForClientScopeDrain is the session-level producer barrier. Teardown first
// prevents acquisition, then services, requests, and cache callbacks release
// their existing leases through normal terminal transitions.
func (sess *daggerSession) waitForClientScopeDrain(ctx context.Context) error {
	for {
		sess.scopeMu.Lock()
		if sess.clientScopesDrainedLocked() {
			sess.scopeMu.Unlock()
			return nil
		}
		if sess.scopeWaitCh == nil {
			sess.scopeWaitCh = make(chan struct{})
		}
		waitCh := sess.scopeWaitCh
		sess.scopeMu.Unlock()

		select {
		case <-waitCh:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// closeClientScope closes root acquisition and releases reachability. Existing
// scopes remain cloneable until their own leases are released.
func (sess *daggerSession) closeClientScope(client *clientRuntime) {
	sess.scopeMu.Lock()
	sess.markClientClosedLocked(client.clientRecord)
	transport := client.transportLease
	client.transportLease = nil
	reclamation := sess.maybeBeginClientRuntimeReclamationLocked(client)
	sess.scopeMu.Unlock()

	client.closeChildren()
	transport.Release()
	sess.finishClientRuntimeReclamation(reclamation)
}

// markSessionRemoved gives authoritative teardown the same serialization point
// as acquisition and reclamation: whichever takes scopeMu first owns the final
// live-session transition.
func (sess *daggerSession) markSessionRemoved() {
	sess.scopeMu.Lock()
	// Work still running under the session's scopes observes the removal
	// before anything can fail it: some readers of the removed state do not
	// take scopeMu.
	sess.scopeAuthority.Close()
	sess.state.Store(sessionStateRemoved)
	sess.scopeMu.Unlock()
}

// beginClientScopeTeardown prevents every client from accepting new root work.
// Existing leased work drains through its normal terminal transitions.
func (sess *daggerSession) beginClientScopeTeardown() {
	sess.clientMu.RLock()
	clients := make([]*clientRuntime, 0, len(sess.clientRuntimes))
	for _, client := range sess.clientRuntimes {
		clients = append(clients, client)
	}
	sess.clientMu.RUnlock()

	var transports []*engine.ClientLifecycleLease
	var parentScopes []*engine.ClientLifecycleLease
	var nestedHandles []*engine.NestedClientTransport
	sess.scopeMu.Lock()
	for _, client := range clients {
		sess.markClientClosedLocked(client.clientRecord)
		if client.transportLease != nil {
			transports = append(transports, client.transportLease)
			client.transportLease = nil
		}
		if client.parentClientScopeLease != nil {
			parentScopes = append(parentScopes, client.parentClientScopeLease)
			client.parentClientScopeLease = nil
		}
		if client.nestedTransport != nil {
			nestedHandles = append(nestedHandles, client.nestedTransport)
		}
	}
	sess.scopeMu.Unlock()
	for _, transport := range transports {
		transport.Release()
	}
	// Close the proxy-owned handles too, so a nested process that outlives
	// teardown observes a terminal closed transport (410, or 204 for its own
	// /shutdown) rather than a retryable admission failure. The handle's close
	// callback re-enters the scope lock, so it runs after the lock is released;
	// every step it performs is idempotent against the work done above.
	for _, handle := range nestedHandles {
		handle.Close()
	}
	// Session teardown is authoritative and disables independent reclamation by
	// publishing sessionStateRemoved first. Release any remaining child edges
	// here so teardown cannot strand a typed lease even if a child never reached
	// its live-session quiescent transition.
	for _, parentScope := range parentScopes {
		parentScope.Release()
	}
}

func (sess *daggerSession) clientMetadataSealed(record *clientRecord) bool {
	sess.scopeMu.Lock()
	defer sess.scopeMu.Unlock()
	return record.metadataSealed
}

func (sess *daggerSession) clientLifecycleSnapshot(client *clientRuntime) (bool, bool, []clientLifecycleLeaseRecord) {
	sess.scopeMu.Lock()
	defer sess.scopeMu.Unlock()
	out := make([]clientLifecycleLeaseRecord, 0, len(client.lifecycleLeases))
	for _, lease := range client.lifecycleLeases {
		out = append(out, lease)
	}
	return client.accepting, client.lifecycleLeases != nil, out
}
