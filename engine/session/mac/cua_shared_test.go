//go:build unix

package mac

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestCuaSharesReadyMacAcrossProviders(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "dagger-cua-share-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	socket := filepath.Join(dir, "daemon.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	name := lumeSharedPrefix + strings.Repeat("a", 26)
	var deleted atomic.Int32
	server := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		switch method {
		case cuaSandboxRPC + "CancelCreateSandbox", cuaSandboxRPC + "DeleteSandbox":
			var req CuaRPCSandboxRequest
			if err := stream.RecvMsg(&req); err != nil {
				return err
			}
			if req.Name != name {
				return status.Error(codes.NotFound, "unknown VM")
			}
			if method == cuaSandboxRPC+"DeleteSandbox" {
				deleted.Add(1)
			}
			return stream.SendMsg(&emptypb.Empty{})
		}
		return status.Error(codes.Unimplemented, method)
	}))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	config := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(config, []byte("[mac]\nidleGracePeriod = \"0s\"\n"), 0600))
	providers := make([]*Provider, 2)
	for i := range providers {
		p := newProvider(t.Context(), "host", config, true, dir)
		api, err := dialCua(socket, dir)
		require.NoError(t, err)
		p.cua.host, p.cua.dir = &cuaBootstrap{client: api}, dir
		t.Cleanup(func() { require.NoError(t, p.Close()) })
		providers[i] = p
	}
	first, second := providers[0], providers[1]
	key := strings.Repeat("a", 64)
	pool := sharedMacPool{dir: filepath.Join(dir, "shared"), key: key, cua: &first.cua}
	require.NoError(t, os.Mkdir(pool.dir, 0700))
	keyDir := filepath.Join(dir, name)
	require.NoError(t, os.Mkdir(keyDir, 0700))
	keySigner, private, err := generateCuaSSHKey()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(keyDir, "id_ed25519"), private, 0600))
	hostKey := append([]byte(name+" "), ssh.MarshalAuthorizedKey(keySigner.PublicKey())...)
	require.NoError(t, os.WriteFile(filepath.Join(keyDir, "known_hosts"), hostKey, 0600))
	require.NoError(t, pool.write(sharedMacVM{Name: name, Ready: true, IdleUntil: time.Now().Add(time.Minute)}))
	_, err = pool.pin(first, name)
	require.NoError(t, err)
	m := machine{OS: "macos", Provider: "cua", Arch: "arm64"}
	spans := tracetest.NewSpanRecorder()
	traces := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	t.Cleanup(func() { require.NoError(t, traces.Shutdown(context.Background())) })
	ctx, parent := traces.Tracer("test").Start(t.Context(), "Mac operation")
	defer parent.End()
	g1, ref1, err := first.acquireSharedCua(ctx, m, key, "")
	require.NoError(t, err)

	g2, ref2, err := second.acquireSharedCua(ctx, m, key, "")
	require.NoError(t, err)

	require.Equal(t, name, g1.parent.vm)
	require.Equal(t, name, g2.parent.vm)
	require.NotEqual(t, g1.endpoint, g2.endpoint)
	require.NoError(t, g2.config.verifyRegistrationPin())
	g3, ref3, err := first.acquireSharedCua(ctx, m, key, "")
	require.NoError(t, err)
	require.Equal(t, g1.endpoint, g3.endpoint)
	require.Equal(t, g1.controlDir, g3.controlDir)
	require.NotEqual(t, g1.controlDir, g2.controlDir)
	require.NoError(t, ref3.release(t.Context(), true))
	require.Len(t, spans.Ended(), 3)
	for _, span := range spans.Ended() {
		require.Equal(t, "Acquire shared Mac VM", span.Name())
		require.Contains(t, span.Attributes(), attribute.String("dagger.mac.vm", name))
	}

	require.NoError(t, ref1.release(t.Context(), true))
	require.NoError(t, first.Close())
	require.NoDirExists(t, g1.controlDir)
	require.Zero(t, deleted.Load())
	require.FileExists(t, g2.config.KnownHostsFile)

	require.NoError(t, ref2.release(t.Context(), true))
	require.EqualValues(t, 1, deleted.Load())
	require.NoFileExists(t, pool.path())
	require.NoDirExists(t, keyDir)
}
