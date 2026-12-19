package engineutil

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"

	"github.com/dagger/dagger/engine"
)

// StartNativeNestedClient serves one leased VM's nested engine API on
// loopback. The VM runs the normal exec session helper to supply attachables.
func (c *Client) StartNativeNestedClient(ctx context.Context, md *engine.ClientMetadata, onUse func()) (func(context.Context) (net.Conn, error), func(), error) {
	if c.Opts == nil || c.SessionHandler == nil || md == nil || md.ClientID == "" || md.ClientSecretToken == "" {
		return nil, nil, fmt.Errorf("missing native nested client configuration")
	}
	parent, err := engine.NestedClientParentID(ctx, md.SessionID)
	if err != nil {
		return nil, nil, err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil, fmt.Errorf("listen for native nested client: %w", err)
	}
	fail, done, err := c.SessionHandler.ExpectNestedExecAttachables(md.SessionID, md.ClientID)
	if err != nil {
		_ = listener.Close()
		return nil, nil, fmt.Errorf("expect native nested client attachables: %w", err)
	}
	if md.ClientHostname == "windows" {
		ctx = engine.WithNativeWindowsAncestor(ctx)
	} else {
		ctx = engine.WithNativeMacAncestor(ctx)
	}
	registrationCtx, cancelRegistration := context.WithCancel(ctx)
	// Requests must acquire their own scope in ServeHTTPToNestedClient. Only
	// transport registration may use the enclosing caller's held scope.
	serveCtx, cancelHTTP := context.WithCancel(context.Background())
	transports := newNestedClientTransportManager(registrationCtx, c.SessionHandler, md, parent, true)
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true) // The session helper upgrades an HTTP/1 connection.
	protocols.SetUnencryptedHTTP2(true)
	var admission sync.Mutex
	closed := false
	helperRequestSeen := false
	server := &http.Server{
		BaseContext: func(net.Listener) context.Context { return serveCtx },
		Protocols:   protocols,
		// As in the Linux executor, ReadHeaderTimeout would cap HTTP/2 lifetimes.
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			user, password, ok := req.BasicAuth()
			if !ok || password != "" || subtle.ConstantTimeCompare([]byte(user), []byte(md.ClientSecretToken)) != 1 {
				http.Error(w, "invalid nested client token", http.StatusUnauthorized)
				return
			}
			admission.Lock()
			if closed {
				admission.Unlock()
				http.Error(w, "nested client proxy is closed", http.StatusGone)
				return
			}
			helperRegistration := false
			if !helperRequestSeen && req.Method == http.MethodGet && req.URL.Path == engine.SessionAttachablesEndpoint {
				client, err := engine.ClientMetadataFromHTTPHeaders(req.Header)
				helperRegistration = err == nil && client != nil && client.ClientID == md.ClientID
			}
			if helperRegistration {
				helperRequestSeen = true
			} else {
				onUse()
			}
			admission.Unlock()
			if helperRegistration {
				// Serving this request ends when the helper's upgraded connection
				// closes. Wake attachables waiters even if the command is still live.
				defer fail(errors.New("the nested Dagger session helper disconnected"))
			}
			transport, requestMD, status, err := transports.transportForRequest(req)
			if err != nil {
				http.Error(w, err.Error(), status)
				return
			}
			c.SessionHandler.ServeHTTPToNestedClient(w, transports.hostedRequest(req), transport, requestMD, parent, false, nil, nil)
		}),
	}
	var stop sync.Once
	closeSession := func() {
		stop.Do(func() {
			admission.Lock()
			closed = true
			admission.Unlock()
			cancelRegistration()
			cancelHTTP()
			_ = server.Close()
			_ = listener.Close()
			transports.Close()
			done()
		})
	}
	context.AfterFunc(registrationCtx, closeSession)
	go func() { _ = server.Serve(listener) }()
	dial := func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp4", listener.Addr().String())
	}
	return dial, closeSession, nil
}
