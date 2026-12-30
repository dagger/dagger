package schema

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

// A plan that is made again asks no origin for what only the function's client may have, and
// starts no service. It fails there, and the function runs.
func TestAReadPlanAsksNoOriginWithCredentials(t *testing.T) {
	ctx, srv, _, _ := resolverOutputFixture(t)
	query, ok := srv.Root().(dagql.ObjectResult[*core.Query])
	require.True(t, ok, "%T", srv.Root())
	replay := core.WithActiveModuleCall(ctx, core.NewActiveModuleCall(dagql.ObjectResult[*core.Module]{}, nil))
	var requests atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer origin.Close()

	for name, args := range map[string]httpArgs{
		"a token in the URL":          {URL: origin.URL + "/page?token=1"},
		"a user in the URL":           {URL: "http://user:password@" + origin.Listener.Addr().String()},
		"a URL that cannot be parsed": {URL: origin.URL + "/%zz", Name: dagql.Opt(dagql.String("page"))},
		"an auth header":              {URL: origin.URL, AuthHeader: dagql.Opt(core.SecretID{})},
		"a service host":              {URL: origin.URL, ExperimentalServiceHost: dagql.Opt(core.ServiceID{})},
	} {
		_, err := (&httpSchema{}).http(replay, query, args)
		require.ErrorContains(t, err, "a read plan is not made again", name)
	}
	require.Zero(t, requests.Load())
}

func TestParseChecksumArg(t *testing.T) {
	t.Run("nil", func(t *testing.T) {
		parsed, err := parseChecksumArg(nil)
		require.NoError(t, err)
		require.Equal(t, digest.Digest(""), parsed)
	})

	t.Run("empty", func(t *testing.T) {
		raw := ""
		parsed, err := parseChecksumArg(&raw)
		require.NoError(t, err)
		require.Equal(t, digest.Digest(""), parsed)
	})

	t.Run("valid", func(t *testing.T) {
		raw := "sha256:8f434346648f6b96df89dda901c5176b10a6d83961c83d4f0df47f85e8a45b2e"
		parsed, err := parseChecksumArg(&raw)
		require.NoError(t, err)
		require.Equal(t, digest.Digest(raw), parsed)
	})

	t.Run("invalid", func(t *testing.T) {
		raw := "not-a-digest"
		_, err := parseChecksumArg(&raw)
		require.ErrorContains(t, err, `invalid checksum "not-a-digest"`)
	})
}
