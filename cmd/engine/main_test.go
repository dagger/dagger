package main

import (
	"net"
	"os"
	"runtime"
	"testing"

	bkconfig "github.com/dagger/dagger/internal/buildkit/cmd/buildkitd/config"
	"github.com/dagger/dagger/network"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
)

func TestParallelismFlag(t *testing.T) {
	t.Parallel()
	app := cli.NewApp()
	addFlags(app)

	cfg := &bkconfig.Config{}
	app.Action = func(c *cli.Context) error {
		err := applyMainFlags(c, cfg)
		if err != nil {
			return err
		}
		return nil
	}

	t.Run("default", func(t *testing.T) {
		err := app.Run([]string{"buildkitd"})
		require.NoError(t, err)
		require.Equal(t, 0, cfg.Workers.OCI.MaxParallelism)
	})
	t.Run("int", func(t *testing.T) {
		err := app.Run([]string{"buildkitd", "--oci-max-parallelism", "5"})
		require.NoError(t, err)
		require.Equal(t, 5, cfg.Workers.OCI.MaxParallelism)
	})
	t.Run("num-cpu", func(t *testing.T) {
		err := app.Run([]string{"buildkitd", "--oci-max-parallelism", "num-cpu"})
		require.NoError(t, err)
		require.Equal(t, runtime.NumCPU(), cfg.Workers.OCI.MaxParallelism)
	})
	t.Run("invalid", func(t *testing.T) {
		err := app.Run([]string{"buildkitd", "--oci-max-parallelism", "foo"})
		require.Error(t, err)
	})
}

func TestEngineNameLabel(t *testing.T) {
	app := cli.NewApp()
	addFlags(app)

	t.Run("default to hostname", func(t *testing.T) {
		enableRunc := true
		cfg := &bkconfig.Config{}
		cfg.Root = t.TempDir()
		cfg.Workers.OCI.Enabled = &enableRunc
		cfg.Workers.OCI.Binary = "/proc/self/exe"
		app.Action = func(c *cli.Context) error {
			err := applyMainFlags(c, cfg)
			if err != nil {
				return err
			}
			hostname, err := os.Hostname()
			if err != nil {
				return err
			}
			require.Equal(t, hostname, engineName)
			return nil
		}

		err := app.Run([]string{"buildkitd"})
		require.NoError(t, err)
	})
}

func TestContainerNetworkCIDR(t *testing.T) {
	t.Parallel()
	attached := func(addrs ...string) []network.Subnet {
		var subnets []network.Subnet
		for _, a := range addrs {
			ip, ipNet, err := net.ParseCIDR(a)
			require.NoError(t, err)
			ipNet.IP = ip
			subnets = append(subnets, network.Subnet{Interface: "eth0", Addr: ipNet})
		}
		return subnets
	}
	for _, tc := range []struct {
		name     string
		cidr     string
		set      bool
		attached []network.Subnet
		want     string
	}{
		{"default, free", network.DefaultCIDR, false, attached("172.17.0.2/16"), network.DefaultCIDR},
		{"default, overlapping, moves", network.DefaultCIDR, false, attached("10.87.0.3/16"), "10.88.0.0/16"},
		{"default, every range in its block overlapping, kept", network.DefaultCIDR, false, attached("10.1.2.3/8"), network.DefaultCIDR},
		{"set, overlapping, kept", network.DefaultCIDR, true, attached("10.87.0.3/16"), network.DefaultCIDR},
		{"not checked", network.DefaultCIDR, false, nil, network.DefaultCIDR},
	} {
		got := containerNetworkCIDR(t.Context(), tc.cidr, tc.set, tc.attached)
		require.Equal(t, tc.want, got, tc.name)
	}
}
