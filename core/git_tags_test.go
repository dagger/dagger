package core

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/util/gitutil"
)

func TestGitTags(t *testing.T) {
	oid := func(c string) string { return strings.Repeat(c, 40) }
	const notUTF8 = "refs/tags/v\xe9"
	remote := &gitutil.Remote{Refs: []*gitutil.Ref{
		{Name: "HEAD", SHA: oid("a")},
		{Name: "refs/heads/main", SHA: oid("a")},
		{Name: "refs/tags/v2", SHA: oid("b")},
		{Name: "refs/tags/v2^{}", SHA: oid("a")},
		{Name: "refs/tags/v1", SHA: oid("a")},
		{Name: "refs/tags/tags/v1", SHA: oid("d")},
		{Name: notUTF8, SHA: oid("a")},
	}}
	tags := ListGitTags(remote)
	require.Equal(t, GitTags{
		{Name: "refs/tags/tags/v1", Object: oid("d"), Peeled: oid("d")},
		{Name: "refs/tags/v1", Object: oid("a"), Peeled: oid("a")},
		{Name: "refs/tags/v2", Object: oid("b"), Peeled: oid("a")},
		{Name: notUTF8, Object: oid("a"), Peeled: oid("a")},
	}, tags)

	t.Run("names mean what they do in a listing", func(t *testing.T) {
		for _, name := range []string{"v1", "tags/v1", "refs/tags/v1", "tags/tags/v1", "v2", "v\xe9", "refs/v1", "main", "v3", ""} {
			tag, found := tags.Lookup(name)
			ref, err := remote.Tags().Lookup(name)
			require.Equal(t, err == nil, found, "%q", name)
			if found {
				require.Equal(t, ref.Name, tag.Name, "%q", name)
			}
		}
	})

	t.Run("a call can hand them to another", func(t *testing.T) {
		value, err := tags.JSONValue()
		require.NoError(t, err)
		decoded, err := GitTagsFromJSONValue(value)
		require.NoError(t, err)
		require.Equal(t, tags, decoded)

		none, err := GitTags(nil).JSONValue()
		require.NoError(t, err)
		decoded, err = GitTagsFromJSONValue(none)
		require.NoError(t, err)
		require.Empty(t, decoded)
	})

	t.Run("identified by names and objects", func(t *testing.T) {
		reordered := &gitutil.Remote{Refs: append([]*gitutil.Ref{remote.Refs[4]}, remote.Refs...)}
		reordered.Refs = append(reordered.Refs[:5], reordered.Refs[6:]...)
		require.Equal(t, tags.Digest(), ListGitTags(reordered).Digest())

		again := append(GitTags(nil), tags...)
		again[2].Object = oid("c") // The same tag made anew at the same commit.
		require.NotEqual(t, tags.Digest(), again.Digest())
		require.NotEqual(t, tags.Digest(), tags[1:].Digest())
	})

	t.Run("a repository's own win over its upstream's", func(t *testing.T) {
		merged := tags[1:3].WithUpstream(GitTags{
			{Name: "refs/tags/v0", Object: oid("e"), Peeled: oid("e")},
			{Name: "refs/tags/v2", Object: oid("e"), Peeled: oid("e")},
		})
		require.Equal(t, GitTags{
			{Name: "refs/tags/v0", Object: oid("e"), Peeled: oid("e")}, tags[1], tags[2],
		}, merged)
		require.Len(t, tags, 4)
	})
}

// Every reader of a repository's tags gets them out of a listing that was
// encoded: a remote's is held so in the session, and a stored repository's in the
// engine's saved cache.
func TestGitTagsOfEncodedListings(t *testing.T) {
	oid := func(c string) string { return strings.Repeat(c, 40) }
	remote := &gitutil.Remote{Refs: []*gitutil.Ref{
		{Name: "HEAD", SHA: oid("a")},
		{Name: "refs/tags/v\xe9", SHA: oid("b")},
		{Name: "refs/tags/v\xe9^{}", SHA: oid("a")},
		{Name: "refs/tags/v\xea", SHA: oid("c")},
		{Name: "refs/tags/v\xea^{}", SHA: oid("d")},
	}}
	tags := ListGitTags(remote)
	require.Len(t, tags, 2)

	env := newPersistedFamiliesTestEnv(t, "git-listing")
	ctx, cache, srv := env.open(t)
	for _, wantHit := range []bool{false, true} {
		listed, hit, err := cachedGitRemote(ctx, cache, env.session, "listing", func(context.Context) (*gitutil.Remote, error) { return remote, nil })
		require.NoError(t, err)
		require.Equal(t, wantHit, hit)
		require.Equal(t, tags, ListGitTags(listed))
	}

	dir := env.directory(t, ctx, cache, srv, "source", "source-snapshot")
	repo := env.attach(t, ctx, cache, srv, "repo", &GitRepository{Backend: &LocalGitRepository{Directory: dir}, Remote: remote})
	repoID := persistedRowID(t, cache, repo)
	ctx, cache, srv = env.restart(t, ctx, cache)
	loaded, err := cache.LoadResultByResultID(ctx, env.session, srv, repoID)
	require.NoError(t, err)
	listed, err := loaded.Unwrap().(*GitRepository).LoadStorageRemote(ctx)
	require.NoError(t, err)
	require.Equal(t, tags, ListGitTags(listed))
}
