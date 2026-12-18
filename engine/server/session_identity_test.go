package server

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/adrg/xdg"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/clientidentity"
	"github.com/stretchr/testify/require"
)

func TestSessionIdentityProof(t *testing.T) {
	old := xdg.StateHome
	xdg.StateHome = t.TempDir()
	t.Cleanup(func() { xdg.StateHome = old })
	t.Setenv("DAGGER_IDENTITY", "")
	require.NoError(t, os.Unsetenv("DAGGER_IDENTITY"))
	key, err := clientidentity.Load()
	require.NoError(t, err)
	t.Setenv("DAGGER_IDENTITY", filepath.Join(xdg.StateHome, "dagger", "identity"))
	signer, err := clientidentity.ForSession()
	require.NoError(t, err)
	expected, err := clientidentity.Fingerprint(key.PublicKey())
	require.NoError(t, err)
	for _, valid := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		sess := &daggerSession{sessionID: "session", mainClientCallerID: "cli", mainAttachablesCtx: ctx, attachables: newSessionAttachableManager()}
		record := &clientRecord{clientID: "cli", daggerSession: sess}
		done := make(chan error, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			done <- (&Server{}).serveSessionAttachables(w, r, record)
		}))
		t.Cleanup(srv.Close)
		conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+engine.SessionAttachablesEndpoint, nil)
		require.NoError(t, err)
		req.Header.Set(clientidentity.OfferHeader, clientidentity.Protocol)
		req.Header.Set(engine.ClientMetadataMetaKey, "metadata")
		require.NoError(t, req.Write(conn))
		resp, err := http.ReadResponse(bufio.NewReader(conn), req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
		challenge := resp.Header.Get(clientidentity.ChallengeHeader)
		require.NotEmpty(t, challenge)
		_, ok := sess.attachables.Lookup("cli")
		require.False(t, ok)
		if valid {
			require.NoError(t, signer.Respond(conn, challenge, "metadata"))
			require.Eventually(t, func() bool {
				caller, ok := sess.attachables.Lookup("cli")
				return ok && caller.(*sessionAttachableCaller).verifiedIdentity == expected
			}, 3*time.Second, time.Millisecond)
		} else {
			require.Error(t, signer.Respond(conn, challenge, "wrong metadata"))
		}
		if valid {
			// Leave the session alive. Only the proof channel goes away.
			require.NoError(t, conn.Close())
		} else {
			cancel()
		}
		select {
		case err := <-done:
			if valid {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "invalid client identity proof")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("identity handshake did not exit")
		}
		cancel()
		_, ok = sess.attachables.Lookup("cli")
		require.False(t, ok)
	}
}
