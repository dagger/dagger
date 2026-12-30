package schema

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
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
		{"GitRef", "__taggedCheckout"},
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

// An older engine put tags in a checkout whose call didn't ask for them, by the
// same fields with the same arguments. What it saved isn't served for a checkout
// without tags: the call of one that has none, and a remote's content digest of it,
// say so.
func TestGitCheckoutWithoutTagsHasItsOwnIdentity(t *testing.T) {
	e := newFollowsTestEngine(t, transferTestSalt(t), "checkout-tags")
	for _, field := range []struct {
		typ, name string
		declares  bool
	}{
		{"GitRef", "__fullCheckout", true},
		{"WorkspaceGit", "__checkout", true},
		{"GitRef", "__taggedCheckout", false},
		{"GitRef", "tree", false},
		{"GitCommit", "tree", false},
	} {
		name := field.typ + "." + field.name
		class, ok := e.srv.ObjectType(field.typ)
		require.True(t, ok, name)
		spec, ok := class.FieldSpec(field.name, "")
		require.True(t, ok, name)
		require.Equal(t, field.declares, slices.ContainsFunc(spec.ImplicitInputs, func(input dagql.ImplicitInput) bool {
			return input.Name == core.GitCheckoutTagsInput.Name
		}), name)
	}

	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass[*core.GitRef](srv))
	srv.InstallObject(dagql.NewClass[*core.GitCommit](srv))
	s := &gitSchema{}
	installGitTagSnapshot(srv)
	dagql.Fields[*core.GitRef]{dagql.NodeFuncWithDynamicInputs("tree", s.tree, s.treeCacheKey).View(AllVersion)}.Install(srv)
	dagql.Fields[*core.GitCommit]{dagql.NodeFuncWithDynamicInputs("tree", s.commitTree, s.commitTreeCacheKey).View(AllVersion)}.Install(srv)
	dagql.Fields[*core.GitRepository]{dagql.NodeFunc("ref", s.ref).View(AllVersion)}.Install(srv)
	u, err := gitutil.ParseURL("https://unreachable.invalid/repository.git")
	require.NoError(t, err)
	cacheGitRemoteListing(t, ctx, cache, u, &gitutil.Remote{})
	sha := strings.Repeat("a", 40)
	repo := resolverAttach(t, ctx, srv, cache, "repository", &core.GitRepository{Backend: &core.RemoteGitRepository{URL: u}, URL: dagql.NonNull(dagql.String(u.Remote()))})
	backend, err := repo.Self().Backend.Get(ctx, &gitutil.Ref{SHA: sha})
	require.NoError(t, err)
	ref := resolverAttach(t, ctx, srv, cache, "ref", &core.GitRef{Repo: repo, Ref: &gitutil.Ref{SHA: sha, Name: sha}, Backend: backend})
	commit := resolverAttach(t, ctx, srv, cache, "commit", &core.GitCommit{Repo: repo, Ref: &gitutil.Ref{SHA: sha}, Backend: backend})
	full, tags, discard := followsArg("depth", dagql.Int(0)), followsArg("includeTags", dagql.Boolean(true)), followsArg("discardGitDir", dagql.Boolean(true))
	for _, tc := range []struct {
		name string
		args []dagql.NamedInput
		says bool
	}{
		{"full history", []dagql.NamedInput{full}, true},
		{"shallow", nil, true},
		{"shallow with tags", []dagql.NamedInput{tags}, false},
		{"full history without .git", []dagql.NamedInput{full, discard}, false},
		{"shallow without .git", []dagql.NamedInput{discard}, false},
	} {
		for _, parent := range []dagql.AnyObjectResult{ref, commit} {
			name := parent.Type().Name() + " " + tc.name
			var tree dagql.ObjectResult[*core.Directory]
			require.NoError(t, srv.Select(ctx, parent, &tree, dagql.Selector{Field: "tree", Args: tc.args}), name)
			frame, err := tree.ResultCall()
			require.NoError(t, err, name)
			require.Equal(t, tc.says, slices.ContainsFunc(frame.ImplicitInputs, func(input *dagql.ResultCallArg) bool {
				return input.Name == core.GitCheckoutTagsInput.Name
			}), name)
		}
	}

	remotes := core.MergeGitRemotes([]core.GitRemote{{Name: "origin", URL: u.Remote(), Implicit: true}}, nil)
	for _, depth := range []int{0, 1} {
		older := hashutil.HashStrings("gitTree", u.Remote(), sha, "true", core.GitCheckoutTimesDigestEntry,
			strconv.Itoa(depth), "false", sha, "remotes", hashutil.HashStrings(gitRemoteDigestInputs(remotes)...).String())
		got, err := calcGitContentDigest(ref.Self(), true, depth, nil)
		require.NoError(t, err)
		require.NotEqual(t, older, got, "depth %d", depth)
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
	keeping := func(tags string) []string {
		return []string{"1", tags, "refs/heads/main", "remotes", hashutil.HashStrings(gitRemoteDigestInputs(remotes)...).String()}
	}

	for _, tc := range []struct {
		name        string
		keepsGitDir bool
		legacy      string
		want        string
	}{
		{
			"without .git", false,
			legacy(false),
			hashutil.HashStrings("gitTree", u.Remote(), sha, "false", core.GitCheckoutTimesDigestEntry).String(),
		},
		{
			"with .git", true,
			legacy(true, keeping("false")...),
			hashutil.HashStrings(append([]string{"gitTree", u.Remote(), sha, "true", core.GitCheckoutTimesDigestEntry}, keeping(core.GitCheckoutTagsDigestEntry)...)...).String(),
		},
	} {
		got, err := calcGitContentDigest(ref, tc.keepsGitDir, 1, nil)
		require.NoError(t, err, tc.name)
		require.NotEqual(t, tc.legacy, got.String(), "%s: the digest of the same inputs without the entry", tc.name)
		require.Equal(t, tc.want, got.String(), tc.name)
	}
}

// The content digest of a remote's tree with tags takes the whole listing that
// its tags are chosen from: an annotated tag made anew at the same commit is
// another tree.
func TestGitContentDigestTakesTags(t *testing.T) {
	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass(srv, dagql.ClassOpts[*core.GitRef]{}))
	u, err := gitutil.ParseURL("https://unreachable.invalid/repository.git")
	require.NoError(t, err)
	repo := resolverAttach(t, ctx, srv, cache, "repository", &core.GitRepository{Backend: &core.RemoteGitRepository{URL: u}, URL: dagql.NonNull(dagql.String(u.Remote()))})
	sha := strings.Repeat("a", 40)
	ref := &core.GitRef{Repo: repo, Ref: &gitutil.Ref{SHA: sha, Name: "refs/heads/main"}}
	tagged := func(object string) *core.GitTags {
		return &core.GitTags{{Name: "refs/tags/v1", Object: strings.Repeat(object, 40), Peeled: sha}}
	}
	digests := map[string]string{}
	for name, tags := range map[string]*core.GitTags{
		"without tags": nil,
		"no tags":      {},
		"tag":          tagged("b"),
		"tag anew":     tagged("c"),
	} {
		dgst, err := calcGitContentDigest(ref, true, 1, tags)
		require.NoError(t, err, name)
		for other, seen := range digests {
			require.NotEqual(t, seen, dgst.String(), "%s and %s", name, other)
		}
		digests[name] = dgst.String()
	}
}

// A remote's tree with .git is named before it is made by what its ref or commit
// is, however that was come by, and by the history and tags it is to have.
func TestRemoteGitTreeManifest(t *testing.T) {
	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass[*core.GitRef](srv))
	srv.InstallObject(dagql.NewClass[*core.GitCommit](srv))
	s := &gitSchema{}
	installGitTagSnapshot(srv)
	u, err := gitutil.ParseURL("https://unreachable.invalid/repository.git")
	require.NoError(t, err)
	cacheGitRemoteListing(t, ctx, cache, u, &gitutil.Remote{})
	repo := resolverAttach(t, ctx, srv, cache, "repository", &core.GitRepository{Backend: &core.RemoteGitRepository{URL: u}, URL: dagql.NonNull(dagql.String(u.Remote()))})
	sha := strings.Repeat("a", 40)
	refOf := func(field, content string) dagql.ObjectResult[*core.GitRef] {
		ref, err := resolverAttach(t, ctx, srv, cache, field, &core.GitRef{Repo: repo, Ref: &gitutil.Ref{SHA: sha, Name: sha}}).
			WithContentDigest(ctx, hashutil.HashStrings(content))
		require.NoError(t, err)
		return ref
	}
	manifest := func(ref dagql.ObjectResult[*core.GitRef], args treeArgs) string {
		t.Helper()
		req := &dagql.CallRequest{ResultCall: &dagql.ResultCall{}}
		require.NoError(t, s.treeCacheKey(ctx, ref, args, req))
		if len(req.ExtraDigests) == 0 {
			return ""
		}
		require.Len(t, req.ExtraDigests, 1)
		require.Equal(t, call.ExtraDigestLabelManifest, req.ExtraDigests[0].Label)
		return req.ExtraDigests[0].Digest.String()
	}
	ref := refOf("ref", "ref")
	want := manifest(ref, treeArgs{Depth: 0})
	require.NotEmpty(t, want)
	require.Equal(t, want, manifest(refOf("ref-of-another-run", "ref"), treeArgs{Depth: 0}))
	require.Equal(t, want, manifest(ref, treeArgs{Depth: -1}), "the full history either way")
	require.Empty(t, manifest(ref, treeArgs{Depth: 0, DiscardGitDir: true}))

	commit, err := resolverAttach(t, ctx, srv, cache, "commit", &core.GitCommit{Repo: repo, Ref: &gitutil.Ref{SHA: sha}}).WithContentDigest(ctx, hashutil.HashStrings("commit"))
	require.NoError(t, err)
	req := &dagql.CallRequest{ResultCall: &dagql.ResultCall{}}
	require.NoError(t, s.commitTreeCacheKey(ctx, commit, commitTreeArgs{Depth: 0}, req))
	require.Len(t, req.ExtraDigests, 1)

	seen := map[string]string{want: "full history"}
	for name, got := range map[string]string{
		"another ref":                 manifest(refOf("other", "other"), treeArgs{Depth: 0}),
		"a commit":                    req.ExtraDigests[0].Digest.String(),
		"shallow":                     manifest(ref, treeArgs{Depth: 1}),
		"tags of a remote with none":  manifest(ref, treeArgs{Depth: 0, IncludeTags: true}),
		"shallow, tags of the remote": manifest(ref, treeArgs{Depth: 1, IncludeTags: true}),
	} {
		require.NotEmpty(t, got, name)
		require.Empty(t, seen[got], name)
		seen[got] = name
	}
}

// The cache takes trees of one manifest for one tree. So two refs whose credentials
// came of two runs of one step have two, though each has the same content-preferred
// digest, unless the credentials say that they are the same.
func TestRemoteGitTreeManifestTellsRunsOfItsCredentialsApart(t *testing.T) {
	u, err := gitutil.ParseURL("https://unreachable.invalid/repository.git")
	require.NoError(t, err)
	manifest := func(credentials digest.Digest) (manifest, preferred string) {
		t.Helper()
		ctx, srv, cache, _ := resolverOutputFixture(t)
		srv.InstallObject(dagql.NewClass[*core.GitRef](srv))
		repo := resolverAttach(t, ctx, srv, cache, "repository", &core.GitRepository{Backend: &core.RemoteGitRepository{URL: u}, URL: dagql.NonNull(dagql.String(u.Remote()))})
		made := resolverAttach(t, ctx, srv, cache, "credentials", &core.Directory{})
		if credentials != "" {
			made, err = made.WithContentDigest(ctx, credentials)
			require.NoError(t, err)
		}
		sha := strings.Repeat("a", 40)
		ref, err := resolverAttach(t, ctx, srv, cache, "ref", &core.GitRef{Repo: repo, Ref: &gitutil.Ref{SHA: sha, Name: sha}}).
			WithDigestOver(ctx, func(digests dagql.InputDigests) (digest.Digest, error) {
				over, err := digests.Of(ctx, made)
				return hashutil.HashStrings("ref", over.String()), err
			})
		require.NoError(t, err)
		name, err := ref.ContentPreferredDigest(ctx)
		require.NoError(t, err)
		req := &dagql.CallRequest{ResultCall: &dagql.ResultCall{}}
		require.NoError(t, (&gitSchema{}).treeCacheKey(ctx, ref, treeArgs{Depth: 1}, req))
		require.Len(t, req.ExtraDigests, 1)
		return req.ExtraDigests[0].Digest.String(), name.String()
	}
	one, _ := manifest(hashutil.HashStrings("same"))
	again, _ := manifest(hashutil.HashStrings("same"))
	require.Equal(t, one, again)

	one, name := manifest("")
	again, sameName := manifest("")
	require.Equal(t, name, sameName)
	require.NotEqual(t, one, again)
}
