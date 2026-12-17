package legacyref

import (
	"testing"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/dagaddress"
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
