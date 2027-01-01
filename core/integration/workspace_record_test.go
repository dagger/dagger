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
		// rejects are the .rej files in the project then.
		rejects []string
	}{
		{
			"text",
			[]string{"wc -l < /tmp/notes.md > /tmp/count; mkdir /tmp/empty; cp /tmp/notes.md from-tmp.txt"},
			[]string{"count 644 0", "empty 755 0", "notes.md 644 0"}, false, nil,
		},
		{
			// As a patch that didn't fit leaves: the files themselves stay.
			"rejected hunks",
			[]string{`printf -- '--- a/f\n+++ b/f\n@@ -1 +1 @@\n-old\n+new\n' | tee code.txt.rej > /tmp/notes.md.rej`},
			[]string{"notes.md 644 0", "notes.md.rej 644 0"}, false, []string{"code.txt.rej"},
		},
		{"binary", []string{"head -c 100 /dev/zero > /tmp/zeros"}, []string{"notes.md 644 0", "zeros 644 0"}, true, nil},
		{"private file", []string{"echo secret > /tmp/key; chmod 600 /tmp/key"}, []string{"key 600 0", "notes.md 644 0"}, true, nil},
		{
			// Git sees no change in what the second one does.
			"modes and owners",
			[]string{
				"echo secret > /tmp/key; chmod 600 /tmp/key; mkdir -m 700 /tmp/dir; echo x > /tmp/dir/x",
				"chmod 644 /tmp/key; chmod 755 /tmp/dir; chown 1000 /tmp/notes.md",
			},
			[]string{"dir 755 0", "key 644 0", "notes.md 644 1000"}, true, nil,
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
			steps = append(steps, outsideStep{"commit", `{"message":"work"}`})
			result := runOutsideAgent(ctx, t, c, core.NewQuery(c).Git(url).Head().AsWorkspace(), steps)

			check := func(ctx context.Context, t *testctx.T, c *dagger.Client, ws *core.Workspace) {
				t.Helper()
				id, err := ws.ID(ctx)
				require.NoError(t, err)
				got, err := onWorkspace(ctx, t, c, id, `file(path: "code.txt") { contents } glob(pattern: "*.rej") withRoot(path: "/workspace") { file(path: "/tmp/notes.md") { contents } directory(path: "/tmp") { id } }`)
				require.NoError(t, err)
				require.Equal(t, "code\n", got.Get("file.contents").String())
				require.Equal(t, "notes\n", got.Get("withRoot.file.contents").String())
				require.ElementsMatch(t, tc.rejects, strs(got.Get("glob")))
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
