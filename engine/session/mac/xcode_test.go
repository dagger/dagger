package mac

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestXcodeProviderSetup(t *testing.T) {
	if !supportsCuaHost() {
		t.Skip("requires an Apple silicon VM host")
	}
	dir := actionPinTestHome(t)
	config := filepath.Join(dir, "config.toml")
	archive := filepath.Join(dir, "Xcode.xip")
	setup := func(runtimeHash string, accepted bool) *Provider {
		t.Helper()
		data := fmt.Sprintf(`
[[machines]]
os = "macos"
provider = "cua"
macOSVersion = "15"
xcodeVersion = "16.4"
[machines.xcode]
archive = %q
archiveSHA256 = %q
simulatorRuntime = %q
simulatorRuntimeSHA256 = %q
licenseAccepted = %t
`, archive, strings.Repeat("a", 64), filepath.Join(dir, "iOS.dmg"), runtimeHash, accepted)
		require.NoError(t, os.WriteFile(config, []byte(data), 0600))
		p := newProvider(t.Context(), "host", config, true, dir)
		t.Cleanup(func() { require.NoError(t, p.Close()) })
		return p
	}
	req := &Requirements{PrivateMachine: true, XcodeVersion: "16.4", MacosVersion: "15"}
	hash := strings.Repeat("b", 64)
	p := setup(hash, true)
	env, err := p.Resolve(t.Context(), req)
	require.NoError(t, err)
	require.Nil(t, p.cua.host)
	plain, err := p.Resolve(t.Context(), &Requirements{PrivateMachine: true, MacosVersion: "15"})
	require.NoError(t, err)
	require.NotEqual(t, env.Id, plain.Id)
	require.Nil(t, p.machines[plain.Id].Xcode)
	same, err := p.ResolveCache(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, env.Id, same.Id)
	changed, err := setup(strings.Repeat("c", 64), true).ResolveCache(t.Context(), req)
	require.NoError(t, err)
	require.NotEqual(t, env.Id, changed.Id)
	_, err = setup(hash, false).Resolve(t.Context(), req)
	require.ErrorContains(t, err, "license")
	_, err = setup("invalid", true).ResolveCache(t.Context(), req)
	require.ErrorContains(t, err, "SHA-256")
	_, err = p.Resolve(t.Context(), &Requirements{PrivateMachine: true, XcodeVersion: "16.3"})
	require.Equal(t, codes.NotFound, status.Code(err))
	require.NoFileExists(t, archive)
}

func TestStageXcodeFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "archive.xip")
	payload := []byte("pinned installer")
	require.NoError(t, os.WriteFile(src, payload, 0600))
	hash := fmt.Sprintf("%x", sha256.Sum256(payload))
	require.NoError(t, stageXcodeFile(t.Context(), dir, "Xcode.xip", src, hash))
	actual, err := os.ReadFile(filepath.Join(dir, "Xcode.xip"))
	require.NoError(t, err)
	require.Equal(t, payload, actual)
	require.NoError(t, os.WriteFile(src, []byte("replacement"), 0600))
	require.ErrorContains(t, stageXcodeFile(t.Context(), dir, "changed.xip", src, hash), "mismatch")
}

func TestManagedXcodeResolution(t *testing.T) {
	if !supportsCuaHost() {
		t.Skip("requires an Apple silicon VM host")
	}
	home := actionPinTestHome(t)
	p := newProvider(t.Context(), "host", filepath.Join(home, "missing.toml"), false, home)
	t.Cleanup(func() { require.NoError(t, p.Close()) })

	plain, err := p.Resolve(t.Context(), &Requirements{PrivateMachine: true})
	require.NoError(t, err)
	require.Nil(t, p.machines[plain.Id].Xcode)

	req := &Requirements{PrivateMachine: true, XcodeVersion: "16.4"}
	env, err := p.ResolveCache(t.Context(), req)
	require.NoError(t, err)
	require.NotEqual(t, plain.Id, env.Id)
	require.Equal(t, "16F6", env.XcodeBuild)
	req.MacosVersion = "15"
	same, err := p.Resolve(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, env.Id, same.Id)
	require.Equal(t, "15.3.1", p.machines[env.Id].MacOSVersion)

	req.MacosVersion = "26"
	_, err = p.Resolve(t.Context(), req)
	require.ErrorContains(t, err, "macOS 15")
	req.XcodeVersion = "26.4"
	tahoe, err := p.Resolve(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "17E192", tahoe.XcodeBuild)
	require.NotEqual(t, env.Id, tahoe.Id)
	req.XcodeVersion = "latest"
	_, err = p.ResolveCache(t.Context(), req)
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Nil(t, p.cua.host)
	cache, err := os.UserCacheDir()
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Join(cache, "dagger", "mac-xcode"))
}

func TestManagedXcodeHostCache(t *testing.T) {
	actionPinTestHome(t)
	c := new(cuaMachines)
	_, err := c.downloadXcode(t.Context(), "16.4")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "dagger --progress=tty -m core api call mac --xcode-version=16.4")

	dir, err := openPrivateMacDirectory("mac-xcode")
	require.NoError(t, err)
	stage, err := os.MkdirTemp(dir, "stage-")
	require.NoError(t, err)
	dest := filepath.Join(dir, "accepted-16F6")
	file := filepath.Join(stage, "Xcode-16.4.0.xip")
	require.NoError(t, os.WriteFile(file, nil, 0600))
	_, err = publishXcode(t.Context(), stage, dest)
	require.ErrorContains(t, err, "empty")
	require.NoDirExists(t, dest)
	require.NoError(t, os.WriteFile(file, []byte("sample archive"), 0600))
	setup, err := publishXcode(t.Context(), stage, dest)
	require.NoError(t, err)
	reused, err := c.downloadXcode(t.Context(), "16.4")
	require.NoError(t, err)
	require.Equal(t, setup, reused)
	require.True(t, reused.LicenseAccepted)
	require.NoError(t, stageXcodeFile(t.Context(), t.TempDir(), "test.xip", reused.Archive, reused.ArchiveSHA256))
	require.NoError(t, os.WriteFile(reused.Archive, []byte("truncated"), 0600))
	_, err = c.downloadXcode(t.Context(), "16.4")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.NoDirExists(t, dest)
	_, err = c.downloadXcode(t.Context(), "16.3")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestXcodeDownloadRequiresExplicitApproval(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires /bin/sh")
	}
	dir := t.TempDir()
	tool := filepath.Join(dir, "mock xcodes")
	require.NoError(t, os.WriteFile(tool, []byte("#!/bin/sh\nset -eu\ntest \"$1\" = download\ntest \"$3\" = --directory\nprintf '%s' \"$2\" > \"$4/version\"\n"), 0700))
	for _, input := range []string{"", "no\n", "\n", "yes\n"} {
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", xcodeDownloadScript, "setup", "16.4", tool, dir)
		cmd.Stdin = strings.NewReader(input)
		err := cmd.Run()
		if input != "yes\n" {
			require.Error(t, err)
			require.Equal(t, 77, cmd.ProcessState.ExitCode())
			require.NoFileExists(t, filepath.Join(dir, "version"))
			continue
		}
		require.NoError(t, err)
		data, err := os.ReadFile(filepath.Join(dir, "version"))
		require.NoError(t, err)
		require.Equal(t, "16.4", string(data))
	}
}

func TestXcodeDownloadRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires /bin/sh")
	}
	dir := t.TempDir()
	tool := filepath.Join(dir, "xcodes")
	require.NoError(t, os.WriteFile(tool, []byte(`#!/bin/sh
if [ ! -f "$4/attempt" ]; then
  touch "$4/attempt"
  echo "download interrupted" >&2
  exit 1
fi
`), 0700))
	for _, reply := range []string{"", "retry"} {
		stage := t.TempDir()
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", xcodeDownloadScript, "setup", "16.4", tool, stage)
		cmd.Stdin = strings.NewReader("yes\n" + reply + "\n")
		out, err := cmd.CombinedOutput()
		require.Contains(t, string(out), "download interrupted\n\nXcodes failed")
		require.Equal(t, 1, strings.Count(string(out), "Type yes"))
		if reply == "" {
			require.Error(t, err)
			require.Equal(t, 1, cmd.ProcessState.ExitCode())
		} else {
			require.NoError(t, err)
		}
	}
}
