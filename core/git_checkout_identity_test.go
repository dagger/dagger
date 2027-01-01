package core

import (
	"context"
	"strings"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
)

// savedByOlderEngine marks a call as one an older engine made, whose
// checkout times every file the same. The fields these tests install give such
// a call another value for GitCheckoutTimesInput. A real older engine's call
// carries no such input at all, which TestHasGitCheckoutTimesInput covers.
type savedByOlderEngine struct{}

// gitCheckoutTimesInputForTest is GitCheckoutTimesInput, except that a call
// made under savedByOlderEngine does not carry its value.
var gitCheckoutTimesInputForTest = dagql.ImplicitInput{
	Name: GitCheckoutTimesInput.Name,
	Resolver: func(ctx context.Context, args map[string]dagql.Input) (dagql.Input, error) {
		if ctx.Value(savedByOlderEngine{}) != nil {
			return dagql.NewString("fixed"), nil
		}
		return GitCheckoutTimesInput.Resolver(ctx, args)
	},
}

// installGitRefTreeForTest installs GitRef.tree as the checkout tests select
// it, declared as production declares it, answering with seed.
func installGitRefTreeForTest(srv *dagql.Server, seed dagql.ObjectResult[*Directory]) {
	dagql.Fields[*GitRef]{dagql.Func("tree", func(context.Context, *GitRef, struct{ DiscardGitDir bool }) (*Directory, error) {
		return seed.Self(), nil
	}).WithInput(gitCheckoutTimesInputForTest).IsPersistable()}.Install(srv)
}

func TestHasGitCheckoutTimesInput(t *testing.T) {
	str := func(s string) *dagql.ResultCallLiteral {
		return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: s}
	}
	input := func(name string, value *dagql.ResultCallLiteral) *dagql.ResultCallArg {
		return &dagql.ResultCallArg{Name: name, Value: value}
	}
	frame := func(inputs ...*dagql.ResultCallArg) *dagql.ResultCall {
		return &dagql.ResultCall{Field: "tree", ImplicitInputs: inputs}
	}

	// The input as the field resolves it.
	resolved, err := GitCheckoutTimesInput.Resolver(t.Context(), nil)
	require.NoError(t, err)
	require.Equal(t, dagql.NewString(gitCheckoutTimesInputValue), resolved)

	require.True(t, hasGitCheckoutTimesInput(frame(input(GitCheckoutTimesInput.Name, str(gitCheckoutTimesInputValue)))))
	require.True(t, hasGitCheckoutTimesInput(frame(
		input("cachePerClient", str("client")),
		input(GitCheckoutTimesInput.Name, str(gitCheckoutTimesInputValue)),
	)), "among other inputs")

	// What an older engine's call is: no such input, or another value.
	require.False(t, hasGitCheckoutTimesInput(nil))
	require.False(t, hasGitCheckoutTimesInput(frame()))
	require.False(t, hasGitCheckoutTimesInput(frame(input("cachePerClient", str("client")))))
	require.False(t, hasGitCheckoutTimesInput(frame(nil)))
	require.False(t, hasGitCheckoutTimesInput(frame(input(GitCheckoutTimesInput.Name, nil))))
	require.False(t, hasGitCheckoutTimesInput(frame(input(GitCheckoutTimesInput.Name, str("fixed")))))
	require.False(t, hasGitCheckoutTimesInput(frame(input(GitCheckoutTimesInput.Name, &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindBool, BoolValue: true}))))
	require.False(t, hasGitCheckoutTimesInput(frame(input("other", str(gitCheckoutTimesInputValue)))), "the input's name matters")
}

// A pinned parent tree that an older engine saved has the same field and
// arguments as one made now, but its files carry the fixed time, which the
// unchanged files of a child would keep. Only a tree made now proves the
// parent.
func TestGitCheckoutBaseRefusesTreeFromOlderEngine(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "tree-times")
	ctx, cache, srv := env.open(t)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*GitRef]{}))
	parent := gitCheckoutIdentityParent(t, env, ctx, cache, srv)
	seed := env.directory(t, ctx, cache, srv, "canonical-seed", "canonical-snapshot")
	installGitRefTreeForTest(srv, seed)

	sel := dagql.Selector{Field: "tree", Args: []dagql.NamedInput{{Name: "discardGitDir", Value: dagql.Boolean(true)}}}
	var current, older dagql.ObjectResult[*Directory]
	require.NoError(t, srv.Select(ctx, parent, &current, sel))
	require.NoError(t, srv.Select(context.WithValue(ctx, savedByOlderEngine{}, true), parent, &older, sel))
	require.NotEqual(t, persistedRowID(t, cache, current), persistedRowID(t, cache, older), "the identity separates the two results")

	sha := strings.Repeat("b", 40)
	require.NoError(t, (&GitCheckoutBase{Parent: parent, Tree: current, CommitSHA: sha}).validateTree(ctx))
	require.Error(t, (&GitCheckoutBase{Parent: parent, Tree: older, CommitSHA: sha}).validateTree(ctx))
	require.Nil(t, (&GitCheckoutBase{Parent: parent, Tree: older, CommitSHA: sha}).provenTree(ctx).Self(), "an unproven tree is dropped, not kept")
	require.NotNil(t, (&GitCheckoutBase{Parent: parent, Tree: current, CommitSHA: sha}).provenTree(ctx).Self())
}

// A retained checkout, or its .git directory, is a base of a child only when
// it was made now, for the same reason.
func TestGitContentsCheckoutBaseRefusesCheckoutFromOlderEngine(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "contents-times")
	ctx, cache, srv := env.open(t)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*GitRef]{}))
	parent := gitCheckoutIdentityParent(t, env, ctx, cache, srv)
	checkout := env.directory(t, ctx, cache, srv, "checkout-seed", "checkout-snapshot")
	gitDir := attachStoredSnapshotTestValue(t, ctx, cache, srv, env.session, "git-dir-seed", storedSnapshotTestValue("Directory", "git-dir-snapshot", "/.git", false), true).(dagql.ObjectResult[*Directory])
	fullCheckout := func(context.Context, *GitRef, struct{}) (*Directory, error) { return checkout.Self(), nil }
	for _, field := range []string{"__fullCheckout", "__taggedCheckout"} {
		dagql.Fields[*GitRef]{dagql.Func(field, fullCheckout).WithInput(gitCheckoutTimesInputForTest).IsPersistable()}.Install(srv)
	}
	dagql.Fields[*Directory]{dagql.Func("directory", func(context.Context, *Directory, struct{ Path string }) (*Directory, error) {
		return gitDir.Self(), nil
	}).IsPersistable()}.Install(srv)

	older := context.WithValue(ctx, savedByOlderEngine{}, true)
	for _, tc := range []struct {
		name      string
		field     string
		ctx       context.Context
		kind      string
		worktree  string
		supported bool
	}{
		{"current", "__fullCheckout", ctx, "checkout", "/", true},
		{"current with tags", "__taggedCheckout", ctx, "checkout", "/", true},
		{"older", "__fullCheckout", older, "checkout-without-object-id-times", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var retained, retainedGit dagql.ObjectResult[*Directory]
			require.NoError(t, srv.Select(tc.ctx, parent, &retained, dagql.Selector{Field: tc.field}))
			base, worktree, kind, err := gitContentsCheckoutBase(ctx, srv, retained)
			require.NoError(t, err)
			require.Equal(t, tc.kind, kind)
			require.Equal(t, tc.worktree, worktree)
			require.Equal(t, tc.supported, base.Self() != nil)

			require.NoError(t, srv.Select(tc.ctx, retained, &retainedGit, dagql.Selector{Field: "directory", Args: []dagql.NamedInput{{Name: "path", Value: dagql.NewString(".git")}}}))
			base, worktree, kind, err = gitContentsCheckoutBase(ctx, srv, retainedGit)
			require.NoError(t, err)
			require.Equal(t, tc.supported, base.Self() != nil)
			if tc.supported {
				require.Equal(t, "checkout-git-dir", kind)
				require.Equal(t, "/", worktree)
			} else {
				require.Equal(t, tc.kind, kind)
			}
		})
	}
}

// gitCheckoutIdentityParent is a remote ref, the parent of a checkout.
func gitCheckoutIdentityParent(t *testing.T, env *persistedFamiliesTestEnv, ctx context.Context, cache *dagql.Cache, srv *dagql.Server) dagql.ObjectResult[*GitRef] {
	t.Helper()
	url, err := gitutil.ParseURL("https://example.com/repo.git")
	require.NoError(t, err)
	remote := &RemoteGitRepository{URL: url, Platform: Platform{OS: "linux", Architecture: "amd64"}}
	repo := env.attach(t, ctx, cache, srv, "remote-repo", &GitRepository{Backend: remote, Remote: &gitutil.Remote{}}).(dagql.ObjectResult[*GitRepository])
	ref := &gitutil.Ref{SHA: strings.Repeat("a", 40)}
	return env.attach(t, ctx, cache, srv, "remote-ref", &GitRef{Repo: repo, Ref: ref, Backend: &RemoteGitRef{Ref: ref, repo: remote}}).(dagql.ObjectResult[*GitRef])
}
