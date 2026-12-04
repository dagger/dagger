//go:build unix

package mac

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestCuaDaemonTransport(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "dagger-cua-rpc-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	socket := filepath.Join(dir, "daemon.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(socket, 0600))
	executable := filepath.Join(dir, "cua")
	const image = "ghcr.io/trycua/macos@sha256:example"
	server := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		switch method {
		case cuaDaemonRPC + "GetInfo":
			if err := stream.RecvMsg(&emptypb.Empty{}); err != nil {
				return err
			}
			return stream.SendMsg(&CuaRPCDaemonInfo{Version: cuaVersion, Pid: 42, SocketPath: socket, Executable: executable})
		case cuaRuntimeRPC + "Setup":
			var req CuaRPCSetupRequest
			if err := stream.RecvMsg(&req); err != nil {
				return err
			}
			if !req.DryRun || len(req.Components) != 1 || req.Components[0] != "lume" {
				return status.Error(codes.InvalidArgument, "expected Lume setup dry run")
			}
			return stream.SendMsg(&CuaRPCSetupResponse{Steps: []*CuaRPCSetupStep{{Name: "lume", Status: 2}}})
		case cuaSandboxRPC + "CreateSandboxStream":
			var req CuaRPCCreateStreamRequest
			if err := stream.RecvMsg(&req); err != nil {
				return err
			}
			vm := req.Create
			if vm == nil || vm.Name != "test" || vm.Image != image || vm.Os != "macos" || vm.Location != "local" ||
				vm.Kind != "vm" || vm.Runtime != "lume" || vm.Cpus != 4 || vm.MemoryMb != 8192 {
				return status.Error(codes.InvalidArgument, "invalid Mac sandbox request")
			}
			if err := stream.SendMsg(&CuaRPCCreateStreamResponse{Progress: &CuaRPCProgress{Phase: "pulling", BytesDone: 20, BytesTotal: 20}}); err != nil {
				return err
			}
			return stream.SendMsg(&CuaRPCCreateStreamResponse{Result: &CuaRPCSandboxResponse{Sandbox: &CuaRPCSandbox{
				Name: vm.Name, Id: "local:" + vm.Name, State: 2, Image: vm.Image, Runtime: vm.Runtime, Location: vm.Location,
			}}})
		case cuaSandboxRPC + "CancelCreateSandbox", cuaSandboxRPC + "DeleteSandbox":
			var req CuaRPCSandboxRequest
			if err := stream.RecvMsg(&req); err != nil {
				return err
			}
			if req.Name != "test" {
				return status.Error(codes.NotFound, "could not find sandbox")
			}
			return stream.SendMsg(&emptypb.Empty{})
		}
		return status.Error(codes.Unimplemented, method)
	}))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	client, err := existingCuaDaemon(ctx, socket, dir, executable)
	require.NoError(t, err)
	require.NotNil(t, client)
	defer client.conn.Close()
	require.Equal(t, 42, client.pid)
	created, err := client.CreateSandbox(ctx, "test", image, nil, 4, 8192)
	require.NoError(t, err)
	require.Equal(t, "local:test", created.ID)
	require.NoError(t, client.CancelCreateSandbox(ctx, "test"))
	require.NoError(t, client.DeleteSandbox(ctx, "test"))
	require.Equal(t, codes.NotFound, status.Code(client.DeleteSandbox(ctx, "missing")))
	_, err = existingCuaDaemon(ctx, socket, dir, executable+".other")
	require.ErrorContains(t, err, "different daemon")
	require.NoError(t, os.Chmod(socket, 0666))
	_, err = existingCuaDaemon(ctx, socket, dir, executable)
	require.ErrorContains(t, err, "private user-owned Unix socket")
}
