package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"time"

	bkclient "github.com/dagger/dagger/internal/buildkit/client"
	"go.opentelemetry.io/otel"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client/drivers"
)

const (
	// TODO: deprecate in a future release
	envDaggerCloudCachetoken = "_EXPERIMENTAL_DAGGER_CACHESERVICE_TOKEN"
)

func newBuildkitClient(ctx context.Context, remote *url.URL, connector drivers.Connector) (_ *bkclient.Client, _ *bkclient.Info, rerr error) {
	backoffConfig := backoff.DefaultConfig
	backoffConfig.MaxDelay = 30 * time.Second
	// A connector can need more time for one connection, such as a Cloud
	// engine endpoint, which answers the first connection of a client when
	// its engine is ready. A shorter limit would end the wait and start
	// it again after a back-off.
	connectTimeout := 10 * time.Second
	if c, ok := connector.(interface{ ConnectTimeout() time.Duration }); ok && c.ConnectTimeout() > connectTimeout {
		connectTimeout = c.ConnectTimeout()
	}
	// A permanent error of the connector ends the wait for the engine: the
	// next attempts get the same error.
	engineWait, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	opts := []bkclient.ClientOpt{
		bkclient.WithTracerProvider(otel.GetTracerProvider()), // TODO verify?
		bkclient.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			conn, err := connector.Connect(ctx)
			var permanent *drivers.PermanentError
			if errors.As(err, &permanent) {
				stop(err)
			}
			return conn, err
		}),
		bkclient.WithGRPCDialOption(grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoffConfig,
			MinConnectTimeout: connectTimeout,
		})),
	}

	c, err := bkclient.New(ctx, remote.String(), opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("buildkit client: %w", err)
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, c.Close())
		}
	}()

	waitCtx, cancel := context.WithTimeout(engineWait, 10*time.Minute)
	defer cancel()
	info, err := c.WaitInfo(waitCtx)
	if err != nil {
		var permanent *drivers.PermanentError
		if cause := context.Cause(engineWait); errors.As(cause, &permanent) {
			return nil, nil, cause
		}
		return nil, nil, err
	}
	if info == nil {
		return nil, nil, fmt.Errorf("remote is not a valid dagger server (no info API)")
	}

	if info.BuildkitVersion.Package != engine.Package {
		return nil, nil, fmt.Errorf("remote is not a valid dagger server (expected %q, got %q)", engine.Package, info.BuildkitVersion.Package)
	}

	return c, info, nil
}
