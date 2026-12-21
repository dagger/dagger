//go:build unix

package mac

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dagger/dagger/engine/telemetryattrs"
	dagtel "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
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
	const phase = "Pulling " + image + " with CuA"
	const detail = "Lume can start with CuA at /tmp/dagger-cua-123/cua.sock"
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
			return stream.SendMsg(&CuaRPCSetupResponse{Steps: []*CuaRPCSetupStep{{Name: "lume", Status: 2, Detail: detail}}})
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
			if err := stream.SendMsg(&CuaRPCCreateStreamResponse{Progress: &CuaRPCProgress{Phase: phase, Fraction: 1, BytesDone: 20, BytesTotal: 20}}); err != nil {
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
	spans := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	t.Cleanup(func() { require.NoError(t, traces.Shutdown(context.Background())) })
	ctx, parent := traces.Tracer("test").Start(ctx, "Mac operation")
	defer parent.End()
	progress := new(macVMProgressRecorder)
	logs := sdklog.NewLoggerProvider(sdklog.WithProcessor(progress))
	t.Cleanup(func() { require.NoError(t, logs.Shutdown(context.Background())) })
	ctx = dagtel.WithLoggerProvider(ctx, logs)
	var terminalProgress []*TerminalProgress
	ctx = withTerminalProgress(ctx, func(progress *TerminalProgress) {
		terminalProgress = append(terminalProgress, progress)
	})

	client, err := existingCuaDaemon(ctx, socket, dir, executable)
	require.NoError(t, err)
	require.NotNil(t, client)
	defer client.conn.Close()
	require.Equal(t, 42, client.pid)
	ctx, bootSpan := startSpan(ctx, "Boot Mac VM")
	created, err := client.CreateSandbox(ctx, "test", image, nil, 4, 8192)
	endSpan(bootSpan, &err)
	require.NoError(t, err)
	require.Equal(t, "local:test", created.ID)
	require.Equal(t, image, created.Image)
	require.Equal(t, []*TerminalProgress{{Stage: "Downloading the macOS image", BytesDone: 20, BytesTotal: 20}}, terminalProgress)
	ended := spans.Ended()
	require.Len(t, ended, 2)
	require.Equal(t, "Check Mac VM runtime", ended[0].Name())
	require.Equal(t, "Boot Mac VM", ended[1].Name())
	for _, span := range ended {
		require.NotContains(t, strings.ToLower(span.Name()), "cua")
		require.NotContains(t, strings.ToLower(span.Status().Description), "cua")
		for _, attr := range span.Attributes() {
			require.NotContains(t, strings.ToLower(string(attr.Key)+attr.Value.String()), "cua")
		}
		for _, event := range span.Events() {
			require.NotContains(t, strings.ToLower(event.Name), "cua")
			for _, attr := range event.Attributes {
				require.NotContains(t, strings.ToLower(string(attr.Key)+attr.Value.String()), "cua")
			}
		}
	}
	setup := ended[0].Events()
	require.Len(t, setup, 1)
	require.Equal(t, "Lume setup", setup[0].Name)
	require.Len(t, setup[0].Attributes, 1)
	require.Contains(t, setup[0].Attributes[0].Value.AsString(), "Lume can start")
	updates := ended[1].Events()
	require.Len(t, updates, 1)
	require.Equal(t, "Mac VM progress", updates[0].Name)
	require.Contains(t, updates[0].Attributes, attribute.Float64("fraction", 1))
	require.Contains(t, updates[0].Attributes, attribute.Int64("bytes_downloaded", 20))
	require.Contains(t, updates[0].Attributes, attribute.Int64("bytes_total", 20))
	require.NotEmpty(t, progress.records)
	for _, record := range progress.records {
		record.WalkAttributes(func(attr attribute.KeyValue) bool {
			require.NotContains(t, strings.ToLower(string(attr.Key)+attr.Value.String()), "cua")
			return true
		})
	}
	last := progress.records[len(progress.records)-1]
	var item string
	var transferred int64
	last.WalkAttributes(func(attr attribute.KeyValue) bool {
		switch attr.Key {
		case telemetryattrs.ProgressItemAttr:
			item = attr.Value.AsString()
		case telemetryattrs.ProgressCurrentAttr:
			transferred = attr.Value.AsInt64()
		}
		return true
	})
	require.Contains(t, item, "Pulling")
	require.Contains(t, updates[0].Attributes, attribute.String("phase", item))
	require.EqualValues(t, 20, transferred)
	require.NoError(t, client.CancelCreateSandbox(ctx, "test"))
	require.NoError(t, client.DeleteSandbox(ctx, "test"))
	require.Equal(t, codes.NotFound, status.Code(client.DeleteSandbox(ctx, "missing")))
	_, err = existingCuaDaemon(ctx, socket, dir, executable+".other")
	require.ErrorContains(t, err, "different daemon")
	require.NoError(t, os.Chmod(socket, 0666))
	_, err = existingCuaDaemon(ctx, socket, dir, executable)
	require.ErrorContains(t, err, "private user-owned Unix socket")
}

type macVMProgressRecorder struct {
	records []sdklog.Record
}

func (r *macVMProgressRecorder) OnEmit(_ context.Context, record *sdklog.Record) error {
	r.records = append(r.records, record.Clone())
	return nil
}

func (*macVMProgressRecorder) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }
func (*macVMProgressRecorder) ForceFlush(context.Context) error                       { return nil }
func (*macVMProgressRecorder) Shutdown(context.Context) error                         { return nil }
