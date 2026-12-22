package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sync"
	"time"

	bkclient "github.com/dagger/dagger/internal/buildkit/client"
	"go.opentelemetry.io/otel"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client/drivers"
)

const (
	// engineWaitReportAfter is how long an engine that does not answer goes
	// unreported: an engine that is starting can refuse its first
	// connections, and a report on every start would only teach its readers to
	// ignore it. It is one dial timeout of a tls:// engine.
	engineWaitReportAfter = 10 * time.Second
	// engineWaitReportEvery is the pause between two reports, so a caller that
	// waits for the engine 300 s reads at most ten of them.
	engineWaitReportEvery = 30 * time.Second
)

// engineWaitReport says, while the client waits for an engine that does not
// answer, which engine it is and why its connection fails. The first report
// comes at the first failed attempt after the wait has lasted after, so an
// engine that is only starting goes unreported, and the next ones at most
// every every. Reports go to report; with none, there are none.
type engineWaitReport struct {
	after, every time.Duration
	report       func(line string)
}

// failedAttempts turns the failed connections of one wait into the lines of
// its engineWaitReport.
type failedAttempts struct {
	engineWaitReport
	remote *url.URL
	start  time.Time

	mu       sync.Mutex
	reported bool
	last     time.Time
}

// failed is told of a connection that failed with err.
func (f *failedAttempts) failed(err error) {
	if f.report == nil {
		return
	}
	now := time.Now()
	elapsed := now.Sub(f.start)
	f.mu.Lock()
	due := elapsed >= f.after && (!f.reported || now.Sub(f.last) >= f.every)
	if due {
		f.reported, f.last = true, now
	}
	f.mu.Unlock()
	if due {
		// The scheme and host alone: the rest of the URL can hold the paths
		// of the client's certificate and key.
		f.report(fmt.Sprintf("Still waiting for the engine at %s://%s after %s: %v",
			f.remote.Scheme, f.remote.Host, elapsed.Round(time.Second), err))
	}
}

func newBuildkitClient(ctx context.Context, remote *url.URL, connector drivers.Connector, wait engineWaitReport) (_ *bkclient.Client, _ *bkclient.Info, rerr error) {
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
	waitCtx, cancel := context.WithTimeout(engineWait, 10*time.Minute)
	defer cancel()
	attempts := &failedAttempts{engineWaitReport: wait, remote: remote, start: time.Now()}
	opts := []bkclient.ClientOpt{
		bkclient.WithTracerProvider(otel.GetTracerProvider()), // TODO verify?
		bkclient.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			conn, err := connector.Connect(ctx)
			var permanent *drivers.PermanentError
			if errors.As(err, &permanent) {
				stop(err)
			} else if err != nil && waitCtx.Err() == nil {
				// A connection that fails because the wait is over is not news,
				// and the wait is over when its own limit passes too: the dial
				// in flight is then canceled by the close of the client.
				attempts.failed(err)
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
