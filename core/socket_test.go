package core

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	engineclient "github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/distconsts"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestSocketAgentDisconnectIsNotTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.sock")
	listener, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Read the complete identities request, then close without a reply.
		_, _ = io.CopyN(io.Discard, conn, 5)
	}()
	conn := newTestAttachableConn(t, func(server *grpc.Server) {
		engineclient.SocketProvider{EnableHostNetworkAccess: true}.Register(server)
	})
	ctx, _ := newSessionResourceFallbackTestContext(t, map[string]*grpc.ClientConn{"source": conn})
	ctx, cancel := context.WithTimeout(ctx, 3*sshAgentIdentityTimeout)
	defer cancel()
	_, err = (&Socket{URLVal: "unix://" + path, SourceClientID: "source"}).AgentFingerprints(ctx)
	require.ErrorContains(t, err, "EOF")
	require.NoError(t, ctx.Err(), "a closed agent must reach the caller before its deadline")
}

func TestSocketUnixDialCancellation(t *testing.T) {
	for _, ready := range []bool{false, true} {
		name := "pending"
		if ready {
			name = "connected"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			detached := make(chan struct{})
			exited := make(chan struct{})
			running := &RunningService{Exec: func(execCtx context.Context, _, _ []string, sio *ServiceIO) error {
				defer close(exited)
				if ready {
					if _, err := sio.Stdout.Write([]byte{distconsts.InitDialUnixReady}); err != nil {
						return err
					}
				} else {
					cancel()
				}
				select {
				case <-execCtx.Done():
					return context.Cause(execCtx)
				case <-time.After(3 * time.Second):
					t.Error("helper outlived canceled dial")
					return context.DeadlineExceeded
				}
			}}
			conn, err := dialContainerUnix(ctx, running, "/test.sock", func() { close(detached) })
			if ready {
				require.NoError(t, err)
				cancel()
				select {
				case <-exited:
					t.Fatal("dial context stopped connected helper")
				default:
				}
				require.NoError(t, conn.Close())
			} else {
				require.ErrorIs(t, err, context.Canceled)
				require.Nil(t, conn)
			}
			select {
			case <-detached:
			default:
				t.Fatal("service still attached")
			}
			select {
			case <-exited:
			default:
				t.Fatal("helper still running")
			}
		})
	}
}

// A legacy client only implements ForwardAgent. It can wait for the first
// request or send a greeting immediately. Neither is a dial acknowledgement.
type legacySocketProvider struct {
	sshforward.UnimplementedSSHServer
	serverFirst bool
}

func (p *legacySocketProvider) ForwardAgent(stream sshforward.SSH_ForwardAgentServer) error {
	if p.serverFirst {
		return stream.Send(&sshforward.BytesMessage{Data: []byte("hello")})
	}
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	return stream.Send(msg)
}

func TestSocketConnectLegacyClient(t *testing.T) {
	for _, tc := range []struct {
		name               string
		serverFirst, proxy bool
	}{
		{"client first", false, false},
		{"server first", true, false},
		{"proxy, client first", false, true},
		{"proxy, server first", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := newTestAttachableConn(t, func(server *grpc.Server) {
				sshforward.RegisterSSHServer(server, &legacySocketProvider{serverFirst: tc.serverFirst})
			})
			if tc.proxy {
				proxy := engineclient.NewSocketSessionProxy(sshforward.NewSSHClient(source))
				source = newTestAttachableConn(t, proxy.Register)
			}
			ctx, _ := newSessionResourceFallbackTestContext(t, map[string]*grpc.ClientConn{"source": source})
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()

			socket := &Socket{URLVal: "tcp://localhost:5432", SourceClientID: "source"}
			conn, err := socket.Connect(ctx)
			require.NoError(t, err)
			defer conn.Close()
			if !tc.serverFirst {
				_, err = io.WriteString(conn, "hello")
				require.NoError(t, err)
			}
			got := make([]byte, 5)
			_, err = io.ReadFull(conn, got)
			require.NoError(t, err)
			require.Equal(t, "hello", string(got))
		})
	}
}
