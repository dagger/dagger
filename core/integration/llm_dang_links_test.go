package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// The Dang readers that open files by path (the module runtime and its
// prebuild, DangCheck and DangEval) resolve a symlink as the engine's
// Directory operations do: within the directory they read, the root of its
// module's context or of the workspace. A named pipe in a source directory is
// an error, not a wait for a writer. Every link here points at a file the test
// wrote.
const (
	dangLinkedFile  = "type Linked {\n  pub n: Int! { 1 }\n}\n"
	dangEscapedFile = "type Escaped {\n  pub n: Int! { 1 }\n}\n"
	dangSharedFile  = "type Shared {\n  pub n: Int! { 1 }\n}\n"
)

// dangToolsTranscript has a canned model call the Dang tools, one call per
// turn, in a conversation bound to ws, and returns its transcript, or the error
// that stopped it.
func dangToolsTranscript(ctx context.Context, t *testctx.T, c *dagger.Client, ws *core.Workspace, calls ...dangToolCall) string {
	t.Helper()
	const prompt = "probe some dang"
	script := core.NewQuery(c).LLM().WithPrompt(prompt)
	for i, call := range calls {
		args, err := json.Marshal(call.args)
		require.NoError(t, err)
		id := fmt.Sprintf("dang_%d", i)
		script = script.
			WithResponse([]core.LLMContentBlockInput{
				{Kind: core.LLMContentBlockKindToolCall, CallID: id, ToolName: call.tool, Arguments: core.JSON(args)},
			}).
			WithToolResult(id, "", false)
	}
	model := cannedRecordingModel(ctx, t, c, script.WithResponse([]core.LLMContentBlockInput{
		{Kind: core.LLMContentBlockKindText, Text: "done"},
	}))
	out, err := core.NewQuery(c).LLM(core.LLMOpts{Model: model}).
		WithWorkspace(ws).
		WithPrompt(prompt).
		Loop().
		Transcript(ctx)
	if err != nil {
		out += "\nerror: " + err.Error()
	}
	t.Logf("transcript:\n%s", out)
	return out
}

// dangModuleObjects loads mod and returns the names of its objects, or the
// error the load fails with.
func dangModuleObjects(ctx context.Context, mod *core.Module) (string, error) {
	objs, err := mod.Objects(ctx)
	if err != nil {
		return "", err
	}
	var names []string
	for i := range objs {
		obj, err := objs[i].AsObject(ctx)
		if err != nil {
			return "", err
		}
		name, err := obj.Name(ctx)
		if err != nil {
			return "", err
		}
		names = append(names, name)
	}
	return strings.Join(names, " "), nil
}

// withDangPipe is dir with a named pipe at path, which a container makes: the
// engine's own API has no way to write one.
func withDangPipe(q *core.Query, dir *core.Directory, path string) *core.Directory {
	return q.Container().From(alpineImage).
		WithDirectory("/dir", dir).
		WithExec([]string{"mkfifo", "/dir/" + path}).
		Directory("/dir")
}

func (LLMSuite) TestDangLinksStayInContext(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	q := core.NewQuery(c)

	t.Run("module runtime", func(ctx context.Context, t *testctx.T) {
		// The module's context is a directory of a larger one, which holds
		// outside.dang: a link that leaves the context has a file beside it.
		const config = `{"name":"test","engineVersion":"latest","sdk":{"source":"dang"}}`
		const mainDang = "type Test {\n  value: String! { \"ok\" }\n}\n"
		load := func(ctx context.Context, contextDir *core.Directory) (string, error) {
			objs, err := dangModuleObjects(ctx, contextDir.AsModule(core.DirectoryAsModuleOpts{SourceRootPath: "mod"}))
			t.Logf("objects: %q, error: %v", objs, err)
			return objs, err
		}
		objects := func(ctx context.Context, contextDir *core.Directory) (string, error) {
			return load(ctx, q.Directory().
				WithNewFile("outside.dang", dangEscapedFile).
				WithDirectory("ctx", contextDir).
				Directory("ctx"))
		}
		module := func() *core.Directory {
			return q.Directory().
				WithNewFile("mod/dagger.json", config).
				WithNewFile("mod/main.dang", mainDang)
		}

		t.Run("a link above the context is a missing file", func(ctx context.Context, t *testctx.T) {
			objs, err := objects(ctx, module().WithSymlink("../../outside.dang", "mod/rel.dang"))
			require.NotContains(t, objs, "Escaped")
			require.ErrorContains(t, err, "mod/rel.dang: no such file or directory")
			require.NotContains(t, err.Error(), "/tmp/dagger-", "the error names the file by its path in the context")
		})

		t.Run("an absolute link resolves within the context", func(ctx context.Context, t *testctx.T) {
			objs, err := objects(ctx, module().
				WithNewFile("abs-target.txt", dangLinkedFile).
				WithSymlink("/abs-target.txt", "mod/abs.dang"))
			require.NoError(t, err)
			require.Contains(t, objs, "Linked")
		})

		t.Run("a link within the context keeps working", func(ctx context.Context, t *testctx.T) {
			objs, err := objects(ctx, module().
				WithNewFile("shared.txt", dangSharedFile).
				WithSymlink("../shared.txt", "mod/sib.dang"))
			require.NoError(t, err)
			require.Contains(t, objs, "Shared")
		})

		t.Run("a named pipe is an error, not a wait", func(ctx context.Context, t *testctx.T) {
			// A load that waited for a writer would wait for this long.
			ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			_, err := load(ctx, withDangPipe(q, module(), "mod/pipe.dang"))
			require.ErrorContains(t, err, "mod/pipe.dang: not a regular file")
		})
	})

	t.Run("a directory of the workspace", func(ctx context.Context, t *testctx.T) {
		// The workspace is a directory of a larger one, which holds
		// outside.dang. The marker is no valid Dang, so a check that reads the
		// file names it in its diagnostics.
		wsDir := q.Directory().
			WithNewFile("dagger.toml", "[modules]\n").
			WithNewDirectory("rel").
			WithSymlink("../../outside.dang", "rel/link.dang").
			WithNewDirectory("abs").
			WithNewFile("abs-target.txt", dangLinkedFile).
			WithSymlink("/abs-target.txt", "abs/link.dang").
			WithNewDirectory("sib").
			WithNewFile("shared.txt", dangSharedFile).
			WithSymlink("../shared.txt", "sib/link.dang").
			// A link to what Dang does not read stays as it is.
			WithNewFile("plain/main.dang", dangLinkedFile).
			WithNewFile("fixtures/data.txt", "data").
			WithSymlink("../fixtures", "plain/testdata")
		workspace := func(dir *core.Directory) *core.Workspace {
			return q.Directory().
				WithNewFile("outside.dang", "OUTSIDE_MARKER\n").
				WithDirectory("ws", dir).
				Directory("ws").
				AsWorkspace()
		}
		check := func(ctx context.Context, t *testctx.T, ws *core.Workspace, dir string) string {
			return dangToolsTranscript(ctx, t, c, ws, dangToolCall{"DangCheck", map[string]string{"at": dir}})
		}
		ws := workspace(wsDir)

		t.Run("a link above the workspace is a missing file", func(ctx context.Context, t *testctx.T) {
			out := check(ctx, t, ws, "rel")
			require.NotContains(t, out, "OUTSIDE_MARKER")
			require.Contains(t, out, "no such file or directory")
			require.NotContains(t, out, "/tmp/dagger-")
		})

		t.Run("an absolute link resolves within the workspace", func(ctx context.Context, t *testctx.T) {
			require.Contains(t, check(ctx, t, ws, "abs"), "ok · abs · 1 file · nothing ran")
		})

		t.Run("a link within the workspace keeps working", func(ctx context.Context, t *testctx.T) {
			require.Contains(t, check(ctx, t, ws, "sib"), "ok · sib · 1 file · nothing ran")
		})

		t.Run("a link to what Dang does not read changes nothing", func(ctx context.Context, t *testctx.T) {
			require.Contains(t, check(ctx, t, ws, "plain"), "ok · plain · 1 file · nothing ran")
		})

		t.Run("a named pipe is an error, not a wait", func(ctx context.Context, t *testctx.T) {
			ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			piped := workspace(withDangPipe(q, wsDir.WithNewFile("bad/main.dang", dangLinkedFile), "bad/pipe.dang"))
			out := check(ctx, t, piped, "bad")
			require.Contains(t, out, "bad/pipe.dang: not a regular file")
			require.NotContains(t, out, "ok · bad")
		})
	})

	t.Run("a directory of a workspace on the host", func(ctx context.Context, t *testctx.T) {
		// The workspace is a directory of a larger one, which holds
		// outside.dang, and the host's own files stay on the host.
		base := t.TempDir()
		workdir := filepath.Join(base, "ws")
		initGitRepo(ctx, t, workdir)
		write := func(name, content string) {
			p := filepath.Join(workdir, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
		}
		link := func(target, name string) {
			p := filepath.Join(workdir, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.Symlink(target, p))
		}
		require.NoError(t, os.WriteFile(filepath.Join(base, "outside.dang"), []byte("OUTSIDE_MARKER\n"), 0o644))
		write("dagger.toml", "[modules]\n")
		link("../../outside.dang", "rel/link.dang")
		write("abs-target.txt", dangLinkedFile)
		link("/abs-target.txt", "abs/link.dang")
		write("shared.txt", dangSharedFile)
		link("../shared.txt", "sib/link.dang")
		write("plain/main.dang", dangLinkedFile)
		write("fixtures/data.txt", "data")
		link("../fixtures", "plain/testdata")

		hc := connect(ctx, t, dagger.WithWorkdir(workdir))
		ws := core.NewQuery(hc).CurrentWorkspace()
		check := func(ctx context.Context, t *testctx.T, dir string) string {
			return dangToolsTranscript(ctx, t, hc, ws, dangToolCall{"DangCheck", map[string]string{"at": dir}})
		}

		t.Run("a link above the workspace is a missing file", func(ctx context.Context, t *testctx.T) {
			out := check(ctx, t, "rel")
			require.NotContains(t, out, "OUTSIDE_MARKER")
			require.Contains(t, out, "no such file or directory")
		})

		t.Run("an absolute link resolves within the workspace", func(ctx context.Context, t *testctx.T) {
			require.Contains(t, check(ctx, t, "abs"), "ok · abs · 1 file · nothing ran")
		})

		t.Run("a link within the workspace keeps working", func(ctx context.Context, t *testctx.T) {
			require.Contains(t, check(ctx, t, "sib"), "ok · sib · 1 file · nothing ran")
		})

		t.Run("a link to what Dang does not read changes nothing", func(ctx context.Context, t *testctx.T) {
			require.Contains(t, check(ctx, t, "plain"), "ok · plain · 1 file · nothing ran")
		})
	})

	t.Run("an installed Git module", func(ctx context.Context, t *testctx.T) {
		// A module of the workspace from a Git repository, whose source has
		// an absolute link to a file at the root of the repository.
		base := workspaceFixture(t, c, "dang-tools")
		helper := base.Directory(".dagger/modules/helper").
			WithNewFile("linked-target.txt", dangLinkedFile).
			WithSymlink("/linked-target.txt", "link.dang")
		svc, _ := gitSmartHTTPServiceDirAuth(ctx, t, c, "", makeGitDir(c, helper, "main"), "", nil)
		repo := "http://" + startedServiceIP(ctx, t, c, svc) + "/repo.git"
		ws := q.Directory().
			WithNewFile("dagger.toml", fmt.Sprintf("[modules.helper]\nsource = %q\n", repo+"@main")).
			AsWorkspace()

		out := dangToolsTranscript(ctx, t, c, ws,
			dangToolCall{"DangCheck", map[string]string{"at": "helper"}},
			dangToolCall{"DangCheck", map[string]string{"source": "helper.ping"}},
		)
		require.Contains(t, out, fmt.Sprintf("ok · module helper (%s@main) · 2 files · nothing ran", repo))
		require.Contains(t, out, "Dagger.Helper.ping: String!")
	})
}
