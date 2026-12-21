package daggercmd

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

func TestShareCommand(t *testing.T) {
	root := testRootCommand()
	cmd, _, err := root.Find([]string{"share"})
	require.NoError(t, err)
	require.Equal(t, "dagger share", cmd.CommandPath())
	require.True(t, commandHasCapability(cmd, mayCallEngine))
	require.True(t, commandHasCapability(cmd, maySelectWorkspace))
	require.Equal(t, []string{"Service"}, commandArtifactTypes(cmd))
	require.NoError(t, validateFlagCapabilities(root, []string{"share", "web", "--allow", "org://acme", "--allow", "peer://" + peerTestID, "--engine=cloud", "-W", "."}))
	require.ErrorContains(t, runShare(cmd, []string{"web"}), "--allow")
	require.ErrorContains(t, startSharedService(t.Context(), "sha256:bad::web"), "invalid peer ID")
}

func TestShareAllow(t *testing.T) {
	t.Setenv("DAGGER_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	rules, err := shareRules(t.Context(), []string{"peer://" + peerTestID, "github://github.com/acme/app@main", "gitlab://gitlab.example.com/acme/app@release/v1"})
	require.NoError(t, err)
	require.Len(t, rules, 3)
	require.Equal(t, peerTestFingerprint, rules[0].ID)
	require.Equal(t, "github", rules[1].Kind)
	require.Equal(t, "gitlab.example.com/acme/app@release/v1", rules[2].ID)
	for _, bad := range []string{"", "github://github.com/acme/app", "token://acme/dag_acme_secret", "user://alice", "gitlab://gitlab.com/acme/app@*", "peer://", "peer://ci", "org://", "https://example.com"} {
		_, err := shareRules(t.Context(), []string{"peer://" + peerTestID, bad})
		require.Error(t, err)
		require.NotContains(t, err.Error(), "dag_acme_secret")
	}
}

func TestSharePins(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	resolve := func(context.Context, string, string) (string, error) {
		calls++
		return strings.Repeat("A", 43), nil
	}
	for _, kind := range []string{"org", "token", "user"} {
		for range 2 {
			id, err := pinShareIdentity(t.Context(), dir, kind, "acme", resolve)
			require.NoError(t, err)
			require.Equal(t, strings.Repeat("A", 43), id)
		}
	}
	require.Equal(t, 3, calls, "do not resolve a name again after a restart")
}

const (
	peerTestID          = "PXQ3VTM-7T6NDNE-CEAHWFR-FL2OGU7-3P4ILWQ-GINWWKY-LBWLMTE-4DYVEAG"
	peerTestFingerprint = "sha256:feG6zZ-fmjaIgD2LEq9ONTb-IXaBkNtZSw2WyZODxUg"
)

func TestSharedServiceAddress(t *testing.T) {
	for _, address := range []string{"unix:///path::name", "tcp://[::1]:80", "dag://#demo.web&ip=::1", "web"} {
		_, _, ok := splitPeerAddress(address)
		require.False(t, ok, address)
	}
}

func TestShareInstructions(t *testing.T) {
	var out bytes.Buffer
	grant := engine.ServiceShare{Owner: peerTestFingerprint, Endpoints: []string{"mac", "secrets"}}
	require.NoError(t, printShare(&out, grant, "host-providers", "user://alice@example.com", true))
	addr := peerTestID + "::host-providers"
	require.Contains(t, out.String(), "dagger --mac-provider "+addr+" --secret-provider op="+addr+" check\n")
	require.NotContains(t, out.String(), "sha256:")
	out.Reset()
	grant.Endpoints = []string{"registry-auth"}
	require.NoError(t, printShare(&out, grant, "host-providers", "user://alice@example.com", true))
	require.Contains(t, out.String(), "--default-registry-auth-provider "+addr)
	out.Reset()
	grant.Endpoints = []string{"mac; bad"}
	require.Error(t, printShare(&out, grant, "host-providers", "user://alice@example.com", true))
	require.Empty(t, out.String())

	grant.Tunnel = true
	grant.Endpoints = []string{"http"}
	require.NoError(t, printShare(&out, grant, "web", "peer://"+peerTestID, false))
	require.Contains(t, out.String(), "dagger start "+peerTestID+"::web\n")
	require.NotContains(t, out.String(), "sha256:")
}
