package mac

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	require.ErrorContains(t, err, "16.4")
	require.ErrorContains(t, err, "26.4")
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Nil(t, p.cua.host)
	cache, err := os.UserCacheDir()
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Join(cache, "dagger", "mac-xcode"))
}

func TestXcodeSetupRequiresHostConsent(t *testing.T) {
	actionPinTestHome(t)
	c := new(cuaMachines)
	_, err := c.downloadXcode(t.Context(), "16.4")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "dagger --progress=tty mac setup --xcode 16.4")

	prompts := 0
	c.confirmXcode = func(_ context.Context, version string) (bool, error) {
		require.Equal(t, "16.4", version)
		prompts++
		return false, nil
	}
	for range 2 {
		_, err := c.downloadXcode(t.Context(), "16.4")
		require.Equal(t, codes.PermissionDenied, status.Code(err))
	}
	require.Equal(t, 1, prompts)
}

func TestXcodeBrowserDownload(t *testing.T) {
	actionPinTestHome(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	downloads := t.TempDir()
	dir, err := openPrivateMacDirectory("mac-xcode")
	require.NoError(t, err)
	release := managedXcodeReleases["16.4"]
	dest := filepath.Join(dir, "accepted-"+release.build)
	archive := filepath.Join(downloads, "Xcode_16.4.xip")
	data := []byte("sample archive")
	require.NoError(t, os.WriteFile(archive+".crdownload", data, 0600))
	require.NoError(t, os.WriteFile(filepath.Join(downloads, "Xcode_16.4_Release_Candidate.xip"), data, 0600))
	opens := 0
	paths, err := release.waitForArchives(ctx, "16.4", downloads, time.Millisecond, func(page string) error {
		opens++
		require.Equal(t, "https://developer.apple.com/download/all/?q=Xcode%2016.4", page)
		return os.Rename(archive+".crdownload", archive)
	})
	require.NoError(t, err)
	require.Equal(t, 1, opens)
	require.Equal(t, []string{archive}, paths)

	_, err = release.importArchive(ctx, paths, dest)
	require.ErrorContains(t, err, "does not match")
	require.NoDirExists(t, dest)
	setup, err := importXcode(ctx, archive, fmt.Sprintf("%x", sha1.Sum(data)), dest)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(data)), setup.ArchiveSHA256)
	require.True(t, setup.LicenseAccepted)
	require.FileExists(t, archive)
	require.NoError(t, os.Remove(archive))
	c := new(cuaMachines)
	reused, err := c.downloadXcode(ctx, "16.4")
	require.NoError(t, err)
	require.Equal(t, setup, reused)
	require.NoError(t, os.WriteFile(reused.Archive, []byte("truncated"), 0600))
	_, err = c.downloadXcode(ctx, "16.4")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.NoDirExists(t, dest)
}

func TestXcodeExistingDownload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "Xcode_26.4_Universal.xip")
	stale := filepath.Join(dir, "Xcode_26.4_Apple_silicon.xip")
	require.NoError(t, os.WriteFile(stale, []byte("stale"), 0600))
	require.NoError(t, os.WriteFile(path, []byte("sample"), 0600))
	open := func(string) error { return fmt.Errorf("unexpected browser launch") }
	release := xcodeRelease{archives: map[string]string{
		filepath.Base(stale): "wrong checksum",
		filepath.Base(path):  fmt.Sprintf("%x", sha1.Sum([]byte("sample"))),
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, err := release.waitForArchives(ctx, "26.4", dir, time.Millisecond, open)
	require.NoError(t, err)
	require.Equal(t, []string{stale, path}, got)
	setup, err := release.importArchive(ctx, got, filepath.Join(dir, "cache"))
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte("sample"))), setup.ArchiveSHA256)
	require.NoError(t, os.Remove(stale))
	require.NoError(t, os.WriteFile(path+".part", nil, 0600))
	time.AfterFunc(10*time.Millisecond, cancel)
	_, err = release.waitForArchives(ctx, "26.4", dir, time.Millisecond, open)
	require.ErrorIs(t, err, context.Canceled)
}
