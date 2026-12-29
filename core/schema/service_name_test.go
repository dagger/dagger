package schema

import (
	"context"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/util/gitutil"
)

// attached returns value as the result of a call of e's own, which another engine's
// can differ from.
func attached[T dagql.Typed](t *testing.T, e *transferTestEngine, ctx context.Context, field string, value T) dagql.ObjectResult[T] {
	t.Helper()
	client, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(t, err)
	return attachDefinitionTestResult(t, ctx, e.cache, e.dag, client.SessionID, field, value)
}

// joinModule makes the clients of e a module's whose code is over ran, as the code
// of a Git module is in a workspace that a command's files were added to.
func joinModule(t *testing.T, e *transferTestEngine, ctx context.Context, ran dagql.AnyResult) {
	t.Helper()
	dagql.Fields[*core.Module]{dagql.NodeFunc("_implementationScoped", func(ctx context.Context, mod dagql.ObjectResult[*core.Module], _ struct{}) (dagql.ObjectResult[*core.Module], error) {
		scoped, err := dagql.NewObjectResultForCurrentCall(ctx, e.dag, mod.Self().Clone())
		if err != nil {
			return scoped, err
		}
		return scoped.WithDigestOver(ctx, func(digests dagql.InputDigests) (digest.Digest, error) {
			of, err := digests.Of(ctx, ran)
			return digest.FromString("code over " + of.String()), err
		}, call.ExtraDigestLabelLookupOnly)
	})}.Install(e.dag)
	e.srv.module = attached(t, e, ctx, "module", &core.Module{NameField: "app", OriginalName: "app"})
}

// Two engines each run one step that can differ from run to run, as a command is.
// What they make over it has a content digest that tells the runs apart, because
// the runs can have made different files. Its name is the same on both, and so is
// the hostname of a service over it: a caller can have put the hostname into a
// string that the cache holds on to.
func TestAServiceHasOneHostnameOverEveryRunOfItsCommand(t *testing.T) {
	t.Parallel()

	str := dagql.NewString
	sel := func(field string, args ...dagql.NamedInput) dagql.Selector {
		return dagql.Selector{Field: field, Args: args}
	}
	setSecret := sel("setSecret", rebuildTestArg("name", str("token")), rebuildTestArg("plaintext", str("p")))
	resolvedRef := sel("__resolvedRef", rebuildTestArg("name", str("refs/heads/main")), rebuildTestArg("commit", str(strings.Repeat("a", 40))))
	selected := func(t *testing.T, e *transferTestEngine, ctx context.Context, from dagql.AnyObjectResult, dest any, sels ...dagql.Selector) {
		t.Helper()
		require.NoError(t, e.dag.Select(ctx, from, dest, sels...))
	}
	// source is a directory that is known by what it holds.
	source := func(t *testing.T, e *transferTestEngine, ctx context.Context) dagql.Input {
		t.Helper()
		var dir dagql.ObjectResult[*core.Directory]
		selected(t, e, ctx, e.dag.Root(), &dir, sel("directory"), sel("withNewFile", rebuildTestArg("path", str("a")), rebuildTestArg("contents", str("b"))))
		dir, err := dir.WithContentDigest(ctx, transferSharedContent)
		require.NoError(t, err)
		id, err := dir.ID()
		require.NoError(t, err)
		return dagql.NewID[*core.Directory](id)
	}
	// remote is a repository that is read with the credentials that with sets.
	remote := func(t *testing.T, e *transferTestEngine, ctx context.Context, with func(*core.RemoteGitRepository)) dagql.ObjectResult[*core.GitRepository] {
		t.Helper()
		url, err := gitutil.ParseURL("https://example.com/repo.git")
		require.NoError(t, err)
		backend := &core.RemoteGitRepository{URL: url}
		with(backend)
		return attached(t, e, ctx, "remote", &core.GitRepository{URL: dagql.NonNull(str(url.Remote())), Backend: backend})
	}
	// into is a container that a directory is copied into.
	into := func(t *testing.T, e *transferTestEngine, ctx context.Context, dir dagql.ObjectResult[*core.Directory]) (ctr dagql.ObjectResult[*core.Container]) {
		t.Helper()
		id, err := dir.ID()
		require.NoError(t, err)
		selected(t, e, ctx, e.dag.Root(), &ctr, sel("container"), sel("withDirectory", rebuildTestArg("path", str("/src")), rebuildTestArg("source", dagql.NewID[*core.Directory](id))))
		return ctr
	}

	for name, over := range map[string]func(t *testing.T, e *transferTestEngine, ctx context.Context, ran dagql.ObjectResult[*core.Directory]) dagql.AnyObjectResult{
		"withVolatileVariable": func(t *testing.T, e *transferTestEngine, ctx context.Context, ran dagql.ObjectResult[*core.Directory]) dagql.AnyObjectResult {
			var ctr dagql.ObjectResult[*core.Container]
			selected(t, e, ctx, into(t, e, ctx, ran), &ctr, sel("withVolatileVariable", rebuildTestArg("name", str("V")), rebuildTestArg("value", str("v"))))
			return ctr
		},
		"Container.withDirectory": func(t *testing.T, e *transferTestEngine, ctx context.Context, ran dagql.ObjectResult[*core.Directory]) dagql.AnyObjectResult {
			var ctr dagql.ObjectResult[*core.Container]
			selected(t, e, ctx, into(t, e, ctx, ran), &ctr, sel("withDirectory", rebuildTestArg("path", str("/more")), rebuildTestArg("source", source(t, e, ctx))))
			return ctr
		},
		"Directory.withDirectory": func(t *testing.T, e *transferTestEngine, ctx context.Context, ran dagql.ObjectResult[*core.Directory]) dagql.AnyObjectResult {
			// A copy into a directory has a content digest where the directory has one,
			// as that of a Dockerfile's step has.
			out, err := ran.WithDigestOver(ctx, func(digests dagql.InputDigests) (digest.Digest, error) {
				of, err := digests.Of(ctx, ran)
				return digest.FromString("step " + of.String()), err
			})
			require.NoError(t, err)
			var dir dagql.ObjectResult[*core.Directory]
			selected(t, e, ctx, out, &dir, sel("withDirectory", rebuildTestArg("path", str("/")), rebuildTestArg("source", source(t, e, ctx))))
			return into(t, e, ctx, dir)
		},
		"a ref of a local repository": func(t *testing.T, e *transferTestEngine, ctx context.Context, ran dagql.ObjectResult[*core.Directory]) dagql.AnyObjectResult {
			var ref dagql.ObjectResult[*core.GitRef]
			selected(t, e, ctx, ran, &ref, sel("repository"), resolvedRef)
			return ref
		},
		"a ref of a local repository with an upstream": func(t *testing.T, e *transferTestEngine, ctx context.Context, _ dagql.ObjectResult[*core.Directory]) dagql.AnyObjectResult {
			dir, err := source(t, e, ctx).(dagql.ID[*core.Directory]).Load(ctx, e.dag)
			require.NoError(t, err)
			repo := attached(t, e, ctx, "local", &core.GitRepository{Backend: &core.LocalGitRepository{
				Directory: dir,
				Upstream: remote(t, e, ctx, func(repo *core.RemoteGitRepository) {
					repo.AuthProvider = attached(t, e, ctx, "provider", &core.GitHTTPAuthProvider{})
				}),
			}})
			var ref dagql.ObjectResult[*core.GitRef]
			selected(t, e, ctx, repo, &ref, resolvedRef)
			return ref
		},
		"a ref that is read with a provider's credentials": func(t *testing.T, e *transferTestEngine, ctx context.Context, _ dagql.ObjectResult[*core.Directory]) dagql.AnyObjectResult {
			var ref dagql.ObjectResult[*core.GitRef]
			selected(t, e, ctx, remote(t, e, ctx, func(repo *core.RemoteGitRepository) {
				repo.AuthProvider = attached(t, e, ctx, "provider", &core.GitHTTPAuthProvider{})
			}), &ref, resolvedRef)
			return ref
		},
		"a ref that is read with a module's secret": func(t *testing.T, e *transferTestEngine, ctx context.Context, ran dagql.ObjectResult[*core.Directory]) dagql.AnyObjectResult {
			joinModule(t, e, ctx, ran)
			var ref dagql.ObjectResult[*core.GitRef]
			selected(t, e, ctx, remote(t, e, ctx, func(repo *core.RemoteGitRepository) {
				selected(t, e, ctx, e.dag.Root(), &repo.AuthToken, setSecret)
			}), &ref, resolvedRef)
			return ref
		},
		"a module's secret": func(t *testing.T, e *transferTestEngine, ctx context.Context, ran dagql.ObjectResult[*core.Directory]) dagql.AnyObjectResult {
			joinModule(t, e, ctx, ran)
			return withSecret(setSecret)(t, e, ctx, "").(dagql.ObjectResult[*core.Container])
		},
		"a socket of a module's host": func(t *testing.T, e *transferTestEngine, ctx context.Context, ran dagql.ObjectResult[*core.Directory]) dagql.AnyObjectResult {
			joinModule(t, e, ctx, ran)
			return withHostSocket(t, e, ctx, "").(dagql.ObjectResult[*core.Container])
		},
		"a workspace": func(t *testing.T, e *transferTestEngine, ctx context.Context, ran dagql.ObjectResult[*core.Directory]) dagql.AnyObjectResult {
			var ws dagql.ObjectResult[*core.Workspace]
			selected(t, e, ctx, ran, &ws, sel("asWorkspace"))
			return ws
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			salt := transferTestSalt(t)
			// made returns the held digest and the name of what an engine makes over its
			// own run of the step, and the hostname of a service over a container.
			made := func(session string) (held, name, host string) {
				e := newTransferTestEngine(t, salt)
				dagql.Fields[*core.Directory]{
					// The step makes a file, as a command does, and an engine of this test can
					// run it.
					dagql.NodeFunc("run", new(directorySchema).withSymlink).View(AllVersion),
					// asGit would read the repository.
					dagql.NodeFunc("repository", func(_ context.Context, dir dagql.ObjectResult[*core.Directory], _ struct{}) (*core.GitRepository, error) {
						return &core.GitRepository{Backend: &core.LocalGitRepository{Directory: dir}}, nil
					}).FollowsFromInputs().View(AllVersion),
				}.Install(e.dag)
				ctx := dagql.ContextWithServer(e.session(t, session), e.dag)
				var ran dagql.ObjectResult[*core.Directory]
				selected(t, e, ctx, e.dag.Root(), &ran, sel("directory"), sel("run", rebuildTestArg("target", str("a")), rebuildTestArg("linkName", str("b"))))
				res := over(t, e, ctx, ran)
				heldDigest, err := dagql.HeldDigest(ctx, res)
				require.NoError(t, err)
				call, err := res.ResultCall()
				require.NoError(t, err)
				nameDigest, err := call.ContentPreferredDigest(ctx)
				require.NoError(t, err)
				if ctr, ok := res.(dagql.ObjectResult[*core.Container]); ok {
					var hostname dagql.String
					selected(t, e, ctx, ctr, &hostname, sel("asService", rebuildTestArg("args", dagql.ArrayInput[dagql.String](dagql.NewStringArray("true")))), sel("hostname"))
					host = hostname.String()
				}
				return heldDigest.String(), nameDigest.String(), host
			}
			aHeld, aName, aHost := made("a")
			bHeld, bName, bHost := made("b")
			require.NotEqual(t, aHeld, bHeld)
			require.Equal(t, aName, bName)
			require.Equal(t, aHost, bHost)
		})
	}
}

// The code of a module scopes the services that it makes of its host's ports. Two
// engines each make the code over a run of their own, so the modules can hold
// different code, though both have one name.
func TestAHostServiceBelongsToTheCodeOfItsModule(t *testing.T) {
	t.Parallel()

	salt := transferTestSalt(t)
	scope := func(session string) string {
		e := newTransferTestEngine(t, salt)
		ctx := dagql.ContextWithServer(e.session(t, session), e.dag)
		joinModule(t, e, ctx, attached(t, e, ctx, "ran", &core.Directory{}))
		input, err := core.CachePerCallerModule.Resolver(ctx, nil)
		require.NoError(t, err)
		again, err := core.CachePerCallerModule.Resolver(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, input, again)
		return input.(dagql.String).String()
	}
	require.NotEqual(t, scope("a"), scope("b"))
}
