package daggercmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dagger/dagger/engine/client"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func TestDefaultProviderFlags(t *testing.T) {
	root := testRootCommand()
	check, _, err := root.Find([]string{"check"})
	require.NoError(t, err)

	for _, name := range []string{"mac-provider", "windows-provider", "git-auth-provider", "default-registry-auth-provider", "secret-provider"} {
		arg := "--" + name + "=tcp://localhost:4242"
		require.NoError(t, validateFlagCapabilities(root, []string{arg, "check"}))
		require.NoError(t, validateFlagCapabilities(root, []string{"check", arg}))
		require.NoError(t, validateFlagCapabilities(root, []string{"session", arg}))
		require.NoError(t, validateFlagCapabilities(root, []string{arg, "-c", "container"}))
		require.Equal(t, []string{string(maySelectProviders)}, root.PersistentFlags().Lookup(name).Annotations[flagCapabilitiesAnnotation])
		require.Contains(t, renderHelp(t, check), "--"+name)
		group, _ := artifactFlagGroup(root.PersistentFlags().Lookup(name))
		require.Equal(t, "Execution options", group)
		for _, args := range [][]string{{"version"}, {"machine", "stop"}, {"machine", "ps"}, {"mac", "desktop"}, {"windows", "setup"}, {"workspace", "cwd"}, {"settings"}, {"trace"}, {"list"}} {
			cmd, _, err := root.Find(args)
			require.NoError(t, err)
			require.Error(t, validateFlagCapabilities(root, append([]string{arg}, args...)), args)
			require.Error(t, validateFlagCapabilities(root, append(args, arg)), args)
			require.NotContains(t, renderHelp(t, cmd), "--"+name)
		}
		require.NotContains(t, renderHelp(t, root), "--"+name)
	}
}

func TestNestedProviderSettings(t *testing.T) {
	saved := providerFlags
	t.Cleanup(func() { providerFlags = saved })
	providerFlags = client.DefaultProviders{}
	t.Setenv("DAGGER_SESSION_PORT", "3030")
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("DAGGER_CONFIG", path)
	require.NoError(t, os.WriteFile(path, []byte("[providers]\nmac='tcp://studio:4242'\n"), 0600))
	var params client.Params
	require.NoError(t, applyProviderDefaults(&params))
	require.Zero(t, params.DefaultProviders)
	providerFlags.Mac = "tcp://mini:4242"
	require.ErrorContains(t, applyProviderDefaults(&params), "starts the session")
}

func TestDefaultProviderSettings(t *testing.T) {
	t.Setenv("DAGGER_SESSION_PORT", "")
	require.NoError(t, os.Unsetenv("DAGGER_SESSION_PORT"))
	saved := providerFlags
	t.Cleanup(func() { providerFlags = saved })
	flags := pflag.NewFlagSet("providers", pflag.ContinueOnError)
	installProviderFlags(flags)
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("DAGGER_CONFIG", path)
	write := func(config string) { t.Helper(); require.NoError(t, os.WriteFile(path, []byte(config), 0600)) }
	var params client.Params
	require.NoError(t, applyProviderDefaults(&params))
	require.Zero(t, params.DefaultProviders)
	write("[workspaces.test.providers]\nmac='tcp://wrong:4242'\n")
	require.NoError(t, applyProviderDefaults(&params))
	require.Zero(t, params.DefaultProviders)
	write("[providers]\nmac='tcp://studio:4242'\ngit-auth='unix:///tmp/auth.sock'\nregistry-auth='tcp://registry:80'\n")
	require.NoError(t, applyProviderDefaults(&params))
	require.Equal(t, client.DefaultProviders{Mac: "tcp://studio:4242", GitAuth: "unix:///tmp/auth.sock", RegistryAuth: "tcp://registry:80"}, params.DefaultProviders)
	require.NoError(t, flags.Parse([]string{"--mac-provider", "tcp://mini:4242"}))
	params = client.Params{DefaultProviders: client.DefaultProviders{GitAuth: "tcp://git:123"}}
	require.NoError(t, applyProviderDefaults(&params))
	require.Equal(t, client.DefaultProviders{Mac: "tcp://mini:4242", GitAuth: "tcp://git:123", RegistryAuth: "tcp://registry:80"}, params.DefaultProviders)
	write("[providers]\nregistry-auth='https://user:secret@registry/'")
	params = client.Params{}
	err := applyProviderDefaults(&params)
	require.ErrorContains(t, err, "registry-auth")
	require.NotContains(t, err.Error(), "secret")
	write("[providers]\nmacs='tcp://studio:4242'\n")
	require.ErrorContains(t, applyProviderDefaults(&params), "invalid [providers]")
	write("broken = [")
	require.NoError(t, applyProviderDefaults(&client.Params{}))
}

func TestProviderPeerIDs(t *testing.T) {
	t.Setenv("DAGGER_SESSION_PORT", "")
	require.NoError(t, os.Unsetenv("DAGGER_SESSION_PORT"))
	saved := providerFlags
	t.Cleanup(func() { providerFlags = saved })
	providerFlags = client.DefaultProviders{
		Mac:          peerTestID + "::host-providers",
		GitAuth:      peerTestID + "::git",
		RegistryAuth: "tcp://[::1]:9999",
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("DAGGER_CONFIG", path)
	require.NoError(t, os.WriteFile(path, []byte("[providers]\nsecret='op="+peerTestID+"::keys'\nmac='ignored::mac'\n"), 0600))
	var params client.Params
	require.NoError(t, applyProviderDefaults(&params))
	require.Equal(t, client.DefaultProviders{
		Mac:          peerTestFingerprint + "::host-providers",
		GitAuth:      peerTestFingerprint + "::git",
		RegistryAuth: "tcp://[::1]:9999",
		Secret:       "op=" + peerTestFingerprint + "::keys",
	}, params.DefaultProviders)
	providerFlags.Mac = "unknown::mac"
	require.ErrorContains(t, applyProviderDefaults(&client.Params{}), "invalid peer ID")
}
