package mac

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func actionPinTestHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	return home
}

func actionPinTestEnvironment(t *testing.T, host string, m machine, cacheOnly bool) (*Provider, *Environment) {
	t.Helper()
	dir := t.TempDir()
	p := newProvider(t.Context(), host, filepath.Join(dir, "missing.toml"), true, dir)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	env, err := p.environment(t.Context(), m, cacheOnly, true)
	require.NoError(t, err)
	return p, env
}

var actionPinTestCua = machine{
	OS: "macos", Provider: "cua", Arch: "arm64", Image: "test", Revision: "test", MacOSBuild: "test",
}

func TestMacActionStatePinIsScopedAndKeepsCheckpoint(t *testing.T) {
	home := actionPinTestHome(t)
	p, env := actionPinTestEnvironment(t, "host", actionPinTestCua, true)
	_, same := actionPinTestEnvironment(t, "host", actionPinTestCua, true)
	_, other := actionPinTestEnvironment(t, "other host", actionPinTestCua, true)
	require.NotEmpty(t, env.ActionStateScope)
	require.Equal(t, env.ActionStateScope, same.ActionStateScope)
	require.Equal(t, env.Id, other.Id)
	require.NotEqual(t, env.ActionStateScope, other.ActionStateScope)
	t.Setenv("HOME", filepath.Join(home, "other"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "other", "cache"))
	_, otherStore := actionPinTestEnvironment(t, "host", actionPinTestCua, true)
	require.NotEqual(t, env.ActionStateScope, otherStore.ActionStateScope)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))

	state := durableState{ID: durableVMNamePrefix + strings.Repeat("a", 26), Environment: env.Id, Ready: true}
	catalog := makeActionPinTestCheckpoint(t, state)
	ref := actionStateRef{catalog: catalog}
	_, _, err := p.lookup(env.Id, state.ID)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))

	request := &ActionStatePinRequest{Environment: env.Id, State: state.ID}
	var group errgroup.Group
	for range 8 {
		group.Go(func() error {
			_, err := p.PinActionState(t.Context(), request)
			return err
		})
	}
	require.NoError(t, group.Wait())
	require.Len(t, p.actionStatePins, 1)
	require.Nil(t, p.cua.host)
	collectorLock := ref.lock(state.ID)
	defer collectorLock.Close()
	locked, err := collectorLock.TryLock()
	require.NoError(t, err)
	require.False(t, locked)
	require.NoError(t, p.Close())
	locked, err = collectorLock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
}

func TestMacActionStateCatalogScopeIsAtomicAndChangesWithStore(t *testing.T) {
	actionPinTestHome(t)
	catalog, err := openActionStateCatalog("cua")
	require.NoError(t, err)
	var ids [8]string
	var group errgroup.Group
	for i := range ids {
		group.Go(func() error {
			id, err := catalog.actionStateStoreID()
			ids[i] = id
			return err
		})
	}
	require.NoError(t, group.Wait())
	for _, id := range ids[1:] {
		require.Equal(t, ids[0], id)
	}
	_, env := actionPinTestEnvironment(t, "host", actionPinTestCua, true)
	require.NoError(t, os.RemoveAll(string(catalog)))
	_, recreated := actionPinTestEnvironment(t, "host", actionPinTestCua, true)
	require.NotEmpty(t, env.ActionStateScope)
	require.NotEmpty(t, recreated.ActionStateScope)
	require.NotEqual(t, env.ActionStateScope, recreated.ActionStateScope)
}

func TestMacActionStatePinRejectsMissingCheckpointAndChecksRoot(t *testing.T) {
	actionPinTestHome(t)
	p, env := actionPinTestEnvironment(t, "host", actionPinTestCua, false)
	root := actionPinTestCua
	root.AllowRoot = true
	rootProvider, rootEnv := actionPinTestEnvironment(t, "host", root, false)
	require.False(t, env.RootAllowed)
	require.True(t, rootEnv.RootAllowed)
	_, err := p.PinActionState(t.Context(), &ActionStatePinRequest{Environment: env.Id, Root: true})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = rootProvider.PinActionState(t.Context(), &ActionStatePinRequest{Environment: rootEnv.Id, Root: true})
	require.NoError(t, err)

	state := durableState{ID: durableVMNamePrefix + strings.Repeat("b", 26), Environment: env.Id, Ready: true, RequiresRoot: true}
	catalog := makeActionPinTestCheckpoint(t, state)
	_, err = p.PinActionState(t.Context(), &ActionStatePinRequest{Environment: env.Id, State: state.ID})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, _, err = p.lookup(env.Id, state.ID)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = rootProvider.PinActionState(t.Context(), &ActionStatePinRequest{Environment: rootEnv.Id, State: state.ID})
	require.Equal(t, codes.NotFound, status.Code(err))

	state.Environment = rootEnv.Id
	require.NoError(t, catalog.write(state.ID, state))
	m, _, err := rootProvider.lookup(rootEnv.Id, state.ID)
	require.NoError(t, err)
	require.True(t, m.actionStateRoot)
	disk := filepath.Join(filepath.Dir(string(catalog)), "lume", state.ID, "disk.img")
	require.NoError(t, os.Remove(disk))
	_, err = rootProvider.PinActionState(t.Context(), &ActionStatePinRequest{Environment: rootEnv.Id, State: state.ID})
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Empty(t, rootProvider.actionStatePins)
	require.FileExists(t, catalog.path(state.ID))
	lock := (actionStateRef{catalog: catalog}).lock(state.ID)
	defer lock.Close()
	locked, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
}

func TestMacActionStatePinRejectsInvalidCuaCheckpoint(t *testing.T) {
	hostKey, _, err := generateCuaSSHKey()
	require.NoError(t, err)
	for _, tt := range []struct {
		name        string
		file        string
		data        string
		destination string
	}{
		{name: "malformed catalog record", file: "catalog", data: "{"},
		{name: "invalid VM name", file: "catalog", data: `{"ID":"invalid","Ready":true}`},
		{name: "malformed config", file: "config.json", data: "{"},
		{name: "empty config", file: "config.json", data: "{}"},
		{name: "invalid cpu count", file: "config.json", data: `{"os":"macOS","cpuCount":0}`},
		{name: "malformed host key", file: "known_hosts", data: "vm ssh-ed25519 invalid\n"},
		{name: "wrong host alias", file: "known_hosts", data: "other-vm " + string(ssh.MarshalAuthorizedKey(hostKey.PublicKey()))},
		{name: "malformed private key", file: "id_ed25519", data: "invalid\n"},
		{name: "wrong username", file: "username", data: "admin\n"},
		{name: "malformed password", file: "password", data: "invalid\n"},
		{name: "symlink password", file: "password", destination: "username"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			actionPinTestHome(t)
			p, env := actionPinTestEnvironment(t, "host", actionPinTestCua, true)
			state := durableState{ID: durableVMNamePrefix + strings.Repeat("a", 26), Environment: env.Id, Ready: true}
			catalog := makeActionPinTestCheckpoint(t, state)
			file := filepath.Join(string(catalog), state.ID, tt.file)
			switch tt.file {
			case "catalog":
				file = catalog.path(state.ID)
			case "config.json":
				file = filepath.Join(filepath.Dir(string(catalog)), "lume", state.ID, tt.file)
			}
			if tt.destination != "" {
				require.NoError(t, os.Remove(file))
				require.NoError(t, os.Symlink(tt.destination, file))
			} else {
				require.NoError(t, os.WriteFile(file, []byte(tt.data), 0600))
			}

			_, err := p.PinActionState(t.Context(), &ActionStatePinRequest{Environment: env.Id, State: state.ID})
			require.Equal(t, codes.NotFound, status.Code(err))
			require.Empty(t, p.actionStatePins)
			require.Nil(t, p.cua.host)
		})
	}
}

func TestMacActionStatePinReturnsCheckpointFilesystemError(t *testing.T) {
	actionPinTestHome(t)
	p, env := actionPinTestEnvironment(t, "host", actionPinTestCua, true)
	state := durableState{ID: durableVMNamePrefix + strings.Repeat("a", 26), Environment: env.Id, Ready: true}
	catalog := makeActionPinTestCheckpoint(t, state)
	keyDir := filepath.Join(string(catalog), state.ID)
	require.NoError(t, os.RemoveAll(keyDir))
	require.NoError(t, os.Symlink(state.ID, keyDir))

	_, err := p.PinActionState(t.Context(), &ActionStatePinRequest{Environment: env.Id, State: state.ID})
	require.ErrorIs(t, err, syscall.ELOOP)
	require.Empty(t, p.actionStatePins)
}

func TestMacActionStatePinLumeUsesStoppedVM(t *testing.T) {
	home := actionPinTestHome(t)
	t.Setenv("PATH", home)
	lume := filepath.Join(home, "lume")
	const fakeLume = `#!/bin/sh
case "$1" in
get) printf '[{"name":"%s","status":"%s"}]' "$2" "$TEST_LUME_STATUS" ;;
*) exit 1 ;;
esac
`
	require.NoError(t, os.WriteFile(lume, []byte(fakeLume), 0700))
	m := machine{OS: "macos", Provider: "lume", Arch: "arm64", Image: "test", User: "user", Revision: "test", MacOSBuild: "test"}
	p, env := actionPinTestEnvironment(t, "host", m, true)
	require.NotEmpty(t, env.ActionStateScope)
	t.Setenv("LUME_HOME", filepath.Join(home, "other-lume-home"))
	_, other := actionPinTestEnvironment(t, "host", m, true)
	require.NotEqual(t, env.ActionStateScope, other.ActionStateScope)
	t.Setenv("LUME_HOME", "")
	catalog, err := openActionStateCatalog("lume")
	require.NoError(t, err)
	state := durableState{ID: durableVMNamePrefix + strings.Repeat("C", 26), Environment: env.Id, Ready: true}
	require.NoError(t, catalog.write(state.ID, state))
	req := &ActionStatePinRequest{Environment: env.Id, State: state.ID}
	t.Setenv("TEST_LUME_STATUS", "running")
	_, err = p.PinActionState(t.Context(), req)
	require.Equal(t, codes.NotFound, status.Code(err))
	t.Setenv("TEST_LUME_STATUS", "stopped")
	_, err = p.PinActionState(t.Context(), req)
	require.NoError(t, err)
	require.Len(t, p.actionStatePins, 1)
}

func makeActionPinTestCheckpoint(t *testing.T, state durableState) snapshotCatalog {
	t.Helper()
	catalog, err := openActionStateCatalog("cua")
	require.NoError(t, err)
	require.NoError(t, catalog.write(state.ID, state))
	checkpointDir := filepath.Join(filepath.Dir(string(catalog)), "home", "sandboxes", ".checkpoints")
	require.NoError(t, os.MkdirAll(checkpointDir, 0700))
	checkpoint, err := json.Marshal(map[string]any{"name": state.ID, "runtime_type": "lume", "pinned": true})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(checkpointDir, state.ID+".json"), checkpoint, 0600))
	vmDir := filepath.Join(filepath.Dir(string(catalog)), "lume", state.ID)
	require.NoError(t, os.MkdirAll(vmDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(vmDir, "config.json"), []byte(`{"os":"macOS","cpuCount":4}`), 0600))
	for _, file := range []string{"disk.img", "nvram.bin"} {
		require.NoError(t, os.WriteFile(filepath.Join(vmDir, file), []byte("test"), 0600))
	}
	writeTestCuaCredentials(t, filepath.Join(string(catalog), state.ID))
	old := time.Now().Add(-2 * durableStateIdleTime)
	require.NoError(t, os.Chtimes(catalog.path(state.ID), old, old))
	return catalog
}

func writeTestCuaCredentials(t *testing.T, keyDir string) (ssh.Signer, ssh.Signer) {
	t.Helper()
	require.NoError(t, os.MkdirAll(keyDir, 0700))
	clientKey, privateKey, err := generateCuaSSHKey()
	require.NoError(t, err)
	hostKey, _, err := generateCuaSSHKey()
	require.NoError(t, err)
	for file, data := range map[string]string{
		"known_hosts": filepath.Base(keyDir) + " " + string(ssh.MarshalAuthorizedKey(hostKey.PublicKey())),
		"id_ed25519":  string(privateKey),
		"username":    cuaGuestUser + "\n",
		"password":    "000102030405060708090a0b0c0d0e0f\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(keyDir, file), []byte(data), 0600))
	}
	return clientKey, hostKey
}
