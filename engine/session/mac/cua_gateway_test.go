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
	"strconv"
	"strings"
	"syscall"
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

func TestCUAGatewayStopsWithItsVM(t *testing.T) {
	for _, event := range []string{"delete VM", "replace boot directory", "cancel"} {
		t.Run(event, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			root := t.TempDir()
			vm, run := filepath.Join(root, "vm"), filepath.Join(root, "boot")
			require.NoError(t, os.Mkdir(vm, 0700))
			require.NoError(t, os.Mkdir(run, 0700))
			config := filepath.Join(vm, "netgw.json")
			data := fmt.Sprintf(`{"listen":{"vfkit":"unixgram://%s/net.sock"},"forwards":[{"host":"127.0.0.1:1122","guest":"172.16.0.2:22"}]}`, run)
			require.NoError(t, os.WriteFile(config, []byte(data), 0600))
			binary := filepath.Join(root, "cua-netgw")
			require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' \"$$\" > netgw.pid\nexec /bin/sleep 300\n"), 0700))
			finished := make(chan error, 1)
			go func() { finished <- RunCUAGateway(ctx, config, binary) }()
			var child int
			require.Eventually(t, func() bool {
				data, err := os.ReadFile(filepath.Join(vm, "netgw.pid"))
				if err != nil {
					return false
				}
				child, err = strconv.Atoi(strings.TrimSpace(string(data)))
				return err == nil && child > 1
			}, 5*time.Second, 10*time.Millisecond)
			require.NoError(t, syscall.Kill(child, 0))
			switch event {
			case "delete VM":
				require.NoError(t, os.RemoveAll(vm))
			case "replace boot directory":
				require.NoError(t, os.Rename(run, run+"-original"))
				require.NoError(t, os.Mkdir(run, 0700))
			case "cancel":
				cancel()
			}
			select {
			case err := <-finished:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("gateway did not exit after its VM stopped using it")
			}
			require.ErrorIs(t, syscall.Kill(child, 0), syscall.ESRCH)
		})
	}
}

func TestRefreshCurrentCUAGatewaySkipsInstall(t *testing.T) {
	state := t.TempDir()
	dir := filepath.Join(state, "gateway", gatewayBinaryHash)
	require.NoError(t, os.MkdirAll(dir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dagger-netgw"), []byte(cuaGatewayLauncher(dir)), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, gatewayAdapter), nil, 0700))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, refreshCUAGateway(ctx, state))
}
