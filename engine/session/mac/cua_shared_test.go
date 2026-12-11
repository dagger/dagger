//go:build unix

package mac

import (
	"bytes"
	"context"
	"errors"
	"io"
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
	require.True(t, g1.vmReused)
	require.True(t, g2.vmReused)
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

func TestSharedCuaSSHCancelsOnlyItsCommand(t *testing.T) {
	if _, err := os.Stat("/usr/bin/ssh"); errors.Is(err, os.ErrNotExist) {
		t.Skip("requires OpenSSH at /usr/bin/ssh")
	} else {
		require.NoError(t, err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	dir, err := os.MkdirTemp("/tmp", "dagger-mux-test-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	const name = "dagger-test"
	keyDir := filepath.Join(dir, name)
	require.NoError(t, os.Mkdir(keyDir, 0700))
	clientKey, private, err := generateCuaSSHKey()
	require.NoError(t, err)
	hostKey, _, err := generateCuaSSHKey()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(keyDir, "id_ed25519"), private, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(keyDir, "known_hosts"), append([]byte(name+" "), ssh.MarshalAuthorizedKey(hostKey.PublicKey())...), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(keyDir, "username"), []byte(cuaGuestUser+"\n"), 0600))

	server := &ssh.ServerConfig{PublicKeyCallback: func(info ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if info.User() != cuaGuestUser || !bytes.Equal(key.Marshal(), clientKey.PublicKey().Marshal()) {
			return nil, errors.New("unexpected test SSH identity")
		}
		return nil, nil
	}}
	server.AddHostKey(hostKey)
	type command struct {
		ssh.Channel
		requests <-chan *ssh.Request
		argv     string
	}
	commands := make(chan command, 2)
	var transports atomic.Int32
	proxy, err := startCuaSSHProxy(func(context.Context) (net.Conn, error) {
		transports.Add(1)
		local, remote := net.Pipe()
		go func() {
			defer remote.Close()
			conn, channels, requests, err := ssh.NewServerConn(remote, server)
			if err != nil {
				return
			}
			defer conn.Close()
			go ssh.DiscardRequests(requests)
			for channel := range channels {
				ch, requests, err := channel.Accept()
				if err != nil {
					return
				}
				request := <-requests
				var args struct{ Command string }
				if request == nil || request.Type != "exec" || ssh.Unmarshal(request.Payload, &args) != nil {
					_ = ch.Close()
					return
				}
				if request.Reply(true, nil) != nil {
					return
				}
				commands <- command{ch, requests, args.Command}
			}
		}()
		return local, nil
	})
	require.NoError(t, err)
	t.Cleanup(proxy.close)
	g := newGuest(machine{Provider: "cua"})
	g.controlDir = dir
	require.NoError(t, g.configureCuaSSH(dir, name, proxy))

	type result struct {
		output string
		err    error
	}
	start := func(ctx context.Context, label string) (<-chan result, command) {
		t.Helper()
		finished := make(chan result, 1)
		go func() {
			out, err := g.run(ctx, label, nil)
			finished <- result{out, err}
		}()
		select {
		case cmd := <-commands:
			require.Equal(t, "export LC_ALL=C LANG=C; "+label, cmd.argv)
			return finished, cmd
		case rejected := <-finished:
			t.Fatalf("open SSH command %s: %v", label, rejected.err)
		case <-ctx.Done():
			t.Fatalf("wait for SSH command %s: %v", label, ctx.Err())
		}
		return nil, command{}
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	canceled, canceledCmd := start(cancelCtx, "cancel")
	survivor, survivorCmd := start(ctx, "survivor")
	cancel()
	select {
	case result := <-canceled:
		require.Error(t, result.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case _, open := <-canceledCmd.requests:
		require.False(t, open, "canceled command's SSH channel is still open")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, err = io.WriteString(survivorCmd, "survivor\n")
	require.NoError(t, err)
	_, err = survivorCmd.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{0}))
	require.NoError(t, err)
	require.NoError(t, survivorCmd.Close())
	select {
	case result := <-survivor:
		require.NoError(t, result.err)
		require.Equal(t, "survivor", result.output)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.EqualValues(t, 1, transports.Load())
}
