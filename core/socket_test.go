package core

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	engineclient "github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/distconsts"
	"github.com/dagger/dagger/internal/buildkit/session/sshforward"
	daggerotel "github.com/dagger/otel-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"google.golang.org/grpc"
	"gotest.tools/v3/assert"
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

// testAgentSSHServer serves an SSH agent to the engine, as a client's
// session attachables do.
type testAgentSSHServer struct {
	sshforward.UnimplementedSSHServer
	agent agent.Agent
}

func (srv *testAgentSSHServer) ForwardAgent(stream sshforward.SSH_ForwardAgentServer) error {
	engineSide, agentSide := net.Pipe()
	go agent.ServeAgent(srv.agent, agentSide)
	return sshforward.Copy(stream.Context(), engineSide, stream, nil)
}

// The time limit on listing an SSH agent's identities is for the agent to
// answer. The engine's own setup before it asks, which a loaded engine can
// stall, doesn't count against it.
func TestAgentFingerprintsOutlastStalledSetup(t *testing.T) {
	t.Parallel()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	assert.NilError(t, err)
	keyring := agent.NewKeyring()
	assert.NilError(t, keyring.Add(agent.AddedKey{PrivateKey: key}))
	pub, err := ssh.NewPublicKey(key.Public())
	assert.NilError(t, err)

	conn := newTestAttachableConn(t, func(server *grpc.Server) {
		sshforward.RegisterSSHServer(server, &testAgentSSHServer{agent: keyring})
	})
	ctx, _ := newSessionResourceFallbackTestContext(t, map[string]*grpc.ClientConn{
		"agent-client": conn,
	})

	// A metrics collection holds its meter provider while its callbacks run,
	// so the first instrument that mounting the agent creates waits for it.
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	collecting := make(chan struct{})
	release := make(chan struct{})
	_, err = provider.Meter("stall").Int64ObservableGauge("stall", metric.WithInt64Callback(
		func(context.Context, metric.Int64Observer) error {
			close(collecting)
			<-release
			return nil
		},
	))
	assert.NilError(t, err)
	go reader.Collect(context.Background(), &metricdata.ResourceMetrics{})
	<-collecting
	time.AfterFunc(sshAgentIdentityTimeout+time.Second, func() { close(release) })
	ctx = daggerotel.WithMeterProvider(ctx, provider)

	socket := &Socket{
		Kind:           SocketKindUnixOpaque,
		URLVal:         "unix:///run/agent.sock",
		SourceClientID: "agent-client",
	}
	fingerprints, err := socket.AgentFingerprints(ctx)
	assert.NilError(t, err)
	assert.DeepEqual(t, fingerprints, []string{ssh.FingerprintSHA256(pub)})
}

// silentSSHServer forwards to an agent that never answers.
type silentSSHServer struct {
	sshforward.UnimplementedSSHServer
}

func (*silentSSHServer) ForwardAgent(stream sshforward.SSH_ForwardAgentServer) error {
	<-stream.Context().Done()
	return nil
}

// An agent that never answers fails the lookup once its time is up, rather
// than holding up module loading.
func TestAgentFingerprintsGiveUpOnSilentAgent(t *testing.T) {
	t.Parallel()
	conn := newTestAttachableConn(t, func(server *grpc.Server) {
		sshforward.RegisterSSHServer(server, &silentSSHServer{})
	})
	ctx, _ := newSessionResourceFallbackTestContext(t, map[string]*grpc.ClientConn{
		"agent-client": conn,
	})
	socket := &Socket{
		Kind:           SocketKindUnixOpaque,
		URLVal:         "unix:///run/agent.sock",
		SourceClientID: "agent-client",
	}
	ctx, cancel := context.WithTimeout(ctx, 3*sshAgentIdentityTimeout)
	defer cancel()
	_, err := socket.AgentFingerprints(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "failed to list SSH agent identities")
	assert.NilError(t, ctx.Err(), "the lookup's own time limit ended it")
}
