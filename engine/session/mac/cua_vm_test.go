//go:build unix

package mac

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestCuaBootCancelsWhileWaitingForCapacity(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "dagger-cua-capacity-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	require.NoError(t, os.Mkdir(filepath.Join(dir, "shared"), 0700))
	socket := filepath.Join(dir, "daemon.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	var attempts atomic.Int32
	server := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		switch method {
		case cuaSandboxRPC + "CreateSandboxStream":
			if err := stream.RecvMsg(&CuaRPCCreateStreamRequest{}); err != nil {
				return err
			}
			attempts.Add(1)
			return status.Error(codes.Internal, "this Mac is already running its limit of macOS VMs")
		case cuaSandboxRPC + "CancelCreateSandbox", cuaSandboxRPC + "DeleteSandbox":
			if err := stream.RecvMsg(&CuaRPCSandboxRequest{}); err != nil {
				return err
			}
			return stream.SendMsg(&emptypb.Empty{})
		}
		return status.Error(codes.Unimplemented, method)
	}))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	api, err := dialCua(socket, dir)
	require.NoError(t, err)
	api.lumeReady.Store(true)
	c := &cuaMachines{host: &cuaBootstrap{client: api}, dir: dir, live: make(map[*cuaAllocation]struct{})}
	t.Cleanup(func() { require.NoError(t, c.close(t.Context())) })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.boot(ctx, machine{OS: "macos", Provider: "cua", Arch: "arm64", Image: "test-image"})
		done <- err
	}()
	require.Eventually(t, func() bool { return attempts.Load() >= 2 }, 5*time.Second, 20*time.Millisecond,
		"Cua must retry after its daemon reports full capacity")
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("Cua boot did not stop after cancellation")
	}
	leases, err := filepath.Glob(filepath.Join(dir, "*.lease"))
	require.NoError(t, err)
	require.Empty(t, leases)
}
