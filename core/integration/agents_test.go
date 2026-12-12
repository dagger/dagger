package core

// These tests cover `dagger agent`, which discovers and composes module @agent
// expertise (hack/designs/workspace-agents.md §3). They verify cross-module discovery, the base
// argument being matched by type (not name), nested discovery through
// object-returning functions, signature validation, and the composed toolset
// (auto-exclusion of the entrypoint + collision-driven namespacing). Driving the
// interactive prompt itself needs a live model and is covered by manual QA.
//
// See also:
// - checks_test.go: the @check sibling this machinery is cloned from.
// - workspace_modules_test.go: installing modules into workspaces.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

type AgentsSuite struct{}

func TestAgents(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(AgentsSuite{})
}

// installAgents mounts the agents testdata and installs the named modules into a
// fresh /work/modules/app workspace.
func installAgents(t *testctx.T, c *dagger.Client, names ...string) (*core.Container, error) {
	env, err := specificTestEnv(t, c, "agents")
	if err != nil {
		return nil, err
	}
	var toml string
	for _, name := range names {
		toml += fmt.Sprintf("[modules.%s]\nsource = \"../%s\"\n", name, name)
	}
	return env.WithWorkdir("app").WithNewFile("dagger.toml", toml), nil
}

func agentFixtureWorkspace(container *core.Container) *core.Workspace {
	return container.Directory("/work").AsWorkspace(core.DirectoryAsWorkspaceOpts{Cwd: "modules/app"})
}

func agentFixtureTools(ctx context.Context, t *testctx.T, c *dagger.Client, ws *core.Workspace, selection *core.Artifacts) (string, error) {
	t.Helper()
	llm, err := composeArtifactAgents(ctx, c, ws, selection)
	if err != nil {
		return "", err
	}
	return llm.Tools(ctx)
}

func (AgentsSuite) TestListAcrossModules(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "editor", "godoc")
	require.NoError(t, err)

	out, err := modGen.With(daggerExec("agent", "-l", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	want := []string{"editor/agent", "godoc/agent"}
	ws := agentFixtureWorkspace(modGen)
	require.ElementsMatch(t, want, listedItemPaths(ctx, t, ws, out))
	out, err = modGen.With(daggerExec("list", "expertise", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, want, listedItemPaths(ctx, t, ws, out))
}

// TestSDKAgents covers the @agent marker in the SDKs that carry their own
// decorator plumbing (the Dang cases above exercise the `@agent` directive
// directly). Each module declares one @agent function and one tool; the agent
// must be discovered and its tool must land in the composed toolset.
func (AgentsSuite) TestSDKAgents(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	for _, tc := range []struct {
		name   string
		module string
		tool   string
	}{
		{"python", "editor-py", "readFilePy"},
		{"typescript", "editor-ts", "readFileTs"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			modGen, err := installAgents(t, c, tc.module)
			require.NoError(t, err)

			out, err := modGen.With(daggerExec("agent", "-l", "-f=link")).Stdout(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{tc.module + "/agent"}, listedItemPaths(ctx, t, agentFixtureWorkspace(modGen), out))

			out, err = agentFixtureTools(ctx, t, c, agentFixtureWorkspace(modGen), nil)
			require.NoError(t, err)
			require.Contains(t, out, "## "+tc.tool)
			// The @agent entrypoint is auto-excluded from the toolset.
			require.NotContains(t, out, "## agent")
		})
	}
}

func (AgentsSuite) TestSelection(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "editor", "godoc")
	require.NoError(t, err)

	out, err := modGen.With(daggerExec("agent", "-l", "-f=link", "editor")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"editor/agent"}, listedItemPaths(ctx, t, agentFixtureWorkspace(modGen), out))
}

// TestLoadModule covers `dagger agent -m`: a module loaded beside the
// workspace's own lists its agents as if it were installed, in addition to
// the workspace's, and in a workspace with no modules at all.
func (AgentsSuite) TestLoadModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	installed, err := installAgents(t, c, "editor", "godoc")
	require.NoError(t, err)
	want, err := installed.With(daggerExec("agent", "-l", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	require.Len(t, strings.Fields(want), 2)

	beside, err := installAgents(t, c, "editor")
	require.NoError(t, err)
	out, err := beside.With(daggerExec("agent", "-l", "-f=link", "-m", "../godoc")).Stdout(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, strings.Fields(want), strings.Fields(out))

	bare, err := installAgents(t, c)
	require.NoError(t, err)
	bare = bare.WithNewFile("dagger.toml", "[modules]\n")
	out, err = bare.With(daggerExec("agent", "-l", "-f=link", "-m", "../godoc", "--load-module", "../editor")).Stdout(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, strings.Fields(want), strings.Fields(out))

	// Rows printed to rerun select the loaded module's agents with the same -m.
	out, err = bare.With(daggerExec("agent", "-l", "-f=cli", "-m", "../godoc")).Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "-m ../godoc")

	// The session's agent composes the loaded module's expertise. EOF exits
	// before inference, but composition has already run its @agent.
	out, err = bare.
		WithNewFile("../editor/main.dang", `
type Editor {
  agent(base: LLM!): LLM! @agent {
    raise "composed the -m module"
  }
}
`).
		WithEnvVariable("OPENAI_API_KEY", "unused").
		WithEnvVariable("OPENAI_MODEL", "unused").
		WithEnvVariable("OPENAI_BASE_URL", "http://127.0.0.1:1").
		With(daggerExecFail("agent", "--progress=plain", "-m", "../editor")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "composed the -m module")
}

func (AgentsSuite) TestNestedDiscovery(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "nested")
	require.NoError(t, err)

	// The @agent lives on NestedTools, reached via the object-returning function
	// Nested.tools; the rollup recurses through functions, so it is discoverable.
	out, err := modGen.With(daggerExec("agent", "-l", "-f=link")).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"nested/tools/agent"}, listedItemPaths(ctx, t, agentFixtureWorkspace(modGen), out))
}

func (AgentsSuite) TestValidationRejectsExtraRequiredArg(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "badagent")
	require.NoError(t, err)

	// badagent's @agent declares a required `extra: String!` beyond its LLM base,
	// which must be rejected at module load.
	out, err := modGen.With(daggerExecFail("agent", "-l")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "may only require a single LLM! argument")
}

func (AgentsSuite) TestValidationRejectsMissingBaseArg(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "badagent-noarg")
	require.NoError(t, err)

	// badagent-noarg's @agent takes no LLM! base argument, which must be
	// rejected at module load — the compose fold has nothing to thread through.
	out, err := modGen.With(daggerExecFail("agent", "-l")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "does not declare a required LLM! argument")
}

func (AgentsSuite) TestValidationRejectsBadReturnType(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "badagent-return")
	require.NoError(t, err)

	// badagent-return's @agent returns String! rather than LLM!, which must be
	// rejected at module load.
	out, err := modGen.With(daggerExecFail("agent", "-l")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "does not return LLM!")
}

func (AgentsSuite) TestCLIComposesWithOwningAgent(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	fixture, err := installAgents(t, c, "editor")
	require.NoError(t, err)
	fixture = fixture.WithNewFile("../editor/main.dang", `
type Editor {
  agent(base: LLM!, me: Agent!): LLM! @agent {
    if (me.name != "agent") { raise "CLI composed with the wrong owning agent" }
    base.withSystemPrompt("Owned by " + me.name)
  }
}
`)
	// EOF exits before inference, but composition must already see the runtime.
	out, err := fixture.
		WithEnvVariable("OPENAI_API_KEY", "unused").
		WithEnvVariable("OPENAI_MODEL", "unused").
		WithEnvVariable("OPENAI_BASE_URL", "http://127.0.0.1:1").
		With(daggerExec("agent", "--progress=plain")).CombinedOutput(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "spawn")
}

func (AgentsSuite) TestComposeToolset(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "editor", "godoc")
	require.NoError(t, err)

	out, err := agentFixtureTools(ctx, t, c, agentFixtureWorkspace(modGen), nil)
	require.NoError(t, err)
	// The @agent entrypoint is auto-excluded from the toolset, so authors don't
	// need `except: ["agent"]`.
	require.NotContains(t, out, "## agent")
	// Collision: both modules define `shared`. Instead of one silently
	// shadowing the other, ALL tools of BOTH conflicting modules are served
	// under namespaced names — the whole toolset, not just the colliding tool,
	// so each module's toolset stays uniform. (godoc's tools being present at
	// all proves the `llm`-named base was threaded correctly.)
	require.Contains(t, out, "## editor_shared")
	require.Contains(t, out, "shared tool from editor")
	require.Contains(t, out, "## godoc_shared")
	require.Contains(t, out, "shared tool from godoc")
	require.Contains(t, out, "## editor_readFile")
	require.Contains(t, out, "## godoc_goDoc")
	require.NotContains(t, out, "## readFile")
	require.NotContains(t, out, "## goDoc")
	require.NotContains(t, out, "## shared")

	// A module with no collisions keeps its bare tool names — namespacing only
	// kicks in when toolsets actually conflict.
	out, err = agentFixtureTools(ctx, t, c, agentFixtureWorkspace(modGen), agentFixtureWorkspace(modGen).Artifacts().FilterURI("editor/**"))
	require.NoError(t, err)
	require.Contains(t, out, "## readFile")
	require.Contains(t, out, "## shared")
	require.NotContains(t, out, "## editor_")
}

// TestComposeExclude covers the exclude arg: dropping a whole agent from the
// composition without enumerating its tools — the shape orchestration modules
// like modules/staff use to keep their own toolset out of spawned workers.
func (AgentsSuite) TestComposeExclude(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "editor", "godoc")
	require.NoError(t, err)

	// Excluding godoc removes its whole toolset; editor's remains — and with
	// the collision partner gone, editor keeps its bare tool names.
	out, err := agentFixtureTools(ctx, t, c, agentFixtureWorkspace(modGen), agentFixtureWorkspace(modGen).Artifacts().WithoutURI("godoc/**"))
	require.NoError(t, err)
	require.Contains(t, out, "## readFile")
	require.Contains(t, out, "## shared")
	require.NotContains(t, out, "## goDoc")
	require.NotContains(t, out, "## editor_")
	require.NotContains(t, out, "## godoc_")

	// Exclude composes with include: the intersection here selects nothing,
	// folding over no agents into the bare workspace-bound LLM.
	out, err = agentFixtureTools(ctx, t, c, agentFixtureWorkspace(modGen), agentFixtureWorkspace(modGen).Artifacts().FilterURI("editor/**").WithoutURI("editor/**"))
	require.NoError(t, err)
	require.NotContains(t, out, "## readFile")
	require.NotContains(t, out, "## goDoc")
}

// TestComposeSeedIsWorkspaceBound locks in that compose's default base LLM is
// bound to the workspace the group was rolled up from. llm() starts unbound,
// so without the explicit withWorkspace seed, reading the composed LLM's
// workspace fails with "no workspace is bound to this LLM".
func (AgentsSuite) TestComposeSeedIsWorkspaceBound(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "editor")
	require.NoError(t, err)

	// Reading the bound workspace back out proves the seed bound one, and the
	// entries prove it's the env workspace the group was rolled up from (its
	// root carries the fixture module tree).
	llm, err := composeArtifactAgents(ctx, c, agentFixtureWorkspace(modGen), nil)
	require.NoError(t, err)
	out, err := llm.Workspace().Directory("/").Entries(ctx)
	require.NoError(t, err)
	require.Contains(t, out, "modules/")
}

// TestAgentReadsSeedWorkspace covers the mid-fold half of the same contract:
// an @agent leaf that reads base.workspace during compose (like a real agent
// scanning project context) must see the seed's bound workspace.
func (AgentsSuite) TestAgentReadsSeedWorkspace(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "wsaware")
	require.NoError(t, err)

	// wsaware:agent derives its system prompt from
	// base.workspace.file("dagger.toml"), so composing succeeds only when the
	// seed is workspace-bound (compose runs each leaf eagerly).
	_, err = agentFixtureTools(ctx, t, c, agentFixtureWorkspace(modGen), nil)
	require.NoError(t, err)
}

// editorSourceWithDoc is the editor fixture's source with readFile's doc string
// swapped for the given marker, used to prove overlay-staged module edits are
// visible to agent composition.
func editorSourceWithDoc(doc string) string {
	return fmt.Sprintf(`"""A basic coding agent, for @agent integration tests."""
type Editor {
  """Compose the editor's tools onto a base LLM. Base named `+"`base`"+`."""
  agent(base: LLM!): LLM! @agent {
    base
      .withTools(currentNode)
      .withSystemPrompt("editor agent system prompt")
  }

  """%s"""
  readFile(path: String!): String! {
    `+"`read ${path}`"+`
  }

  """shared tool from editor"""
  shared(x: String!): String! {
    `+"`editor shared ${x}`"+`
  }
}
`, doc)
}

// TestOverlayModuleSourceIsResolvedThroughOverlay pins the half of the overlay
// module machinery that works today: Workspace.moduleSource, resolved off a
// workspace carrying a staged (unexported) edit, loads the module from the
// overlay rather than from disk. workspaceOverlayModules (core/schema/
// workspace_overlay_modules.go) resolves its modules exactly this way.
func (AgentsSuite) TestOverlayModuleSourceIsResolvedThroughOverlay(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "editor")
	require.NoError(t, err)

	const marker = "OVERLAY EDITED DOC MARKER"
	out, err := modGen.
		With(daggerQuery(
			`{workspace: currentWorkspace{withNewFile(path:"/modules/editor/main.dang", contents:%s){moduleSource(path:"/modules/editor"){asModule{name objects{asObject{name functions{name description}}}}}}}}`,
			strconv.Quote(editorSourceWithDoc(marker)),
		)).
		Stdout(ctx)
	require.NoError(t, err)
	require.Contains(t, out, marker)
	require.NotContains(t, out, "Read a file (stub).")
}

// TestOverlayModuleSourceEdit locks in the self-repair loop: an agent that
// edits a module's source and recomposes itself must see its own STAGED edit,
// with nothing exported to disk. The edit is staged and the toolset selected in
// a single query, off the Workspace returned by withNewFile.
// workspaceOverlayModules re-resolves the module through the overlay for
// composition (Workspace.artifacts), and the resulting binding pins that module's
// schema (boundTool.definingSchema), so LLM.tools renders from the
// overlay-loaded definition rather than the served (on-disk) one.
func (AgentsSuite) TestOverlayModuleSourceEdit(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "editor")
	require.NoError(t, err)

	const marker = "OVERLAY EDITED DOC MARKER"

	out, err := agentFixtureTools(ctx, t, c, agentFixtureWorkspace(modGen).WithNewFile("/modules/editor/main.dang", editorSourceWithDoc(marker)), nil)
	require.NoError(t, err)
	require.Contains(t, out, "## readFile")
	require.Contains(t, out, marker)
	require.NotContains(t, out, "Read a file (stub).")

	// Control: the un-staged workspace still composes the on-disk source.
	out, err = agentFixtureTools(ctx, t, c, agentFixtureWorkspace(modGen), nil)
	require.NoError(t, err)
	require.Contains(t, out, "Read a file (stub).")
	require.NotContains(t, out, marker)
}

// TestComposedToolsRecoverFromBrokenOverlayModule pins active-tool reload
// semantics. An LLM keeps the module schemas it was composed with across both
// invalid and valid workspace edits; only explicit strict recomposition adopts
// the edited module and returns a new LLM.
func (AgentsSuite) TestComposedToolsRecoverFromBrokenOverlayModule(ctx context.Context, t *testctx.T) {
	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	moduleDir := filepath.Join(workdir, "modules", "editor")
	require.NoError(t, os.MkdirAll(moduleDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(workdir, "dagger.toml"),
		[]byte("[modules.editor]\nsource = \"./modules/editor\"\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(moduleDir, "dagger.json"),
		[]byte(`{"name":"editor","engineVersion":"v1.0.0-beta.20","sdk":"dang"}`),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(moduleDir, "main.dang"),
		[]byte(editorSourceWithDoc("Read a file (stub).")),
		0o644,
	))

	c := connect(ctx, t, dagger.WithWorkdir(workdir), dagger.WithLoadWorkspaceModules())
	composed, err := composeArtifactAgents(ctx, c, core.NewQuery(c).CurrentWorkspace(), nil)
	require.NoError(t, err)
	baseline, err := composed.Tools(ctx)
	require.NoError(t, err)
	require.Contains(t, baseline, "## readFile")
	require.Contains(t, baseline, "Read a file (stub).")

	// A tool edit advances the bound Workspace without recomposing the LLM. An
	// invalid edit must not be compiled by ordinary tool listing, so all tools
	// from the composed schema remain available for repair.
	broken := core.NewQuery(c).CurrentWorkspace().WithNewFile("modules/editor/main.dang", "type Editor {")
	tools, err := composed.WithWorkspace(broken).Tools(ctx)
	require.NoError(t, err)
	require.Equal(t, baseline, tools)

	// Explicit reload remains strict: it must report the bad source rather than
	// claim that the invalid composition succeeded.
	_, err = composeArtifactAgents(ctx, c, broken, nil)
	require.Error(t, err)
	require.ErrorContains(t, err, "load from workspace overlay")

	// A valid replacement is equally inert for the active LLM: changing source
	// does not implicitly change the listed tool docs before an explicit reload.
	const marker = "REPAIRED OVERLAY DOC MARKER"
	repaired := broken.WithNewFile("modules/editor/main.dang", editorSourceWithDoc(marker))
	tools, err = composed.WithWorkspace(repaired).Tools(ctx)
	require.NoError(t, err)
	require.Equal(t, baseline, tools)
	require.NotContains(t, tools, marker)

	// Explicit recomposition is the reload boundary. It strictly resolves the
	// repaired overlay and binds the edited module schema into the returned LLM.
	composed, err = composeArtifactAgents(ctx, c, repaired, nil)
	require.NoError(t, err)
	reloaded, err := composed.Tools(ctx)
	require.NoError(t, err)
	require.Contains(t, reloaded, marker)
	require.NotContains(t, reloaded, "Read a file (stub).")
}

// TestOverlayWithModule covers the other half: a module installed into the
// workspace config through the overlay (Workspace.withModule, i.e. the agent's
// `install` tool) contributes its agent's tools without any export to disk —
// including its type existing in the LLM's bound schema, which the served
// (on-disk) module set alone cannot provide.
func (AgentsSuite) TestOverlayWithModule(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	// Only editor is installed on disk; godoc arrives via the overlay.
	modGen, err := installAgents(t, c, "editor")
	require.NoError(t, err)

	out, err := agentFixtureTools(ctx, t, c, agentFixtureWorkspace(modGen).WithModule("../godoc"), nil)
	require.NoError(t, err)
	// Both fixtures define `shared`, so the collision namespaces both toolsets
	// — the same shape TestComposeToolset asserts for the on-disk install.
	require.Contains(t, out, "## godoc_goDoc")
	require.Contains(t, out, "## godoc_shared")
	require.Contains(t, out, "shared tool from godoc")
	require.Contains(t, out, "## editor_readFile")
	require.Contains(t, out, "## editor_shared")
}

// TestOverlayUnrelatedEditKeepsToolset is the regression guard: an overlay that
// touches nothing module-related must compose exactly the served toolset, i.e.
// the overlay re-resolution must not kick in (or duplicate anything) for
// unrelated edits.
func (AgentsSuite) TestOverlayUnrelatedEditKeepsToolset(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "editor", "godoc")
	require.NoError(t, err)

	baseline, err := agentFixtureTools(ctx, t, c, agentFixtureWorkspace(modGen), nil)
	require.NoError(t, err)

	out, err := agentFixtureTools(ctx, t, c, agentFixtureWorkspace(modGen).WithNewFile("/README.md", "unrelated edit"), nil)
	require.NoError(t, err)
	require.Equal(t, baseline, out)
}

// TestExpertiseOriginalModuleOutlivesReadingSession is a regression test for
// Expertise.originalModule (and Module.dependencies) publishing a module's
// value as a second result.
// A Dang module includes itself in its deps, so attaching that second result
// pointed the long-lived module's self entry at it; once the session that read
// originalModule closed, the second result was collected and every later walk
// of the module's deps (loading a held object, calling a function) failed for
// good with "has no call frame". It runs on a private engine so the reading
// client is a truly separate session.
func (AgentsSuite) TestExpertiseOriginalModuleOutlivesReadingSession(ctx context.Context, t *testctx.T) {
	outer := connect(ctx, t)
	engineSvc := devEngineContainerAsService(devEngineContainer(outer))
	tunnel, err := core.NewQuery(outer).Host().Tunnel(engineSvc).Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = tunnel.Stop(ctx, core.ServiceStopOpts{Kill: true})
		_, _ = engineSvc.Stop(ctx)
	})
	endpoint, err := tunnel.Endpoint(ctx, core.ServiceEndpointOpts{Scheme: "tcp"})
	require.NoError(t, err)

	workdir := t.TempDir()
	initGitRepo(ctx, t, workdir)
	moduleDir := filepath.Join(workdir, "modules", "probe")
	require.NoError(t, os.MkdirAll(moduleDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workdir, "dagger.toml"), []byte("[modules.probe]\nsource = \"./modules/probe\"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(moduleDir, "dagger.json"), []byte(`{"name":"probe","engineVersion":"v1.0.0-beta.20","sdk":"dang"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(moduleDir, "main.dang"), []byte(`type Probe {
  agent(base: LLM!): LLM! @agent { base.withTools(currentNode) }

  hello: String! { "hello" }
}
`), 0o644))

	// Session A serves the module, holds one of its objects and lists its
	// expertise.
	a, err := dagger.Connect(ctx, dagger.WithRunnerHost(endpoint), dagger.WithWorkdir(workdir), dagger.WithLoadWorkspaceModules(), dagger.WithLogOutput(testutil.ClientLogOutput(t)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = a.Close() })
	var held struct{ Probe struct{ ID core.ID } }
	require.NoError(t, a.Do(ctx, &dagger.Request{Query: `{probe{id}}`}, &dagger.Response{Data: &held}))
	var listed struct {
		CurrentWorkspace struct {
			Artifacts struct {
				FilterTypes struct{ AsExpertise []struct{ ID core.ID } }
			}
		}
	}
	require.NoError(t, a.Do(ctx, &dagger.Request{
		Query: `{currentWorkspace{artifacts{filterTypes(types:["Expertise"]){asExpertise{id}}}}}`,
	}, &dagger.Response{Data: &listed}))
	expertise := listed.CurrentWorkspace.Artifacts.FilterTypes.AsExpertise
	require.Len(t, expertise, 1)

	// Session B reads the module through one of A's expertise entries, along
	// with its dependencies (which include the module itself), then leaves,
	// releasing everything only it owns.
	b, err := dagger.Connect(ctx, dagger.WithRunnerHost(endpoint), dagger.WithLogOutput(testutil.ClientLogOutput(t)))
	require.NoError(t, err)
	var original struct {
		Node struct {
			OriginalModule struct {
				Name         string
				Dependencies []struct{ Name string }
			}
		}
	}
	require.NoError(t, b.Do(ctx, &dagger.Request{
		Query:     `query($id: ID!) { node(id: $id) { ... on Expertise { originalModule { name dependencies { name } } } } }`,
		Variables: map[string]any{"id": expertise[0].ID},
	}, &dagger.Response{Data: &original}))
	require.Equal(t, "probe", original.Node.OriginalModule.Name)
	require.NotEmpty(t, original.Node.OriginalModule.Dependencies)
	require.NoError(t, b.Close())

	// A's module must still be whole. The engine releases B's session
	// asynchronously, so keep checking across that window.
	for i := range 10 {
		var reloaded struct{ Node struct{ Hello string } }
		require.NoError(t, a.Do(ctx, &dagger.Request{
			Query:     `query($id: ID!) { node(id: $id) { ... on Probe { hello } } }`,
			Variables: map[string]any{"id": held.Probe.ID},
		}, &dagger.Response{Data: &reloaded}), "reloading the held object (attempt %d)", i)
		require.Equal(t, "hello", reloaded.Node.Hello)
		var called struct{ Probe struct{ Hello string } }
		require.NoError(t, a.Do(ctx, &dagger.Request{Query: `{probe{hello}}`}, &dagger.Response{Data: &called}), "calling the module (attempt %d)", i)
		require.Equal(t, "hello", called.Probe.Hello)
		time.Sleep(time.Second)
	}
}

func (AgentsSuite) TestEmptySelectionComposesBareLLM(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	modGen, err := installAgents(t, c, "editor")
	require.NoError(t, err)

	// A selection matching no agent folds over nothing and returns the bare
	// workspace-bound LLM (builtins only) — no error, and no editor tools.
	out, err := agentFixtureTools(ctx, t, c, agentFixtureWorkspace(modGen), agentFixtureWorkspace(modGen).Artifacts().FilterURI("does-not-exist/**"))
	require.NoError(t, err)
	require.NotContains(t, out, "## readFile")
}
