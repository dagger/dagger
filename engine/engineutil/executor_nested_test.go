package engineutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/stretchr/testify/require"
)

type nestedTransportSessionHandler struct {
	registered     atomic.Int32
	closed         atomic.Int32
	served         atomic.Int32
	fromExecHelper atomic.Bool
}

func (handler *nestedTransportSessionHandler) ExpectNestedExecAttachables(string, string) (func(error), func(), error) {
	return func(error) {}, func() {}, nil
}

func (handler *nestedTransportSessionHandler) RegisterNestedClientTransportForExec(
	_ context.Context,
	metadata *engine.ClientMetadata,
	_ string,
	_ string,
	fromExecHelper bool,
) (*engine.NestedClientTransport, error) {
	handler.registered.Add(1)
	handler.fromExecHelper.Store(fromExecHelper)
	transport := engine.NewNestedClientTransport(func() { handler.closed.Add(1) })
	return transport, nil
}

func (handler *nestedTransportSessionHandler) RegisterNestedCLITransportForExec(
	_ context.Context,
	_ *engine.ClientMetadata,
	_ string,
) (*engine.NestedClientTransport, error) {
	handler.registered.Add(1)
	transport := engine.NewNestedClientTransport(func() { handler.closed.Add(1) })
	return transport, nil
}

func (handler *nestedTransportSessionHandler) ServeHTTPToNestedClient(
	http.ResponseWriter,
	*http.Request,
	*engine.NestedClientTransport,
	*engine.ClientMetadata,
	string,
	bool,
	dagql.AnyObjectResult,
	dagql.Typed,
) {
	handler.served.Add(1)
}

func (handler *nestedTransportSessionHandler) ServeHTTPToNewSession(http.ResponseWriter, *http.Request) {
}

type recordingNestedTransportSessionHandler struct {
	nestedTransportSessionHandler
	bindings map[string]string
	parents  map[string]string
}

func (handler *recordingNestedTransportSessionHandler) RegisterNestedClientTransportForExec(
	ctx context.Context, metadata *engine.ClientMetadata, parent, attachables string, fromExecHelper bool,
) (*engine.NestedClientTransport, error) {
	handler.bindings[metadata.ClientID] = attachables
	handler.parents[metadata.ClientID] = parent
	return handler.nestedTransportSessionHandler.RegisterNestedClientTransportForExec(ctx, metadata, parent, attachables, fromExecHelper)
}

// ownAttachables records a CLI that owns its attachables as bound to itself.
const ownAttachables = "(own)"

func (handler *recordingNestedTransportSessionHandler) RegisterNestedCLITransportForExec(
	ctx context.Context, metadata *engine.ClientMetadata, parent string,
) (*engine.NestedClientTransport, error) {
	handler.bindings[metadata.ClientID] = ownAttachables
	handler.parents[metadata.ClientID] = parent
	return handler.nestedTransportSessionHandler.RegisterNestedCLITransportForExec(ctx, metadata, parent)
}

func TestNestedCLIRegistersOwnAttachablesWithoutRebindingSDK(t *testing.T) {
	t.Parallel()
	handler := &recordingNestedTransportSessionHandler{bindings: map[string]string{}, parents: map[string]string{}}
	manager := newNestedClientTransportManager(t.Context(), handler, &engine.ClientMetadata{
		SessionID: "sealed-session", ClientID: "bootstrap", ClientSecretToken: "sealed-secret",
	}, "sealed-parent", false)
	defer manager.Close()

	request := func(id, path string) *engine.NestedClientTransport {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header = (engine.ClientMetadata{
			ClientID: id, SessionID: "forged-session", ClientSecretToken: "forged-secret",
		}).AppendToHTTPHeaders(req.Header)
		transport, metadata, status, err := manager.transportForRequest(req)
		require.NoError(t, err)
		require.Zero(t, status)
		require.Equal(t, "sealed-session", metadata.SessionID)
		require.Equal(t, "sealed-secret", metadata.ClientSecretToken)
		require.Equal(t, "sealed-parent", handler.parents[id])
		return transport
	}

	cli := request("cli", engine.SessionAttachablesEndpoint)
	require.Equal(t, ownAttachables, handler.bindings["cli"])
	require.Same(t, cli, request("cli", engine.InitEndpoint))
	require.Same(t, cli, request("cli", engine.SessionAttachablesEndpoint))
	require.Equal(t, int32(1), handler.registered.Load(), "another channel must not register another identity")

	sdk := request("sdk", engine.InitEndpoint)
	require.Equal(t, "bootstrap", handler.bindings["sdk"])
	require.Same(t, sdk, request("sdk", engine.SessionAttachablesEndpoint))
	require.Equal(t, "bootstrap", handler.bindings["sdk"], "an existing binding cannot switch to CLI-owned attachables")
	require.Equal(t, int32(2), handler.registered.Load())

	// The exec's session helper serves the bootstrap's own channel: that
	// does not make the bootstrap a CLI that owns its host.
	request("bootstrap", engine.SessionAttachablesEndpoint)
	require.Equal(t, "bootstrap", handler.bindings["bootstrap"])
	require.Equal(t, int32(3), handler.registered.Load())

	cli.Close()
	require.Same(t, cli, request("cli", engine.SessionAttachablesEndpoint))
	require.True(t, cli.Closed(), "a closed CLI cannot replace its channel by reclaiming its ID")
}

func TestNestedClientParentUsesHeldScopeNotContextMetadata(t *testing.T) {
	t.Parallel()

	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{
		SessionID: "session",
		ClientID:  "workspace-owner",
	})
	lease := engine.NewClientLifecycleLease(engine.ClientLeaseRequest, "test", func() {}, nil)
	t.Cleanup(lease.Release)
	scope, err := engine.NewClientScope(&engine.ClientMetadata{
		SessionID: "session",
		ClientID:  "executable-client",
	}, lease)
	require.NoError(t, err)
	ctx, err = engine.ContextWithClientScope(ctx, scope)
	require.NoError(t, err)

	parentClientID, err := engine.NestedClientParentID(ctx, "session")
	require.NoError(t, err)
	require.Equal(t, "executable-client", parentClientID)

	_, err = engine.NestedClientParentID(ctx, "other-session")
	require.ErrorContains(t, err, "does not match")
}

// Every client an exec hosts is registered as getting its attachables from the
// exec's session helper, if the exec has one, so the session ends waits for
// them with the exec.
func TestContainerNestedTransportsRegisterWhetherTheHelperRuns(t *testing.T) {
	t.Parallel()

	for _, fromExecHelper := range []bool{true, false} {
		handler := &nestedTransportSessionHandler{}
		handler.fromExecHelper.Store(!fromExecHelper)
		manager := newNestedClientTransportManager(t.Context(), handler, &engine.ClientMetadata{
			SessionID: "session",
			ClientID:  "proxy-template",
		}, "parent", fromExecHelper)
		_, _, _, err := manager.transportForRequest(httptest.NewRequest(http.MethodGet, "/query", nil))
		require.NoError(t, err)
		require.Equal(t, fromExecHelper, handler.fromExecHelper.Load())
		manager.Close()
	}
}

func TestContainerNestedTransportsAreExactPerRequestClient(t *testing.T) {
	t.Parallel()

	handler := &nestedTransportSessionHandler{}
	manager := newNestedClientTransportManager(t.Context(), handler, &engine.ClientMetadata{
		SessionID:         "session",
		ClientID:          "proxy-template",
		ClientSecretToken: "proxy-secret",
		ClientVersion:     engine.Version,
	}, "parent", true)

	request := func(metadata engine.ClientMetadata) (*engine.NestedClientTransport, *engine.ClientMetadata, int, error) {
		req := httptest.NewRequest(http.MethodGet, "/v1/traces", nil)
		req.Header = metadata.AppendToHTTPHeaders(req.Header)
		return manager.transportForRequest(req)
	}

	first, firstMetadata, status, err := request(engine.ClientMetadata{
		ClientID:          "first",
		SessionID:         "untrusted-session",
		ClientSecretToken: "untrusted-secret",
		ClientVersion:     "v0.21.6",
	})
	require.NoError(t, err)
	require.Zero(t, status)
	require.Equal(t, "first", firstMetadata.ClientID)
	require.Equal(t, "session", firstMetadata.SessionID)
	require.Equal(t, "proxy-secret", firstMetadata.ClientSecretToken)
	require.Equal(t, "v0.21.6", firstMetadata.ClientVersion)
	require.True(t, firstMetadata.ClientVersionDeclared)
	require.False(t, first.Closed())
	// The exec's own client is registered first, since "first" is bound to it.
	require.Equal(t, int32(2), handler.registered.Load())

	same, sameMetadata, _, err := request(engine.ClientMetadata{ClientID: "first"})
	require.NoError(t, err)
	require.Same(t, first, same)
	require.Same(t, firstMetadata, sameMetadata)
	require.Equal(t, int32(2), handler.registered.Load())

	second, secondMetadata, _, err := request(engine.ClientMetadata{ClientID: "second"})
	require.NoError(t, err)
	require.NotSame(t, first, second)
	require.Equal(t, "second", secondMetadata.ClientID)
	require.Equal(t, int32(3), handler.registered.Load())

	first.Close()
	closed, _, _, err := request(engine.ClientMetadata{ClientID: "first"})
	require.NoError(t, err)
	require.Same(t, first, closed, "a closed client ID must never be rebound")
	require.True(t, closed.Closed())
	require.Equal(t, int32(3), handler.registered.Load())

	manager.Close()
	require.True(t, second.Closed())
	require.Equal(t, int32(3), handler.closed.Load())
	manager.Close()
	require.Equal(t, int32(3), handler.closed.Load(), "manager cleanup must be idempotent")

	_, _, status, err = request(engine.ClientMetadata{ClientID: "third"})
	require.Error(t, err)
	require.Equal(t, http.StatusGone, status)
}

func TestContainerNestedTransportManagerUsesExactHeaderlessProxyIdentity(t *testing.T) {
	t.Parallel()

	handler := &nestedTransportSessionHandler{}
	manager := newNestedClientTransportManager(t.Context(), handler, &engine.ClientMetadata{
		SessionID: "session",
		ClientID:  "proxy-template",
	}, "parent", true)

	req := httptest.NewRequest(http.MethodGet, "/v1/traces", nil)
	transport, metadata, status, err := manager.transportForRequest(req)
	require.NoError(t, err)
	require.Equal(t, "proxy-template", metadata.ClientID)
	require.False(t, transport.Closed())
	require.Zero(t, status)
	require.Equal(t, int32(1), handler.registered.Load())

	malformed := httptest.NewRequest(http.MethodGet, "/query", nil)
	malformed.Header.Set(engine.ClientMetadataMetaKey, "not-base64")
	_, _, status, err = manager.transportForRequest(malformed)
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, int32(1), handler.registered.Load(), "malformed metadata must not fall through to the proxy identity")

	emptyID := httptest.NewRequest(http.MethodGet, "/query", nil)
	emptyID.Header = (engine.ClientMetadata{}).AppendToHTTPHeaders(emptyID.Header)
	_, _, status, err = manager.transportForRequest(emptyID)
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, int32(1), handler.registered.Load(), "an explicit empty ID must not fall through to the proxy identity")

	manager.Close()
	require.Equal(t, int32(1), handler.closed.Load())
	manager.Close()
	require.Equal(t, int32(1), handler.closed.Load())
}

// Nested clients are linked to the exec hosting them, not to the short
// setupNestedClient phase whose context registration runs under: that phase
// ends before the container starts, so the client's requests never fall
// inside it.
func TestContainerNestedClientLinkedToExecOp(t *testing.T) {
	t.Parallel()

	wcprof.EnsureRecorder()
	execCtx, execOp := wcprof.BeginOp(wcprof.ContextWithProfiling(t.Context()), wcprof.OpKindExec, "exec.run", wcprof.OpOpts{})
	phaseCtx, phaseOp := wcprof.BeginOp(execCtx, wcprof.OpKindExecPhase, "exec.setupNestedClient", wcprof.OpOpts{})
	// The recorder is process-wide: a client ID of this run's own.
	clientID := fmt.Sprintf("nested-client-link-%d", execOp.ID())
	handler := &nestedTransportSessionHandler{}
	manager := newNestedClientTransportManager(phaseCtx, handler, &engine.ClientMetadata{
		SessionID: "session",
		ClientID:  clientID,
	}, "parent", true)
	manager.profExecOpID = execOp.ID()
	phaseOp.End(wcprof.OutcomeOK)

	_, metadata, _, err := manager.transportForRequest(httptest.NewRequest(http.MethodGet, "/query", nil))
	require.NoError(t, err)
	require.Equal(t, clientID, metadata.ClientID)
	manager.Close()
	execOp.End(wcprof.OutcomeOK)

	var buf bytes.Buffer
	require.NoError(t, wcprof.Active().WriteDump(&buf, false))
	header, events, err := wcprof.ReadDump(&buf)
	require.NoError(t, err)
	var from []uint64
	for _, ev := range events {
		if ev.Type == "link" && ev.LinkKind == wcprof.LinkKindNestedClient.String() && header.Strings[ev.IdentID] == clientID {
			from = append(from, ev.ParentID)
		}
	}
	require.Equal(t, []uint64{execOp.ID()}, from)
}

// gatedRegistrationHandler blocks each registration until released so tests
// can hold a registration in flight while other proxy operations race it.
type gatedRegistrationHandler struct {
	nestedTransportSessionHandler
	entered  chan struct{}
	release  chan struct{}
	failNext atomic.Bool
}

func (handler *gatedRegistrationHandler) RegisterNestedClientTransportForExec(
	ctx context.Context,
	metadata *engine.ClientMetadata,
	parentClientID string,
	attachablesClientID string,
	fromExecHelper bool,
) (*engine.NestedClientTransport, error) {
	// Only the logical clients' own registrations are held: the exec's own
	// client, which the manager registers before them, goes through.
	if metadata.ClientID == attachablesClientID {
		return handler.nestedTransportSessionHandler.RegisterNestedClientTransportForExec(ctx, metadata, parentClientID, attachablesClientID, fromExecHelper)
	}
	handler.entered <- struct{}{}
	<-handler.release
	if handler.failNext.CompareAndSwap(true, false) {
		return nil, errors.New("registration rejected")
	}
	return handler.nestedTransportSessionHandler.RegisterNestedClientTransportForExec(ctx, metadata, parentClientID, attachablesClientID, fromExecHelper)
}

type transportOutcome struct {
	transport *engine.NestedClientTransport
	status    int
	err       error
}

func requestNestedTransport(manager *nestedClientTransportManager, clientID string) <-chan transportOutcome {
	out := make(chan transportOutcome, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/query", nil)
		req.Header = (engine.ClientMetadata{ClientID: clientID}).AppendToHTTPHeaders(req.Header)
		transport, _, status, err := manager.transportForRequest(req)
		out <- transportOutcome{transport: transport, status: status, err: err}
	}()
	return out
}

func TestContainerNestedTransportManagerCloseDoesNotWaitForRegistration(t *testing.T) {
	t.Parallel()

	handler := &gatedRegistrationHandler{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	manager := newNestedClientTransportManager(t.Context(), handler, &engine.ClientMetadata{
		SessionID: "session",
		ClientID:  "proxy-template",
	}, "parent", true)

	first := requestNestedTransport(manager, "first")
	<-handler.entered

	// Exec cleanup closes the manager while the server-side registration is
	// still in flight. It must not wait for that registration: the session
	// serving it may itself be waiting for this exec's cleanup.
	closed := make(chan struct{})
	go func() {
		manager.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("manager.Close blocked behind an in-flight registration")
	}

	close(handler.release)
	outcome := <-first
	require.NoError(t, outcome.err)
	require.True(t, outcome.transport.Closed(), "a registration that completes after Close must close its transport")
	// The exec's own client, which Close closed, and "first".
	require.Equal(t, int32(2), handler.closed.Load())

	_, _, status, err := manager.transportForRequest(httptest.NewRequest(http.MethodGet, "/query", nil))
	require.Error(t, err)
	require.Equal(t, http.StatusGone, status)
}

func TestContainerNestedTransportManagerJoinsInFlightRegistration(t *testing.T) {
	t.Parallel()

	handler := &gatedRegistrationHandler{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	manager := newNestedClientTransportManager(t.Context(), handler, &engine.ClientMetadata{
		SessionID: "session",
		ClientID:  "proxy-template",
	}, "parent", true)

	first := requestNestedTransport(manager, "first")
	<-handler.entered
	// Requests for the same ID while its registration is in flight must join
	// that registration rather than start another one.
	joiners := make([]<-chan transportOutcome, 0, 4)
	for range 4 {
		joiners = append(joiners, requestNestedTransport(manager, "first"))
	}
	select {
	case outcome := <-joiners[0]:
		t.Fatalf("joiner returned before the registration finished: %+v", outcome)
	case <-time.After(50 * time.Millisecond):
	}

	close(handler.release)
	outcome := <-first
	require.NoError(t, outcome.err)
	require.False(t, outcome.transport.Closed())
	for _, joiner := range joiners {
		joined := <-joiner
		require.NoError(t, joined.err)
		require.Same(t, outcome.transport, joined.transport)
	}
	// The exec's own client, and "first" once.
	require.Equal(t, int32(2), handler.registered.Load(), "concurrent requests for one ID must register once")
}

func TestContainerNestedTransportManagerCanceledRequestStopsWaiting(t *testing.T) {
	t.Parallel()

	handler := &gatedRegistrationHandler{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	manager := newNestedClientTransportManager(t.Context(), handler, &engine.ClientMetadata{
		SessionID: "session",
		ClientID:  "proxy-template",
	}, "parent", true)

	// The registration is held; the request that
	// started it is canceled meanwhile.
	ctx, cancel := context.WithCancel(t.Context())
	canceled := make(chan transportOutcome, 1)
	go func() {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/query", nil)
		req.Header = (engine.ClientMetadata{ClientID: "first"}).AppendToHTTPHeaders(req.Header)
		transport, _, status, err := manager.transportForRequest(req)
		canceled <- transportOutcome{transport: transport, status: status, err: err}
	}()
	<-handler.entered
	cancel()
	select {
	case outcome := <-canceled:
		require.ErrorIs(t, outcome.err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("a canceled request kept waiting for the registration")
	}

	// The registration carries on for the requests that share it.
	joiner := requestNestedTransport(manager, "first")
	close(handler.release)
	outcome := <-joiner
	require.NoError(t, outcome.err)
	require.False(t, outcome.transport.Closed())
	// The exec's own client, and "first".
	require.Equal(t, int32(2), handler.registered.Load())
}

func TestContainerNestedTransportManagerDoesNotCacheFailedRegistration(t *testing.T) {
	t.Parallel()

	handler := &gatedRegistrationHandler{
		entered: make(chan struct{}, 2),
		release: make(chan struct{}),
	}
	close(handler.release)
	handler.failNext.Store(true)
	manager := newNestedClientTransportManager(t.Context(), handler, &engine.ClientMetadata{
		SessionID: "session",
		ClientID:  "proxy-template",
	}, "parent", true)

	request := func() (*engine.NestedClientTransport, int, error) {
		req := httptest.NewRequest(http.MethodGet, "/query", nil)
		req.Header = (engine.ClientMetadata{ClientID: "first"}).AppendToHTTPHeaders(req.Header)
		transport, _, status, err := manager.transportForRequest(req)
		return transport, status, err
	}

	_, status, err := request()
	require.ErrorContains(t, err, "registration rejected")
	require.Equal(t, http.StatusConflict, status, "a rejected registration must be terminal for SSE clients")

	transport, status, err := request()
	require.NoError(t, err)
	require.Zero(t, status)
	require.False(t, transport.Closed())
	// The exec's own client, and the retried registration of "first".
	require.Equal(t, int32(2), handler.registered.Load(), "the retried registration is the first successful one")

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			same, _, err := request()
			require.NoError(t, err)
			require.Same(t, transport, same)
		}()
	}
	wg.Wait()
	require.Equal(t, int32(2), handler.registered.Load())
}

// A logical client of an exec with a session helper, such as a CLI, is bound
// to the exec's own client. The manager registers that client first, so the
// logical client registers without waiting for the helper, which starts
// alongside the command; the helper's own first request then finds the
// exec's client registered.
func TestContainerNestedTransportManagerRegistersTheExecClientFirst(t *testing.T) {
	t.Parallel()

	for _, fromExecHelper := range []bool{true, false} {
		t.Run(fmt.Sprintf("fromExecHelper=%t", fromExecHelper), func(t *testing.T) {
			handler := &recordingNestedTransportSessionHandler{bindings: map[string]string{}, parents: map[string]string{}}
			manager := newNestedClientTransportManager(t.Context(), handler, &engine.ClientMetadata{
				SessionID: "session", ClientID: "bootstrap", ClientSecretToken: "secret",
			}, "parent", fromExecHelper)
			defer manager.Close()

			request := func(id, path string) *engine.NestedClientTransport {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, path, nil)
				req.Header = (engine.ClientMetadata{ClientID: id}).AppendToHTTPHeaders(req.Header)
				transport, _, _, err := manager.transportForRequest(req)
				require.NoError(t, err)
				return transport
			}

			request("cli", engine.InitEndpoint)
			require.Equal(t, "bootstrap", handler.bindings["cli"])
			_, bootstrapRegistered := handler.bindings["bootstrap"]
			require.Equal(t, fromExecHelper, bootstrapRegistered)

			request("bootstrap", engine.SessionAttachablesEndpoint)
			require.Equal(t, int32(2), handler.registered.Load(), "the helper's request must reuse the exec's client")
		})
	}
}
