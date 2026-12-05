//go:build unix

package mac

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCUAGatewayKeepsGuestSSHPrivate(t *testing.T) {
	// A short path also works with the smaller Darwin Unix socket limit.
	sockets, err := os.MkdirTemp("/tmp", "mac-gw-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(sockets) })
	home := t.TempDir()
	vm := "dagger-test"
	dir := filepath.Join(home, "vmm", "lume", vm)
	require.NoError(t, os.MkdirAll(dir, 0700))
	cfgPath := filepath.Join(dir, "netgw.json")
	data := fmt.Sprintf(`{"listen":{"vfkit":"unixgram://%s/net.sock"},"forwards":[{"host":"127.0.0.1:1122","guest":"172.16.0.2:22"},{"host":"127.0.0.1:13211","guest":"172.16.0.2:3211"}],"rules":"original.json","tree":{"peers":"unrelated.json"}}`, sockets)
	require.NoError(t, os.WriteFile(cfgPath, []byte(data), 0600))
	require.NoError(t, ConfigureCUAGateway(cfgPath))
	actual, err := os.ReadFile(cfgPath + ".dagger")
	require.NoError(t, err)
	var config struct {
		Forwards []struct{ Host, Guest string }
		Rules    string
		Tree     map[string]string
	}
	require.NoError(t, json.Unmarshal(actual, &config))
	require.Len(t, config.Forwards, 1)
	require.Equal(t, "172.16.0.2:3211", config.Forwards[0].Guest)
	require.Equal(t, "original.json", config.Rules)
	require.Equal(t, "172.16.0.2", config.Tree["guest_ip"])
	require.Equal(t, filepath.Join(sockets, "ssh.sock"), config.Tree["ingress"])
	ln, err := net.Listen("unix", config.Tree["ingress"])
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	result := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			result <- err
			return
		}
		defer c.Close()
		want := "CUATREE 1 198.19.0.1 22\n"
		got := make([]byte, len(want))
		_, err = io.ReadFull(c, got)
		if err == nil && string(got) != want {
			err = fmt.Errorf("unexpected request %q", got)
		}
		if err == nil {
			_, err = io.WriteString(c, "OK\nSSH-2.0-test\r\n")
		}
		result <- err
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := dialCUAGuestSSH(ctx, home, vm)
	require.NoError(t, err)
	defer conn.Close()
	banner, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Equal(t, "SSH-2.0-test\r\n", string(banner))
	require.NoError(t, <-result)
	require.NoError(t, os.Chmod(sockets, 0755))
	require.ErrorContains(t, ConfigureCUAGateway(cfgPath), "private directory")
}
