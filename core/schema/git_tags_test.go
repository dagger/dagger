package schema

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/gitutil"
)

func TestGitTagSnapshot(t *testing.T) {
	one, two, tagObject := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("a", 40)
	f := newGitRevisionFixture(t, &gitutil.Remote{Refs: []*gitutil.Ref{
		{Name: "HEAD", SHA: two},
		{Name: "refs/tags/v2", SHA: tagObject},
		{Name: "refs/tags/v2^{}", SHA: two},
		{Name: "refs/tags/v1", SHA: one},
	}}, "", nil)
	f.srv.InstallObject(dagql.NewClass[*core.JSONValue](f.srv))
	dagql.Fields[*core.GitRepository]{
		dagql.NodeFunc("__tagSnapshot", f.schema.tagSnapshot).WithInput(dagql.PerSessionInput).View(AllVersion),
	}.Install(f.srv)
	v1 := core.GitTag{Name: "refs/tags/v1", Object: one, Peeled: one}
	v2 := core.GitTag{Name: "refs/tags/v2", Object: tagObject, Peeled: two}

	tags, remote, err := selectGitTags(f.ctx, f.srv, f.parent, true)
	require.NoError(t, err)
	require.Equal(t, core.GitTags{v1, v2}, tags)

	stored := func(name string, refs ...*gitutil.Ref) dagql.ObjectResult[*core.GitRepository] {
		return resolverAttach(t, f.ctx, f.srv, f.cache, name, &core.GitRepository{
			Backend: &core.LocalGitRepository{Upstream: f.parent},
			Remote:  &gitutil.Remote{Refs: refs},
		})
	}
	moved := stored("moved", &gitutil.Ref{Name: "refs/tags/v1", SHA: two})
	movedV1 := core.GitTag{Name: "refs/tags/v1", Object: two, Peeled: two}

	tags, _, err = selectGitTags(f.ctx, f.srv, moved, false)
	require.NoError(t, err)
	require.Equal(t, core.GitTags{movedV1}, tags, "its storage alone")

	tags, both, err := selectGitTags(f.ctx, f.srv, moved, true)
	require.NoError(t, err)
	require.Equal(t, core.GitTags{movedV1, v2}, tags, "its own tag of a name that the remote has too")

	// Repositories that list the same tags give one value, whichever they are.
	_, none, err := selectGitTags(f.ctx, f.srv, stored("untagged", &gitutil.Ref{Name: "HEAD", SHA: two}), true)
	require.NoError(t, err)
	digestOf := func(value dagql.ObjectResult[*core.JSONValue]) string {
		dgst, err := value.ContentPreferredDigest(f.ctx)
		require.NoError(t, err)
		return dgst.String()
	}
	require.Equal(t, digestOf(remote), digestOf(none))
	require.NotEqual(t, digestOf(remote), digestOf(both))
}
