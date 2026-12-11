//go:build unix

package mac

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const bootstrapHost = "ssh://dagger@127.0.0.1:2222"

func registerTestMac(t *testing.T, dataHome string) string {
	t.Helper()
	dir := filepath.Join(dataHome, "dagger", "mac", "default")
	require.NoError(t, os.MkdirAll(dir, 0700))
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	privateKey, err := ssh.MarshalPrivateKey(key, "")
	require.NoError(t, err)
	publicKey, err := ssh.NewPublicKey(pub)
	require.NoError(t, err)
	files := map[string]string{
		"endpoint":   bootstrapHost + "\n",
		"id_ed25519": string(pem.EncodeToMemory(privateKey)),
		"known_hosts": "[127.0.0.1]:2222 " +
			string(ssh.MarshalAuthorizedKey(publicKey)),
		"platform": "arm64\n15.2\n24C101\n16.2\n16C5032a\n",
		"revision": "demo-v1\n",
	}
	for name, contents := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600))
	}
	return dir
}

func TestResolveRegisteredDefaultMac(t *testing.T) {
	data := t.TempDir()
	registerTestMac(t, data)
	t.Setenv("PATH", t.TempDir())
	path := filepath.Join(data, "missing.toml")
	p := newProvider(t.Context(), "host", path, false, data)
	defer p.Close()
	env, err := p.Resolve(t.Context(), &Requirements{Arch: "arm64", XcodeVersion: "16.2"})
	require.NoError(t, err)
	require.Equal(t, "24C101", env.MacosBuild)
	require.Equal(t, "16C5032a", env.XcodeBuild)
	require.Equal(t, "demo-v1", env.Revision)
	m, _, err := p.lookup(env.Id, "")
	require.NoError(t, err)
	require.True(t, m.AllowTerminal)
	require.False(t, m.AllowSystem)
	require.False(t, m.AllowRoot)
	require.Equal(t, []string{"/bin/sh", "-c", `exec "$HOME/bin/dagger-mac-reset"`}, m.Reset)
	require.NotEmpty(t, m.TrustDomain)

	another := newProvider(t.Context(), "host", path, false, data)
	defer another.Close()
	second, err := another.Resolve(t.Context(), &Requirements{})
	require.NoError(t, err)
	require.Equal(t, env.Id, second.Id)

	_, err = p.Resolve(t.Context(), &Requirements{MacosVersion: "99.9"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

func TestDefaultMacConfigPrecedence(t *testing.T) {
	data := t.TempDir()
	registerTestMac(t, data)
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("PATH", t.TempDir())
	for _, tc := range []struct {
		name, config, expect string
		explicit             bool
	}{
		{name: "ignore other platforms", config: "[[machines]]\nos = \"windows\""},
		{name: "configured Mac", config: "[[machines]]\nos = \"macos\"\nflavor = \"other\"", expect: "no matching [[machines]]"},
		{name: "explicit empty", config: "", explicit: true, expect: "no matching [[machines]]"},
		{name: "invalid explicit", config: "[", explicit: true, expect: "read Mac configuration"},
		{name: "invalid implicit", config: "[", expect: "read Mac configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte(tc.config), 0600))
			p := newProvider(t.Context(), "host", path, tc.explicit, data)
			defer p.Close()
			env, err := p.Resolve(t.Context(), &Requirements{Flavor: "default"})
			if tc.expect == "" {
				require.NoError(t, err)
				require.Equal(t, "demo-v1", env.Revision)
			} else {
				require.ErrorContains(t, err, tc.expect)
			}
		})
	}
}

func TestDefaultMacReadOnlyProbe(t *testing.T) {
	data := t.TempDir()
	dir := registerTestMac(t, data)
	require.NoError(t, os.Remove(filepath.Join(dir, "platform")))
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	t.Setenv("DAGGER_TEST_DEFAULT_SSH_CALLS", calls)
	sshMock := `#!/bin/sh
printf '%s\n' "$@" >> "$DAGGER_TEST_DEFAULT_SSH_CALLS"
printf 'x86_64\n15.2\n24C101\n\n\nend\n'
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "ssh"), []byte(sshMock), 0700))
	t.Setenv("PATH", bin)
	path := filepath.Join(data, "missing.toml")
	p := newProvider(t.Context(), "host", path, false, data)
	defer p.Close()
	_, err := p.ResolveCache(t.Context(), &Requirements{Arch: "x86_64"})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = os.Stat(calls)
	require.ErrorIs(t, err, os.ErrNotExist)
	for range 2 {
		env, err := p.Resolve(t.Context(), &Requirements{Arch: "x86_64"})
		require.NoError(t, err)
		require.Equal(t, "24C101", env.MacosBuild)
		require.Empty(t, env.Revision)
		require.Empty(t, env.XcodeBuild)
	}
	_, err = p.ResolveCache(t.Context(), &Requirements{Arch: "x86_64"})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	raw, err := os.ReadFile(calls)
	require.NoError(t, err)
	require.Contains(t, string(raw), bootstrapHost)
	require.Contains(t, string(raw), "uname -m")
	require.NotContains(t, string(raw), "dagger-mac-reset")
	require.NotContains(t, string(raw), ".dagger-mac-leases")
}

func TestDefaultMacRequiresSafeRegistration(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	data := t.TempDir()

	for _, raw := range []string{
		"ssh://dagger@localhost:22",
		"ssh://dagger@192.0.2.7:22",
		"ssh://dagger:password@127.0.0.1:22",
		"ssh://-oProxyCommand@127.0.0.1:22",
		"ssh://dagger@127.0.0.1:22/path",
		"ssh://dagger@127.0.0.1:22?x=y",
	} {
		_, err := localMacEndpoint(raw)
		require.Error(t, err, "%s", raw)
	}
	for _, raw := range []string{bootstrapHost, "ssh://dagger@[::1]:2222"} {
		_, err := localMacEndpoint(raw)
		require.NoError(t, err, "%s", raw)
	}

	dir := registerTestMac(t, data)
	require.NoError(t, os.Chmod(dir, 0755))
	_, err := readDefaultMac(data)
	require.ErrorContains(t, err, "unsafe path")
	require.NoError(t, os.Chmod(dir, 0700))
	key := filepath.Join(dir, "id_ed25519")
	require.NoError(t, os.Chmod(key, 0644))
	_, err = readDefaultMac(data)
	require.ErrorContains(t, err, "regular user-owned file")
	require.NoError(t, os.Chmod(key, 0600))
	platform := filepath.Join(dir, "platform")
	require.NoError(t, os.Rename(platform, platform+".new"))
	require.NoError(t, os.Symlink(platform+".new", platform))
	_, err = readDefaultMac(data)
	require.ErrorContains(t, err, "regular user-owned file")
}

func TestDefaultCuaResolveLeavesRuntimeStopped(t *testing.T) {
	if !supportsCuaHost() {
		t.Skip("Cua Mac requires Apple silicon macOS")
	}
	data := t.TempDir()
	path := filepath.Join(data, "missing.toml")
	first := newProvider(t.Context(), "first client", path, false, data)
	defer first.Close()
	second := newProvider(t.Context(), "second client", path, false, data)
	defer second.Close()
	env, err := first.Resolve(t.Context(), &Requirements{})
	if status.Code(err) == codes.NotFound && strings.Contains(err.Error(), "supports host") {
		t.Skip("Cua requires a newer host macOS version")
	}
	require.NoError(t, err)
	require.Equal(t, cuaPreparationRevision, env.Revision)
	require.NotEmpty(t, env.MacosBuild)
	other, err := second.Resolve(t.Context(), &Requirements{Arch: "arm64"})
	require.NoError(t, err)
	require.Equal(t, env.Id, other.Id)
	_, err = first.Resolve(t.Context(), &Requirements{MacosVersion: "99.9"})
	require.Equal(t, codes.NotFound, status.Code(err))
	require.ErrorContains(t, err, "available")
	require.Nil(t, first.cua.host)
	require.Nil(t, second.cua.host)
}

func TestRegisteredMacSSHOptions(t *testing.T) {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("OpenSSH is unavailable")
	}
	data := filepath.Join(t.TempDir(), `Application Support "name" 50%`)
	registerTestMac(t, data)
	m, err := readDefaultMac(data)
	require.NoError(t, err)
	g := newGuest(m)
	opts, err := g.sshOptions()
	require.NoError(t, err)
	out, err := run(t.Context(), nil, sshPath, append([]string{"-G"}, append(opts, "--", bootstrapHost)...)...)
	require.NoError(t, err)
	require.Contains(t, out, "userknownhostsfile "+m.KnownHostsFile+"\n")
	require.Contains(t, out, "identityfile "+strings.ReplaceAll(m.IdentityFile, "%", "%%")+"\n")
	require.Contains(t, out, "identityagent none\n")
	require.Contains(t, out, "globalknownhostsfile none\n")
	require.Contains(t, out, "forwardagent no\n")
	require.Contains(t, out, "stricthostkeychecking true\n")

	raw, err := os.ReadFile(m.KnownHostsFile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(m.KnownHostsFile, append(raw, byte('\n')), 0600))
	_, err = g.sshOptions()
	require.ErrorContains(t, err, "keys changed during this session")
}
