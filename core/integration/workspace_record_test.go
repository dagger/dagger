package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/engineconn"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestReturnedWorkspaceRecorded: what a tool changed in the workspace it returns
// is recorded, so that restoring the session doesn't run the tool's containers
// again. What a patch would lose is kept as the tool returned it.
func (LLMSuite) TestReturnedWorkspaceRecorded(ctx context.Context, t *testctx.T) {
	dir, git := workspaceExportCheckout(ctx, t)
	for file, contents := range map[string]string{
		"dagger.toml":               "[modules.files]\nsource = \"modules/files\"\n",
		"modules/files/dagger.json": `{"name":"files","engineVersion":"latest","sdk":"dang"}`,
		"modules/files/main.dang":   outsideDang,
		".gitattributes":            "*.bat text eol=crlf\n",
		"run.bat":                   "hi\r\n",
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(contents), 0o644))
	}
	git("add", "-A")
	git("commit", "-m", "base")
	git("branch", "feature")
	publishCheckpointRemote(ctx, t, dir)
	url := strings.TrimSpace(git("remote", "get-url", "origin"))

	notes := outsideStep{"write", `{"path":"/tmp/notes.md","contents":"notes\n"}`}
	code := outsideStep{"write", `{"path":"/workspace/code.txt","contents":"code\n"}`}

	for _, tc := range []struct {
		name string
		// scripts are what containers do to the files, one after another.
		scripts []string
		// want is what is in /tmp then: path, mode and owner.
		want []string
		// reruns is set when restoring the session runs the containers again.
		reruns bool
		// kept are the .rej and .out files in the project then.
		kept []string
		// tree is set for a workspace whose files include the .git.
		tree bool
	}{
		{
			name:    "text",
			scripts: []string{"wc -l < /tmp/notes.md > /tmp/count; mkdir /tmp/empty; cp /tmp/notes.md from-tmp.txt"},
			want:    []string{"count 644 0", "empty 755 0", "notes.md 644 0"},
		},
		{
			// As a patch that didn't fit leaves: the files themselves stay.
			name:    "rejected hunks",
			scripts: []string{`printf -- '--- a/f\n+++ b/f\n@@ -1 +1 @@\n-old\n+new\n' | tee code.txt.rej > /tmp/notes.md.rej`},
			want:    []string{"notes.md 644 0", "notes.md.rej 644 0"},
			kept:    []string{"code.txt.rej"},
		},
		{
			name:    "binary",
			scripts: []string{"head -c 100 /dev/zero > /tmp/zeros"},
			want:    []string{"notes.md 644 0", "zeros 644 0"},
			reruns:  true,
		},
		{
			name:    "private file",
			scripts: []string{"echo secret > /tmp/key; chmod 600 /tmp/key"},
			want:    []string{"key 600 0", "notes.md 644 0"},
			reruns:  true,
		},
		{
			// Git sees no change in what the second one does.
			name: "modes and owners",
			scripts: []string{
				"echo secret > /tmp/key; chmod 600 /tmp/key; mkdir -m 700 /tmp/dir; echo x > /tmp/dir/x",
				"chmod 644 /tmp/key; chmod 755 /tmp/dir; chown 1000 /tmp/notes.md",
			},
			want:   []string{"dir 755 0", "key 644 0", "notes.md 644 1000"},
			reruns: true,
		},
		{
			// Workspace.withoutFiles takes such a name for a pattern.
			name:    "names with a wildcard",
			scripts: []string{"touch '/tmp/*' '*.out' keep.out", "rm '/tmp/*' './*.out'"},
			want:    []string{"notes.md 644 0"},
			reruns:  true,
			kept:    []string{"keep.out"},
		},
		{
			// With a .git there, git apply converts them as .gitattributes says.
			name:    "line endings",
			scripts: []string{`sed -i 's/\r$//' run.bat`},
			want:    []string{"notes.md 644 0"},
			reruns:  true,
			tree:    true,
		},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			c, sink := connectWithTrace(ctx, t, engineconn.Config{})
			steps := []outsideStep{notes, code}
			for _, script := range tc.scripts {
				args, err := json.Marshal(map[string]string{"script": script})
				require.NoError(t, err)
				steps = append(steps, outsideStep{"shell", string(args)})
			}
			ws, bat := core.NewQuery(c).Git(url).Head().AsWorkspace(), "hi\r\n"
			if tc.tree {
				ws, bat = core.NewQuery(c).Git(url).Head().Tree().AsWorkspace(), "hi\n"
			} else {
				steps = append(steps, outsideStep{"commit", `{"message":"work"}`})
			}
			result := runOutsideAgent(ctx, t, c, ws, steps)

			check := func(ctx context.Context, t *testctx.T, c *dagger.Client, ws *core.Workspace) {
				t.Helper()
				id, err := ws.ID(ctx)
				require.NoError(t, err)
				got, err := onWorkspace(ctx, t, c, id, `file(path: "code.txt") { contents } bat: file(path: "run.bat") { contents } rej: glob(pattern: "*.rej") out: glob(pattern: "*.out") withRoot(path: "/workspace") { file(path: "/tmp/notes.md") { contents } directory(path: "/tmp") { id } }`)
				require.NoError(t, err)
				require.Equal(t, "code\n", got.Get("file.contents").String())
				require.Equal(t, "notes\n", got.Get("withRoot.file.contents").String())
				require.Equal(t, bat, got.Get("bat.contents").String())
				require.ElementsMatch(t, tc.kept, append(strs(got.Get("rej")), strs(got.Get("out"))...))
				q := core.NewQuery(c)
				out, err := q.Container().From(alpineImage).
					WithDirectory("/tmp", core.Ref[*core.Directory](q, core.ID(got.Get("withRoot.directory.id").String()))).
					WithWorkdir("/tmp").WithExec([]string{"sh", "-c", "stat -c '%n %a %u' *"}).Stdout(ctx)
				require.NoError(t, err)
				require.Equal(t, tc.want, strings.Split(strings.TrimSpace(out), "\n"))
			}
			check(ctx, t, c, result.Workspace())

			recipe, fields := recipeFields(ctx, t, c, sink, result)
			require.Equal(t, tc.reruns, fields["withExec"])
			require.NoError(t, c.Close())
			target := connect(ctx, t)
			check(ctx, t, target, core.Ref[*core.LLM](core.NewQuery(target), recipe).Workspace())
		})
	}

	// A workspace holds more than files: a branch or a remote that a tool
	// switched to stays, also when the commit is the one it was.
	t.Run("another ref at the same commit", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		run := func(steps ...outsideStep) *core.Workspace {
			return runOutsideAgent(ctx, t, c, core.NewQuery(c).Git(url).Head().AsWorkspace(), steps).Workspace()
		}
		state := func(ws *core.Workspace) gjson.Result {
			id, err := ws.ID(ctx)
			require.NoError(t, err)
			got, err := onWorkspace(ctx, t, c, id, `git { head { ref } } file(path: "code.txt") { contents }`)
			require.NoError(t, err)
			require.Equal(t, "code\n", got.Get("file.contents").String())
			return got.Get("git.head.ref")
		}
		require.NotContains(t, state(run(notes, code)).String(), "feature")
		require.Equal(t, "refs/heads/feature", state(run(notes, outsideStep{"branch", `{"url":"` + url + `","name":"feature"}`}, code)).String())

		config, err := run(notes, outsideStep{"remote", `{"url":"` + url + `","name":"fork"}`}).
			Git().Head().Tree().File(".git/config").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, config, `[remote "fork"]`)
	})
}
