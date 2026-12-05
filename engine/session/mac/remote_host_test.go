package mac

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

func TestRemoteVMHostTransport(t *testing.T) {
	if os.Getenv("TEST_DAGGER_MAC_PROVIDER_CHILD") == "1" {
		if err := ServeVMHost(context.Background(), "test-vm-host", os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if runtime.GOOS == "windows" {
		t.Skip("SSH VM host test uses a Unix process")
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(`[[machines]]
os="macos"
arch="arm64"
provider="lume"
image="test-base"
user="builder"
macOSVersion="15.3.1"
macOSBuild="24D70"
revision="test"
`), 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ssh, err := grpc.NewClient("passthrough:///stdio", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
		child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRemoteVMHostTransport$")
		child.Env = append(os.Environ(), "TEST_DAGGER_MAC_PROVIDER_CHILD=1", "DAGGER_CONFIG="+path)
		child.Stderr = os.Stderr
		return startProviderSSH(child)
	}))
	require.NoError(t, err)
	defer ssh.Close()
	proxy := &remoteVMHost{conn: ssh, machines: NewMachinesClient(ssh), interactive: NewInteractiveClient(ssh)}
	lis := bufconn.Listen(1 << 20)
	front := grpc.NewServer()
	proxy.Register(front)
	go front.Serve(lis)
	defer front.Stop()
	client, err := grpc.NewClient("passthrough:///front", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	require.NoError(t, err)
	defer client.Close()
	machines := NewMachinesClient(client)
	result, err := machines.Resolve(ctx, &Requirements{Arch: "arm64"})
	require.NoError(t, err)
	require.Equal(t, "24D70", result.MacosBuild)
	require.NotEmpty(t, result.Id)
	// This stream fails in the allocator before opening a guest socket. The status
	// must return over both hops even if the caller has already closed its upload.
	connect, err := machines.Connect(metadata.AppendToOutgoingContext(ctx, "dagger-mac-lease", "missing"))
	require.NoError(t, err)
	require.NoError(t, connect.CloseSend())
	_, err = connect.Recv()
	require.ErrorContains(t, err, "unknown or released Mac lease")
	require.False(t, errors.Is(err, io.EOF))
}

func TestRemoteVMHostHeadersAndTarget(t *testing.T) {
	md := macForwardHeaders(metadata.Pairs("dagger-mac-lease", "id", "authorization", "secret", desktopSSHPass, "private", "traceparent", "trace"))
	require.Equal(t, metadata.Pairs("dagger-mac-lease", "id", "traceparent", "trace"), md)
	for _, invalid := range []string{"-Fconfig", "user@host command", "host\nother", "ssh://user@host"} {
		_, err := sshVMHostCommand(t.Context(), invalid, "dagger", "internal-mac-provider")
		require.Error(t, err)
	}
}
