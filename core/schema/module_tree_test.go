package schema

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

func TestModuleTreePath(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		moduleDir, address, want string
	}{
		{"modules/app", "../lib", "modules/lib"},
		{"modules/app", "./sub", "modules/app/sub"},
		{"modules/app", ".", "modules/app"},
		{"modules/app", "/modules/lib", "modules/lib"},
		{"modules/app", "/", "."},
		{"modules/app", "../..", "."},
		{".", "lib", "lib"},
		{".", "/lib/../other", "other"},
	} {
		got, err := moduleTreePath(tc.moduleDir, tc.address)
		require.NoError(t, err, tc.address)
		require.Equal(t, tc.want, got, tc.address)
	}

	for _, tc := range []struct {
		moduleDir, address string
	}{
		{"modules/app", "../../.."},
		{"modules/app", "../../../outside"},
		{".", ".."},
	} {
		_, err := moduleTreePath(tc.moduleDir, tc.address)
		require.ErrorContains(t, err, "leaves the module's own tree", tc.address)
	}
}

// A call that serves a module of the tree its caller was loaded from is one a
// plan can make again at another commit only where that tree is a commit's: a
// workspace identified by its content, or a revision of a Git tree. A tree on
// the client's disk is read as it is, and nothing identifies it.
func TestCallerTreeIsACommit(t *testing.T) {
	t.Parallel()

	dag, err := dagql.NewServer(t.Context(), &core.Module{})
	require.NoError(t, err)
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*core.ModuleSource]{Typed: &core.ModuleSource{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*core.Workspace]{Typed: &core.Workspace{}}))

	workspaceOf := func(name string, source core.WorkspaceSource) dagql.ObjectResult[*core.Workspace] {
		ws := &core.Workspace{}
		ws.SetSource(source)
		res, err := dagql.NewObjectResultForCall(ws, dag, &dagql.ResultCall{SyntheticOp: "caller-tree-workspace-" + name})
		require.NoError(t, err)
		return res
	}
	callerOf := func(name string, src *core.ModuleSource, workspace dagql.ObjectResult[*core.Workspace]) dagql.ObjectResult[*core.Module] {
		src.Workspace = workspace
		srcRes, err := dagql.NewObjectResultForCall(src, dag, &dagql.ResultCall{SyntheticOp: "caller-tree-source-" + name})
		require.NoError(t, err)
		res, err := dagql.NewObjectResultForCall(
			&core.Module{NameField: name, Source: dagql.NonNull(srcRes)},
			dag, &dagql.ResultCall{SyntheticOp: "caller-tree-module-" + name})
		require.NoError(t, err)
		return res
	}
	local := func() *core.ModuleSource {
		return &core.ModuleSource{Kind: core.ModuleSourceKindLocal, Local: &core.LocalModuleSource{}}
	}
	git := func() *core.ModuleSource {
		return &core.ModuleSource{Kind: core.ModuleSourceKindGit, Git: &core.GitModuleSource{CloneRef: "github.com/acme/repo"}}
	}

	hostSource := core.NewWorkspaceSourceClientLocal("/src/repo")
	gitSource := core.NewWorkspaceSourceGitRef(dagql.Result[*core.GitRef]{})
	dirSource := core.NewWorkspaceSourceDirectory(dagql.ObjectResult[*core.Directory]{})
	overlay := func(base core.WorkspaceSource) core.WorkspaceSource {
		return core.NewWorkspaceSourceOverlay(base, []string{"a.txt"}, nil, dagql.ObjectResult[*core.Changeset]{})
	}

	var noWorkspace dagql.ObjectResult[*core.Workspace]
	for _, tc := range []struct {
		name   string
		caller dagql.ObjectResult[*core.Module]
		want   bool
	}{
		{"loaded through a workspace on a Git ref", callerOf("ws-git", local(), workspaceOf("git", gitSource)), true},
		{"loaded through a workspace on a directory of the engine", callerOf("ws-dir", local(), workspaceOf("dir", dirSource)), true},
		{"loaded through a workspace of edits on a Git ref", callerOf("ws-git-edits", local(), workspaceOf("git-edits", overlay(gitSource))), true},
		{"loaded through a workspace on the client's disk", callerOf("ws-host", local(), workspaceOf("host", hostSource)), false},
		{"loaded through a workspace of edits on the client's disk", callerOf("ws-host-edits", local(), workspaceOf("host-edits", overlay(hostSource))), false},
		{"loaded through a workspace that has no source", callerOf("ws-none", local(), workspaceOf("none", nil)), false},
		{"served from a revision of a Git tree", callerOf("git", git(), noWorkspace), true},
		{"loaded from the client's disk with no workspace", callerOf("local", local(), noWorkspace), false},
		{"with no source", dagql.ObjectResult[*core.Module]{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, callerTreeIsACommit(tc.caller))
		})
	}

	t.Run("a module without a valid source", func(t *testing.T) {
		res, err := dagql.NewObjectResultForCall(&core.Module{NameField: "bare"}, dag, &dagql.ResultCall{SyntheticOp: "caller-tree-module-bare"})
		require.NoError(t, err)
		require.False(t, callerTreeIsACommit(res))
	})
}
