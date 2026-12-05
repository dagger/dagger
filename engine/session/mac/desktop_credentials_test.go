package mac

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDesktopCredentialsUseAcquiredMac(t *testing.T) {
	dir := t.TempDir()
	g := &guest{config: machine{
		Provider: "ssh", IdentityFile: filepath.Join(dir, "id_ed25519"), RegistrationPin: "pin",
	}, endpoint: "ssh://dagger@127.0.0.1:2222"}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "desktop-password"), []byte("registered-test-password\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "username"), []byte("managed\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "password"), []byte("managed-test-password\n"), 0600))

	p := &Provider{useDefault: true}
	user, password, err := p.readDesktopCredentials(g)
	require.NoError(t, err)
	require.Equal(t, "dagger", user)
	require.Equal(t, "registered-test-password", string(password))

	p.useDefault = false
	user, password, err = p.readDesktopCredentials(g)
	require.NoError(t, err)
	require.Empty(t, user)
	require.Empty(t, password)

	g.config.Provider = "cua"
	user, password, err = p.readDesktopCredentials(g)
	require.NoError(t, err)
	require.Equal(t, "managed", user)
	require.Equal(t, "managed-test-password", string(password))

	require.NoError(t, os.Chmod(filepath.Join(dir, "password"), 0644))
	_, password, err = p.readDesktopCredentials(g)
	require.Error(t, err)
	require.Empty(t, password)
}
