package legacyref

import (
	"testing"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

func TestReplacementRequiresOneUnkeyedRoute(t *testing.T) {
	const raw = "dag://provider/marker"
	const link = "dag://#Provider.marker"
	addr, err := dagaddress.Parse(raw)
	require.NoError(t, err)
	ref := From(raw, addr)
	file := artifact.Path{Matrix: "Provider.marker", Type: "type:File"}
	paths := artifact.Paths{file}

	require.Contains(t, ref.Message(link, paths, true, "File"), link)
	require.Equal(t, ref.fallback(), ref.Message(link, paths, false, "File"))
	require.Equal(t, ref.fallback(), ref.Message(link, nil, true, "File"))
	require.Equal(t, ref.fallback(), ref.Message(link, artifact.Paths{file, file}, true, "File"))
	require.Equal(t, ref.fallback(), ref.Message(link+"&name=private", paths, true, "File"))

	paths[0].Dimensions = []string{"name"}
	require.Equal(t, ref.fallback(), ref.Message(link, paths, true, "File"))
}

func TestPinnedSecretStaysPrivate(t *testing.T) {
	for _, raw := range []string{"dag://provider/token", "dag://github.com/acme/app@v1:provider/token"} {
		addr, err := dagaddress.Parse(raw)
		require.NoError(t, err)
		paths := artifact.Paths{{Matrix: "Provider.token", Type: "type:Secret"}}
		msg := From(raw, addr).Message("dag://#Provider.token", paths, true, "Secret")
		require.NotContains(t, msg, "token")
		require.Contains(t, msg, "dagger list -a -f link")
		if addr.Absolute {
			require.Contains(t, msg, "--absolute")
		}
	}
}

func TestSettingLocation(t *testing.T) {
	const config = `[modules.consumer.settings]
go_base = "dag://provider/base"
files = ["dag://provider/first", "dag://provider/second"]
[env.dev.modules.consumer.settings]
go_base = "dag://provider/base"
`
	locate := func(env, key, value string) string {
		source := workspace.FindSettingSource([]byte(config), nil, env, "consumer", key)
		return settingLocation("dagger.toml", source, value)
	}
	require.Equal(t, "dagger.toml:2", locate("", "go_base", "dag://provider/base"))
	require.Equal(t, "dagger.toml:5", locate("dev", "go_base", "dag://provider/base"))
	require.Equal(t, "env.dev.modules.consumer.settings.go_base", locate("dev", "go_base", "dag://other/base"))
	require.Equal(t, "dagger.toml:3", locate("dev", "files", `["dag://provider/first","dag://provider/second"]`))
	require.Equal(t, "modules.consumer.settings.files", locate("dev", "files", `["dag://provider/second"]`))
}

func TestWorkspaceWarningClients(t *testing.T) {
	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	ctx := dagql.ContextWithCache(t.Context(), cache)
	owner := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{SessionID: "s", ClientID: "owner"})
	caller := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{SessionID: "s", ClientID: "caller"})
	// A nested caller can reuse verified advice for its inherited workspace.
	w := workspaceWarnings(owner, "checkout")
	require.Same(t, w, workspaceWarnings(caller, "checkout"))
	require.NotSame(t, w, workspaceWarnings(caller, "other"))
	key := warningKey{file: "dagger.toml", path: "modules.consumer.settings.input"}
	require.True(t, w.first(owner, key))
	require.True(t, w.first(caller, key))
	require.False(t, w.first(caller, key))
	key.file = "subdir/dagger.toml"
	require.True(t, w.first(caller, key))
}
