//go:build unix

package mac

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const sharedGatewayHelperEnv = "DAGGER_TEST_SHARED_GATEWAY_HELPER"

func TestMain(m *testing.M) {
	// Live provider tests install their own executable as the Cua gateway adapter.
	if len(os.Args) == 4 && os.Args[1] == "internal-cua-gateway" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err := RunCUAGateway(ctx, os.Args[2], os.Args[3])
		stop()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if filepath.Base(os.Args[0]) == "cua-netgw" && os.Getenv(sharedGatewayHelperEnv) == "1" {
		// The cleanup code inspects the real process arguments, but the
		// helper never opens a socket or starts a gateway.
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestCloseSharedLumeGatewayRequiresMatchingConfig(t *testing.T) {
	testBin, err := os.Executable()
	require.NoError(t, err)
	root := t.TempDir()
	bin := filepath.Join(root, "cua-netgw")
	require.NoError(t, os.Symlink(testBin, bin))
	vm := lumeSharedPrefix + rand.Text()
	dir := sharedGatewayDir(vm)
	require.NotEmpty(t, dir)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := func(config string) (int, <-chan struct{}) {
		t.Helper()
		cmd := exec.CommandContext(ctx, bin, "-config", config)
		cmd.Env = append(os.Environ(), sharedGatewayHelperEnv+"=1")
		require.NoError(t, cmd.Start())
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			<-done
		})
		return cmd.Process.Pid, done
	}
	owned, stopped := start(filepath.Join(dir, "gateway.json"))
	unrelated, otherStopped := start(filepath.Join(root, "other.json"))
	writeOwner := func(pid int) {
		t.Helper()
		require.NoError(t, os.Mkdir(dir, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "owner"), []byte(strconv.Itoa(pid)), 0600))
	}

	writeOwner(unrelated)
	require.NoError(t, closeSharedGateway(ctx, vm))
	require.NoDirExists(t, dir)
	select {
	case <-otherStopped:
		t.Fatal("cleanup stopped a process with a different gateway config")
	default:
	}

	writeOwner(owned)
	require.NoError(t, closeSharedGateway(ctx, vm))
	require.NoDirExists(t, dir)
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("cleanup did not stop the matching gateway process")
	}
}
