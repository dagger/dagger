package daggercmd

import (
	"bytes"
	"crypto/mldsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIdentityCommand(t *testing.T) {
	root := testRootCommand()
	cmd, _, err := root.Find([]string{"identity"})
	require.NoError(t, err)
	require.Equal(t, "dagger identity", cmd.CommandPath())
	require.False(t, commandHasCapability(cmd, mayCallEngine))
	require.False(t, commandHasCapability(cmd, maySelectWorkspace))
	for _, flag := range []string{"--engine=cloud", "--workspace=."} {
		require.Error(t, validateFlagCapabilities(root, []string{"identity", flag}))
		require.Error(t, validateFlagCapabilities(root, []string{flag, "identity"}))
	}
	path := filepath.Join(t.TempDir(), "identity")
	t.Setenv("DAGGER_IDENTITY", path)
	run := func(args ...string) (string, error) {
		var stdout bytes.Buffer
		c := identityCmd()
		c.SetArgs(args)
		c.SetOut(&stdout)
		c.SilenceErrors = true
		c.SilenceUsage = true
		err := c.Execute()
		return stdout.String(), err
	}
	out, err := run()
	require.Error(t, err)
	require.Empty(t, out)
	// Fix the fingerprint format for a known test seed.
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA44(), make([]byte, mldsa.PrivateKeySize))
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600))
	first, err := run()
	require.NoError(t, err)
	require.Equal(t, "PXQ3VTM-7T6NDNE-CEAHWFR-FL2OGU7-3P4ILWQ-GINWWKY-LBWLMTE-4DYVEAG\n", first)
	same, err := run()
	require.NoError(t, err)
	require.Equal(t, first, same)
	_, err = run("extra")
	require.Error(t, err)
}
