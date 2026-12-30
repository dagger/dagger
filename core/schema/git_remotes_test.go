package schema

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
)

func TestGitRemotesListRetainsSource(t *testing.T) {
	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass[*core.GitRemoteHandle](srv))
	s := &gitSchema{}
	lookups := 0
	dagql.Fields[*core.GitRepository]{
		dagql.NodeFunc("remotes", s.remotes),
		dagql.NodeFunc("remote", func(ctx context.Context, parent dagql.ObjectResult[*core.GitRepository], args gitRemoteArgs) (dagql.ObjectResult[*core.GitRemoteHandle], error) {
			lookups++
			return s.remote(ctx, parent, args)
		}),
	}.Install(srv)
	upstream := ""
	remotes := make([]core.GitRemote, 32)
	for i := range remotes {
		remotes[i] = core.GitRemote{Name: fmt.Sprintf("remote-%02d", i), URL: fmt.Sprintf("https://example.test/repo-%02d", i)}
	}
	parent := resolverAttach(t, ctx, srv, cache, "repository", &core.GitRepository{Remotes: remotes, UpstreamRemote: &upstream})
	list, err := parent.Select(ctx, srv, dagql.Selector{Field: "remotes"})
	require.NoError(t, err)
	for i, remote := range remotes {
		item, err := list.NthValue(ctx, i+1)
		require.NoError(t, err)
		handle, ok := dagql.UnwrapAs[*core.GitRemoteHandle](item)
		require.True(t, ok)
		require.Equal(t, remote.Name, handle.Name.String())
		require.Equal(t, remote.URL, handle.URL)
		require.Same(t, parent.Self(), handle.Source.Self())
		id, err := item.ID()
		require.NoError(t, err)
		loaded, err := srv.Load(ctx, id)
		require.NoError(t, err)
		restored, ok := dagql.UnwrapAs[*core.GitRemoteHandle](loaded)
		require.True(t, ok)
		require.Same(t, parent.Self(), restored.Source.Self())
	}
	require.Zero(t, lookups, "listing must use its configuration read rather than look up every remote again")
}

func TestCapturedGitRemoteNames(t *testing.T) {
	for _, name := range []string{"team/trunk", "team.fork", "-fork", "origin", "", "bad..name", "bad name", "bad\nname"} {
		t.Run(name, func(t *testing.T) {
			remotes, err := json.Marshal([]core.GitRemote{{Name: name, URL: "https://example.test/repo"}})
			require.NoError(t, err)
			repo, err := (&gitSchema{}).withRemoteSelection(t.Context(), &core.GitRepository{}, gitRemoteSelectionArgs{Remotes: string(remotes), UpstreamRemote: name})
			if name == "team/trunk" || name == "team.fork" || name == "-fork" || name == "origin" {
				require.NoError(t, err)
				require.Equal(t, name, repo.Remotes[0].Name)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestGitRefAndCommitPreserveRemoteIdentity(t *testing.T) {
	for _, kind := range []string{"ref", "commit"} {
		for _, input := range []string{"selection", "capability", "routing"} {
			t.Run(kind+"/"+input, func(t *testing.T) {
				ctx, srv, cache, _ := resolverOutputFixture(t)
				srv.InstallObject(dagql.NewClass[*core.GitRef](srv))
				srv.InstallObject(dagql.NewClass[*core.GitCommit](srv))
				srv.InstallObject(dagql.NewClass[*core.Secret](srv))
				s := &gitSchema{}
				dagql.Fields[*core.GitRepository]{
					dagql.NodeFunc("__resolvedRef", s.resolvedRef).View(AllVersion),
					dagql.NodeFunc("commit", s.commit).View(AllVersion),
				}.Install(srv)
				dir := &core.Directory{Dir: new(core.LazyAccessor[string, *core.Directory]), Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory])}
				dir.SetPath("/")
				dir.SetSnapshot(nil)
				storage := resolverAttach(t, ctx, srv, cache, "storage", dir)
				url, err := gitutil.ParseURL("https://unreachable.invalid/repository.git")
				require.NoError(t, err)
				sha := strings.Repeat("a", 40)
				var previousDigests []string
				count := 4
				if input == "routing" {
					count = 2
				}
				for i := range count {
					backend := &core.LocalGitRepository{Directory: storage}
					repo := &core.GitRepository{
						Backend: backend,
						URL:     dagql.NonNull(dagql.String(url.Remote())),
						Remotes: []core.GitRemote{{Name: "fork", URL: url.Remote()}, {Name: "trunk", URL: "https://unreachable.invalid/trunk.git"}},
					}
					if input == "routing" {
						repo.Remotes = []core.GitRemote{{Name: "origin", URL: url.Remote(), Implicit: i == 1}}
					} else if input == "selection" {
						// An absent hint and a captured detached HEAD are distinct too:
						// only the former may discover tracking configuration from storage.
						if i > 0 {
							upstream := []string{"", "fork", "trunk"}[i-1]
							repo.UpstreamRemote = &upstream
						}
					} else if i > 0 {
						// Identical storage can be supplied without a source capability,
						// or derived from differently authenticated remote repositories.
						name := "source-" + strconv.Itoa(i)
						token := resolverAttach(t, ctx, srv, cache, "token-"+name, &core.Secret{Handle: dagql.SessionResourceHandle(name)})
						backend.Upstream = resolverAttach(t, ctx, srv, cache, name, &core.GitRepository{
							Backend: &core.RemoteGitRepository{URL: url, AuthToken: token},
							URL:     repo.URL,
						})
					}
					parent := resolverAttach(t, ctx, srv, cache, "repository-"+strconv.Itoa(i), repo)
					var resultDigest string
					var retained dagql.ObjectResult[*core.GitRepository]
					if kind == "ref" {
						var ref dagql.ObjectResult[*core.GitRef]
						require.NoError(t, srv.Select(ctx, parent, &ref, dagql.Selector{Field: "__resolvedRef", Args: []dagql.NamedInput{
							{Name: "name", Value: dagql.String("refs/heads/main")}, {Name: "commit", Value: dagql.String(sha)},
						}}))
						retained = ref.Self().Repo
						digest, err := ref.ContentPreferredDigest(ctx)
						require.NoError(t, err)
						resultDigest = digest.String()
					} else {
						var commit dagql.ObjectResult[*core.GitCommit]
						require.NoError(t, srv.Select(ctx, parent, &commit, dagql.Selector{Field: "commit", Args: []dagql.NamedInput{
							{Name: "id", Value: dagql.String(sha)},
						}}))
						retained = commit.Self().Repo
						digest, err := commit.ContentPreferredDigest(ctx)
						require.NoError(t, err)
						resultDigest = digest.String()
					}
					require.Equal(t, repo.UpstreamRemote, retained.Self().UpstreamRemote)
					require.Same(t, backend.Upstream.Self(), core.GitUpstream(retained).Self())
					require.NotContains(t, previousDigests, resultDigest, "different remote selection or authority must not share cached refs or commits")
					previousDigests = append(previousDigests, resultDigest)
				}
			})
		}
	}
}

// The ancestor found for two heads is one result, so what is read of it is read
// once. It is none with a detached HEAD of the same commit, whose remote may be
// reached with known hosts that a ref's identity leaves out: asRepository on the
// ancestor would return the HEAD's repository.
func TestGitCommonAncestorIdentity(t *testing.T) {
	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass[*core.GitRef](srv))
	sha := strings.Repeat("a", 40)
	s := &gitSchema{mergeBase: func(ctx context.Context, ref, _ *core.GitRef) (*core.GitRef, error) {
		found := &gitutil.Ref{SHA: sha}
		backend, err := ref.Repo.Self().Backend.Get(ctx, found)
		return &core.GitRef{Repo: ref.Repo, Backend: backend, Ref: found}, err
	}}
	dagql.Fields[*core.GitRepository]{
		dagql.NodeFunc("__resolvedRef", s.resolvedRef).View(AllVersion),
	}.Install(srv)
	dagql.Fields[*core.GitRef]{
		dagql.NodeFunc("commonAncestor", s.commonAncestor).FollowsFromInputs(),
		dagql.NodeFunc("asRepository", s.gitRefAsRepository).FollowsFromInputs(),
	}.Install(srv)
	url, err := gitutil.ParseURL("https://unreachable.invalid/repository.git")
	require.NoError(t, err)

	repository := func(name, knownHosts string) dagql.ObjectResult[*core.GitRepository] {
		return resolverAttach(t, ctx, srv, cache, name, &core.GitRepository{
			Backend: &core.RemoteGitRepository{URL: url, SSHKnownHosts: knownHosts},
			URL:     dagql.NonNull(dagql.String(url.Remote())),
		})
	}
	ref := func(repo dagql.ObjectResult[*core.GitRepository], name, commit string) (ref dagql.ObjectResult[*core.GitRef]) {
		require.NoError(t, srv.Select(ctx, repo, &ref, dagql.Selector{Field: "__resolvedRef", Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(name)}, {Name: "commit", Value: dagql.String(commit)},
		}}))
		return ref
	}
	knownHosts := func(ref dagql.ObjectResult[*core.GitRef]) string {
		var repo dagql.ObjectResult[*core.GitRepository]
		require.NoError(t, srv.Select(ctx, ref, &repo, dagql.Selector{Field: "asRepository"}))
		return repo.Self().Backend.(*core.RemoteGitRepository).SSHKnownHosts
	}

	require.Equal(t, "host key", knownHosts(ref(repository("pinned", "host key"), "", sha)))

	plain := repository("plain", "")
	main := ref(plain, "refs/heads/main", strings.Repeat("b", 40))
	mainID, err := main.ID()
	require.NoError(t, err)
	ancestor := func(head string) (found dagql.ObjectResult[*core.GitRef]) {
		require.NoError(t, srv.Select(ctx, ref(plain, "refs/heads/"+head, strings.Repeat(head, 40)), &found, dagql.Selector{
			Field: "commonAncestor",
			Args:  []dagql.NamedInput{{Name: "other", Value: dagql.NewID[*core.GitRef](mainID)}},
		}))
		return found
	}
	first, second := ancestor("c"), ancestor("d")
	require.Empty(t, knownHosts(first), "the ancestor's repository is that of a HEAD reached another way")

	firstDigest, err := first.ContentPreferredDigest(ctx)
	require.NoError(t, err)
	secondDigest, err := second.ContentPreferredDigest(ctx)
	require.NoError(t, err)
	require.Equal(t, firstDigest, secondDigest)
}
