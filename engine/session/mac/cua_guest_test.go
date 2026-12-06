package mac

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestCuaSSHSetupClassifiesLocalDeadlineAndMissingExit(t *testing.T) {
	localDeadline, cancelLocal := context.WithTimeoutCause(t.Context(), 0, errCuaSSHSetupTimeout)
	defer cancelLocal()
	callerDeadline, cancelCaller := context.WithTimeout(t.Context(), 0)
	defer cancelCaller()
	missingExit := &ssh.ExitMissingError{}
	exit := &ssh.ExitError{}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want error
	}{
		{name: "local deadline and missing exit", ctx: localDeadline, err: missingExit, want: errCuaSSHSetupTimeout},
		{name: "local deadline and completed command", ctx: localDeadline, err: exit, want: exit},
		{name: "caller deadline and missing exit", ctx: callerDeadline, err: missingExit, want: missingExit},
		{name: "live context and missing exit", ctx: t.Context(), err: missingExit, want: missingExit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := cuaSSHSetupCommandError(tc.ctx, "end image desktop session", tc.err)
			require.ErrorIs(t, err, tc.want)
			require.ErrorContains(t, err, "end image desktop session")
			if tc.want != errCuaSSHSetupTimeout {
				require.NotErrorIs(t, err, errCuaSSHSetupTimeout)
			}
		})
	}
}

func TestCuaSSHSetupReadsProgressAndConfirmation(t *testing.T) {
	const stages = "dagger-ssh-step find setup share\ndagger-ssh-step end image desktop session\n"
	for _, tc := range []struct {
		name         string
		suffix       string
		confirmation string
	}{
		{name: "progress only"},
		{name: "confirmed setup", suffix: "guest-nonce\n", confirmation: "guest-nonce"},
		{name: "unrecognized progress", suffix: "dagger-ssh-step unsupported stage\nguest-nonce\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage, confirmation := cuaSSHSetupResult([]byte(stages + tc.suffix))
			require.Equal(t, "end image desktop session", stage)
			require.Equal(t, tc.confirmation, confirmation)
		})
	}
}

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
