package engineutil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/dagger/dagger/internal/buildkit/executor"
	resourcestypes "github.com/dagger/dagger/internal/buildkit/executor/resources/types"
	"github.com/dagger/dagger/internal/buildkit/solver/pb"
	bknetwork "github.com/dagger/dagger/internal/buildkit/util/network"
	"github.com/dagger/dagger/util/cleanups"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Exercise the real OCI spec generator, including containerd's default path.
// This is the boundary runc uses to place withExec and service processes; it
// must not inherit the engine's /engine cgroup as its default parent.
func TestGenerateBaseSpecCgroupParent(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		defaultParent string
		execParent    string
		want          string
	}{
		{name: "default", want: "/exec/exec-id"},
		{name: "explicit root", defaultParent: "/", want: "/exec/exec-id"},
		{name: "configured parent", defaultParent: "/workloads", want: "/workloads/exec/exec-id"},
		{name: "relative parent", defaultParent: "workloads", want: "/workloads/exec/exec-id"},
		{name: "exec overrides configured parent", defaultParent: "/workloads", execParent: "/other", want: "/other/exec/exec-id"},
		{name: "systemd parent", defaultParent: "workloads.slice:dagger:", want: "workloads.slice:dagger:exec-id"},
		{name: "explicit engine descendant", defaultParent: "/engine", want: "/engine/exec/exec-id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &Client{Opts: &Opts{DefaultCgroupParent: tc.defaultParent}}
			state := &execState{
				id: "exec-id",
				procInfo: &executor.ProcessInfo{Meta: executor.Meta{
					Args:         []string{"sh"},
					Cwd:          "/",
					CgroupParent: tc.execParent,
				}},
				networkNamespace: &noopNetworkNamespace{},
				cleanups:         &cleanups.Cleanups{},
			}
			t.Cleanup(func() { require.NoError(t, state.cleanups.Run()) })

			require.NoError(t, client.generateBaseSpec(t.Context(), state))
			require.Equal(t, tc.want, state.resourceCgroupPath)
			if tc.name == "systemd parent" {
				require.Equal(t, tc.want, state.spec.Linux.CgroupsPath)
			} else {
				require.Equal(t, tc.want+"/container", state.spec.Linux.CgroupsPath)
			}
		})
	}
}

func TestConsumeRecursiveReadOnlyOption(t *testing.T) {
	t.Parallel()

	input := mount.Mount{Type: "bind", Source: "/source", Options: []string{"rbind", "rro", "nosuid"}}
	got, recursive := consumeRecursiveReadOnlyOption(input)
	require.True(t, recursive)
	require.Equal(t, []string{"rbind", "nosuid"}, got.Options)
	// The original is retained for diagnostics and other consumers.
	require.Equal(t, []string{"rbind", "rro", "nosuid"}, input.Options)

	got, recursive = consumeRecursiveReadOnlyOption(mount.Mount{Options: []string{"rbind", "ro"}})
	require.False(t, recursive)
	require.Equal(t, []string{"rbind", "ro"}, got.Options)
}

func TestSetupNetworkUsesPoolForDefaultHostname(t *testing.T) {
	provider := &recordingNetworkProvider{}
	client := &Client{
		Opts: &Opts{
			ExecutorRoot: t.TempDir(),
			NetworkProviders: map[pb.NetMode]bknetwork.Provider{
				pb.NetMode_UNSET: provider,
			},
		},
	}
	state := &execState{
		procInfo: &executor.ProcessInfo{
			Meta: executor.Meta{
				NetMode: pb.NetMode_UNSET,
			},
		},
		cleanups: &cleanups.Cleanups{},
	}
	t.Cleanup(func() {
		require.NoError(t, state.cleanups.Run())
	})

	require.NoError(t, client.setupNetwork(context.Background(), state))
	require.Equal(t, defaultHostname, state.procInfo.Meta.Hostname)
	require.Equal(t, []string{""}, provider.hostnames)
}

func TestSetupNetworkPassesCustomHostnameToNetworkProvider(t *testing.T) {
	provider := &recordingNetworkProvider{}
	client := &Client{
		Opts: &Opts{
			ExecutorRoot: t.TempDir(),
			NetworkProviders: map[pb.NetMode]bknetwork.Provider{
				pb.NetMode_UNSET: provider,
			},
		},
	}
	state := &execState{
		procInfo: &executor.ProcessInfo{
			Meta: executor.Meta{
				NetMode:  pb.NetMode_UNSET,
				Hostname: "custom",
			},
		},
		cleanups: &cleanups.Cleanups{},
	}
	t.Cleanup(func() {
		require.NoError(t, state.cleanups.Run())
	})

	require.NoError(t, client.setupNetwork(context.Background(), state))
	require.Equal(t, "custom", state.procInfo.Meta.Hostname)
	require.Equal(t, []string{"custom"}, provider.hostnames)
}

func TestSetupNetworkKeepsInsecureExecsOutOfPool(t *testing.T) {
	provider := &recordingNetworkProvider{}
	client := &Client{
		Opts: &Opts{
			ExecutorRoot: t.TempDir(),
			NetworkProviders: map[pb.NetMode]bknetwork.Provider{
				pb.NetMode_UNSET: provider,
			},
		},
	}
	state := &execState{
		procInfo: &executor.ProcessInfo{
			Meta: executor.Meta{
				NetMode:      pb.NetMode_UNSET,
				SecurityMode: pb.SecurityMode_INSECURE,
			},
		},
		cleanups: &cleanups.Cleanups{},
	}
	t.Cleanup(func() {
		require.NoError(t, state.cleanups.Run())
	})

	require.NoError(t, client.setupNetwork(context.Background(), state))
	require.NotEmpty(t, state.procInfo.Meta.Hostname)
	require.NotEqual(t, defaultHostname, state.procInfo.Meta.Hostname)
	require.Equal(t, []string{state.procInfo.Meta.Hostname}, provider.hostnames)
}

func TestSetupNetworkHostAliasesForExitedService(t *testing.T) {
	// "dagger-exited-service.invalid" never resolves (RFC 2606), standing in for
	// a bound service that has already exited and left DNS.
	setup := func(t *testing.T, skipUnresolvable bool) (*execState, error) {
		client := &Client{
			Opts: &Opts{
				ExecutorRoot: t.TempDir(),
				NetworkProviders: map[pb.NetMode]bknetwork.Provider{
					pb.NetMode_UNSET: &recordingNetworkProvider{},
				},
			},
		}
		state := &execState{
			procInfo: &executor.ProcessInfo{
				Meta: executor.Meta{
					NetMode: pb.NetMode_UNSET,
				},
			},
			execMD: &ExecutionMetadata{
				HostAliases: map[string][]string{
					"dagger-exited-service.invalid": {"dep"},
				},
				SkipUnresolvableHostAliases: skipUnresolvable,
			},
			sessionID: "test-session",
			cleanups:  &cleanups.Cleanups{},
		}
		t.Cleanup(func() {
			require.NoError(t, state.cleanups.Run())
		})
		return state, client.setupNetwork(context.Background(), state)
	}

	t.Run("fails by default", func(t *testing.T) {
		_, err := setup(t, false)
		require.ErrorContains(t, err, "lookup dagger-exited-service.invalid for hosts file")
	})

	t.Run("skipped for interactive execs", func(t *testing.T) {
		state, err := setup(t, true)
		require.NoError(t, err)
		hosts, err := os.ReadFile(state.hostsFilePath)
		require.NoError(t, err)
		require.NotRegexp(t, `\sdep\n`, string(hosts))
	})
}

type recordingNetworkProvider struct {
	hostnames []string
}

var _ bknetwork.Provider = (*recordingNetworkProvider)(nil)

func (p *recordingNetworkProvider) New(_ context.Context, hostname string) (bknetwork.Namespace, error) {
	p.hostnames = append(p.hostnames, hostname)
	return &noopNetworkNamespace{}, nil
}

func (p *recordingNetworkProvider) Close() error {
	return nil
}

type noopNetworkNamespace struct{}

var _ bknetwork.Namespace = (*noopNetworkNamespace)(nil)

func (ns *noopNetworkNamespace) Close() error {
	return nil
}

func (ns *noopNetworkNamespace) Set(*specs.Spec) error {
	return nil
}

func (ns *noopNetworkNamespace) Sample() (*resourcestypes.NetworkSample, error) {
	return nil, nil
}

// A recursive bind in a container rootfs must be detached without reading the
// mount table: with many containers running that read is slow and holds the
// kernel's mount lock, which made cleanup of 1000 parallel execs take seconds
// each. The full-table walk stays as the fallback when detaching fails.
func TestUnmountFromRootfs(t *testing.T) {
	t.Parallel()

	const dst = "/rootfs/etc/hosts"
	type call struct {
		op    string
		flags int
	}
	detachErr := errors.New("detach failed")
	for _, tc := range []struct {
		name      string
		recursive bool
		detachErr error
		want      []call
	}{
		{name: "bind", want: []call{{"unmount", 0}}},
		{name: "rbind detaches", recursive: true, want: []call{{"syscall", unix.MNT_DETACH}}},
		{name: "rbind falls back", recursive: true, detachErr: detachErr, want: []call{{"syscall", unix.MNT_DETACH}, {"recursive", 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls []call
			record := func(op string, err error) func(string, int) error {
				return func(target string, flags int) error {
					require.Equal(t, dst, target)
					calls = append(calls, call{op, flags})
					return err
				}
			}
			ops := rootfsUnmountOps{
				unmount:          record("unmount", nil),
				unmountRecursive: record("recursive", nil),
				unmountSyscall:   record("syscall", tc.detachErr),
			}
			require.NoError(t, unmountFromRootfs(ops, dst, tc.recursive))
			require.Equal(t, tc.want, calls)
		})
	}
}

// A rootfs still busy after the unmount retries is detached rather than
// failing the exec; any other unmount failure is still reported.
func TestUnmountRootfs(t *testing.T) {
	t.Parallel()

	const rootfs = "/tmp/rootfs1"
	type call struct {
		op    string
		flags int
	}
	busy := fmt.Errorf("failed to unmount target %s: %w", rootfs, unix.EBUSY)
	for _, tc := range []struct {
		name       string
		unmountErr error
		detachErr  error
		want       []call
		wantErr    []error
	}{
		{name: "unmounts", want: []call{{"unmount", 0}}},
		{name: "busy detaches", unmountErr: busy, want: []call{{"unmount", 0}, {"syscall", unix.MNT_DETACH}}},
		{name: "busy and detach fails", unmountErr: busy, detachErr: unix.EPERM, want: []call{{"unmount", 0}, {"syscall", unix.MNT_DETACH}}, wantErr: []error{unix.EBUSY, unix.EPERM}},
		{name: "other error is reported", unmountErr: unix.EPERM, want: []call{{"unmount", 0}}, wantErr: []error{unix.EPERM}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls []call
			record := func(op string, err error) func(string, int) error {
				return func(target string, flags int) error {
					require.Equal(t, rootfs, target)
					calls = append(calls, call{op, flags})
					return err
				}
			}
			ops := rootfsUnmountOps{
				unmount:          record("unmount", tc.unmountErr),
				unmountRecursive: record("recursive", nil),
				unmountSyscall:   record("syscall", tc.detachErr),
			}
			err := unmountRootfs(t.Context(), ops, "exec-id", rootfs)
			if len(tc.wantErr) == 0 {
				require.NoError(t, err)
			}
			for _, want := range tc.wantErr {
				require.ErrorIs(t, err, want)
			}
			require.Equal(t, tc.want, calls)
		})
	}
}

// The temp dir behind a mount target must not be removed recursively: if the
// unmount cleanup failed, the mount is still live and a recursive remove
// would delete its contents through the mount point.
func TestRemoveMountTempDir(t *testing.T) {
	t.Parallel()

	t.Run("empty dir is removed", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, removeMountTempDir(dir))
		_, err := os.Stat(dir)
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("non-empty dir survives", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		sentinel := filepath.Join(dir, "sentinel")
		require.NoError(t, os.WriteFile(sentinel, []byte("x"), 0o644))
		require.Error(t, removeMountTempDir(dir))
		require.FileExists(t, sentinel)
	})
}

// setupRootfs registers the temp-dir removal before the unmount, so Run
// executes the unmount first; a failed unmount must not be followed by a
// recursive delete through the still-mounted rootfs.
func TestRootfsCleanupAfterFailedUnmount(t *testing.T) {
	t.Parallel()

	rootfsPath := t.TempDir()
	sentinel := filepath.Join(rootfsPath, "still-mounted")
	require.NoError(t, os.WriteFile(sentinel, []byte("x"), 0o644))

	var c cleanups.Cleanups
	// same registration order as setupRootfs
	c.Add("remove rootfs temp dir", func() error { return removeMountTempDir(rootfsPath) })
	c.Add("unmount rootfs", func() error { return unix.EBUSY })

	err := c.Run()
	require.ErrorIs(t, err, unix.EBUSY)
	require.FileExists(t, sentinel)
	require.DirExists(t, rootfsPath)
}

func TestSetProxyEnvsSystemEnv(t *testing.T) {
	t.Setenv("_DAGGER_ENGINE_SYSTEMENV_GOPROXY", "https://goproxy.example.com")
	t.Setenv("_DAGGER_ENGINE_SYSTEMENV_UV_DEFAULT_INDEX", "https://pypi.example.com/simple")
	t.Setenv("_DAGGER_ENGINE_SYSTEMENV_PIP_INDEX_URL", "https://pypi.example.com/simple")
	t.Setenv("_DAGGER_ENGINE_SYSTEMENV_", "ignored")

	// passed to every exec, with or without exec metadata, unless the
	// container sets the variable itself
	state := &execState{
		spec:       &specs.Spec{Process: &specs.Process{}},
		origEnvMap: map[string]string{"UV_DEFAULT_INDEX": "https://own.example.com/simple"},
	}
	require.NoError(t, (&Client{}).setProxyEnvs(context.Background(), state))
	require.Contains(t, state.spec.Process.Env, "GOPROXY=https://goproxy.example.com")
	require.Contains(t, state.spec.Process.Env, "PIP_INDEX_URL=https://pypi.example.com/simple")
	for _, kv := range state.spec.Process.Env {
		require.NotContains(t, kv, "UV_DEFAULT_INDEX=")
		require.NotContains(t, kv, "ignored")
	}
}
