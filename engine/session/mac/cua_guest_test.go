package mac

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestConnectCuaSSHUsesPreparedAccount(t *testing.T) {
	dir := t.TempDir()
	const name = "dagger-test"
	keyDir := filepath.Join(dir, name)
	require.NoError(t, os.Mkdir(keyDir, 0700))
	clientKey, privateKey, err := generateCuaSSHKey()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(keyDir, "id_ed25519"), privateKey, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(keyDir, "known_hosts"), append([]byte(name+" "), ssh.MarshalAuthorizedKey(clientKey.PublicKey())...), 0600))

	for _, tc := range []struct{ name, username string }{
		{name: "legacy", username: cuaImageSSHUser},
		{name: "prepared", username: cuaGuestUser},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "prepared" {
				require.NoError(t, os.WriteFile(filepath.Join(keyDir, "username"), []byte(tc.username+"\n"), 0600))
			}
			g := newGuest(machine{})
			require.NoError(t, g.connectCuaSSH(dir, name))
			t.Cleanup(g.cuaSSH.close)
			require.Contains(t, g.endpoint, "ssh://"+tc.username+"@127.0.0.1:")
			require.NotEmpty(t, g.config.RegistrationPin)
		})
	}
}
