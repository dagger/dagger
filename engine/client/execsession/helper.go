package execsession

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/client/secretprovider"
	"github.com/dagger/dagger/engine/session/git"
	"github.com/dagger/dagger/engine/session/h2c"
)

// Serve registers the local files, sockets, and other host services with its nested Dagger session.
func Serve(ctx context.Context, ready io.Writer) error {
	portStr, ok := os.LookupEnv("DAGGER_SESSION_PORT")
	if !ok {
		return fmt.Errorf("DAGGER_SESSION_PORT not set")
	}
	_, err := strconv.Atoi(portStr)
	if err != nil {
		return fmt.Errorf("DAGGER_SESSION_PORT invalid: %w", err)
	}

	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:"+portStr)
	if err != nil {
		return fmt.Errorf("failed to connect to session server: %w", err)
	}

	defer conn.Close()

	attachables := []client.SessionAttachable{
		// secrets
		secretprovider.NewSecretProvider(),
		// sockets
		client.SocketProvider{EnableHostNetworkAccess: true},
		// host=>container networking
		h2c.NewTunnelListenerAttachable(ctx),
		// Git attachable
		git.NewGitAttachable(ctx),
	}
	// filesync
	filesyncer, err := client.NewFilesyncer()
	if err != nil {
		return err
	}
	attachables = append(attachables, filesyncer.AsSource(), filesyncer.AsTarget())

	nestedClientID := os.Getenv(engine.NestedClientIDEnv)
	if nestedClientID == "" {
		return fmt.Errorf("%s not set", engine.NestedClientIDEnv)
	}
	headers := engine.ClientMetadata{ClientID: nestedClientID}.AppendToHTTPHeaders(http.Header{})
	if token := os.Getenv("DAGGER_SESSION_TOKEN"); token != "" {
		req := http.Request{Header: headers}
		req.SetBasicAuth(token, "")
	}
	sessionSrv, err := client.ConnectSessionAttachables(ctx, conn, headers, attachables...)
	if err != nil {
		return err
	}
	defer sessionSrv.Stop()
	if ready != nil {
		if _, err := io.WriteString(ready, "READY\n"); err != nil {
			return fmt.Errorf("signal session helper readiness: %w", err)
		}
	}

	sessionSrv.Run(ctx)

	return nil
}
