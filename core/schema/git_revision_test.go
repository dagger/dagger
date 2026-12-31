package schema

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

type gitRevisionFixture struct {
	ctx    context.Context
	srv    *dagql.Server
	cache  *dagql.Cache
	schema *gitSchema
	repo   *core.GitRepository
	parent dagql.ObjectResult[*core.GitRepository]
	walks  []gitRevisionWalk
}

type gitRevisionWalk struct {
	base *gitutil.Ref
	rev  gitutil.Revision
}

// newGitRevisionFixture serves GitRepository.ref for a remote repository whose
// commit walk is stubbed: walking any revision yields walked. A non-nil remote
// is seeded into the session's ls-remote cache, standing in for the network.
// Without one, a call that lists the remote fails.
func newGitRevisionFixture(t *testing.T, remote *gitutil.Remote, walked string, walkErr error) *gitRevisionFixture {
	t.Helper()
	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.View = workspaceLockingVersion
	srv.InstallObject(dagql.NewClass[*core.GitRef](srv))
	f := &gitRevisionFixture{ctx: ctx, srv: srv, cache: cache}
	s := &gitSchema{walkRevision: func(_ context.Context, _ *core.GitRepository, base *gitutil.Ref, rev gitutil.Revision) (string, error) {
		f.walks = append(f.walks, gitRevisionWalk{base: base, rev: rev})
		return walked, walkErr
	}}
	f.schema = s
	dagql.Fields[*core.GitRepository]{
		dagql.NodeFunc("__resolvedRef", s.resolvedRef).View(AllVersion).IsPersistable(),
		dagql.NodeFunc("ref", s.revision).View(AllVersion).
			WithInput(gitLockScopedInput("name")).World(dagql.WorldInherited).Repeatable(),
	}.Install(srv)
	u, err := gitutil.ParseURL("https://unreachable.invalid/repository.git")
	require.NoError(t, err)
	if remote != nil {
		cacheGitRemoteListing(t, ctx, cache, u, remote)
	}
	f.repo = &core.GitRepository{
		Backend: &core.RemoteGitRepository{URL: u},
		URL:     dagql.NonNull(dagql.String(u.Remote())),
	}
	f.parent = resolverAttach(t, ctx, srv, cache, "repository", f.repo)
	return f
}

// remoteReadHook is the plan hook of a function that takes nothing.
type remoteReadHook struct{}

func (remoteReadHook) Prepare(context.Context, *dagql.CallRequest) (*dagql.ReadPlanCall, error) {
	return &dagql.ReadPlanCall{BaseSelfDigest: digest.FromString("reads a remote")}, nil
}

func (remoteReadHook) Returned(context.Context, dagql.AnyResult, func(dagql.AnyResult) bool, func(dagql.AnyResult) (dagql.ReadStepRef, bool)) (dagql.ReadReturn, error) {
	return dagql.ReadReturn{Reusable: true}, nil
}

func (remoteReadHook) Rebind(context.Context, *dagql.ReadPlanCall, dagql.ReadReturn, dagql.AnyResult, func(dagql.ReadStepRef) (dagql.AnyResult, error)) (dagql.AnyResult, error) {
	return nil, errors.New("nothing to rebind")
}

// A function that asks a remote where its ref is leaves a plan that asks again, unless the
// URL that it made the repository from has a credential in it, which no plan may keep.
func TestAPlanKeepsNoCredentialOfAGitRemote(t *testing.T) {
	for name, tc := range map[string]struct{ url, unrecorded string }{
		"no user":           {url: "https://unreachable.invalid/repository.git"},
		"a user of HTTPS":   {url: "https://token@unreachable.invalid/repository.git", unrecorded: dagql.ReadUnrecordedUnrecipeableInput},
		"a user of SSH":     {url: "ssh://git@unreachable.invalid/repository.git"},
		"a password of SSH": {url: "ssh://git:secret@unreachable.invalid/repository.git", unrecorded: dagql.ReadUnrecordedUnrecipeableInput},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGitRevisionFixture(t, nil, "", errors.New("must not walk"))
			f.srv.InstallObject(dagql.NewClass[*core.RemoteGitMirror](f.srv))
			dagql.Fields[*core.Query]{
				dagql.NodeFunc("__gitRepository", f.schema.gitRepository).FollowsFromInputs().Repeatable().View(AllVersion),
				dagql.Func("_remoteGitMirror", func(_ context.Context, _ *core.Query, args remoteGitMirrorArgs) (*core.RemoteGitMirror, error) {
					return core.NewRemoteGitMirror(args.RemoteURL), nil
				}).FollowsFromInputs().View(AllVersion),
			}.Install(f.srv)
			repository := func(ctx context.Context) (repo dagql.ObjectResult[*core.GitRepository], err error) {
				err = f.srv.Select(ctx, f.srv.Root(), &repo, dagql.Selector{
					Field: "__gitRepository",
					View:  f.srv.View,
					Args:  []dagql.NamedInput{{Name: "url", Value: dagql.NewString(tc.url)}},
				})
				return repo, err
			}
			// one that is there when the function asks for it
			repo, err := repository(f.ctx)
			require.NoError(t, err)
			lock := workspace.NewLock()
			inputs, err := gitLockInputs(repo.Self(), "main")
			require.NoError(t, err)
			require.NoError(t, lock.SetLookup(workspace.CoreLockNamespace, workspace.LockOperationGitSHA, inputs, strings.Repeat("a", 40)))

			evidence := &dagql.CacheDecision{}
			field := dagql.NodeFuncWithDynamicInputs("readsRemote", func(ctx context.Context, _ dagql.ObjectResult[*core.GitRepository], _ struct{}) (dagql.String, error) {
				repo, err := repository(ctx)
				if err != nil {
					return "", err
				}
				var ref dagql.ObjectResult[*core.GitRef]
				if err := f.srv.Select(core.WithWorkspaceLookupLockOverride(ctx, lock), repo, &ref, dagql.Selector{
					Field: "ref",
					View:  f.srv.View,
					Args:  []dagql.NamedInput{{Name: "name", Value: dagql.String("main")}},
				}); err != nil {
					return "", err
				}
				return dagql.String(ref.Self().Ref.SHA), nil
			}, func(_ context.Context, _ dagql.ObjectResult[*core.GitRepository], _ struct{}, req *dagql.CallRequest) error {
				req.CacheEvidence, req.CacheReported = evidence, true
				return nil
			}).View(AllVersion)
			field.Spec.ReadMetadata.PlanHook = remoteReadHook{}
			dagql.Fields[*core.GitRepository]{field}.Install(f.srv)

			var sha dagql.String
			require.NoError(t, f.srv.Select(f.ctx, f.parent, &sha, dagql.Selector{Field: "readsRemote", View: f.srv.View}))
			require.Equal(t, strings.Repeat("a", 40), sha.String())
			require.Equal(t, dagql.CacheOutcomeExecuted, evidence.Outcome)
			require.Equal(t, tc.unrecorded, evidence.ReadUnrecorded, evidence.ReadUnrecordedCall)
		})
	}
}

// cacheGitRemoteListing has the remote at u list what listing says, for ctx's
// session.
func cacheGitRemoteListing(t *testing.T, ctx context.Context, cache *dagql.Cache, u *gitutil.GitURL, listing *gitutil.Remote) {
	t.Helper()
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(t, err)
	_, err = cache.GetOrInitArbitrary(ctx, clientMetadata.SessionID,
		hashutil.HashStrings(clientMetadata.SessionID, u.Remote()).String(),
		func(context.Context) (any, error) {
			payload, err := json.Marshal(listing)
			return string(payload), err
		})
	require.NoError(t, err)
}

func (f *gitRevisionFixture) ref(ctx context.Context, name string, extra ...dagql.NamedInput) (dagql.ObjectResult[*core.GitRef], error) {
	var result dagql.ObjectResult[*core.GitRef]
	err := f.srv.Select(ctx, f.parent, &result, dagql.Selector{
		Field: "ref",
		View:  f.srv.View,
		Args:  append([]dagql.NamedInput{{Name: "name", Value: dagql.String(name)}}, extra...),
	})
	return result, err
}

func gitLockNames(t *testing.T, lock *workspace.Lock) []string {
	t.Helper()
	var names []string
	for _, entry := range lock.Entries() {
		require.Equal(t, workspace.LockOperationGitSHA, entry.Operation)
		require.Len(t, entry.Inputs, 2)
		names = append(names, entry.Inputs[1].(string))
	}
	return names
}

func TestGitRefRevisionUsesLockedBase(t *testing.T) {
	pinned := strings.Repeat("a", 40)
	walked := strings.Repeat("b", 40)
	f := newGitRevisionFixture(t, nil, walked, nil)

	lock := workspace.NewLock()
	inputs, err := gitLockInputs(f.repo, "HEAD")
	require.NoError(t, err)
	require.NoError(t, lock.SetLookup(workspace.CoreLockNamespace, workspace.LockOperationGitSHA, inputs, pinned))
	ctx := core.WithWorkspaceLookupLockOverride(f.ctx, lock)

	ref, err := f.ref(ctx, "HEAD~3")
	require.NoError(t, err)
	require.Equal(t, walked, ref.Self().Ref.SHA)
	require.Equal(t, walked, ref.Self().Ref.Name, "a revision resolves to a detached ref")

	require.Len(t, f.walks, 1)
	require.Equal(t, pinned, f.walks[0].base.SHA, "the base resolves through the HEAD pin, like head")
	require.Equal(t, "HEAD", f.walks[0].base.Name)
	require.Equal(t, []gitutil.RevisionStep{{Op: '~', N: 3}}, f.walks[0].rev.Steps)
	require.Equal(t, []string{"HEAD"}, gitLockNames(t, lock), "no entry for the full expression")
}

func TestGitRefRevisionWritesBaseLockOnly(t *testing.T) {
	head := strings.Repeat("c", 40)
	walked := strings.Repeat("d", 40)
	remote := &gitutil.Remote{
		Refs:    []*gitutil.Ref{{Name: "HEAD", SHA: head}, {Name: "refs/heads/main", SHA: head}},
		Symrefs: map[string]string{"HEAD": "refs/heads/main"},
	}

	for _, expr := range []string{"main~2", "main^2", "main~1^2~1"} {
		t.Run(expr, func(t *testing.T) {
			f := newGitRevisionFixture(t, remote, walked, nil)
			lock := workspace.NewLock()
			ctx := core.WithWorkspaceLookupLockOverride(f.ctx, lock)

			ref, err := f.ref(ctx, expr)
			require.NoError(t, err)
			require.Equal(t, walked, ref.Self().Ref.SHA)
			require.Equal(t, walked, ref.Self().Ref.Name)
			require.Len(t, f.walks, 1)
			require.Equal(t, head, f.walks[0].base.SHA)
			require.Equal(t, "refs/heads/main", f.walks[0].base.Name)
			require.Equal(t, expr, f.walks[0].rev.Expr)

			require.Equal(t, []string{"main"}, gitLockNames(t, lock), "only the base is locked, as ref(name: \"main\") would be")
			inputs, err := gitLockInputs(f.repo, "main")
			require.NoError(t, err)
			value, ok := lock.GetLookup(workspace.CoreLockNamespace, workspace.LockOperationGitSHA, inputs)
			require.True(t, ok)
			require.Equal(t, head, value, "the base pin records the base commit, not the walked one")
		})
	}
}

func TestGitRefRevisionFullSHABase(t *testing.T) {
	base := strings.Repeat("e", 40)
	walked := strings.Repeat("f", 40)
	f := newGitRevisionFixture(t, nil, walked, nil)
	lock := workspace.NewLock()
	ctx := core.WithWorkspaceLookupLockOverride(f.ctx, lock)

	ref, err := f.ref(ctx, base+"~2^2")
	require.NoError(t, err)
	require.Equal(t, walked, ref.Self().Ref.SHA)
	require.Len(t, f.walks, 1)
	require.Equal(t, base, f.walks[0].base.SHA)
	require.Empty(t, lock.Entries(), "a full SHA base is never locked")

	scope, err := gitLockScopedInput("name").Resolver(ctx, map[string]dagql.Input{"name": dagql.String(base + "~2^2")})
	require.NoError(t, err)
	require.Equal(t, dagql.NewString(""), scope, "a revision of a full SHA is shared across clients")
}

func TestGitRefRevisionPinnedCommit(t *testing.T) {
	pinned := strings.Repeat("1", 40)
	f := newGitRevisionFixture(t, nil, "", errors.New("must not walk"))

	ref, err := f.ref(f.ctx, "main~2", dagql.NamedInput{Name: "commit", Value: dagql.String(pinned)})
	require.NoError(t, err)
	require.Equal(t, pinned, ref.Self().Ref.SHA)
	require.Equal(t, pinned, ref.Self().Ref.Name)
	require.Empty(t, f.walks)
}

func TestGitRefRevisionErrors(t *testing.T) {
	head := strings.Repeat("2", 40)
	remote := &gitutil.Remote{
		Refs:    []*gitutil.Ref{{Name: "HEAD", SHA: head}, {Name: "refs/heads/main", SHA: head}},
		Symrefs: map[string]string{"HEAD": "refs/heads/main"},
	}

	t.Run("unsupported syntax", func(t *testing.T) {
		for _, expr := range []string{"HEAD^{tree}", "main@{1}", "HEAD:go.mod", "main..HEAD", "HEAD^!", "HEAD~x"} {
			f := newGitRevisionFixture(t, remote, "", errors.New("must not walk"))
			lock := workspace.NewLock()
			_, err := f.ref(core.WithWorkspaceLookupLockOverride(f.ctx, lock), expr)
			require.ErrorIs(t, err, gitutil.ErrInvalidRevision, expr)
			require.ErrorContains(t, err, "supported forms are", expr)
			require.Empty(t, f.walks)
			require.Empty(t, lock.Entries())
		}
	})

	t.Run("unknown base", func(t *testing.T) {
		f := newGitRevisionFixture(t, remote, "", errors.New("must not walk"))
		lock := workspace.NewLock()
		_, err := f.ref(core.WithWorkspaceLookupLockOverride(f.ctx, lock), "nope~1")
		require.ErrorContains(t, err, `resolve "nope~1": repository does not contain ref "nope"`)
		require.Empty(t, f.walks)
		require.Empty(t, lock.Entries())
	})

	t.Run("walk failure", func(t *testing.T) {
		f := newGitRevisionFixture(t, remote, "", errors.New(`resolve "HEAD~9": HEAD~8 is a root commit`))
		_, err := f.ref(core.WithWorkspaceLookupLockOverride(f.ctx, workspace.NewLock()), "HEAD~9")
		require.ErrorContains(t, err, `resolve "HEAD~9": HEAD~8 is a root commit`)
	})
}

// stubShortSHA makes the fixture expand prefixes of full, and count it.
func (f *gitRevisionFixture) stubShortSHA(full string, calls *int) {
	f.schema.shortSHA = func(_ context.Context, _ *core.GitRepository, prefix string) (string, error) {
		*calls++
		if strings.HasPrefix(full, prefix) {
			return full, nil
		}
		return "", fmt.Errorf("%w: %q", gitutil.ErrShortSHANotFound, prefix)
	}
}

// recordedRefName returns the name argument of the call result was
// recorded as, which replaying its recipe resolves again.
func recordedRefName(t *testing.T, f *gitRevisionFixture, result dagql.AnyResult, field string) string {
	t.Helper()
	record, err := f.cache.CapturePersistedRecord(f.ctx, result)
	require.NoError(t, err)
	require.Equal(t, field, record.Call.Field)
	require.EqualValues(t, f.srv.View, record.Call.View, "recorded in the caller's view")
	for _, arg := range record.Call.Args {
		if arg.Name == "name" || arg.Name == "id" {
			return arg.Value.StringValue
		}
	}
	t.Fatalf("recorded %s call has no name argument", field)
	return ""
}

// An abbreviated SHA resolves to a commit for good, so the result records the
// full SHA: replaying it must not depend on the commits the engine happened to
// have fetched when it was first resolved.
func TestGitRefShortSHARecordsFullSHA(t *testing.T) {
	head := strings.Repeat("3", 40)
	full := "00dc3801b40963aedc3439ba8d636600f0873987"
	walked := strings.Repeat("4", 40)
	remote := &gitutil.Remote{
		Refs:    []*gitutil.Ref{{Name: "HEAD", SHA: head}, {Name: "refs/heads/main", SHA: head}},
		Symrefs: map[string]string{"HEAD": "refs/heads/main"},
	}

	t.Run("ref", func(t *testing.T) {
		f := newGitRevisionFixture(t, remote, "", errors.New("must not walk"))
		var calls int
		f.stubShortSHA(full, &calls)
		ref, err := f.ref(core.WithWorkspaceLookupLockOverride(f.ctx, workspace.NewLock()), full[:12])
		require.NoError(t, err)
		require.Equal(t, full, ref.Self().Ref.SHA)
		require.Equal(t, full, ref.Self().Ref.Name)
		require.Equal(t, 1, calls)
		require.Equal(t, full, recordedRefName(t, f, ref, "ref"))
	})

	t.Run("revision", func(t *testing.T) {
		f := newGitRevisionFixture(t, remote, walked, nil)
		var calls int
		f.stubShortSHA(full, &calls)
		ref, err := f.ref(core.WithWorkspaceLookupLockOverride(f.ctx, workspace.NewLock()), full[:7]+"~2")
		require.NoError(t, err)
		require.Equal(t, walked, ref.Self().Ref.SHA)
		require.Len(t, f.walks, 1)
		require.Equal(t, full, f.walks[0].base.SHA)
		require.Equal(t, walked, recordedRefName(t, f, ref, "ref"), "a revision of an abbreviated SHA records the walked commit")
	})

	t.Run("revision of a named ref", func(t *testing.T) {
		f := newGitRevisionFixture(t, remote, walked, nil)
		ref, err := f.ref(core.WithWorkspaceLookupLockOverride(f.ctx, workspace.NewLock()), "main~2")
		require.NoError(t, err)
		require.Equal(t, "main~2", recordedRefName(t, f, ref, "ref"), "a revision of a moving ref stays an expression")
	})

	t.Run("named ref wins", func(t *testing.T) {
		branch := &gitutil.Remote{
			Refs:    append(slices.Clone(remote.Refs), &gitutil.Ref{Name: "refs/heads/" + full[:7], SHA: head}),
			Symrefs: remote.Symrefs,
		}
		f := newGitRevisionFixture(t, branch, "", errors.New("must not walk"))
		var calls int
		f.stubShortSHA(full, &calls)
		ref, err := f.ref(core.WithWorkspaceLookupLockOverride(f.ctx, workspace.NewLock()), full[:7])
		require.NoError(t, err)
		require.Equal(t, head, ref.Self().Ref.SHA)
		require.Zero(t, calls, "a ref named like a prefix is not expanded")
	})

	t.Run("commit", func(t *testing.T) {
		f := newGitRevisionFixture(t, nil, "", errors.New("must not walk"))
		f.srv.InstallObject(dagql.NewClass[*core.GitCommit](f.srv))
		dagql.Fields[*core.GitRepository]{
			dagql.NodeFunc("commit", f.schema.commit).View(AllVersion),
		}.Install(f.srv)
		var calls int
		f.stubShortSHA(full, &calls)
		var commit dagql.ObjectResult[*core.GitCommit]
		require.NoError(t, f.srv.Select(f.ctx, f.parent, &commit, dagql.Selector{
			Field: "commit",
			View:  f.srv.View,
			Args:  []dagql.NamedInput{{Name: "id", Value: dagql.String(full[:9])}},
		}))
		require.Equal(t, full, commit.Self().Ref.SHA)
		require.Equal(t, 1, calls)
		require.Equal(t, full, recordedRefName(t, f, commit, "commit"))

		// the same result as selecting the full SHA directly
		var direct dagql.ObjectResult[*core.GitCommit]
		require.NoError(t, f.srv.Select(f.ctx, f.parent, &direct, dagql.Selector{
			Field: "commit",
			View:  f.srv.View,
			Args:  []dagql.NamedInput{{Name: "id", Value: dagql.String(full)}},
		}))
		viaPrefix, err := f.cache.CapturePersistedRecord(f.ctx, commit)
		require.NoError(t, err)
		viaFull, err := f.cache.CapturePersistedRecord(f.ctx, direct)
		require.NoError(t, err)
		require.Equal(t, viaFull.ResultID, viaPrefix.ResultID)
	})

	t.Run("pinned commit", func(t *testing.T) {
		f := newGitRevisionFixture(t, remote, "", errors.New("must not walk"))
		var calls int
		f.stubShortSHA(full, &calls)
		ref, err := f.ref(f.ctx, full[:7], dagql.NamedInput{Name: "commit", Value: dagql.String(full)})
		require.NoError(t, err)
		require.Equal(t, full, ref.Self().Ref.SHA)
		require.Zero(t, calls, "a prefix pinned to its commit is not expanded")
	})
}

// A plan that is made again looks a ref up as the function that made it did, but it
// does nothing else that the function would. It records no pin in the workspace's lock. It
// starts no service that the remote is reached through: it fails there, and the function
// runs.
func TestAReadPlanOnlyReadsAGitRemote(t *testing.T) {
	head := strings.Repeat("c", 40)
	remote := &gitutil.Remote{Refs: []*gitutil.Ref{{Name: "refs/heads/main", SHA: head}}}
	replay := func(ctx context.Context) context.Context {
		return core.WithActiveModuleCall(ctx, core.NewActiveModuleCall(dagql.ObjectResult[*core.Module]{}, nil))
	}

	t.Run("a ref that the lock does not pin", func(t *testing.T) {
		f := newGitRevisionFixture(t, remote, "", nil)
		lock := workspace.NewLock()
		// one client, with one scope for what it looks up
		ctx := core.WithWorkspaceLookupLockOverride(f.ctx, lock)

		_, err := f.ref(replay(ctx), "main")
		require.ErrorContains(t, err, "would record a pin", "the client's own lookup would find it")
		require.Empty(t, lock.Entries())

		ref, err := f.ref(dagql.WithPlanCacheScope(replay(ctx), true), "main")
		require.NoError(t, err)
		require.Equal(t, head, ref.Self().Ref.SHA, "the plan compares what the remote has")
		require.Empty(t, lock.Entries())

		ref, err = f.ref(ctx, "main")
		require.NoError(t, err)
		require.Equal(t, head, ref.Self().Ref.SHA)
		require.Equal(t, []string{"main"}, gitLockNames(t, lock), "the client's own lookup is made, and pins it")

		ref, err = f.ref(replay(core.WithWorkspaceLookupLockOverride(f.ctx, lock)), "main")
		require.NoError(t, err)
		require.Equal(t, head, ref.Self().Ref.SHA, "what the lock pins is read there")
	})

	t.Run("a ref of a workspace with no lock", func(t *testing.T) {
		f := newGitRevisionFixture(t, remote, "", nil)
		ref, err := f.ref(replay(f.ctx), "main")
		require.NoError(t, err)
		require.Equal(t, head, ref.Self().Ref.SHA)
	})

	t.Run("a remote that is reached through a service", func(t *testing.T) {
		f := newGitRevisionFixture(t, remote, "", nil)
		f.repo.Backend.(*core.RemoteGitRepository).Services = core.ServiceBindings{{Hostname: "git"}}
		_, err := f.ref(replay(f.ctx), "main")
		require.ErrorContains(t, err, "through a service")
	})

	// A repository that was committed to has the release tags of the remote that it was
	// derived from, though it is stored here.
	t.Run("a stored repository whose remote is reached through a service", func(t *testing.T) {
		f := newGitRevisionFixture(t, remote, "", nil)
		f.repo.Backend.(*core.RemoteGitRepository).Services = core.ServiceBindings{{Hostname: "git"}}
		commit := &core.GitCommit{
			Repo: resolverAttach(t, f.ctx, f.srv, f.cache, "stored", &core.GitRepository{
				Backend: &core.LocalGitRepository{Upstream: f.parent},
			}),
			Ref:     &gitutil.Ref{SHA: head},
			Backend: &core.LocalGitRef{},
		}
		for _, ancestor := range []bool{false, true} {
			_, err := selectGitReleaseTag(replay(f.ctx), commit, false, ancestor)
			require.ErrorContains(t, err, "through a service")
		}
	})
}
