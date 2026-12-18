package schema

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/util/gitutil"
)

// planTestServerBase gives planTestServer's embedded server a name of its own:
// the server has a method named Server, which an embedded field of that name
// would hide.
type planTestServerBase = core.Server

// planTestServer is the narrowest server a request for file contents reaches.
// RemoteGitRepository.fetchBlobs asks the current query for its services
// before it runs git, and binds none. Any other method of the server panics,
// which means the request reached more than this stub stands in for.
type planTestServer struct {
	planTestServerBase
}

func (planTestServer) Services(context.Context) (*core.Services, error) {
	return core.NewServices(), nil
}

func planTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Dagger", "-c", "user.email=dagger@localhost"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// planTestBloblessMirror is a blobless mirror of a one-commit source holding
// files, with the commit's trees and none of its contents, as a mirror is
// before a sparse tree fetches any. It returns the mirror, the commit and each
// path's object ID.
func planTestBloblessMirror(t *testing.T, files map[string]string) (mirror, sha string, oids map[string]string) {
	t.Helper()
	source := t.TempDir()
	planTestGit(t, source, "init", "--quiet", "--initial-branch=main")
	for p, body := range files {
		require.NoError(t, os.MkdirAll(filepath.Join(source, filepath.Dir(p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(source, p), []byte(body), 0o644))
	}
	planTestGit(t, source, "add", "-A")
	planTestGit(t, source, "commit", "--quiet", "-m", "base")
	planTestGit(t, source, "config", "uploadpack.allowFilter", "true")
	planTestGit(t, source, "config", "uploadpack.allowAnySHA1InWant", "true")
	sha = planTestGit(t, source, "rev-parse", "HEAD")
	oids = map[string]string{}
	for p := range files {
		oids[p] = planTestGit(t, source, "rev-parse", "HEAD:"+p)
	}

	mirror = t.TempDir()
	planTestGit(t, mirror, "init", "--bare", "--quiet")
	planTestGit(t, mirror, "remote", "add", "origin", "file://"+source)
	planTestGit(t, mirror, "config", "extensions.partialClone", "origin")
	planTestGit(t, mirror, "config", "remote.origin.promisor", "true")
	planTestGit(t, mirror, "config", "remote.origin.partialCloneFilter", "blob:none")
	planTestGit(t, mirror, "fetch", "--quiet", "--filter=blob:none", "--depth=1", "origin", sha)
	return mirror, sha, oids
}

// A workspace with a native module and a module whose entrypoint is a Dang
// source plans its files with one request for file contents: the config files
// and every dang.toml go together. The walk reads the two modules' dang.toml
// files, through the two reads that fetch what they find, and they hold
// different contents, so a read that fetched its own would be a request of its
// own.
func TestPlanGitWorkspaceFilesFetchesEveryDangConfigWithTheConfigFiles(t *testing.T) {
	t.Parallel()
	const (
		nativeDang = "native/dang.toml"
		entryDang  = "entry/entrypoint/dang.toml"
	)
	mirror, sha, oids := planTestBloblessMirror(t, map[string]string{
		"dagger.toml":                "[modules.native]\nsource = \"./native\"\n\n[modules.entry]\nsource = \"./entry\"\n",
		"native/dagger-module.toml":  "name = \"native\"\n\n[entrypoint]\nkind = \"native\"\n",
		nativeDang:                   "dang = \"2.5\"\n\n[imports.Dagger]\ndagger = \"v1.0.0-beta.32\"\n",
		"entry/dagger-module.toml":   "name = \"entry\"\n\n[entrypoint]\nkind = \"dang\"\nsource = \"./entrypoint\"\n",
		entryDang:                    "dang = \"2.1\"\n\n[imports.Dagger]\ndagger = \"v1.0.0-beta.32\"\n",
		"entry/entrypoint/main.dang": "pub hello: String! { \"hello\" }\n",
		"unrelated/file.txt":         "not a config\n",
	})
	require.NotEqual(t, oids[nativeDang], oids[entryDang], "the two dang.toml files must be different blobs")

	// Each request for file contents lists the object IDs it asks for. Git
	// would fetch a missing blob by itself on a read that needed it, in a
	// request this test could not tell from the plan's own, so lazy fetching is
	// off: a read of a blob the plan did not fetch fails.
	var requests [][]string
	var commands []string
	git := gitutil.NewGitCLI(gitutil.WithGitDir(mirror), gitutil.WithEnv("GIT_NO_LAZY_FETCH=1"),
		gitutil.WithExec(func(_ context.Context, cmd *exec.Cmd) error {
			args := strings.Join(cmd.Args[1:], " ")
			commands = append(commands, args)
			if strings.Contains(args, " fetch ") && strings.Contains(args, "--filter=blob:none") && strings.Contains(args, "--stdin") {
				in, err := io.ReadAll(cmd.Stdin)
				if err != nil {
					return err
				}
				cmd.Stdin = strings.NewReader(string(in))
				requests = append(requests, strings.Fields(string(in)))
			}
			return cmd.Run()
		}))

	ctx := core.ContextWithQuery(t.Context(), &core.Query{Server: planTestServer{}})
	repo := &core.RemoteGitRepository{URL: &gitutil.GitURL{Scheme: "file", Path: mirror}}
	files, err := core.LoadGitTreeFiles(ctx, repo, git, sha)
	require.NoError(t, err)

	planned, err := planGitWorkspaceFiles(ctx, files, ".")
	require.NoError(t, err)

	// The walk visited both modules and read both dang.toml files.
	require.Contains(t, planned, "native/dagger-module.toml")
	require.Contains(t, planned, "entry/dagger-module.toml")
	for _, p := range []string{nativeDang, entryDang} {
		read := "cat-file blob " + oids[p]
		require.True(t, slices.ContainsFunc(commands, func(c string) bool { return strings.HasSuffix(c, read) }), "%s was not read", p)
	}

	// One request, which asks for the config files and both dang.toml files.
	require.Len(t, requests, 1, "requests for file contents: %v", requests)
	for _, p := range []string{"dagger.toml", "native/dagger-module.toml", "entry/dagger-module.toml", nativeDang, entryDang} {
		require.Contains(t, requests[0], oids[p], "the request does not ask for %s", p)
	}
	require.NotContains(t, requests[0], oids["unrelated/file.txt"])
}
