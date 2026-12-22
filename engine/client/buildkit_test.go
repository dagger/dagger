package client

import (
	"context"
	"errors"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client/drivers"
	controlapi "github.com/dagger/dagger/internal/buildkit/api/services/control"
	apitypes "github.com/dagger/dagger/internal/buildkit/api/types"
)

// Connecting asks the engine for its version and size once: with a remote
// engine, every extra ask is another round trip before the session starts.
func TestNewBuildkitClientAsksForInfoOnce(t *testing.T) {
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	control := &countingControl{}
	controlapi.RegisterControlServer(srv, control)
	go srv.Serve(lis)
	defer srv.Stop()

	remote, err := url.Parse("tcp://engine")
	require.NoError(t, err)
	c, info, err := newBuildkitClient(t.Context(), remote, connectorFunc(lis.DialContext), engineWaitReport{})
	require.NoError(t, err)
	defer c.Close()

	require.Equal(t, engine.Package, info.BuildkitVersion.Package)
	require.Equal(t, "v9.9.9", info.BuildkitVersion.Version)
	require.Equal(t, 7, info.SystemInfo.NumCPU)
	require.EqualValues(t, 1, control.infoCalls.Load())
}

// A permanent error of the connector, such as a refusal of the credentials
// of the client, ends the wait for the engine at once: the next attempts get
// the same error.
func TestNewBuildkitClientStopsAtAPermanentErrorOfTheConnector(t *testing.T) {
	refusal := &drivers.PermanentError{Err: errors.New("the token is not valid")}
	connector := connectorFunc(func(context.Context) (net.Conn, error) {
		return nil, refusal
	})
	remote, err := url.Parse("dagger-cloud://engine.example.com")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	_, _, err = newBuildkitClient(ctx, remote, connector, engineWaitReport{})
	require.ErrorIs(t, err, refusal)
	require.NoError(t, ctx.Err(), "the client waited for the engine after the permanent error")
}

// refusingEngine is a tls:// engine address that nothing listens on, so every
// connection to it is refused at once, with the connector of the real driver
// and a count of the attempts made.
func refusingEngine(t *testing.T) (remote *url.URL, addr string, connector drivers.Connector, attempts *atomic.Int32) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr = lis.Addr().String()
	require.NoError(t, lis.Close())

	remote, err = url.Parse("tls://" + addr)
	require.NoError(t, err)
	driver, err := drivers.GetDriver(t.Context(), remote)
	require.NoError(t, err)
	dialer, err := driver.Provision(t.Context(), remote, &drivers.DriverOpts{})
	require.NoError(t, err)
	attempts = &atomic.Int32{}
	return remote, addr, connectorFunc(func(ctx context.Context) (net.Conn, error) {
		attempts.Add(1)
		return dialer.Connect(ctx)
	}), attempts
}

// A client that cannot reach its engine ends with an error that says which
// engine and why. A caller that gives up first has nothing else to show its
// user, and the error is all of a client that is canceled during the wait.
func TestNewBuildkitClientNamesTheEngineItCannotReach(t *testing.T) {
	t.Parallel()
	remote, addr, connector, _ := refusingEngine(t)

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, _, err := newBuildkitClient(ctx, remote, connector, engineWaitReport{})
	require.Error(t, err)
	require.ErrorContains(t, err, addr)
	require.ErrorContains(t, err, "connection refused")
}

// A wait that ends while the first connection to the engine is in progress
// ends with the error of the context, as one that ends between two attempts
// does. A connection that hangs, such as the handshake with an engine that
// does not answer, holds the client in its call to the engine until the wait
// ends, and the call then fails with a status of its own, which is not an
// error of the context. A caller that cancels the wait relies on the error of
// the context to tell its own cancel from a failure.
func TestNewBuildkitClientEndsWithTheErrorOfTheContextWhenTheWaitEndsDuringADial(t *testing.T) {
	t.Parallel()
	remote, err := url.Parse("tcp://engine")
	require.NoError(t, err)

	var dials atomic.Int32
	connector := connectorFunc(func(ctx context.Context) (net.Conn, error) {
		dials.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, _, err = newBuildkitClient(ctx, remote, connector, engineWaitReport{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 1, dials.Load(), "the wait did not end during the first dial")
}

// While a client waits for an engine that does not answer, it says which
// engine and why, so a program that runs the CLI as its session can show it
// before it gives up. It says so at most once in a while.
func TestNewBuildkitClientReportsTheEngineItCannotReach(t *testing.T) {
	t.Parallel()
	remote, addr, connector, attempts := refusingEngine(t)

	var mu sync.Mutex
	var lines []string
	ctx, cancel := context.WithTimeout(t.Context(), 3500*time.Millisecond)
	defer cancel()
	_, _, err := newBuildkitClient(ctx, remote, connector, engineWaitReport{
		every: 1500 * time.Millisecond,
		report: func(line string) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, line)
		},
	})
	require.Error(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, len(lines), 2, "the wait made %d attempts", attempts.Load())
	require.Less(t, len(lines), int(attempts.Load()), "every failed attempt was reported")
	for _, line := range lines {
		require.Contains(t, line, "Still waiting for the engine at tls://"+addr)
		require.Contains(t, line, "connection refused")
	}
}

// An engine that fails its first connections for less than the time given
// goes unreported: it can be starting.
func TestNewBuildkitClientReportsNothingBeforeTheWaitHasLasted(t *testing.T) {
	t.Parallel()
	remote, _, connector, attempts := refusingEngine(t)

	var reported atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
	defer cancel()
	_, _, err := newBuildkitClient(ctx, remote, connector, engineWaitReport{
		after:  time.Hour,
		report: func(string) { reported.Add(1) },
	})
	require.Error(t, err)
	require.GreaterOrEqual(t, attempts.Load(), int32(2), "the client did not keep trying")
	require.Zero(t, reported.Load())
}

type countingControl struct {
	controlapi.UnimplementedControlServer
	infoCalls atomic.Int32
}

func (c *countingControl) Info(context.Context, *controlapi.InfoRequest) (*controlapi.InfoResponse, error) {
	c.infoCalls.Add(1)
	return &controlapi.InfoResponse{
		BuildkitVersion: &apitypes.BuildkitVersion{Package: engine.Package, Version: "v9.9.9"},
		SystemInfo:      &controlapi.SystemInfo{NumCPU: 7},
	}, nil
}

type connectorFunc func(context.Context) (net.Conn, error)

func (f connectorFunc) Connect(ctx context.Context) (net.Conn, error) { return f(ctx) }
func (f connectorFunc) EngineID() string                              { return "" }
func (f connectorFunc) ClaimID() string                               { return "" }
