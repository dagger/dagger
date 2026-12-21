//go:build unix

package mac

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestCuaActionRestoreWaitsForSSHBeforeRotatingKey(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "mac-restore-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	const name = "dagger-test"
	keyDir := filepath.Join(dir, name)
	require.NoError(t, os.Mkdir(keyDir, 0700))
	source := filepath.Join(dir, "checkpoint")
	oldKey, hostKey := writeTestCuaCredentials(t, source)
	vmDir := filepath.Join(dir, "home", "vmm", "lume", name)
	require.NoError(t, os.MkdirAll(vmDir, 0700))
	config := fmt.Sprintf(`{"listen":{"vfkit":"unixgram://%s/net.sock"}}`, dir)
	require.NoError(t, os.WriteFile(filepath.Join(vmDir, "netgw.json"), []byte(config), 0600))
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "ssh.sock"), Net: "unix"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	require.NoError(t, listener.SetDeadline(deadline))
	acceptGateway := func(reply string) net.Conn {
		t.Helper()
		conn, err := listener.AcceptUnix()
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(deadline))
		const request = "CUATREE 1 198.19.0.1 22\n"
		header := make([]byte, len(request))
		_, err = io.ReadFull(conn, header)
		require.NoError(t, err)
		require.Equal(t, request, string(header))
		_, err = io.WriteString(conn, reply)
		require.NoError(t, err)
		return conn
	}
	acceptSSH := func(key ssh.PublicKey) <-chan ssh.NewChannel {
		t.Helper()
		server := &ssh.ServerConfig{PublicKeyCallback: func(info ssh.ConnMetadata, offered ssh.PublicKey) (*ssh.Permissions, error) {
			if info.User() != cuaGuestUser || ssh.FingerprintSHA256(offered) != ssh.FingerprintSHA256(key) {
				return nil, errors.New("unexpected SSH identity")
			}
			return nil, nil
		}}
		server.AddHostKey(hostKey)
		conn, channels, requests, err := ssh.NewServerConn(acceptGateway("OK\n"), server)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		go ssh.DiscardRequests(requests)
		return channels
	}

	finished := make(chan error, 1)
	go func() { finished <- rotateCuaActionIdentity(ctx, dir, name, source) }()

	// The gateway cannot reach SSH on the first attempt.
	require.NoError(t, acceptGateway("NO\n").Close())
	channels := acceptSSH(oldKey.PublicKey())
	session := <-channels
	require.NotNil(t, session)
	require.Equal(t, "session", session.ChannelType())
	channel, requests, err := session.Accept()
	require.NoError(t, err)
	request := <-requests
	require.NotNil(t, request)
	require.Equal(t, "exec", request.Type)
	var exec struct{ Command string }
	require.NoError(t, ssh.Unmarshal(request.Payload, &exec))
	require.Contains(t, exec.Command, `"$HOME/.ssh/authorized_keys"`)
	require.NoError(t, request.Reply(true, nil))
	data, err := io.ReadAll(channel)
	require.NoError(t, err)
	newKey, _, _, rest, err := ssh.ParseAuthorizedKey(data)
	require.Empty(t, rest)
	require.NoError(t, err)
	require.NotEqual(t, ssh.FingerprintSHA256(oldKey.PublicKey()), ssh.FingerprintSHA256(newKey))
	_, err = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{0}))
	require.NoError(t, err)
	require.NoError(t, channel.Close())

	acceptSSH(newKey)
	require.NoError(t, <-finished)
	require.Nil(t, <-channels, "the inherited SSH connection must run only one command")
	stored, err := readCuaActionCredentials(keyDir)
	require.NoError(t, err)
	require.Equal(t, ssh.FingerprintSHA256(newKey), ssh.FingerprintSHA256(stored.signer.PublicKey()))
	saved, err := readCuaActionCredentials(source)
	require.NoError(t, err)
	require.Equal(t, ssh.FingerprintSHA256(oldKey.PublicKey()), ssh.FingerprintSHA256(saved.signer.PublicKey()))
}
