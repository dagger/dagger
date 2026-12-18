package daggercmd

import (
	"testing"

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
	require.NoError(t, validateFlagCapabilities(root, []string{"share", "web", "--engine=cloud", "-W", "."}))
	require.ErrorContains(t, runShare(cmd, []string{"web"}), "--allow-peer")
	require.ErrorContains(t, startSharedService(t.Context(), "sha256:bad::web"), "invalid peer ID")
}
