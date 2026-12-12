package daggercmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dagger.io/dagger/core"

	"dagger.io/dagger"
	"github.com/dagger/dagger/dagql/dagui"
	"github.com/dagger/dagger/dagql/idtui"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/archive"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/testctx"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

type agentTestConn struct {
	do func(*http.Request) (*http.Response, error)
}

func (c agentTestConn) Host() string { return "agent-test" }
func (c agentTestConn) Close() error { return nil }
func (c agentTestConn) Do(req *http.Request) (*http.Response, error) {
	return c.do(req)
}

func TestResumeServable(t *testing.T) {
	const traceID = "0123456789abcdef0123456789abcdef"
	archiveReply := func(status int, body string) *archive.Client {
		return archive.NewClient(agentTestConn{do: func(req *http.Request) (*http.Response, error) {
			require.Equal(t, "/v1/telemetry/archives/"+traceID, req.URL.Path)
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}})
	}
	for _, tc := range []struct {
		name   string
		source *archive.Client
		cloud  bool
		want   bool
	}{
		{name: "live archive", source: archiveReply(http.StatusConflict, `{"error":"state","state":"active"}`), want: true},
		{name: "sealed archive", source: archiveReply(http.StatusConflict, `{"error":"state","state":"closed"}`), want: true},
		{name: "unsealed archive", source: archiveReply(http.StatusOK, `{"traceID":"`+traceID+`","state":"interrupted"}`), want: true},
		{name: "no archive, no cloud", source: archiveReply(http.StatusNotFound, `{"error":"not_found"}`)},
		{name: "no archive, cloud", source: archiveReply(http.StatusNotFound, `{"error":"not_found"}`), cloud: true, want: true},
		{name: "archive unavailable, no cloud", source: archiveReply(http.StatusServiceUnavailable, `{"error":"io"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resumeServable(t.Context(), tc.source, traceID, func(context.Context) bool { return tc.cloud })
			require.Equal(t, tc.want, got)
		})
	}
}

func TestAgentLoadModuleFlag(t *testing.T) {
	flag := agentCmd.Flags().Lookup("load-module")
	require.NotNil(t, flag)
	require.Equal(t, "m", flag.Shorthand)
	require.Equal(t, "stringArray", flag.Value.Type(), "-m repeats to load several modules")
	require.True(t, FlagAvailableForCommand(agentCmd, flag))

	modules := agentCommandLoadModules(agentCmd, []string{
		"-m", "github.com/vito/fab/notes", "--list", "editor",
		"--load-module=./local", "--unknown-module-filter",
	})
	require.Equal(t, []string{"github.com/vito/fab/notes", "./local"}, modules)
	require.Empty(t, agentCommandLoadModules(agentCmd, []string{"--list"}))
}

func TestAgentListReplaysLoadModules(t *testing.T) {
	cmd := &cobra.Command{Use: "agent"}
	cmd.Flags().StringArrayP("load-module", "m", nil, "")
	require.NoError(t, cmd.Flags().Parse([]string{"-m", "github.com/vito/fab/notes", "-m", "./local"}))
	require.Equal(t, []string{"-m", "github.com/vito/fab/notes", "-m", "./local"}, artifactListReplayArgs(cmd))

	// The single-module -m of other commands is not replayed.
	other := &cobra.Command{Use: "check"}
	other.Flags().StringP("load-module", "m", "", "")
	require.NoError(t, other.Flags().Parse([]string{"-m", "./local"}))
	require.Empty(t, artifactListReplayArgs(other))
}

func TestAgentClientParams(t *testing.T) {
	params, err := agentClientParams(nil, nil)
	require.NoError(t, err)
	require.True(t, params.SkipWorkspaceModules)
	require.Empty(t, params.ExtraModules)
	require.Empty(t, params.Module)

	// -m modules load beside the workspace's, never as its main module.
	params, err = agentClientParams([]string{"editor"}, []string{"github.com/vito/fab/notes", "./local"})
	require.NoError(t, err)
	require.True(t, params.SkipWorkspaceModules)
	require.Empty(t, params.Module)
	require.Equal(t, []engine.ExtraModule{
		{Ref: "github.com/vito/fab/notes"},
		{Ref: "./local"},
	}, params.ExtraModules)
	require.Nil(t, params.Workspace)

	// An absolute filter still selects the workspace.
	params, err = agentClientParams([]string{"dag://github.com/acme/repo@main:editor"}, []string{"./local"})
	require.NoError(t, err)
	require.NotNil(t, params.Workspace)
	require.Equal(t, "github.com/acme/repo@main", *params.Workspace)
	require.Equal(t, []engine.ExtraModule{{Ref: "./local"}}, params.ExtraModules)

	_, err = agentClientParams(nil, []string{" "})
	require.ErrorContains(t, err, "-m/--load-module requires a module")
}

func TestPrintResumeHint(t *testing.T) {
	const traceID = "0123456789abcdef0123456789abcdef"
	var out bytes.Buffer
	printResumeHint(&out, traceID, nil)
	require.Contains(t, out.String(), "  dagger agent --resume "+traceID+"\n")

	out.Reset()
	printResumeHint(&out, traceID, []string{"github.com/vito/fab/notes", "./my notes"})
	require.Contains(t, out.String(), "  dagger agent -m github.com/vito/fab/notes -m './my notes' --resume "+traceID+"\n")
}

func TestValidateBackfillFlags(t *testing.T) {
	require.NoError(t, validateBackfillFlags(false, false))
	require.NoError(t, validateBackfillFlags(false, true))
	require.NoError(t, validateBackfillFlags(true, true))
	require.ErrorContains(t, validateBackfillFlags(true, false), "--backfill requires -r/--resume")
}

func TestRestoreSessionInitializationNeedsNoProvider(t *testing.T) {
	// A nil engine client makes any destination LLM/workspace query a failure.
	// Restoring client plumbing must not evaluate either before bootstrap.
	h := newShellCallHandler(nil, &idtui.FrontendMock{})
	h.llmModel = "destination-provider-does-not-exist"
	s, err := h.initLLMSession(t.Context(), nil, true)
	require.NoError(t, err)
	require.NotNil(t, s.Target())
	require.Nil(t, s.Target().llm)
	require.Nil(t, s.Target().initialLLM)
	require.Nil(t, s.Target().lastSynced())
	require.Empty(t, s.Target().model)
	require.Nil(t, s.Target().runtime())
}

func TestSelectedModelProviderSurvivesReset(t *testing.T) {
	for _, mode := range []string{"blank", "initial", "trace"} {
		t.Run(mode, func(t *testing.T) {
			var queries []string
			dag, err := dagger.Connect(t.Context(), dagger.WithConn(agentTestConn{do: func(req *http.Request) (*http.Response, error) {
				var query dagger.Request
				require.NoError(t, json.NewDecoder(req.Body).Decode(&query))
				queries = append(queries, query.Query)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":{"node":{"withModel":{"model":"gpt-5","provider":"openai-codex","id":"reset"}},"llm":{"id":"reset"}}}`))}, nil
			}}))
			require.NoError(t, err)
			defer dag.Close()

			seed := core.Ref[*core.LLM](core.NewQuery(dag), core.ID("seed"))
			a := &sessionAgent{
				session: &LLMSession{dag: dag, plumbingCtx: t.Context()},
				llm:     seed,
			}
			require.NoError(t, a.Model(t.Context(), "gpt-5", core.LLMWithModelOpts{Provider: "openai-codex"}))
			require.Equal(t, "gpt-5", a.model)
			require.Equal(t, "openai-codex", a.provider)
			for _, query := range queries {
				require.Contains(t, query, `provider:"openai-codex"`)
			}
			queries = nil
			// Avoid workspace discovery: only exercise the reset model selection.
			a.llm = nil
			switch mode {
			case "initial":
				a.initialLLM = seed
			case "trace":
				a.tracedReset = seed
			}
			_, err = a.resetLLM().ID(t.Context())
			require.NoError(t, err)
			require.Len(t, queries, 1)
			require.Contains(t, queries[0], `provider:"openai-codex"`)
			require.Contains(t, queries[0], `model:"gpt-5"`)
		})
	}
}

func TestManualModelDoesNotPinPreviousProvider(t *testing.T) {
	var queries []string
	dag, err := dagger.Connect(t.Context(), dagger.WithConn(agentTestConn{do: func(req *http.Request) (*http.Response, error) {
		var query dagger.Request
		require.NoError(t, json.NewDecoder(req.Body).Decode(&query))
		queries = append(queries, query.Query)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":{"node":{"withModel":{"model":"gpt-5","provider":"openai"}}}}`))}, nil
	}}))
	require.NoError(t, err)
	defer dag.Close()
	a := &sessionAgent{
		session:  &LLMSession{dag: dag, plumbingCtx: t.Context()},
		llm:      core.Ref[*core.LLM](core.NewQuery(dag), core.ID("seed")),
		provider: "openai-codex",
	}
	require.NoError(t, a.Model(t.Context(), "gpt-5"))
	require.Equal(t, "openai", a.provider)
	for _, query := range queries {
		require.NotContains(t, query, "provider:")
	}
}

func TestTracedResetDoesNotRebindExportBaseline(t *testing.T) {
	var queries []string
	dag, err := dagger.Connect(t.Context(), dagger.WithConn(agentTestConn{do: func(req *http.Request) (*http.Response, error) {
		var query dagger.Request
		require.NoError(t, json.NewDecoder(req.Body).Decode(&query))
		queries = append(queries, query.Query)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":{"node":{"withoutMessageHistory":{"withModel":{"id":"reset"}}}}}`))}, nil
	}}))
	require.NoError(t, err)
	defer dag.Close()

	a := &sessionAgent{
		session:     &LLMSession{dag: dag, plumbingCtx: t.Context()},
		tracedReset: core.Ref[*core.LLM](core.NewQuery(dag), core.ID("traced-snapshot")).WithoutMessageHistory(),
		model:       "test-model",
	}
	// An export is allowed to move comparison bookkeeping, never the reset seed.
	a.setLastSynced(core.Ref[*core.Workspace](core.NewQuery(dag), core.ID("exported-baseline")))
	_, err = a.resetLLM().ID(t.Context())
	require.NoError(t, err)
	require.Len(t, queries, 1)
	require.Contains(t, queries[0], "traced-snapshot")
	require.Contains(t, queries[0], "withoutMessageHistory")
	require.Contains(t, queries[0], "test-model")
	require.NotContains(t, queries[0], "withWorkspace")
	require.NotContains(t, queries[0], "currentWorkspace")
	require.NotContains(t, queries[0], "exported-baseline")
}

func (DaggerCMDSuite) TestTracePromptIgnoresBrokenDestinationModule(ctx context.Context, t *testctx.T) {
	dir := t.TempDir()
	// A real module lookup at this path must fail. Trace startup should use only
	// core client facilities, without even attempting to parse this definition.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dagger.json"), []byte("not valid JSON"), 0600))
	dag, err := dagger.Connect(ctx)
	require.NoError(t, err)
	defer dag.Close()
	h := newInteractivePromptHandler(dag, interactivePromptModeOpts{restore: restoreRequest()})
	h.moduleURL = dir
	require.NoError(t, h.Initialize(ctx))
	ordinary := newInteractivePromptHandler(dag, interactivePromptModeOpts{})
	ordinary.moduleURL = dir
	ordinary.noModule = false
	require.Error(t, ordinary.Initialize(ctx), "control: loading the destination definition must fail")
}

func (DaggerCMDSuite) TestTraceRestoreRuntimeQueries(ctx context.Context, t *testctx.T) {
	dag, err := dagger.Connect(ctx)
	require.NoError(t, err)
	defer dag.Close()
	id, err := core.NewQuery(dag).LLM(core.LLMOpts{Model: "openai/gpt-4o"}).WithSystemPrompt("traced configuration").ID(ctx)
	require.NoError(t, err)
	target := &sessionRestore{dag: dag}
	chief, err := target.Rehydrate(ctx, dagui.AgentRestore{ID: "cli-restore-chief", Name: "chief", State: "IDLE"}, string(id))
	require.NoError(t, err)
	worker, err := target.Rehydrate(ctx, dagui.AgentRestore{ID: "cli-restore-worker", Name: "worker", ParentAgentID: "cli-restore-chief", State: "FAILED", Error: "original failure"}, string(id))
	require.NoError(t, err)
	require.NoError(t, target.Subscribe(ctx, worker, chief, []string{"FAILED", "IDLE"}))
	chiefState, err := core.Ref[*core.Agent](core.NewQuery(dag), core.ID(chief)).State(ctx)
	require.NoError(t, err)
	require.Equal(t, core.AgentStateIdle, chiefState, "notify on an inert restored agent must not wake a subscriber")
	workerError, err := core.Ref[*core.Agent](core.NewQuery(dag), core.ID(worker)).Error(ctx)
	require.NoError(t, err)
	require.Equal(t, "original failure", workerError)
}

func TestSnapshotWorkspaceFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		captureErr string
		cancel     bool
	}{
		{name: "snapshot succeeds"},
		{name: "large untracked file", captureErr: "worktree content exceeds the configured per-file bound"},
		{name: "too many untracked files", captureErr: "untracked content exceeds the configured aggregate bounds"},
		{name: "dirty submodule", captureErr: "capture rejected a changed submodule"},
		{name: "cancelled", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var warnings bytes.Buffer
			ctx, cancel := context.WithCancel(slog.WithLogger(t.Context(), slog.New(slog.NewTextHandler(&warnings, nil))))
			defer cancel()
			wantWorkspace := "captured-workspace"
			if tc.captureErr != "" {
				wantWorkspace = "current-workspace"
			}
			snapshots, liveReads := 0, 0
			dag, err := dagger.Connect(ctx, dagger.WithConn(agentTestConn{do: func(req *http.Request) (*http.Response, error) {
				var query dagger.Request
				require.NoError(t, json.NewDecoder(req.Body).Decode(&query))
				var payload any
				switch {
				case strings.Contains(query.Query, "snapshot"):
					snapshots++
					if tc.cancel {
						cancel()
						return nil, context.Canceled
					}
					if tc.captureErr != "" {
						payload = map[string]any{"errors": []map[string]string{{"message": tc.captureErr}}}
					} else {
						payload = map[string]any{"data": map[string]any{"currentWorkspace": map[string]any{"snapshot": map[string]string{"id": wantWorkspace}}}}
					}

				case strings.Contains(query.Query, "currentWorkspace"):
					liveReads++
					payload = map[string]any{"data": map[string]any{"currentWorkspace": map[string]string{"id": "current-workspace"}}}
				default:
					require.Contains(t, query.Query, "node")
					payload = map[string]any{"data": map[string]any{"node": map[string]string{"id": "captured-workspace"}}}
				}
				body, err := json.Marshal(payload)
				require.NoError(t, err)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body))}, nil
			}}))
			require.NoError(t, err)
			defer dag.Close()
			ws, err := snapshotWorkspace(ctx, dag)
			require.Equal(t, 1, snapshots)
			if tc.cancel {
				require.ErrorIs(t, err, context.Canceled)
				require.Zero(t, liveReads)
				require.Empty(t, warnings.String())
				return
			}
			require.NoError(t, err)
			id, err := ws.ID(ctx)
			require.NoError(t, err)
			require.Equal(t, wantWorkspace, string(id))
			if tc.captureErr != "" {
				require.Equal(t, 1, liveReads)
				require.Contains(t, warnings.String(), "level=WARN")
				require.Contains(t, warnings.String(), tc.captureErr)
				require.Contains(t, warnings.String(), "continuing with the live workspace")
			} else {
				require.Zero(t, liveReads)
				require.Empty(t, warnings.String())
			}
		})
	}
}
