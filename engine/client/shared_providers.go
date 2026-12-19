package client

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"regexp"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/core/socket"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/internal/clientidentity"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

var shareName = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")

// ValidShareName reports whether name can identify a shared service.
func ValidShareName(name string) bool { return shareName.MatchString(name) }

func sharedAddress(address string) (string, string, bool) {
	owner, name, ok := strings.Cut(address, "::")
	return owner, name, ok && clientidentity.ValidFingerprint(owner) && ValidShareName(name)
}

// Connect only to the named endpoint on the service selected by the user.
// Resolve on first use and retain its ID. A later share under the same name
// must not take over a running job.
func (c *Client) providerDialer(address, endpoint string) providerDialer {
	owner, name, shared := sharedAddress(address)
	if !shared {
		return func(ctx context.Context, _ string) (net.Conn, error) {
			network, target, err := providerAddress(address)
			if err != nil {
				return nil, err
			}
			return (&net.Dialer{}).DialContext(ctx, network, target)
		}
	}
	return func(ctx context.Context, _ string) (net.Conn, error) {
		id, err := c.providerSocket(ctx, owner, name, endpoint)
		if err != nil {
			return nil, err
		}
		sdk := c.Dagger()
		sock := core.Loaded[*core.Socket](core.NewQuery(sdk), core.ID(id))
		return socket.Dial(ctx, sock, socket.WithClient(sdk))
	}
}

// Resolve all endpoints of one grant together. A Git lookup during
// workspace initialization cannot run a second workspace query.
func (c *Client) providerSocket(ctx context.Context, owner, name, endpoint string) (string, error) {
	c.providerMu.Lock()
	defer c.providerMu.Unlock()
	if c.imports == nil {
		c.imports = make(map[string]*engine.ImportedService)
	}
	address := owner + "::" + name
	svc := c.imports[address]
	if svc == nil {
		imported, watch, err := c.ImportService(ctx, owner, name)
		if err != nil {
			return "", err
		}
		_ = watch.Close()
		c.imports[address] = imported
		svc = imported
	}
	id := svc.Sockets[endpoint]
	if id == "" {
		return "", errors.New("provider endpoint unavailable")
	}
	return id, nil
}

type providerDialer func(context.Context, string) (net.Conn, error)

func (dial providerDialer) connect() (*grpc.ClientConn, error) {
	return grpc.NewClient("passthrough:///provider", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(dial))
}

func (p DefaultProviders) shared() bool {
	_, secret, _ := strings.Cut(p.Secret, "=")
	for _, addr := range []string{secret, p.Mac, p.Windows, p.GitAuth, p.RegistryAuth} {
		if _, _, ok := sharedAddress(addr); ok {
			return true
		}
	}
	return false
}

// The embedded Go SDK normally only uses GraphQL. Shared providers also
// use Socket.Connect on the same authenticated engine session.
type providerSession struct {
	DirectConn
	*grpc.ClientConn
}

func (s providerSession) GRPCConn() (grpc.ClientConnInterface, error) { return s.ClientConn, nil }
func (s providerSession) Close() error                                { return s.ClientConn.Close() }

func (c *Client) providerSDK(ctx context.Context) (*dagger.Client, error) {
	if c.nestedSessionPort != 0 {
		return nil, errors.New("shared providers require a top-level client")
	}
	creds := sessionCredentials{
		"authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(c.engineToken()+":")),
		strings.ToLower(engine.ClientMetadataMetaKey): c.httpClient.headers.Get(engine.ClientMetadataMetaKey),
	}
	cc, err := grpc.NewClient("passthrough:///dagger", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithPerRPCCredentials(creds),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return c.dialContextNoClientClose(ctx) }))
	if err != nil {
		return nil, err
	}
	sdk, err := dagger.Connect(ctx, dagger.WithConn(providerSession{EngineConn(c), cc}))
	if err != nil {
		_ = cc.Close()
	}
	return sdk, err
}

type sessionCredentials map[string]string

func (s sessionCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return s, nil
}
func (sessionCredentials) RequireTransportSecurity() bool { return false }
