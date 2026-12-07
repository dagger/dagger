package engineutil

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql"

	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

type nativeNestedTestHandler struct {
	nestedTransportSessionHandler
	registrations chan nativeNestedRegistration
	serveScopes   chan bool
	helperFailure chan error
	closedHelper  atomic.Int32
}

type nativeNestedRegistration struct {
	client, parent, bootstrap, session string
	macAncestor                        bool
}

func (h *nativeNestedTestHandler) RegisterNestedClientTransportForExec(ctx context.Context, md *engine.ClientMetadata, parent, attachables string, helper bool) (*engine.NestedClientTransport, error) {
	h.registrations <- nativeNestedRegistration{
		client: md.ClientID, parent: parent, bootstrap: attachables, session: md.SessionID, macAncestor: engine.HasNativeMacAncestor(ctx),
	}
	return h.nestedTransportSessionHandler.RegisterNestedClientTransportForExec(ctx, md, parent, attachables, helper)
}

func (h *nativeNestedTestHandler) ExpectNestedExecAttachables(string, string) (func(error), func(), error) {
	return func(err error) { h.helperFailure <- err }, func() { h.closedHelper.Add(1) }, nil
}

func (h *nativeNestedTestHandler) ServeHTTPToNestedClient(w http.ResponseWriter, req *http.Request, transport *engine.NestedClientTransport, md *engine.ClientMetadata, parent string, inert bool, module dagql.AnyObjectResult, call dagql.Typed) {
	_, hasDelegatingScope := engine.ClientScopeFromContext(req.Context())
	h.serveScopes <- hasDelegatingScope
	h.nestedTransportSessionHandler.ServeHTTPToNestedClient(w, req, transport, md, parent, inert, module, call)
}

func TestNativeNestedAPIRequiresLeaseToken(t *testing.T) {
	parentLease := engine.NewClientLifecycleLease(engine.ClientLeaseRequest, "native guest", func() {}, nil)
	defer parentLease.Release()
	scope, err := engine.NewClientScope(&engine.ClientMetadata{SessionID: "session", ClientID: "parent"}, parentLease)
	require.NoError(t, err)
	ctx, err := engine.ContextWithClientScope(t.Context(), scope)
	require.NoError(t, err)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{SessionID: "session", ClientID: "workspace-owner"})
	handler := &nativeNestedTestHandler{
		registrations: make(chan nativeNestedRegistration, 3),
		serveScopes:   make(chan bool, 5),
		helperFailure: make(chan error, 2),
	}
	bk := &Client{Opts: &Opts{SessionHandler: handler}}
	var observed atomic.Int32
	dial, closeSession, err := bk.StartNativeNestedClient(ctx, &engine.ClientMetadata{
		SessionID: "session", ClientID: "mac-helper", ClientSecretToken: "lease-token",
	}, func() { observed.Add(1) })
	require.NoError(t, err)
	defer closeSession()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	request := func(path, token string, metadata *engine.ClientMetadata) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://native"+path, nil)
		require.NoError(t, err)
		if token != "" {
			req.SetBasicAuth(token, "")
		}
		if metadata != nil {
			req.Header = metadata.AppendToHTTPHeaders(req.Header)
		}
		res, err := client.Do(req)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		return res.StatusCode
	}
	require.Equal(t, http.StatusUnauthorized, request(engine.QueryEndpoint, "", nil))
	require.Equal(t, http.StatusUnauthorized, request(engine.QueryEndpoint, "incorrect", nil))
	require.Equal(t, http.StatusUnauthorized, request(engine.InitEndpoint, "incorrect", nil))
	require.Zero(t, handler.registered.Load())
	require.Zero(t, observed.Load())
	require.Equal(t, http.StatusOK, request(engine.SessionAttachablesEndpoint, "lease-token", &engine.ClientMetadata{ClientID: "mac-helper"}))
	require.Zero(t, observed.Load())
	select {
	case err := <-handler.helperFailure:
		require.ErrorContains(t, err, "session helper disconnected")
	case <-time.After(time.Second):
		t.Fatal("helper disconnect did not fail the attachables gate")
	}
	require.Equal(t, http.StatusOK, request(engine.InitEndpoint, "lease-token", nil))
	require.EqualValues(t, 1, observed.Load())
	require.Equal(t, http.StatusOK, request(engine.QueryEndpoint, "lease-token", nil))
	require.Equal(t, http.StatusOK, request(engine.QueryEndpoint, "lease-token", &engine.ClientMetadata{ClientID: "guest-cli"}))
	require.Equal(t, http.StatusOK, request(engine.SessionAttachablesEndpoint, "lease-token", &engine.ClientMetadata{ClientID: "mac-helper"}))
	require.EqualValues(t, 4, observed.Load())
	require.EqualValues(t, 2, handler.registered.Load())
	require.True(t, handler.fromExecHelper.Load())
	require.Equal(t, nativeNestedRegistration{client: "mac-helper", parent: "parent", bootstrap: "mac-helper", session: "session", macAncestor: true}, <-handler.registrations)
	require.Equal(t, nativeNestedRegistration{client: "guest-cli", parent: "parent", bootstrap: "mac-helper", session: "session", macAncestor: true}, <-handler.registrations)
	for range 5 {
		require.False(t, <-handler.serveScopes)
	}
	closeSession()
	closeSession()
	require.Empty(t, handler.helperFailure)
	require.EqualValues(t, 1, handler.closedHelper.Load())
	require.EqualValues(t, 2, handler.closed.Load())
	_, err = dial(ctx)
	require.Error(t, err)
}
