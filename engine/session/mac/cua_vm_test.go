//go:build unix

package mac

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dagtel "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestManagedMacTraceAttributes(t *testing.T) {
	image, err := ResolveCUAImage("26")
	require.NoError(t, err)
	m := machine{
		OS: "macos", Provider: "cua", Arch: image.Architecture,
		Image: image.Reference, Revision: cuaPreparationRevision, MacOSBuild: image.OSBuild,
	}
	spans := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	t.Cleanup(func() { require.NoError(t, traces.Shutdown(context.Background())) })
	ctx, parent := traces.Tracer("test").Start(t.Context(), "Mac operation")
	p := &Provider{machines: make(map[string]machine)}
	env, err := p.environment(ctx, m, false, false)
	require.NoError(t, err)
	require.Equal(t, m, p.machines[env.Id])
	c := mockCuaBootDaemon(t, func(_, _ string) error {
		return status.Error(codes.InvalidArgument, "stop before guest setup")
	})
	_, err = c.bootNamed(ctx, m, "dagger-test", false)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	parent.End()
	ended := spans.Ended()
	require.Len(t, ended, 3)
	require.Equal(t, "Delete Mac VM", ended[0].Name())
	require.Equal(t, "Boot Mac VM", ended[1].Name())
	require.Equal(t, parent.SpanContext().SpanID(), ended[1].Parent().SpanID())
	require.Contains(t, ended[1].Attributes(), attribute.Bool(dagtel.UIRevealAttr, true))
	require.Contains(t, ended[1].Attributes(), attribute.String("dagger.mac.image", "macos:"+image.tag+"@"+image.Digest))
	require.Contains(t, ended[2].Attributes(), attribute.String("dagger.mac.provider", "managed"))
	require.Contains(t, ended[2].Attributes(), attribute.String("dagger.mac.arch", image.Architecture))
}

func TestCuaBootCancelsWhileWaitingForCapacity(t *testing.T) {
	var attempts atomic.Int32
	c := mockCuaBootDaemon(t, func(_, _ string) error {
		attempts.Add(1)
		return status.Error(codes.Internal, "this Mac is already running its limit of macOS VMs")
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.boot(ctx, machine{OS: "macos", Provider: "cua", Arch: "arm64", Image: "test-image"})
		done <- err
	}()
	// Wait for the second failed boot to finish before canceling the capacity wait.
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return attempts.Load() >= 2 && len(c.live) == 0
	}, 5*time.Second, 20*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("Cua boot did not stop after cancellation")
	}
	leases, err := filepath.Glob(filepath.Join(c.dir, "*.lease"))
	require.NoError(t, err)
	require.Empty(t, leases)
}

func TestCuaBootWaitsForTrackedGuestAfterCapacityRefusal(t *testing.T) {
	const runningGuest = "dagger-aaaaaaaaaaaaaaaaaaaaaaaaaa"
	var attempts atomic.Int32
	firstAttempt := make(chan struct{})
	c := mockCuaBootDaemon(t, func(_, _ string) error {
		if attempts.Add(1) == 1 {
			close(firstAttempt)
			return status.Error(codes.Internal, "this Mac is already running its limit of macOS VMs")
		}
		return status.Error(codes.InvalidArgument, "received retry after release")
	})
	c.trackRunning(runningGuest)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.boot(ctx, machine{OS: "macos", Provider: "cua", Arch: "arm64", Image: "test-image"})
		done <- err
	}()
	select {
	case <-firstAttempt:
	case <-ctx.Done():
		t.Fatal("Cua did not attempt to boot a second guest")
	}
	// The default capacity retry would start another VM after one second.
	require.Never(t, func() bool { return attempts.Load() > 1 }, 1500*time.Millisecond, 20*time.Millisecond,
		"Cua must wait while the tracked guest remains busy")
	active := &cuaAllocation{fleet: c, name: runningGuest, api: c.host.client}
	require.NoError(t, active.dispose(ctx))
	select {
	case err := <-done:
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "received retry after release")
	case <-time.After(2 * time.Second):
		t.Fatal("Cua did not retry after the tracked guest stopped")
	}
	require.Equal(t, int32(2), attempts.Load())
}

func TestCuaCapacityAdmitsOneProbeAtATime(t *testing.T) {
	c := &cuaMachines{}
	c.trackRunning("first-guest")
	c.trackRunning("second-guest")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reclaim := func(context.Context) bool { return false }
	c.trackDisposed("first-guest")
	admitted, err := c.waitForCapacityProbe(ctx, reclaim)
	require.NoError(t, err)
	require.True(t, admitted)

	type probeResult struct {
		admitted bool
		err      error
	}
	second := make(chan probeResult, 1)
	go func() {
		admitted, err := c.waitForCapacityProbe(ctx, reclaim)
		second <- probeResult{admitted, err}
	}()
	secondIsWaiting := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.capacityChanged != nil
	}
	require.Eventually(t, secondIsWaiting, time.Second, 10*time.Millisecond)
	c.trackDisposed("second-guest")
	require.Eventually(t, secondIsWaiting, time.Second, 10*time.Millisecond,
		"the second probe must wait again if the first probe is active")
	c.releaseCapacityProbe()
	select {
	case result := <-second:
		require.NoError(t, result.err)
		require.True(t, result.admitted)
		c.releaseCapacityProbe()
	case <-ctx.Done():
		t.Fatal("Cua did not admit the second probe after the first probe finished")
	}
}

func TestCuaBootChecksMatchingLumeCapacityLog(t *testing.T) {
	const capacity = "The number of virtual machines exceeds the limit. The maximum supported number of active virtual machines has been reached."
	for _, tc := range []struct {
		name          string
		otherVM       bool
		stale         bool
		logError      string
		otherRPCError bool
		wantRetry     bool
	}{
		{name: "matching VM at capacity", logError: capacity, wantRetry: true},
		{name: "another VM at capacity", logError: capacity, otherVM: true},
		{name: "stale capacity log", logError: capacity, stale: true},
		{name: "unrelated Lume error", logError: "guest disk is full"},
		{name: "unrelated daemon error", logError: capacity, otherRPCError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			c := mockCuaBootDaemon(t, func(dir, name string) error {
				if attempts.Add(1) > 1 {
					return status.Error(codes.InvalidArgument, "received retry")
				}
				logDir := filepath.Join(dir, "home", "vmm", "lume")
				if err := os.MkdirAll(logDir, 0700); err != nil {
					return err
				}
				loggedName := name
				if tc.otherVM {
					loggedName = "dagger-aaaaaaaaaaaaaaaaaaaaaaaaaa"
				}
				when := time.Now().UTC()
				if tc.stale {
					when = when.Add(-time.Minute)
				}
				line := fmt.Sprintf("[%s] ERROR: Failed in VM.run errorType=NSError name=%s error=%s\n",
					when.Format(time.RFC3339), loggedName, tc.logError)
				if err := os.WriteFile(filepath.Join(logDir, "serve.log"), []byte(line), 0600); err != nil {
					return err
				}
				if tc.otherRPCError {
					return status.Error(codes.Aborted, "failed to initialize the guest network")
				}
				return status.Errorf(codes.Aborted, "lume VM '%s' never started (45s after `lume run`)", name)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := c.boot(ctx, machine{OS: "macos", Provider: "cua", Arch: "arm64", Image: "test-image"})
			if tc.wantRetry {
				require.Equal(t, int32(2), attempts.Load())
				require.Equal(t, codes.InvalidArgument, status.Code(err))
			} else {
				require.Equal(t, int32(1), attempts.Load())
				require.Equal(t, codes.Aborted, status.Code(err))
			}
		})
	}
}

func mockCuaBootDaemon(t *testing.T, create func(dir, name string) error) *cuaMachines {
	t.Helper()
	return mockCuaDaemon(t, func(dir, method string, stream grpc.ServerStream) error {
		switch method {
		case cuaSandboxRPC + "CreateSandboxStream":
			var req CuaRPCCreateStreamRequest
			if err := stream.RecvMsg(&req); err != nil {
				return err
			}
			return create(dir, req.Create.GetName())
		case cuaSandboxRPC + "CancelCreateSandbox", cuaSandboxRPC + "DeleteSandbox":
			if err := stream.RecvMsg(&CuaRPCSandboxRequest{}); err != nil {
				return err
			}
			return stream.SendMsg(&emptypb.Empty{})
		}
		return status.Error(codes.Unimplemented, method)
	})
}

func mockCuaDaemon(t *testing.T, handle func(dir, method string, stream grpc.ServerStream) error) *cuaMachines {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "dagger-mac-vm-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	require.NoError(t, os.Mkdir(filepath.Join(dir, "shared"), 0700))
	socket := filepath.Join(dir, "daemon.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	server := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		return handle(dir, method, stream)
	}))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	api, err := dialCua(socket, dir)
	require.NoError(t, err)
	api.lumeReady.Store(true)
	c := &cuaMachines{host: &cuaBootstrap{client: api}, dir: dir, live: make(map[*cuaAllocation]struct{})}
	t.Cleanup(func() { require.NoError(t, c.close(t.Context())) })
	return c
}

func TestMacRestoreCancellation(t *testing.T) {
	for _, mode := range []string{"shared", "dedicated"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var published, deleted atomic.Bool
			c := mockCuaDaemon(t, func(_, method string, stream grpc.ServerStream) error {
				switch method {
				case cuaSandboxRPC + "ForkSandbox":
					var req CuaRPCForkRequest
					if err := stream.RecvMsg(&req); err != nil {
						return err
					}
					// The runtime continues the restore after the caller cancels.
					cancel()
					select {
					case <-stream.Context().Done():
						return stream.Context().Err()
					case <-time.After(30 * time.Millisecond):
					}
					published.Store(true)
					return stream.SendMsg(&CuaRPCSandboxResponse{Sandbox: &CuaRPCSandbox{Name: req.Name, Id: "local:" + req.Name}})
				case cuaSandboxRPC + "DeleteSandbox":
					if !published.Load() {
						return status.Error(codes.NotFound, "restore in progress")
					}
					deleted.Store(true)
				case cuaSandboxRPC + "CancelCreateSandbox":
				default:
					return status.Error(codes.Unimplemented, method)
				}
				return stream.SendMsg(&emptypb.Empty{})
			})
			m := machine{Provider: "cua"}
			if mode == "shared" {
				pool := sharedMacPool{dir: filepath.Join(c.dir, "shared"), key: strings.Repeat("a", 64), cua: c}
				_, _, err := pool.acquire(ctx, &Provider{}, m, "saved")
				require.ErrorIs(t, err, context.Canceled)
				require.NoFileExists(t, pool.path())
			} else {
				name := cuaGuestPrefix + strings.Repeat("b", 26)
				_, err := c.forkActionState(ctx, m, "saved", name, "", true)
				require.ErrorIs(t, err, context.Canceled)
				require.NoFileExists(t, filepath.Join(c.dir, name+".lease"))
			}
			pending, err := filepath.Glob(filepath.Join(c.dir, "*.fork"))
			require.NoError(t, err)
			require.Empty(t, pending)
			require.True(t, deleted.Load(), "the restored VM must be deleted after it becomes visible")
			require.Empty(t, c.running)
			require.Empty(t, c.live)
		})
	}
}

func TestMacRestoreLostReply(t *testing.T) {
	var visible atomic.Bool
	c := mockCuaDaemon(t, func(_, method string, stream grpc.ServerStream) error {
		switch method {
		case cuaSandboxRPC + "ForkSandbox":
			return status.Error(codes.Unavailable, "lost restore reply")
		case cuaSandboxRPC + "DeleteSandbox":
			if !visible.Swap(false) {
				return status.Error(codes.NotFound, "restore in progress")
			}
		case cuaSandboxRPC + "CancelCreateSandbox":
		default:
			return status.Error(codes.Unimplemented, method)
		}
		return stream.SendMsg(&emptypb.Empty{})
	})
	pool := sharedMacPool{dir: filepath.Join(c.dir, "shared"), key: strings.Repeat("c", 64), cua: c}
	_, _, err := pool.acquire(t.Context(), &Provider{}, machine{Provider: "cua"}, "saved")
	require.ErrorContains(t, err, "lost restore reply")
	require.NoFileExists(t, pool.path(), "an interrupted restore must not block the next command")
	pending, err := filepath.Glob(filepath.Join(c.dir, "*.fork"))
	require.NoError(t, err)
	require.Len(t, pending, 1)
	record := pending[0]
	c.reap(t.Context(), c.host.client, c.dir)
	require.FileExists(t, record)
	visible.Store(true)
	c.reap(t.Context(), c.host.client, c.dir)
	require.False(t, visible.Load())
	require.NoFileExists(t, record)
}

func TestMacReapInterruptedRestore(t *testing.T) {
	var attempts atomic.Int32
	c := mockCuaDaemon(t, func(_, method string, stream grpc.ServerStream) error {
		if method != cuaSandboxRPC+"DeleteSandbox" {
			return status.Error(codes.Unimplemented, method)
		}
		attempts.Add(1)
		return status.Error(codes.NotFound, "VM absent")
	})
	record := filepath.Join(c.dir, cuaGuestPrefix+strings.Repeat("a", 26)+".fork")
	lock, err := lockCua(t.Context(), record)
	require.NoError(t, err)
	c.reap(t.Context(), c.host.client, c.dir)
	require.Zero(t, attempts.Load(), "another CLI owns the restore")
	require.NoError(t, lock.Close())

	old := time.Now().Add(-2 * unsettledLumeCloneAge)
	require.NoError(t, os.Chtimes(record, old, old))
	c.reap(t.Context(), c.host.client, c.dir)
	require.Equal(t, int32(1), attempts.Load())
	require.NoFileExists(t, record)
}
