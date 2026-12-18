package daggercmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client"
	"github.com/stretchr/testify/require"
)

const (
	peerTestID          = "PXQ3VTM-7T6NDNE-CEAHWFR-FL2OGU7-3P4ILWQ-GINWWKY-LBWLMTE-4DYVEAG"
	peerTestFingerprint = "sha256:feG6zZ-fmjaIgD2LEq9ONTb-IXaBkNtZSw2WyZODxUg"
)

func TestPeerAliases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("DAGGER_CONFIG", path)
	_, err := resolvePeer("studio")
	require.ErrorContains(t, err, "unknown peer")
	require.NoError(t, os.WriteFile(path, []byte("[peers]\nstudio='"+peerTestID+"'\nother='studio'\n[workspaces.test.peers]\nci='"+peerTestID+"'\n"), 0600))
	for _, id := range []string{"studio", peerTestID, peerTestFingerprint} {
		got, err := resolvePeer(id)
		require.NoError(t, err)
		require.Equal(t, peerTestFingerprint, got)
	}
	for _, invalid := range []string{"other", "ci", peerTestID[:62] + "A"} {
		_, err := resolvePeer(invalid)
		require.Error(t, err)
	}
	for _, address := range []string{"unix:///path::name", "tcp://[::1]:80", "dag://#demo.web&ip=::1", "web"} {
		_, _, ok := splitPeerAddress(address)
		require.False(t, ok, address)
	}
}

func TestProviderPeerAliases(t *testing.T) {
	t.Setenv("DAGGER_SESSION_PORT", "")
	require.NoError(t, os.Unsetenv("DAGGER_SESSION_PORT"))
	saved := providerFlags
	t.Cleanup(func() { providerFlags = saved })
	providerFlags = client.DefaultProviders{
		Mac:          "studio::host-providers",
		GitAuth:      peerTestID + "::git",
		RegistryAuth: "tcp://[::1]:9999",
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("DAGGER_CONFIG", path)
	require.NoError(t, os.WriteFile(path, []byte("[peers]\nstudio='"+peerTestID+"'\n[providers]\nsecret='op=studio::keys'\nmac='ignored::mac'\n"), 0600))
	var params client.Params
	require.NoError(t, applyProviderDefaults(&params))
	require.Equal(t, client.DefaultProviders{
		Mac:          peerTestFingerprint + "::host-providers",
		GitAuth:      peerTestFingerprint + "::git",
		RegistryAuth: "tcp://[::1]:9999",
		Secret:       "op=" + peerTestFingerprint + "::keys",
	}, params.DefaultProviders)
	providerFlags.Mac = "unknown::mac"
	require.ErrorContains(t, applyProviderDefaults(&client.Params{}), "unknown peer")
}

func TestShareInstructions(t *testing.T) {
	var out bytes.Buffer
	grant := engine.ServiceShare{Owner: peerTestFingerprint, Endpoints: []string{"mac", "secrets"}}
	require.NoError(t, printShare(&out, grant, "host-providers", "ci", true))
	addr := peerTestID + "::host-providers"
	require.Contains(t, out.String(), "dagger --mac-provider "+addr+" --secret-provider op="+addr+" check\n")
	require.NotContains(t, out.String(), "sha256:")
	out.Reset()
	grant.Endpoints = []string{"mac; bad"}
	require.Error(t, printShare(&out, grant, "host-providers", "ci", true))
	require.Empty(t, out.String())

	grant.Tunnel = true
	grant.Endpoints = []string{"http"}
	require.NoError(t, printShare(&out, grant, "web", peerTestFingerprint, false))
	require.Contains(t, out.String(), "dagger start "+peerTestID+"::web\n")
	require.NotContains(t, out.String(), "sha256:")
}
