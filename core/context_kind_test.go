package core

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
)

// A module's context is of the kind of source it is read from. A source loaded
// through a workspace has the kind of the workspace's source, which is what
// tells the copy of HEAD, the checkout and a clone of a remote apart.
func TestContextKind(t *testing.T) {
	dag := newCoreDagqlServerForTest(t, &Query{})
	installModuleObjectTestModuleClass(dag)
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*Workspace]{Typed: &Workspace{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*GitRepository]{Typed: &GitRepository{}}))

	// Only what a kind reads of each result matters, so none is in a cache.
	workspace := func(source WorkspaceSource) dagql.ObjectResult[*Workspace] {
		ws := &Workspace{}
		ws.SetSource(source)
		res, err := dagql.NewObjectResultForCall(ws, dag, moduleObjectTestSyntheticCall("workspace", ws))
		require.NoError(t, err)
		return res
	}
	gitRef := func(backend GitRepositoryBackend) dagql.Result[*GitRef] {
		repo := &GitRepository{Backend: backend}
		repoRes, err := dagql.NewObjectResultForCall(repo, dag, moduleObjectTestSyntheticCall("repo", repo))
		require.NoError(t, err)
		ref := &GitRef{Repo: repoRes}
		res, err := dagql.NewResultForCall(ref, moduleObjectTestSyntheticCall("ref", ref))
		require.NoError(t, err)
		return res
	}
	// kindOf is the kind of the context of a module whose context source is of
	// kind, loaded through ws unless it is zero.
	kindOf := func(kind ModuleSourceKind, ws dagql.ObjectResult[*Workspace]) string {
		src := &ModuleSource{Kind: kind, Workspace: ws}
		res, err := dagql.NewObjectResultForCall(src, dag, moduleObjectTestSyntheticCall("source", src))
		require.NoError(t, err)
		return contextKind(&Module{ContextSource: dagql.NonNull(res)})
	}
	var noWorkspace dagql.ObjectResult[*Workspace]

	t.Run("a module with no context source", func(t *testing.T) {
		require.Empty(t, contextKind(&Module{}))
		require.Empty(t, contextKind(nil))
	})

	t.Run("a source loaded another way than through a workspace", func(t *testing.T) {
		require.Equal(t, "host", kindOf(ModuleSourceKindLocal, noWorkspace))
		require.Equal(t, "git-remote", kindOf(ModuleSourceKindGit, noWorkspace))
		require.Equal(t, "directory", kindOf(ModuleSourceKindDir, noWorkspace))
		require.Equal(t, "module-source-other", kindOf("other", noWorkspace))
	})

	t.Run("a source loaded through a workspace", func(t *testing.T) {
		head := workspace(&WorkspaceSourceGitRef{Ref: gitRef(&LocalGitRepository{})})
		clone := workspace(&WorkspaceSourceGitRef{Ref: gitRef(&RemoteGitRepository{})})
		checkout := workspace(&WorkspaceSourceClientLocal{HostPath: "/work"})

		// The copy of HEAD and a clone are git sources both, and they differ from
		// each other and from the checkout.
		require.Equal(t, "git-local", kindOf(ModuleSourceKindGit, head))
		require.Equal(t, "git-remote", kindOf(ModuleSourceKindGit, clone))
		require.Equal(t, "host", kindOf(ModuleSourceKindLocal, checkout))
	})

	t.Run("the kinds of a workspace's source", func(t *testing.T) {
		local := &WorkspaceSourceGitRef{Ref: gitRef(&LocalGitRepository{})}
		checkout := &WorkspaceSourceClientLocal{HostPath: "/work"}
		// An overlay is of the kind of its base, as edits on a source don't make
		// another kind of it, and what is of none of these kinds is named by its
		// Go type.
		for _, tc := range []struct {
			name   string
			source WorkspaceSource
			want   string
		}{
			{"client local", checkout, "host"},
			{"rootless", &WorkspaceSourceRootlessLocal{HostPath: "/work"}, "rootless"},
			{"directory", &WorkspaceSourceDirectory{}, "directory"},
			{"local ref", local, "git-local"},
			{"remote ref", &WorkspaceSourceGitRef{Ref: gitRef(&RemoteGitRepository{})}, "git-remote"},
			{"overlay on the checkout", &WorkspaceSourceOverlay{Base: checkout}, "host"},
			{"overlay on a ref", &WorkspaceSourceOverlay{Base: local}, "git-local"},
			{"ref with no repository", &WorkspaceSourceGitRef{}, "*core.WorkspaceSourceGitRef"},
			{"repository of another kind", &WorkspaceSourceGitRef{Ref: gitRef(nil)}, "git-<nil>"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				require.Equal(t, tc.want, workspaceSourceKind(tc.source))
				// The kind of the module source doesn't matter where a workspace
				// loaded it.
				require.Equal(t, tc.want, kindOf(ModuleSourceKindLocal, workspace(tc.source)))
			})
		}
	})
}
