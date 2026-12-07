package mac

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMachineCapacityCountsWaitersAcrossClients(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Mac capacity uses Unix file locks")
	}
	private := t.TempDir()
	t.Setenv("HOME", private)
	t.Setenv("XDG_CACHE_HOME", private)
	cache, err := os.UserCacheDir()
	require.NoError(t, err)
	dir := filepath.Join(cache, "dagger", waiterDirectory)
	count := func(want int32) {
		t.Helper()
		got, err := countCapacityWaiters(dir)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	count(0)
	_, err = os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
	first, err := registerCapacityWaiter(t.Context())
	require.NoError(t, err)
	defer first.Close()
	second, err := registerCapacityWaiter(t.Context())
	require.NoError(t, err)
	defer second.Close()
	count(2)
	require.NoError(t, first.Close())
	count(1)
	require.NoError(t, second.Close())
	count(0)
	ctx, cancel := context.WithCancel(t.Context())
	_, err = acquireMacWhenAvailable(ctx, func(context.Context) (*guest, error) {
		return nil, &macCapacityError{err: errors.New("test capacity limit")}
	}, func(context.Context) bool {
		count(1)
		cancel()
		return false
	}, nil)
	require.ErrorIs(t, err, context.Canceled)
	count(0)
}

func TestMachineCapacityObservations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a Unix shell")
	}
	bin, state := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("XDG_CONFIG_HOME", "")
	seen, warnings := observeRunningMacs(t.Context(), state, nil)
	require.EqualValues(t, -1, seen)
	require.Empty(t, warnings)
	stub := `#!/bin/sh
if [ -n "$XDG_CONFIG_HOME" ]; then
	echo '[{"name":"a","os":"macOS","status":"running"},{"name":"disk","os":"macOS","status":"stopped"}]'
else
	echo '[{"name":"a","os":"macOS","status":"running"},{"name":"external","os":"macOS","status":"running"},{"name":"other","os":"linux","status":"running"}]'
fi
`
	managedBin := filepath.Join(state, "home", "runtimes", "lume", "0.7.0", "lume")
	require.NoError(t, os.MkdirAll(filepath.Dir(managedBin), 0700))
	require.NoError(t, os.WriteFile(managedBin, []byte(stub), 0700))
	seen, warnings = observeRunningMacs(t.Context(), state, nil)
	require.EqualValues(t, 2, seen)
	require.Empty(t, warnings)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "lume"), []byte("#!/bin/sh\nexit 1\n"), 0700))
	seen, warnings = observeRunningMacs(t.Context(), state, nil)
	require.EqualValues(t, 1, seen)
	require.Len(t, warnings, 1)
}
