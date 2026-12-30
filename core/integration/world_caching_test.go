package core

// These tests cover what a module function reads beside its arguments, and which
// later calls its result still answers for it: a call whose key names all it read is
// answered in every session, and one that read its workspace in its own.
//
// See also:
// - cross_session_test.go: what the key of a function's call names.
// - checks_caching_test.go: how a check's result is cached.

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"testing"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/dagger/internal/testutil"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// worldModule is a workspace of a module, in a directory of its own, whose
// functions say what they read and which run of theirs read it. It is unique to the
// test.
func worldModule(t testing.TB, c *dagger.Client) *core.Container {
	t.Helper()
	return goGitBase(t, c).
		WithNewFile("dagger.toml", "[modules.world]\nsource = \"./world\"\nmain = true\n").
		WithNewFile("world/dagger.json", `{"name":"world","engineVersion":"v1.0.0-beta.20","sdk":{"source":"go"},"source":"."}`).
		WithNewFile("world/main.go", `package main

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strings"

	"dagger/world/internal/dagger"
)

const nonce = "`+rand.Text()+`"

type World struct{}

// Own reads back a file that it wrote in its own container.
func (*World) Own(ctx context.Context) (string, error) {
	if err := os.WriteFile("own.txt", []byte("own"), 0o600); err != nil {
		return "", err
	}
	contents, err := dag.CurrentModule().WorkdirFile("own.txt").Contents(ctx)
	return contents + " " + rand.Text(), err
}

// Status reads a file of the workspace, which there may be none of.
func (*World) Status(ctx context.Context, ws *dagger.Workspace) string {
	contents, err := ws.File("status.txt").Contents(ctx)
	if err != nil {
		contents = "missing"
	}
	return contents + " " + rand.Text()
}

// Head is the commit that the workspace has checked out.
func (*World) Head(ctx context.Context, ws *dagger.Workspace) (string, error) {
	commit, err := ws.Git().Head().Commit(ctx)
	return commit + " " + rand.Text(), err
}

// Page is the file at a URL, which there may be none of, and its time as image tells it.
func (*World) Page(ctx context.Context, url, image string) (string, error) {
	page := dag.HTTP(url)
	if _, err := page.Sync(ctx); err != nil {
		return "missing " + rand.Text(), nil
	}
	contents, err := dag.Container().From(image).
		WithMountedFile("/page", page).
		WithExec([]string{"sh", "-c", "echo $(cat /page)@$(stat -c %Y /page)"}).
		Stdout(ctx)
	return strings.TrimSpace(contents) + " " + rand.Text(), err
}

// Release is that of the image that a tag is at.
func (*World) Release(ctx context.Context, image string) (string, error) {
	release, err := dag.Container().From(image).File("/etc/alpine-release").Contents(ctx)
	return strings.TrimSpace(release) + " " + rand.Text(), err
}

// Healthy checks the file.
// +check
func (*World) Healthy(ctx context.Context, ws *dagger.Workspace) error {
	contents, err := ws.File("status.txt").Contents(ctx)
	if err != nil {
		return err
	}
	if contents != "healthy" {
		return errors.New("the status is " + contents)
	}
	return nil
}
`)
}

func (ModuleSuite) TestFunctionsFollowWhatTheyRead(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	mod := worldModule(t, c)

	// callIn calls the function in a session of its own, and returns what it read, which
	// run read it, and the container as the session left it.
	callIn := func(ctx context.Context, t *testctx.T, ctr *core.Container, function ...string) (read, run string, _ *core.Container) {
		t.Helper()
		ctr = ctr.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec(append([]string{"dagger", "call"}, function...), core.ContainerWithExecOpts{DaggerInDaggerNewSession: true})
		out, err := ctr.Stdout(ctx)
		require.NoError(t, err)
		read, run, ok := strings.Cut(strings.TrimSpace(out), " ")
		require.True(t, ok, out)
		return read, run, ctr
	}
	call := func(ctx context.Context, t *testctx.T, ctr *core.Container, function ...string) (read, run string) {
		t.Helper()
		read, run, _ = callIn(ctx, t, ctr, function...)
		return read, run
	}

	t.Run("its own container", func(ctx context.Context, t *testctx.T) {
		_, first := call(ctx, t, mod, "own")
		_, second := call(ctx, t, mod, "own")
		require.Equal(t, first, second, "a function that reads back what it wrote is answered in every session")
	})

	t.Run("its workspace", func(ctx context.Context, t *testctx.T) {
		for _, want := range []string{"missing", "healthy", "broken", "missing"} {
			ctr := mod
			if want != "missing" {
				ctr = mod.WithNewFile("status.txt", want)
			}
			read, _ := call(ctx, t, ctr, "status")
			require.Equal(t, want, read)
		}
	})

	// The key of the function is the same whatever the lock of the workspace pins. The
	// function is answered with what it found under each lock, and not by its key.
	t.Run("the image that its workspace pins", func(ctx context.Context, t *testctx.T) {
		pinning := func(address string) *core.Container {
			ref, err := core.NewQuery(c).Container().From(address).ImageRef(ctx)
			require.NoError(t, err)
			_, digest, ok := strings.Cut(ref, "@")
			require.True(t, ok, ref)
			return mod.WithNewFile("dagger.lock", mustMarshalOCISHALock(t, digest))
		}
		runs := map[string]string{}
		for _, release := range []string{"3.19", "3.20", "3.19", "3.20"} {
			read, run := call(ctx, t, pinning("alpine:"+release), "release", "--image", "alpine:latest")
			require.True(t, strings.HasPrefix(read, release+"."), "%s under the lock of %s", read, release)
			if first, ok := runs[release]; ok {
				require.Equal(t, first, run, "a function that finds the lock it read is answered")
			}
			runs[release] = run
		}
		require.NotEqual(t, runs["3.19"], runs["3.20"])

		// A lock that pins nothing for the image finds neither of them: the function looks
		// the image up, and the lock pins what it found.
		_, run, after := callIn(ctx, t, mod, "release", "--image", "alpine:latest")
		require.NotContains(t, []string{runs["3.19"], runs["3.20"]}, run)
		lock, err := after.File("dagger.lock").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, lock, `"oci-sha",["docker.io/library/alpine:latest"]`)
		// That one answers where the lock has the pin, and where it still has none.
		for name, ctr := range map[string]*core.Container{"with the pin": after, "without it": mod} {
			_, again := call(ctx, t, ctr, "release", "--image", "alpine:latest")
			require.Equal(t, run, again, name)
		}
	})

	t.Run("the commit of its workspace", func(ctx context.Context, t *testctx.T) {
		ctr := mod
		for _, change := range []string{"first", "second"} {
			ctr = ctr.
				WithNewFile("change.txt", change).
				WithExec([]string{"git", "add", "."}).
				WithExec([]string{"git", "commit", "-m", change})
			want, err := ctr.WithExec([]string{"git", "rev-parse", "HEAD"}).Stdout(ctx)
			require.NoError(t, err)
			read, _ := call(ctx, t, ctr, "head")
			require.Equal(t, strings.TrimSpace(want), read)
		}
	})
}

// A function that reads a URL is answered in a later session while the file there is the
// one that it read: the contents and the time. One that found none runs in every session:
// nothing says why there was none. So does one that reads a URL which can hold a token.
func (ModuleSuite) TestFunctionsFollowAnHTTPFile(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	mod := worldModule(t, c)

	site := core.NewQuery(c).CacheVolume("site-" + rand.Text())
	origin, err := core.NewQuery(c).Container().
		From(busyboxImage).
		WithMountedCache("/srv", site).
		WithExposedPort(80).
		WithDefaultArgs([]string{"httpd", "-v", "-f", "-h", "/srv"}).
		AsService().
		Start(ctx)
	require.NoError(t, err)
	onSite := func(script string) string {
		t.Helper()
		out, err := core.NewQuery(c).Container().
			From(alpineImage).
			WithServiceBinding("origin", origin).
			WithMountedCache("/srv", site).
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"sh", "-ec", script}).
			Stdout(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}
	// The sessions of the test have no binding of the service, so they ask for it by
	// its address, as they would for one of the internet.
	url := "http://" + onSite("getent hosts origin | cut -d' ' -f1") + "/page.txt"
	publish := func(contents string, at int) {
		t.Helper()
		onSite(fmt.Sprintf("echo -n %s > /srv/next && touch -d @%d /srv/next && mv /srv/next /srv/page.txt", contents, at))
	}
	image, err := core.NewQuery(c).Container().From(alpineImage).ImageRef(ctx)
	require.NoError(t, err)
	callAt := func(url, want string) (run string) {
		t.Helper()
		out, err := mod.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"dagger", "call", "page", "--url", url, "--image", image}, core.ContainerWithExecOpts{DaggerInDaggerNewSession: true}).
			Stdout(ctx)
		require.NoError(t, err)
		read, run, ok := strings.Cut(strings.TrimSpace(out), " ")
		require.True(t, ok, out)
		require.Equal(t, want, read)
		return run
	}
	call := func(want string) string {
		t.Helper()
		return callAt(url, want)
	}

	publish("one", 1000000000)
	one := call("one@1000000000")
	require.Equal(t, one, call("one@1000000000"), "the file is as it was")
	publish("two", 1000000060)
	two := call("two@1000000060")
	require.NotEqual(t, one, two)
	require.Equal(t, two, call("two@1000000060"), "the file is as it was")
	publish("one", 1000000000)
	require.Equal(t, one, call("one@1000000000"), "the file is what the first run read")
	publish("one", 1000000120)
	later := call("one@1000000120")
	require.NotEqual(t, one, later, "the same contents have another time")
	require.Equal(t, later, call("one@1000000120"), "the file is as it was")

	onSite("rm /srv/page.txt")
	require.NotEqual(t, call("missing"), call("missing"), "nothing tells that the file is still missing")
	publish("one", 1000000000)
	require.Equal(t, one, call("one@1000000000"), "the file is what the first run read")

	require.NotEqual(t, callAt(url+"?token=1", "one@1000000000"), callAt(url+"?token=1", "one@1000000000"),
		"the origin is asked by the function alone")
}

// A function that reads a Git remote is answered in a later session as long as the
// remote says the same there, and so is a function that calls it. It runs when the
// remote says something else, and is answered again by its first run when the remote
// is back at what that one read.
func (ModuleSuite) TestFunctionsFollowAGitRemote(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)

	mod := goGitBase(t, c).
		WithNewFile("dagger.toml", "[modules.app]\nsource = \"./app\"\nmain = true\n").
		WithNewFile("world/dagger.json", `{"name":"world","engineVersion":"v1.0.0-beta.20","sdk":{"source":"go"},"source":"."}`).
		WithNewFile("world/main.go", `package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strings"

	"dagger/world/internal/dagger"
)

const nonce = "`+rand.Text()+`"

type World struct{}

// Releases are the tags of the remote that name a first version.
func (*World) Releases(ctx context.Context, url string) (string, error) {
	tags, err := dag.Git(url).Tags(ctx, dagger.GitRepositoryTagsOpts{Patterns: []string{"refs/tags/v1.*"}})
	return strings.Join(tags, ",") + " " + rand.Text(), err
}

// Kept is an object that keeps the workspace that it was made in.
type Kept struct {
	Workspace *dagger.Workspace // +private
	Run string // +private
}

func (*World) Keep(ctx context.Context) (*Kept, error) {
	var id string
	if err := dag.QueryBuilder().Select("currentWorkspace").Select("id").Bind(&id).Execute(ctx); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(id)
	if err != nil {
		return nil, err
	}
	kept := &Kept{Workspace: &dagger.Workspace{}, Run: rand.Text()}
	return kept, json.Unmarshal(encoded, kept.Workspace)
}

// Note is a file of the workspace that the object keeps, and which run made the object.
func (k *Kept) Note(ctx context.Context) (string, error) {
	note, err := k.Workspace.File("note.txt").Contents(ctx)
	return note + ":" + k.Run, err
}

// Pinned is the commit of a tag.
func (*World) Pinned(ctx context.Context, url string) (string, error) {
	commit, err := dag.Git(url).Tag("v1.0.0").Commit(ctx)
	return commit + " " + rand.Text(), err
}

// Tagged are the tags that a checkout of the main branch has.
func (*World) Tagged(ctx context.Context, url string) (string, error) {
	tags, err := dag.Git(url).Branch("main").Tree(dagger.GitRefTreeOpts{IncludeTags: true}).Glob(ctx, ".git/refs/tags/*")
	return strings.Join(tags, ",") + " " + rand.Text(), err
}

// Described are the tags that the .git of the workspace has.
func (*World) Described(ctx context.Context, ws *dagger.Workspace) (string, error) {
	tags, err := ws.Git().Directory().Glob(ctx, "refs/tags/*")
	return strings.Join(tags, ",") + " " + rand.Text(), err
}

// Noted is the object that a tag is, in a checkout of a ref.
func (*World) Noted(ctx context.Context, ref *dagger.GitRef) (string, error) {
	object, err := ref.Tree(dagger.GitRefTreeOpts{IncludeTags: true}).File(".git/refs/tags/noted").Contents(ctx)
	return strings.TrimSpace(object) + " " + rand.Text(), err
}

// Manifests are files of the commit of the workspace, in a checkout without .git.
func (*World) Manifests(ctx context.Context, ws *dagger.Workspace) (string, error) {
	files, err := ws.Git().Head().Tree(dagger.GitRefTreeOpts{DiscardGitDir: true}).Glob(ctx, "world/*.json")
	return strings.Join(files, ",") + " " + rand.Text(), err
}

// Version is the release that the commit of the workspace is.
func (*World) Version(ctx context.Context, ws *dagger.Workspace) (string, error) {
	release, err := ws.Git().Head().TargetCommit().ReleaseTag(ctx)
	if err != nil || release == nil {
		return "none " + rand.Text(), err
	}
	name, err := release.Name(ctx)
	return name + " " + rand.Text(), err
}
`).
		WithNewFile("app/dagger.json", `{"name":"app","engineVersion":"v1.0.0-beta.20","sdk":{"source":"go"},"source":".","dependencies":[{"name":"world","source":"../world"}]}`).
		WithNewFile("app/main.go", `package main

import (
	"context"
	"crypto/rand"
	"strings"

	"dagger/app/internal/dagger"
)

const nonce = "`+rand.Text()+`"

type App struct{}

// Releases are those that the function of another module finds.
func (*App) Releases(ctx context.Context, url string) (string, error) {
	releases, err := dag.World().Releases(ctx, url)
	return strings.ReplaceAll(releases, " ", ":") + " " + rand.Text(), err
}

// Pinned is the commit that the function of another module finds.
func (*App) Pinned(ctx context.Context, url string) (string, error) {
	commit, err := dag.World().Pinned(ctx, url)
	return strings.ReplaceAll(commit, " ", ":") + " " + rand.Text(), err
}

// Tagged are the tags that the function of another module finds.
func (*App) Tagged(ctx context.Context, url string) (string, error) {
	tags, err := dag.World().Tagged(ctx, url)
	return strings.ReplaceAll(tags, " ", ":") + " " + rand.Text(), err
}

// Described are the tags that the function of another module finds.
func (*App) Described(ctx context.Context, ws *dagger.Workspace) (string, error) {
	tags, err := dag.World().Described(ctx, ws)
	return strings.ReplaceAll(tags, " ", ":") + " " + rand.Text(), err
}

// Noted is the object that the function of another module finds.
func (*App) Noted(ctx context.Context, ref *dagger.GitRef) (string, error) {
	object, err := dag.World().Noted(ctx, ref)
	return strings.ReplaceAll(object, " ", ":") + " " + rand.Text(), err
}

// Manifests are the files that the function of another module finds.
func (*App) Manifests(ctx context.Context, ws *dagger.Workspace) (string, error) {
	files, err := dag.World().Manifests(ctx, ws)
	return strings.ReplaceAll(files, " ", ":") + " " + rand.Text(), err
}

// Version is the release that the function of another module finds, in the workspace
// that it is given.
func (*App) Version(ctx context.Context, ws *dagger.Workspace) (string, error) {
	version, err := dag.World().Version(ctx, ws)
	return strings.ReplaceAll(version, " ", ":") + " " + rand.Text(), err
}
`)

	const daemonPort = 9418
	daemon := core.NewQuery(c).Container().
		From(alpineImage).
		WithExec([]string{"apk", "add", "git", "git-daemon"}).
		WithDirectory("/root/srv", makeGitDir(c, mod.Directory(".").WithoutDirectory(".git"), "main")).
		WithExec([]string{"cp", "-r", "/root/srv/repo.git", "/root/srv/tagged.git"}).
		WithExec([]string{"cp", "-r", "/root/srv/repo.git", "/root/srv/noted.git"}).
		WithExposedPort(daemonPort).
		WithDefaultArgs([]string{"sh", "-c", "git daemon --verbose --export-all --enable=receive-pack --base-path=/root/srv"}).
		AsService()
	daemon, err := daemon.Start(ctx)
	require.NoError(t, err)

	client := goGitBase(t, c).WithServiceBinding("origin", daemon)
	run := func(ctx context.Context, t *testctx.T, script string) string {
		t.Helper()
		out, err := client.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec([]string{"sh", "-ec", script}).
			Stdout(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}
	// The sessions of the test have no binding of the service, so they ask for it by
	// its address, as they would for a remote of the internet.
	address := run(ctx, t, "getent hosts origin | cut -d' ' -f1")
	url := fmt.Sprintf("git://%s:%d/repo.git", address, daemonPort)
	// push pushes the refspecs from a clone whose HEAD is a commit of its own.
	pushTo := func(ctx context.Context, t *testctx.T, url, refspecs string) {
		t.Helper()
		run(ctx, t, "git clone -q "+url+" /repo && cd /repo && git commit -q --allow-empty -m "+rand.Text()+
			" && git push -q origin "+refspecs)
	}
	push := func(ctx context.Context, t *testctx.T, refspecs string) {
		t.Helper()
		pushTo(ctx, t, url, refspecs)
	}
	push(ctx, t, "HEAD:refs/tags/v1.0.0")

	// call calls the function in a session of its own. It returns what the remote said,
	// and which runs of the two functions said it.
	call := func(ctx context.Context, t *testctx.T, ctr *core.Container, args ...string) (_ *core.Container, read, inner, outer string) {
		t.Helper()
		ctr = ctr.
			WithEnvVariable("CACHEBUSTER", rand.Text()).
			WithExec(append([]string{"dagger", "call"}, args...), core.ContainerWithExecOpts{DaggerInDaggerNewSession: true})
		out, err := ctr.Stdout(ctx)
		require.NoError(t, err)
		found, outer, ok := strings.Cut(strings.TrimSpace(out), " ")
		require.True(t, ok, out)
		read, inner, ok = strings.Cut(found, ":")
		require.True(t, ok, out)
		return ctr, read, inner, outer
	}

	t.Run("its tags", func(ctx context.Context, t *testctx.T) {
		_, read, inner, outer := call(ctx, t, mod, "releases", "--url", url)
		require.Equal(t, "v1.0.0", read)
		same := func(why string) {
			t.Helper()
			_, again, innerAgain, outerAgain := call(ctx, t, mod, "releases", "--url", url)
			require.Equal(t, read, again, why)
			require.Equal(t, inner, innerAgain, why)
			require.Equal(t, outer, outerAgain, why)
		}
		same("the remote is as it was")
		push(ctx, t, "HEAD:refs/heads/other HEAD:refs/tags/nightly")
		same("the remote has another tag, which the function did not ask for")

		push(ctx, t, "HEAD:refs/tags/v1.1.0")
		_, changed, innerChanged, outerChanged := call(ctx, t, mod, "releases", "--url", url)
		require.Equal(t, "v1.0.0,v1.1.0", changed)
		require.NotEqual(t, inner, innerChanged)
		require.NotEqual(t, outer, outerChanged)

		push(ctx, t, ":refs/tags/v1.1.0")
		same("the remote is back at what the first run read")
	})

	t.Run("a checkout with its tags", func(ctx context.Context, t *testctx.T) {
		// a repository whose tags no other test changes
		url := strings.TrimSuffix(url, "repo.git") + "tagged.git"
		// The lookup of the branch pins its commit, and a function of a session that finds no
		// pin runs.
		mod, _, _, _ := call(ctx, t, mod, "tagged", "--url", url)
		_, read, inner, outer := call(ctx, t, mod, "tagged", "--url", url)
		require.Empty(t, read)
		same := func(why string) {
			t.Helper()
			_, again, innerAgain, outerAgain := call(ctx, t, mod, "tagged", "--url", url)
			require.Equal(t, read, again, why)
			require.Equal(t, inner, innerAgain, why)
			require.Equal(t, outer, outerAgain, why)
		}
		same("the remote is as it was")
		pushTo(ctx, t, url, "HEAD:refs/heads/other")
		same("the remote has another branch, which the checkout doesn't")

		pushTo(ctx, t, url, "origin/main:refs/tags/v1.0.0")
		_, changed, innerChanged, outerChanged := call(ctx, t, mod, "tagged", "--url", url)
		require.Contains(t, changed, "v1.0.0")
		require.NotEqual(t, inner, innerChanged)
		require.NotEqual(t, outer, outerChanged)

		pushTo(ctx, t, url, ":refs/tags/v1.0.0")
		same("the remote is back at what the first run read")
	})

	// One tag, at one commit, can say something else later. A checkout has the tag as the
	// remote has it, also where the cache has a checkout with each of the others.
	t.Run("a tag that says something else", func(ctx context.Context, t *testctx.T) {
		// a repository whose tags no other test changes
		url := strings.TrimSuffix(url, "repo.git") + "noted.git"
		note := func(message string) {
			t.Helper()
			run(ctx, t, "git clone -q "+url+" /repo && cd /repo && GIT_COMMITTER_DATE=2020-01-01T00:00:00Z git tag -f -a noted -m "+message+
				" origin/main && git push -q -f origin refs/tags/noted")
		}
		type found struct{ read, inner, outer string }
		of := func(args ...string) (f found) {
			t.Helper()
			_, f.read, f.inner, f.outer = call(ctx, t, mod, args...)
			return f
		}
		described := []string{"-W", url + "@main", "described"}
		noted := []string{"noted", "--ref", url + "#" + run(ctx, t, "git ls-remote "+url+" refs/heads/main | cut -f1")}

		none := of(described...)
		require.Empty(t, none.read)
		require.Equal(t, none, of(described...), "the remote is as it was")

		note("one")
		one, objectOne := of(described...), of(noted...)
		require.Contains(t, one.read, "noted")
		require.Equal(t, one, of(described...), "the remote is as it was")
		require.Equal(t, objectOne, of(noted...), "the remote is as it was")
		pushTo(ctx, t, url, "origin/main:refs/heads/same")
		require.Equal(t, one, of(described...), "the remote has another branch, which the checkout doesn't")

		note("two")
		two, objectTwo := of(described...), of(noted...)
		require.Equal(t, one.read, two.read, "the tag has its name still")
		require.NotEqual(t, one.inner, two.inner, "the .git has another object")
		require.NotEqual(t, one.outer, two.outer)
		require.NotEqual(t, objectOne.read, objectTwo.read)

		note("one")
		require.Equal(t, one, of(described...), "the remote is back at what an earlier run read")
		require.Equal(t, objectOne, of(noted...), "the remote is back at what an earlier run read")
		note("two")
		require.Equal(t, two, of(described...), "the remote is back at what an earlier run read")
		require.Equal(t, objectTwo, of(noted...), "the remote is back at what an earlier run read")

		pushTo(ctx, t, url, ":refs/tags/noted")
		require.Equal(t, none, of(described...), "the remote is back at what the first run read")

		// A checkout without .git is that of the commit, whichever branch has it.
		manifests := of("-W", url+"@main", "manifests")
		require.Equal(t, "world/dagger.json", manifests.read)
		require.Equal(t, manifests, of("-W", url+"@same", "manifests"))
	})

	// The first lookup of a tag pins its commit in the lock of the workspace, so the
	// function of a session that finds no pin runs, and a later one compares the pin.
	t.Run("the commit that the workspace pins", func(ctx context.Context, t *testctx.T) {
		_, first, _, _ := call(ctx, t, mod, "pinned", "--url", url)
		pinned, commit, inner, outer := call(ctx, t, mod, "pinned", "--url", url)
		require.Equal(t, first, commit)

		push(ctx, t, "+HEAD:refs/tags/v1.0.0")
		_, again, innerAgain, outerAgain := call(ctx, t, pinned, "pinned", "--url", url)
		require.Equal(t, commit, again, "the workspace keeps the commit it pinned")
		require.Equal(t, inner, innerAgain)
		require.Equal(t, outer, outerAgain)

		unpinned, moved, _, _ := call(ctx, t, mod, "pinned", "--url", url)
		require.NotEqual(t, commit, moved, "a workspace with no pin finds the commit that the tag is at")
		lock, err := unpinned.File("dagger.lock").Contents(ctx)
		require.NoError(t, err)
		require.Contains(t, lock, moved, "the session that found no pin recorded one")
	})

	// A function of a module at a commit of its own is called in two workspaces, and has one
	// key in both.
	t.Run("the workspace that the object it returns keeps", func(ctx context.Context, t *testctx.T) {
		run(ctx, t, "git clone -q "+url+` /repo && cd /repo && for note in one two; do
				echo -n $note > note.txt && git add . && git commit -q -m $note && git push -q origin HEAD:refs/heads/note-$note
			done`)
		module := url + "/world@" + run(ctx, t, "git ls-remote "+url+" refs/heads/main | cut -f1")
		runs := map[string]bool{}
		for _, note := range []string{"one", "two", "one", "two"} {
			out, err := client.
				WithEnvVariable("CACHEBUSTER", rand.Text()).
				WithExec([]string{"dagger", "call", "-m", module, "-W", url + "@note-" + note, "keep", "note"}, core.ContainerWithExecOpts{DaggerInDaggerNewSession: true}).
				Stdout(ctx)
			require.NoError(t, err)
			read, run, ok := strings.Cut(strings.TrimSpace(out), ":")
			require.True(t, ok, out)
			require.Equal(t, note, read, "the object keeps the workspace of the call that it is given to")
			runs[run] = true
		}
		require.Len(t, runs, 1, "the function reads nothing of the workspace")
	})

	// A function called on a branch finds the release that the branch's commit is, which
	// the commit doesn't say: it can be given its tag later.
	t.Run("the release that a workspace of the remote is at", func(ctx context.Context, t *testctx.T) {
		version := func(want string) (inner, outer string) {
			t.Helper()
			_, read, inner, outer := call(ctx, t, mod, "-W", url+"@main", "version")
			require.Equal(t, want, read)
			return inner, outer
		}
		inner, outer := version("none")
		same := func(want, wantInner, wantOuter, why string) {
			t.Helper()
			gotInner, gotOuter := version(want)
			require.Equal(t, wantInner, gotInner, why)
			require.Equal(t, wantOuter, gotOuter, why)
		}
		same("none", inner, outer, "the commit has no tag still")

		push(ctx, t, "origin/main:refs/tags/v3.0.0")
		innerReleased, outerReleased := version("refs/tags/v3.0.0")
		require.NotEqual(t, inner, innerReleased)
		require.NotEqual(t, outer, outerReleased)
		same("refs/tags/v3.0.0", innerReleased, outerReleased, "the commit has its tag still")

		push(ctx, t, "HEAD:refs/heads/main")
		same("none", inner, outer, "the branch is at another commit with no tag")
	})
}

// A check of a module that two workspaces have runs in each, with the files of
// that one, whether the two are asked for together or one after the other.
func (ChecksSuite) TestCheckOfTwoWorkspaces(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	mod := worldModule(t, c)
	workspace := func(status string) string {
		id, err := mod.WithNewFile("status.txt", status).Directory("/work").AsWorkspace().ID(ctx)
		require.NoError(t, err)
		return fmt.Sprintf(`node(id: %q) { ... on Workspace { artifacts { filterTypes(types: ["Check"]) { asChecks { sync { error { message } } } } } } }`, id)
	}
	healthy, broken := workspace("healthy"), workspace("broken")

	type outcome struct {
		Artifacts struct {
			FilterTypes struct {
				AsChecks []struct {
					Sync struct {
						Error *struct{ Message string }
					}
				}
			}
		}
	}
	requireOutcome := func(t *testctx.T, got outcome, want string) {
		t.Helper()
		require.Len(t, got.Artifacts.FilterTypes.AsChecks, 1)
		failure := got.Artifacts.FilterTypes.AsChecks[0].Sync.Error
		if want == "" {
			require.Nil(t, failure)
			return
		}
		require.NotNil(t, failure)
		require.Contains(t, failure.Message, want)
	}

	for range 2 {
		got, err := testutil.QueryWithClient[struct{ Healthy, Broken outcome }](c, t, "{ healthy: "+healthy+" broken: "+broken+" }", nil)
		require.NoError(t, err)
		requireOutcome(t, got.Healthy, "")
		requireOutcome(t, got.Broken, "the status is broken")
	}
	for _, one := range []struct{ query, want string }{{broken, "the status is broken"}, {healthy, ""}, {broken, "the status is broken"}} {
		got, err := testutil.QueryWithClient[struct{ Node outcome }](c, t, "{ "+one.query+" }", nil)
		require.NoError(t, err)
		requireOutcome(t, got.Node, one.want)
	}
}
