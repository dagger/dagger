package schema

import (
	"strconv"
	"strings"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/stretchr/testify/require"
)

// Every field that makes a Git checkout carries core.GitCheckoutTimesInput, as
// the schema an engine runs declares it: the input changes the recipe digest of
// the call, so that a checkout an older engine saved, whose files have one
// time, is not served for one that times each file by its object ID.
func TestGitCheckoutFieldsCarryTheirTimesIdentity(t *testing.T) {
	e := newFollowsTestEngine(t, transferTestSalt(t), "checkout-times")
	want, err := core.GitCheckoutTimesInput.Resolver(e.ctx, nil)
	require.NoError(t, err)
	require.NotNil(t, want)

	for _, field := range []struct{ typ, name string }{
		{"GitRef", "tree"},
		{"GitRef", "__fullCheckout"},
		{"GitCommit", "tree"},
		{"GitRef", "__sparseWorkspaceTree"},
		{"GitRepository", "__sparseFiles"},
		{"WorkspaceGit", "__checkout"},
	} {
		name := field.typ + "." + field.name
		class, ok := e.srv.ObjectType(field.typ)
		require.True(t, ok, name)
		spec, ok := class.FieldSpec(field.name, "")
		require.True(t, ok, name)
		var inputs int
		for _, input := range spec.ImplicitInputs {
			if input.Name != core.GitCheckoutTimesInput.Name {
				continue
			}
			inputs++
			got, err := input.Resolver(e.ctx, nil)
			require.NoError(t, err, name)
			require.Equal(t, want, got, name)
		}
		require.Equal(t, 1, inputs, "%s declares the input once", name)
	}
}

// A remote checkout's content digest takes an entry for how the checkout times
// its files, so that a checkout of the same commit that an older engine saved,
// with the same files and other times, is not in its equivalence class.
func TestGitContentDigestTakesHowCheckoutsTimeTheirFiles(t *testing.T) {
	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*core.GitRef]{}))
	u, err := gitutil.ParseURL("https://unreachable.invalid/repository.git")
	require.NoError(t, err)
	repo := resolverAttach(t, ctx, srv, cache, "repository", &core.GitRepository{Backend: &core.RemoteGitRepository{URL: u}, URL: dagql.NonNull(dagql.String(u.Remote()))})
	sha := strings.Repeat("a", 40)
	ref := &core.GitRef{Repo: repo, Ref: &gitutil.Ref{SHA: sha, Name: "refs/heads/main"}}

	// The digest of a call before engines timed files by object ID: the same
	// inputs, without the entry.
	legacy := func(keepsGitDir bool, more ...string) string {
		inputs := []string{"gitTree", u.Remote(), sha, strconv.FormatBool(keepsGitDir)}
		return hashutil.HashStrings(append(inputs, more...)...).String()
	}
	remotes := core.MergeGitRemotes([]core.GitRemote{{Name: "origin", URL: u.Remote(), Implicit: true}}, nil)
	keeping := []string{"1", "false", "refs/heads/main", "remotes", hashutil.HashStrings(gitRemoteDigestInputs(remotes)...).String()}

	for _, tc := range []struct {
		name   string
		args   treeArgs
		legacy string
		want   string
	}{
		{
			"without .git", treeArgs{DiscardGitDir: true, Depth: 1},
			legacy(false),
			hashutil.HashStrings("gitTree", u.Remote(), sha, "false", core.GitCheckoutTimesDigestEntry).String(),
		},
		{
			"with .git", treeArgs{Depth: 1},
			legacy(true, keeping...),
			hashutil.HashStrings(append([]string{"gitTree", u.Remote(), sha, "true", core.GitCheckoutTimesDigestEntry}, keeping...)...).String(),
		},
	} {
		got, err := calcGitContentDigest(ref, tc.args)
		require.NoError(t, err, tc.name)
		require.NotEqual(t, tc.legacy, got.String(), "%s: the digest of the same inputs without the entry", tc.name)
		require.Equal(t, tc.want, got.String(), tc.name)
	}
}
