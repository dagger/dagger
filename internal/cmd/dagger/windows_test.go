package daggercmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWindowsSetupHostOnly(t *testing.T) {
	root := testRootCommand()
	args := []string{"windows", "setup"}
	cmd, _, err := root.Find(args)
	require.NoError(t, err)
	require.Equal(t, "setup", cmd.Name())
	require.True(t, commandHasCapability(cmd, mayCallEngine))
	require.True(t, commandHasCapability(cmd, mayRenderPipeline))
	require.False(t, commandHasCapability(cmd, maySelectWorkspace))
	require.False(t, commandHasCapability(cmd, maySelectProviders))
	require.Error(t, validateFlagCapabilities(root, append(args, "--windows-provider=unix:///other.sock")))
}
