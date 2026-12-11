package mac

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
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
