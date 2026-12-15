package core

// "Legacy default path" is a specific hidden config field that preserves the
// old behavior of +defaultPath specifically when it is used by the
// now-deprecated "toolchain modules" feature.
//
// These tests cover that behavior through both inputs that can enable it:
// explicit workspace config, via the hidden legacy-default-path field, and
// runtime compat projection from a legacy dagger.json toolchains config. In both
// cases, the toolchain module's +defaultPath inputs must resolve from the
// consuming workspace root instead of the toolchain module source root.

import (
	"context"
	"strings"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

type WorkspaceLegacyDefaultPathSuite struct{}

func TestWorkspaceLegacyDefaultPath(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(WorkspaceLegacyDefaultPathSuite{})
}

func (WorkspaceLegacyDefaultPathSuite) TestToolchainDefaultPathResolvesFromWorkspace(ctx context.Context, t *testctx.T) {
	const (
		workspaceMarker = "from workspace root"
		toolMarker      = "from tool module source"
	)

	for _, tc := range []struct {
		name  string
		setup func(testing.TB, *dagger.Client) *core.Container
	}{
		{
			name: "native workspace config",
			setup: func(t testing.TB, c *dagger.Client) *core.Container {
				return legacyDefaultPathFixture(t, c, workspaceMarker, toolMarker).
					WithNewFile("dagger.toml", `[modules.reader]
source = "tool"
legacy-default-path = true
`)
			},
		},
		{
			name: "compat dagger.json",
			setup: func(t testing.TB, c *dagger.Client) *core.Container {
				return legacyDefaultPathFixture(t, c, workspaceMarker, toolMarker).
					WithNewFile("dagger.json", `{
  "name": "app",
  "toolchains": [
    {
      "name": "reader",
      "source": "tool"
    }
  ]
}`)
			},
		},
	} {
		tc := tc
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c := connect(ctx, t)

			ctr := tc.setup(t, c)
			out, err := ctr.With(daggerCall("reader", "read")).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, workspaceMarker, strings.TrimSpace(out))
			require.NotContains(t, out, toolMarker)
		})
	}
}

// TestToolchainDefaultPathResolvesFromGitWorkspace covers the same
// legacy-default-path behavior for a remote (git) workspace. A repo migrated to
// Dagger 1.0 has a root dagger.toml (a Workspace) and no dagger.json (a Module),
// so the legacy-default-path context source — the workspace root — is a git ref
// pointing at a config-less repo root. Git module sources require a dagger
// config file, so without tolerating its absence this fails to resolve with
// "does not contain a dagger config file", even though a local workspace (whose
// module sources already tolerate a missing config) works fine.
func (WorkspaceLegacyDefaultPathSuite) TestToolchainDefaultPathResolvesFromGitWorkspace(ctx context.Context, t *testctx.T) {
	const (
		workspaceMarker = "from workspace root"
		toolMarker      = "from tool module source"
	)

	c := connect(ctx, t)

	readerFixture := core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "go/legacy-default-path-reader"))
	workspaceDir := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", `[modules.reader]
source = "tool"
legacy-default-path = true
`).
		WithNewFile("workspace-marker.txt", workspaceMarker).
		WithDirectory("tool", readerFixture).
		WithNewFile("tool/workspace-marker.txt", toolMarker)

	remoteRef := workspaceSelectionRemoteRef(ctx, t, c, workspaceDir)

	cli := core.NewQuery(c).Container().From(alpineImage).
		WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
		WithWorkdir("/empty")
	out, err := cli.
		With(workspaceSelectionDaggerCall("-W", remoteRef, "reader", "read")).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, workspaceMarker, strings.TrimSpace(out))
	require.NotContains(t, out, toolMarker)

	// Listing checks reads every module's +defaultPath context too.
	out, err = cli.
		With(workspaceSelectionDaggerExec("-W", remoteRef, "check", "-l", "-f=link")).
		Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "dag://#Reader.checkMarker\n", out)
}

// Value workspaces load legacy toolchains with their own root as the
// +defaultPath context, including pending edits.
func (WorkspaceLegacyDefaultPathSuite) TestToolchainDefaultPathResolvesFromValueWorkspace(ctx context.Context, t *testctx.T) {
	testToolchainDefaultPathFromValueWorkspace(ctx, t, false)
}

func (WorkspaceLegacyDefaultPathSuite) TestToolchainFileDefaultPathResolvesFromValueWorkspace(ctx context.Context, t *testctx.T) {
	testToolchainDefaultPathFromValueWorkspace(ctx, t, true)
}

func testToolchainDefaultPathFromValueWorkspace(ctx context.Context, t *testctx.T, fileDefault bool) {
	const (
		workspaceMarker = "from workspace root"
		toolMarker      = "from tool module source"
	)

	c := connect(ctx, t)

	readerFixture := core.NewQuery(c).Host().Directory(testDataPath(t, "modules", "go/legacy-default-path-reader"))
	// File defaults read the context source directly. Directory defaults can
	// use the attached workspace and would not detect a filtered context.
	if fileDefault {
		readerFixture = readerFixture.WithNewFile("main.go", `package main

import (
    "context"
    "fmt"
    "dagger/reader/internal/dagger"
)

type Reader struct { Source *dagger.File }

func New(
    // +defaultPath="/workspace-marker.txt"
    source *dagger.File,
) *Reader { return &Reader{Source: source} }

// +check
func (m *Reader) CheckMarker(ctx context.Context) error {
    contents, err := m.Source.Contents(ctx)
    if err != nil { return err }
    if contents != "from workspace root" { return fmt.Errorf("unexpected marker: %q", contents) }
    return nil
}
`)
	}
	source := core.NewQuery(c).Directory().
		WithNewFile("dagger.toml", `[modules.reader]
source = "tool"
legacy-default-path = true
`).
		WithNewFile("workspace-marker.txt", workspaceMarker).
		WithDirectory("tool", readerFixture).
		WithNewFile("tool/workspace-marker.txt", toolMarker)
	daemon, url := gitService(ctx, t, c, source)
	for _, tc := range []struct {
		name string
		ws   *core.Workspace
	}{
		{"directory", source.WithNewFile(".gitignore", "/workspace-marker.txt\n").AsWorkspace()},
		{"git", core.NewQuery(c).Git(url, core.GitOpts{ExperimentalServiceHost: daemon}).Branch("main").AsWorkspace().
			WithNewFile(".gitignore", "/workspace-marker.txt\n")},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			ws := tc.ws
			checks, err := ws.Artifacts().FilterTypes([]string{"Check"}).Items(ctx)
			require.NoError(t, err)
			require.Len(t, checks, 1)
			name, err := checks[0].URI(ctx)
			require.NoError(t, err)
			require.Equal(t, "dag://#Reader.checkMarker", name)

			passed, err := artifactValue[*core.Check](ctx, t, c, &checks[0]).Pass(ctx)
			require.NoError(t, err)
			require.True(t, passed)

			// The module code is unchanged, so only the context tree differs.
			// Its content must distinguish module instances in the cache.
			edited := ws.WithNewFile("workspace-marker.txt", "wrong marker")
			editedChecks, err := edited.Artifacts().FilterTypes([]string{"Check"}).Items(ctx)
			require.NoError(t, err)
			require.Len(t, editedChecks, 1)
			passed, err = artifactValue[*core.Check](ctx, t, c, &editedChecks[0]).Pass(ctx)
			require.NoError(t, err)
			require.False(t, passed)

			passed, err = artifactValue[*core.Check](ctx, t, c, &checks[0]).Pass(ctx)
			require.NoError(t, err)
			require.True(t, passed)
		})
	}
}

func legacyDefaultPathFixture(t testing.TB, c *dagger.Client, workspaceMarker, toolMarker string) *core.Container {
	t.Helper()

	return goGitBase(t, c).
		WithNewFile("/work/workspace-marker.txt", workspaceMarker).
		With(withModuleFixture(t, c, "/work/tool", "go/legacy-default-path-reader")).
		WithNewFile("/work/tool/workspace-marker.txt", toolMarker).
		WithWorkdir("/work")
}
