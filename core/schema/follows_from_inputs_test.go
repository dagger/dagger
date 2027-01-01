package schema

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/stretchr/testify/require"
)

// followsTestEngine is one cache with core's whole schema, as an engine has
// it.
type followsTestEngine struct {
	t   *testing.T
	ctx context.Context
	srv *dagql.Server
}

func newFollowsTestEngine(t *testing.T, salt []byte, session string) *followsTestEngine {
	t.Helper()
	e := newTransferTestEngine(t, salt)
	return &followsTestEngine{t: t, ctx: e.session(t, session), srv: e.dag}
}

func followsArg(name string, value dagql.Input) dagql.NamedInput {
	return dagql.NamedInput{Name: name, Value: value}
}

func (e *followsTestEngine) dir(from dagql.AnyObjectResult, field string, args ...dagql.NamedInput) dagql.ObjectResult[*core.Directory] {
	e.t.Helper()
	var out dagql.ObjectResult[*core.Directory]
	require.NoError(e.t, e.srv.Select(e.ctx, from, &out, dagql.Selector{Field: field, Args: args}), field)
	return out
}

func (e *followsTestEngine) file(from dagql.AnyObjectResult, field string, args ...dagql.NamedInput) dagql.ObjectResult[*core.File] {
	e.t.Helper()
	var out dagql.ObjectResult[*core.File]
	require.NoError(e.t, e.srv.Select(e.ctx, from, &out, dagql.Selector{Field: field, Args: args}), field)
	return out
}

func (e *followsTestEngine) changeset(from dagql.AnyObjectResult, field string, args ...dagql.NamedInput) dagql.ObjectResult[*core.Changeset] {
	e.t.Helper()
	var out dagql.ObjectResult[*core.Changeset]
	require.NoError(e.t, e.srv.Select(e.ctx, from, &out, dagql.Selector{Field: field, Args: args}), field)
	return out
}

// value is the field's scalar or list result, encoded.
func (e *followsTestEngine) value(from dagql.AnyObjectResult, field string, args ...dagql.NamedInput) string {
	e.t.Helper()
	var out dagql.AnyResult
	require.NoError(e.t, e.srv.Select(e.ctx, from, &out, dagql.Selector{Field: field, Args: args}), field)
	raw, err := json.Marshal(out.Unwrap())
	require.NoError(e.t, err)
	return string(raw)
}

// digest is the content digest core gives a directory or file.
func (e *followsTestEngine) digest(res dagql.AnyObjectResult) string {
	e.t.Helper()
	var out dagql.String
	require.NoError(e.t, e.srv.Select(e.ctx, res, &out, dagql.Selector{Field: "digest"}))
	return out.String()
}

func (e *followsTestEngine) ctr(from dagql.AnyObjectResult, field string, args ...dagql.NamedInput) dagql.ObjectResult[*core.Container] {
	e.t.Helper()
	var out dagql.ObjectResult[*core.Container]
	require.NoError(e.t, e.srv.Select(e.ctx, from, &out, dagql.Selector{Field: field, Args: args}), field)
	return out
}

// ctrState is what core gives a container: its rootfs's content digest, and
// its configuration as its own fields read it.
func (e *followsTestEngine) ctrState(c dagql.ObjectResult[*core.Container]) string {
	e.t.Helper()
	state := e.digest(e.dir(c, "rootfs"))
	for _, field := range []string{"entrypoint", "defaultArgs", "user", "workdir", "envVariables", "labels", "exposedPorts", "mounts"} {
		state += " " + field + "=" + e.value(c, field)
	}
	return state
}

func followsID[T dagql.Typed](t *testing.T, res dagql.ObjectResult[T]) dagql.ID[T] {
	t.Helper()
	id, err := res.ID()
	require.NoError(t, err)
	return dagql.NewID[T](id)
}

// followsResults runs every Directory, File, Changeset and Container field core
// declares to follow from its inputs (dagql.FieldSpec.FollowsFromInputs) on
// e, over inputs it makes itself, and returns what core's content digest
// gives for each result, or the result itself for a scalar. File.withReplaced
// declares it and isn't run: it finds its matches with ripgrep, which the unit
// test's container doesn't have.
func followsResults(t *testing.T, e *followsTestEngine) map[string]string {
	t.Helper()
	root := e.srv.Root()
	out := map[string]string{}
	scratch := e.dir(root, "directory")
	out["Query.directory"] = e.digest(scratch)
	base := e.dir(scratch, "withNewFile", followsArg("path", dagql.NewString("a.txt")), followsArg("contents", dagql.NewString("A")))
	base = e.dir(base, "withNewDirectory", followsArg("path", dagql.NewString("d")))
	base = e.dir(base, "withNewFile", followsArg("path", dagql.NewString("d/b.txt")), followsArg("contents", dagql.NewString("B")))
	// Enough paths that a field walking a map of them would write them in
	// another order on the second engine with no real chance of a match.
	var many []dagql.NamedInput
	for i := range 64 {
		many = append(many, followsArg("path", dagql.NewString(fmt.Sprintf("m/%d/f%02d.txt", i%8, i))))
	}
	for i, path := range many {
		base = e.dir(base, "withNewFile", path, followsArg("contents", dagql.NewString(fmt.Sprint(i))))
	}
	out["Directory.withNewFile, withNewDirectory"] = e.digest(base)
	a := e.file(base, "file", followsArg("path", dagql.NewString("a.txt")))
	out["Directory.file"] = e.digest(a)
	out["Directory.directory"] = e.digest(e.dir(base, "directory", followsArg("path", dagql.NewString("d"))))
	out["Directory.withDirectory"] = e.digest(e.dir(scratch, "withDirectory", followsArg("path", dagql.NewString("x")), followsArg("source", followsID(t, base))))
	out["Directory.withFile"] = e.digest(e.dir(scratch, "withFile", followsArg("path", dagql.NewString("f.txt")), followsArg("source", followsID(t, a))))
	out["Directory.withFiles"] = e.digest(e.dir(scratch, "withFiles", followsArg("path", dagql.NewString("p")), followsArg("sources", dagql.ArrayInput[dagql.ID[*core.File]]{followsID(t, a)})))
	out["Directory.withoutDirectory"] = e.digest(e.dir(base, "withoutDirectory", followsArg("path", dagql.NewString("d"))))
	out["Directory.withoutFile"] = e.digest(e.dir(base, "withoutFile", followsArg("path", dagql.NewString("a.txt"))))
	out["Directory.withoutFiles"] = e.digest(e.dir(base, "withoutFiles", followsArg("paths", dagql.ArrayInput[dagql.String]{dagql.NewString("a.txt")})))
	out["Directory.withSymlink"] = e.digest(e.dir(base, "withSymlink", followsArg("target", dagql.NewString("a.txt")), followsArg("linkName", dagql.NewString("l"))))
	out["Directory.withTimestamps"] = e.digest(e.dir(base, "withTimestamps", followsArg("timestamp", dagql.Int(1))))
	out["Directory.filter"] = e.digest(e.dir(base, "filter", followsArg("include", dagql.ArrayInput[dagql.String]{dagql.NewString("*.txt")})))
	smaller := e.dir(base, "withoutFile", followsArg("path", dagql.NewString("a.txt")))
	out["Directory.diff"] = e.digest(e.dir(base, "diff", followsArg("other", followsID(t, smaller))))
	changes := e.changeset(base, "changes", followsArg("from", followsID(t, smaller)))
	out["Directory.changes, withChanges"] = e.digest(e.dir(smaller, "withChanges", followsArg("changes", followsID(t, changes))))
	out["Changeset.filter, Directory.withChanges"] = e.digest(e.dir(smaller, "withChanges", followsArg("changes", followsID(t, e.changeset(changes, "filter", followsArg("include", dagql.ArrayInput[dagql.String]{dagql.NewString("*.txt")}))))))
	out["Directory.withPlatform"] = e.digest(e.dir(base, "withPlatform", followsArg("platform", core.Platform{OS: "linux", Architecture: "arm64"})))
	out["Directory.withPatch"] = e.digest(e.dir(base, "withPatch", followsArg("patch", dagql.NewString("--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-A\n\\ No newline at end of file\n+C\n\\ No newline at end of file\n"))))
	out["Directory.entries"] = e.value(base, "entries")
	out["Directory.glob"] = e.value(base, "glob", followsArg("pattern", dagql.NewString("**")))
	out["Directory.digest"] = e.digest(base)
	out["Directory.name"] = e.value(base, "name")
	configured := e.dir(e.dir(base, "withNewFile", followsArg("path", dagql.NewString("dagger.toml")), followsArg("contents", dagql.NewString(""))),
		"withNewFile", followsArg("path", dagql.NewString("d/dagger.lock")), followsArg("contents", dagql.NewString("")))
	var ws dagql.ObjectResult[*core.Workspace]
	require.NoError(t, e.srv.Select(e.ctx, configured, &ws, dagql.Selector{Field: "asWorkspace", Args: []dagql.NamedInput{followsArg("cwd", dagql.NewString("d"))}}))
	require.Equal(t, "dagger.toml", ws.Self().ConfigFile)
	require.Equal(t, "d/dagger.lock", ws.Self().LockFile)
	out["Directory.asWorkspace"] = strings.Join([]string{ws.Self().Address, ws.Self().Cwd, ws.Self().ConfigFile, ws.Self().LockFile}, " ")
	made := e.file(root, "file", followsArg("name", dagql.NewString("q.txt")), followsArg("contents", dagql.NewString("Q")))
	out["Query.file"] = e.digest(made)
	out["Query.blob"] = e.digest(e.file(root, "blob", followsArg("name", dagql.NewString("q.bin")), followsArg("contents", dagql.Bytes("Q"))))
	out["File.contents"] = e.value(a, "contents")
	out["File.digest"] = e.digest(a)
	out["File.name"] = e.value(a, "name")
	out["File.size"] = e.value(a, "size")
	out["File.stat"] = e.value(a, "stat")
	out["File.withName"] = e.digest(e.file(a, "withName", followsArg("name", dagql.NewString("renamed.txt"))))
	out["File.withTimestamps"] = e.digest(e.file(a, "withTimestamps", followsArg("timestamp", dagql.Int(1))))

	str := dagql.NewString
	strs := func(v ...string) dagql.ArrayInput[dagql.String] {
		return dagql.ArrayInput[dagql.String](dagql.NewStringArray(v...))
	}
	c := e.ctr(root, "container")
	out["Query.container"] = e.ctrState(c)
	c = e.ctr(c, "withNewFile", followsArg("path", str("/n.txt")), followsArg("contents", str("N")))
	out["Container.withNewFile"] = e.ctrState(c)
	out["Container.withDirectory"] = e.ctrState(e.ctr(c, "withDirectory", followsArg("path", str("/d")), followsArg("source", followsID(t, base))))
	out["Container.withFile"] = e.ctrState(e.ctr(c, "withFile", followsArg("path", str("/f.txt")), followsArg("source", followsID(t, a))))
	out["Container.withFiles"] = e.ctrState(e.ctr(c, "withFiles", followsArg("path", str("/p")), followsArg("sources", dagql.ArrayInput[dagql.ID[*core.File]]{followsID(t, a)})))
	out["Container.withoutFile"] = e.ctrState(e.ctr(c, "withoutFile", followsArg("path", str("/n.txt"))))
	out["Container.withoutFiles"] = e.ctrState(e.ctr(c, "withoutFiles", followsArg("paths", strs("/n.txt"))))
	withD := e.ctr(c, "withDirectory", followsArg("path", str("/d")), followsArg("source", followsID(t, base)))
	out["Container.withoutDirectory"] = e.ctrState(e.ctr(withD, "withoutDirectory", followsArg("path", str("/d"))))
	out["Container.withSymlink"] = e.ctrState(e.ctr(c, "withSymlink", followsArg("target", str("/n.txt")), followsArg("linkName", str("/l"))))
	out["Container.withEnvVariable"] = e.ctrState(e.ctr(c, "withEnvVariable", followsArg("name", str("E")), followsArg("value", str("v"))))
	withE := e.ctr(c, "withEnvVariable", followsArg("name", str("E")), followsArg("value", str("v")))
	out["Container.withoutEnvVariable"] = e.ctrState(e.ctr(withE, "withoutEnvVariable", followsArg("name", str("E"))))
	out["Container.withWorkdir"] = e.ctrState(e.ctr(c, "withWorkdir", followsArg("path", str("/w"))))
	out["Container.withoutWorkdir"] = e.ctrState(e.ctr(c, "withoutWorkdir"))
	mounted := e.ctr(c, "withMountedDirectory", followsArg("path", str("/m")), followsArg("source", followsID(t, base)))
	out["Container.withMountedDirectory"] = e.ctrState(mounted) + " /m=" + e.digest(e.dir(mounted, "directory", followsArg("path", str("/m"))))
	mountedFile := e.ctr(c, "withMountedFile", followsArg("path", str("/mf.txt")), followsArg("source", followsID(t, a)))
	out["Container.withMountedFile"] = e.ctrState(mountedFile) + " /mf.txt=" + e.digest(e.file(mountedFile, "file", followsArg("path", str("/mf.txt"))))
	mountedFiles := e.ctr(c, "withMountedFiles", followsArg("path", str("/mfs")), followsArg("sources", dagql.ArrayInput[dagql.ID[*core.File]]{followsID(t, a)}))
	out["Container.withMountedFiles"] = e.ctrState(mountedFiles)
	var volume dagql.ObjectResult[*core.CacheVolume]
	require.NoError(t, e.srv.Select(e.ctx, root, &volume, dagql.Selector{Field: "cacheVolume", Args: []dagql.NamedInput{followsArg("key", str("follows"))}}))
	out["Container.withMountedCache"] = e.ctrState(e.ctr(c, "withMountedCache", followsArg("path", str("/cache")), followsArg("cache", followsID(t, volume))))
	out["Container.withMountedTemp"] = e.ctrState(e.ctr(c, "withMountedTemp", followsArg("path", str("/t"))))
	out["Container.withoutMount"] = e.ctrState(e.ctr(mounted, "withoutMount", followsArg("path", str("/m"))))
	secret := e.secret(root)
	out["Container.withMountedSecret"] = e.ctrState(e.ctr(c, "withMountedSecret", followsArg("path", str("/s")), followsArg("source", followsID(t, secret))))
	out["Container.withSecretVariable"] = e.ctrState(e.ctr(c, "withSecretVariable", followsArg("name", str("S")), followsArg("secret", followsID(t, secret))))
	withS := e.ctr(c, "withSecretVariable", followsArg("name", str("S")), followsArg("secret", followsID(t, secret)))
	out["Container.withoutSecretVariable"] = e.ctrState(e.ctr(withS, "withoutSecretVariable", followsArg("name", str("S"))))
	out["Container.withEntrypoint"] = e.ctrState(e.ctr(c, "withEntrypoint", followsArg("args", strs("/bin/e"))))
	withEP := e.ctr(c, "withEntrypoint", followsArg("args", strs("/bin/e")))
	out["Container.withoutEntrypoint"] = e.ctrState(e.ctr(withEP, "withoutEntrypoint"))
	out["Container.withDefaultArgs"] = e.ctrState(e.ctr(c, "withDefaultArgs", followsArg("args", strs("x"))))
	withDA := e.ctr(c, "withDefaultArgs", followsArg("args", strs("x")))
	out["Container.withoutDefaultArgs"] = e.ctrState(e.ctr(withDA, "withoutDefaultArgs"))
	out["Container.withLabel"] = e.ctrState(e.ctr(c, "withLabel", followsArg("name", str("l")), followsArg("value", str("v"))))
	withL := e.ctr(c, "withLabel", followsArg("name", str("l")), followsArg("value", str("v")))
	out["Container.withoutLabel"] = e.ctrState(e.ctr(withL, "withoutLabel", followsArg("name", str("l"))))
	out["Container.withUser"] = e.ctrState(e.ctr(c, "withUser", followsArg("name", str("u"))))
	out["Container.withoutUser"] = e.ctrState(e.ctr(e.ctr(c, "withUser", followsArg("name", str("u"))), "withoutUser"))
	out["Container.withExposedPort"] = e.ctrState(e.ctr(c, "withExposedPort", followsArg("port", dagql.NewInt(80))))
	out["Container.withoutExposedPort"] = e.ctrState(e.ctr(e.ctr(c, "withExposedPort", followsArg("port", dagql.NewInt(80))), "withoutExposedPort", followsArg("port", dagql.NewInt(80))))
	out["Container.withAnnotation"] = e.ctrState(e.ctr(c, "withAnnotation", followsArg("name", str("a")), followsArg("value", str("v"))))
	out["Container.withoutAnnotation"] = e.ctrState(e.ctr(e.ctr(c, "withAnnotation", followsArg("name", str("a")), followsArg("value", str("v"))), "withoutAnnotation", followsArg("name", str("a"))))
	out["Container.withRootfs"] = e.ctrState(e.ctr(c, "withRootfs", followsArg("directory", followsID(t, base))))
	// A directory below its snapshot's root is copied.
	out["Container.withRootfs of a subdirectory"] = e.ctrState(e.ctr(c, "withRootfs", followsArg("directory", followsID(t, e.dir(base, "directory", followsArg("path", str("d")))))))
	service := e.service(root)
	out["Container.withServiceBinding"] = e.ctrState(e.ctr(c, "withServiceBinding", followsArg("alias", str("svc")), followsArg("service", followsID(t, service))))
	out["Directory.withPatchFile"] = e.digest(e.dir(base, "withPatchFile", followsArg("patch", followsID(t, e.file(root, "file", followsArg("name", str("a.patch")), followsArg("contents", str("--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-A\n\\ No newline at end of file\n+C\n\\ No newline at end of file\n")))))))
	out["Directory.chown"] = e.digest(e.dir(base, "chown", followsArg("path", str("/")), followsArg("owner", str("1000:1000"))))
	out["File.chown"] = e.digest(e.file(a, "chown", followsArg("owner", str("1000:1000"))))
	object := e.file(root, "file", followsArg("name", str("o.json")), followsArg("contents", str(`{"b":1,"a":[2]}`)))
	out["File.asJson"] = e.value(object, "asJson")
	withH := e.ctr(c, "withDockerHealthcheck", followsArg("args", strs("true")))
	out["Container.withDockerHealthcheck"] = e.value(withH, "dockerHealthcheck")
	withoutH := e.ctr(withH, "withoutDockerHealthcheck")
	var none dagql.AnyResult
	require.NoError(t, e.srv.Select(e.ctx, withoutH, &none, dagql.Selector{Field: "dockerHealthcheck"}))
	require.Nil(t, none)
	out["Container.withoutDockerHealthcheck"] = e.ctrState(withoutH)
	// Not "sh", which shell answers where no command is set.
	out["Container.withShell"] = e.value(e.ctr(c, "withShell", followsArg("interactive", strs("bash"))), "shell")
	out["Container.withDefaultTerminalCmd"] = e.value(e.ctr(c, "withDefaultTerminalCmd", followsArg("args", strs("bash"))), "shell")
	out["Container.directory"] = e.digest(e.dir(withD, "directory", followsArg("path", str("/d"))))
	out["Container.file"] = e.digest(e.file(c, "file", followsArg("path", str("/n.txt"))))
	out["Container.rootfs"] = e.digest(e.dir(c, "rootfs"))
	return out
}

func (e *followsTestEngine) secret(root dagql.AnyObjectResult) dagql.ObjectResult[*core.Secret] {
	e.t.Helper()
	var out dagql.ObjectResult[*core.Secret]
	require.NoError(e.t, e.srv.Select(e.ctx, root, &out, dagql.Selector{Field: "setSecret", Args: []dagql.NamedInput{followsArg("name", dagql.NewString("s")), followsArg("plaintext", dagql.NewString("p"))}}))
	return out
}

func (e *followsTestEngine) service(root dagql.AnyObjectResult) dagql.ObjectResult[*core.Service] {
	e.t.Helper()
	var out dagql.ObjectResult[*core.Service]
	require.NoError(e.t, e.srv.Select(e.ctx, root, &out, dagql.Selector{Field: "container"}, dagql.Selector{Field: "asService", Args: []dagql.NamedInput{followsArg("args", dagql.ArrayInput[dagql.String](dagql.NewStringArray("true")))}}))
	return out
}

// A field that declares its result follows from its inputs meets the bar
// dagql.FieldSpec.FollowsFromInputs states: two runs of it over the same
// inputs give the same content digest. Every field core declares is run on
// two caches, a second or more apart, so any
// time a step writes would differ between them, and what core's content
// digest gives is compared. Some of them mount snapshots, as a diff does,
// which takes CAP_SYS_ADMIN, so it runs privileged, in test-split's testEbpf.
func TestDeclaredFieldsFollowFromTheirInputs(t *testing.T) {
	if err := gitMountNamespaces(); err != nil {
		t.Skipf("a diff mounts snapshots, which takes CAP_SYS_ADMIN; testEbpf runs this privileged: %v", err)
	}
	salt := transferTestSalt(t)
	first := followsResults(t, newFollowsTestEngine(t, salt, "follows-a"))
	time.Sleep(1100 * time.Millisecond)
	second := followsResults(t, newFollowsTestEngine(t, salt, "follows-b"))
	for name, value := range first {
		require.Equal(t, value, second[name], name)
	}
	require.Len(t, second, len(first))
}

// The fields that place a value without running a process, and read from
// outside the engine only content a hash in their key addresses, say so in
// every call core makes of them. So do the fields that read an exec's output,
// which their container's value holds, the fields that name a handle and the
// labels of a planned check or generator. Mounting a cache volume follows from its
// inputs, but a process run over that mount reads the volume's contents,
// which no call holds, so it doesn't. Inheriting a system variable only names
// it; the process that reads the engine's value doesn't follow either. A git
// tree's call says so unless it keeps .git with tags in it
// (TestGitTreeFollowsFromItsInputsUnlessItKeepsTags).
func TestFieldsThatFollowFromInputsDeclareIt(t *testing.T) {
	e := newFollowsTestEngine(t, transferTestSalt(t), "follows-declared")
	for _, tc := range []struct {
		typ, field string
		follows    bool
	}{
		{"Container", "from", true},
		{"Directory", "withPlatform", true},
		{"Container", "withMountedCache", true},
		{"Container", "__withSystemEnvVariable", true},
		{"GitRepository", "__sparseFiles", true},
		{"GitRef", "__sparseWorkspaceLists", true},
		{"GitRef", "__sparseWorkspaceTree", true},
		{"Query", "__httpFile", true},
		{"Query", "cacheVolume", true},
		{"Query", "_httpState", true},
		{"Query", "_remoteGitMirror", true},
		{"Query", "__gitRepository", true},
		{"GitRepository", "__resolvedRef", true},
		{"Directory", "asWorkspace", true},
		// Looks a ref up by name, or HEAD, in the checkout of the client that asks.
		{"GitRef", "asWorkspace", false},
		{"GitRepository", "asWorkspace", false},
		// Read out of the refs that the remote has when a session lists them.
		{"GitRepository", "head", false},
		{"GitRepository", "ref", false},
		{"GitRepository", "latest", false},
		{"GitRepository", "branches", false},
		{"GitRepository", "tags", false},
		{"Query", "_clientFilesyncMirror", true},
		{"Container", "stdout", true},
		{"Container", "stderr", true},
		{"Container", "combinedOutput", true},
		{"Container", "exitCode", true},
		{"Check", "__withAddress", true},
		{"Generator", "__withWorkspace", true},
		// Cheap steps an exec is commonly built over: an engine that names its
		// own run of one misses every exec cached over another engine's.
		{"Container", "withMountedVolume", true},
		{"Container", "withUnixSocket", true},
		{"Container", "withServiceEndpointVariable", true},
		{"Container", "import", true},
		{"Container", "asService", true},
		// A struct field's accessor reads its receiver.
		{"Module", "sdk", true},
		{"Container", "withExec", false},
		// Reads the engine's own name.
		{"Query", "engine", false},
		// Expanded with the host's environment, and listed in map order.
		{"Container", "withEnvFileVariables", false},
		{"Container", "labels", false},
		// A directory's stat gives the size its filesystem keeps for it, and,
		// at the root of a mount, the name the engine mounted it at.
		{"Directory", "stat", false},
		{"Container", "stat", false},
		// Images are resized for the model the session's LLM configuration
		// routes to.
		{"LLM", "withContent", false},
		{"LLM", "withToolResult", false},
	} {
		typ, ok := e.srv.ObjectType(tc.typ)
		require.True(t, ok, tc.typ)
		spec, ok := typ.FieldSpec(tc.field, "")
		require.True(t, ok, tc.typ+"."+tc.field)
		require.Equal(t, tc.follows, spec.FollowsFromInputs, tc.typ+"."+tc.field)
	}
	// An older view's stdout and stderr run the container's default command
	// where no command ran, and its asService replays on the command's
	// receiver the calls made after the command.
	ctrClass, ok := e.srv.ObjectType("Container")
	require.True(t, ok)
	for _, field := range []string{"stdout", "stderr", "asService"} {
		spec, ok := ctrClass.FieldSpec(field, "v0.11.0")
		require.True(t, ok, field)
		require.False(t, spec.FollowsFromInputs, field)
	}

	root := e.srv.Root()
	base := e.dir(e.dir(root, "directory"), "withNewFile", followsArg("path", dagql.NewString("a.txt")), followsArg("contents", dagql.NewString("A")))
	var volume dagql.ObjectResult[*core.CacheVolume]
	require.NoError(t, e.srv.Select(e.ctx, root, &volume, dagql.Selector{Field: "cacheVolume", Args: []dagql.NamedInput{followsArg("key", dagql.NewString("declared"))}}))
	for name, res := range map[string]dagql.AnyObjectResult{
		"Directory.withPlatform":            e.dir(base, "withPlatform", followsArg("platform", core.Platform{OS: "linux", Architecture: "arm64"})),
		"Container.withMountedCache":        e.ctr(e.ctr(root, "container"), "withMountedCache", followsArg("path", dagql.NewString("/cache")), followsArg("cache", followsID(t, volume))),
		"Container.__withSystemEnvVariable": e.ctr(e.ctr(root, "container"), "__withSystemEnvVariable", followsArg("name", dagql.NewString("GODEBUG"))),
	} {
		frame, err := res.ResultCall()
		require.NoError(t, err, name)
		require.True(t, frame.FollowsFromInputs, name)
	}
}

// Files read by their object IDs from a remote repository are one value on every
// engine: the repository each engine makes to read them from is one too.
func TestFilesOfARemoteRepositoryAreOneValueOnEveryEngine(t *testing.T) {
	t.Parallel()
	salt := transferTestSalt(t)
	read := func(session string) string {
		t.Helper()
		e := newFollowsTestEngine(t, salt, session)
		var repo dagql.ObjectResult[*core.GitRepository]
		require.NoError(t, e.srv.Select(e.ctx, e.srv.Root(), &repo, dagql.Selector{Field: "__gitRepository", Args: []dagql.NamedInput{
			followsArg("url", dagql.NewString("https://unreachable.invalid/repository.git")),
		}}))
		files := e.dir(repo, "__sparseFiles", followsArg("files", dagql.ArrayInput[dagql.String](dagql.NewStringArray("100644 "+strings.Repeat("a", 40)+" a.txt"))))
		value, err := dagql.ValueDigest(e.ctx, files)
		require.NoError(t, err)
		return value.String()
	}
	require.Equal(t, read("files-a"), read("files-b"))
}

// A git tree's call says it follows from its inputs, as the engine's own
// cache counts two trees of one commit as the same, .git included: git reads
// the same objects from either's pack. gitTreeFollowsFromInputs says which of
// those that keep .git don't: a remote's with tags, and a local repository's with
// its full history. GitRef.tree takes a remote's full history from
// __fullCheckout, which is declared the same way.
func TestGitTreeFollowsFromItsInputsUnlessItKeepsTags(t *testing.T) {
	e := newFollowsTestEngine(t, transferTestSalt(t), "follows-tree")
	for _, field := range []struct {
		typ, name string
		follows   bool
	}{
		{"GitRef", "tree", true},
		{"GitCommit", "tree", true},
		{"GitRef", "__fullCheckout", true},
		{"GitRef", "__taggedCheckout", false},
	} {
		name := field.typ + "." + field.name
		class, ok := e.srv.ObjectType(field.typ)
		require.True(t, ok, name)
		spec, ok := class.FieldSpec(field.name, "")
		require.True(t, ok, name)
		require.Equal(t, field.follows, spec.FollowsFromInputs, name)
		require.Equal(t, field.follows, spec.FollowsWithdrawn != nil, name)
	}

	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass[*core.GitRef](srv))
	srv.InstallObject(dagql.NewClass[*core.GitCommit](srv))
	s := &gitSchema{}
	installGitTagSnapshot(srv)
	// GitRef.__fullCheckout declared as the schema declares it (above),
	// without the checkout it would fetch.
	fullCheckout := dagql.NodeFuncWithDynamicInputs("__fullCheckout", func(ctx context.Context, parent dagql.ObjectResult[*core.GitRef], _ struct{}) (inst dagql.ObjectResult[*core.Directory], err error) {
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return inst, err
		}
		query, err := core.CurrentQuery(ctx)
		if err != nil {
			return inst, err
		}
		return dagql.NewObjectResultForCurrentCall(ctx, srv, &core.Directory{
			Platform: query.Platform(),
			Dir:      new(core.LazyAccessor[string, *core.Directory]),
			Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
			Lazy:     &core.DirectoryGitTreeLazy{LazyState: core.NewLazyState(), Ref: parent, KeepGitDir: true},
		})
	}, s.fullCheckoutCacheKey).FollowsFromInputs().IsPersistable()
	dagql.Fields[*core.GitRepository]{dagql.NodeFunc("ref", s.ref).View(AllVersion).IsPersistable()}.Install(srv)
	dagql.Fields[*core.GitRef]{
		dagql.NodeFuncWithDynamicInputs("tree", s.tree, s.treeCacheKey).FollowsFromInputs().View(AllVersion).IsPersistable(),
		dagql.NodeFunc("targetCommit", s.targetCommit).View(AllVersion),
		fullCheckout,
		dagql.NodeFuncWithDynamicInputs("__taggedCheckout", s.taggedCheckout, s.taggedCheckoutCacheKey).IsPersistable(),
	}.Install(srv)
	dagql.Fields[*core.GitCommit]{dagql.NodeFuncWithDynamicInputs("tree", s.commitTree, s.commitTreeCacheKey).FollowsFromInputs().View(AllVersion).IsPersistable()}.Install(srv)
	sha := strings.Repeat("a", 40)
	u, err := gitutil.ParseURL("https://unreachable.invalid/repository.git")
	require.NoError(t, err)
	listing := &gitutil.Remote{Refs: []*gitutil.Ref{{Name: "refs/tags/v1", SHA: sha}}}
	cacheGitRemoteListing(t, ctx, cache, u, listing)
	remote := &core.GitRepository{Backend: &core.RemoteGitRepository{URL: u}, URL: dagql.NonNull(dagql.String(u.Remote()))}
	storage := resolverAttach(t, ctx, srv, cache, "storage", &core.Directory{})
	local := &core.GitRepository{Backend: &core.LocalGitRepository{Directory: storage}, Remote: listing}
	discard, tags := followsArg("discardGitDir", dagql.Boolean(true)), followsArg("includeTags", dagql.Boolean(true))
	for _, tc := range []struct {
		name          string
		args          []dagql.NamedInput
		remote, local bool
	}{
		{"without .git", []dagql.NamedInput{discard}, true, true},
		{"without .git, tags asked", []dagql.NamedInput{discard, tags}, true, true},
		{"without .git, full history", []dagql.NamedInput{discard, followsArg("depth", dagql.Int(0))}, true, true},
		{"with .git", nil, true, true},
		{"with .git, two commits deep", []dagql.NamedInput{followsArg("depth", dagql.Int(2))}, true, true},
		{"with .git and tags", []dagql.NamedInput{tags}, false, false},
		{"with .git, full history", []dagql.NamedInput{followsArg("depth", dagql.Int(0))}, true, false},
		{"with .git, full history and tags", []dagql.NamedInput{followsArg("depth", dagql.Int(0)), tags}, false, false},
	} {
		for _, of := range []struct {
			name    string
			repo    *core.GitRepository
			follows bool
		}{{"remote", remote, tc.remote}, {"local", local, tc.local}} {
			backend, err := of.repo.Backend.Get(ctx, &gitutil.Ref{SHA: sha})
			require.NoError(t, err)
			repo := resolverAttach(t, ctx, srv, cache, of.name, of.repo)
			ref := resolverAttach(t, ctx, srv, cache, of.name+"-ref", &core.GitRef{Repo: repo, Ref: &gitutil.Ref{SHA: sha, Name: sha}, Backend: backend})
			commit := resolverAttach(t, ctx, srv, cache, of.name+"-commit", &core.GitCommit{Repo: repo, Ref: &gitutil.Ref{SHA: sha}, Backend: backend})
			for _, parent := range []dagql.AnyObjectResult{ref, commit} {
				name := of.name + " " + parent.Type().Name() + ".tree " + tc.name
				var tree dagql.ObjectResult[*core.Directory]
				require.NoError(t, srv.Select(ctx, parent, &tree, dagql.Selector{Field: "tree", Args: tc.args}), name)
				frame, err := tree.ResultCall()
				require.NoError(t, err, name)
				require.Equal(t, of.follows, frame.FollowsFromInputs, name)
				// Written from the tree's ID, a call that follows from its
				// inputs for neither kind of repository, or for one of them,
				// isn't taken to. The others' full histories are entries of
				// other fields.
				id, err := tree.RecipeID(ctx)
				require.NoError(t, err, name)
				if id.Field() == "tree" && !of.follows {
					require.True(t, gitTreeIDMayDiffer(id), name)
				}
			}
		}
	}
	for _, args := range [][]*call.Argument{
		{call.NewArgument("discardGitDir", call.NewLiteralBool(true), false)},
		nil,
		{call.NewArgument("depth", call.NewLiteralInt(2), false)},
	} {
		id := call.New().Append(new(core.Directory).Type(), "tree", call.WithArgs(args...))
		require.False(t, gitTreeIDMayDiffer(id), id.Display())
	}
}

// Storage that was derived from a remote has its own tags, and a tree of it takes
// the remote's too. A shallow one takes them only when it asks, so reading a commit
// that is stored here doesn't need the remote, and its call says that it follows
// from its inputs.
func TestShallowTreeOfOwnedStorageAsksNoRemote(t *testing.T) {
	ctx, srv, cache, _ := resolverOutputFixture(t)
	srv.InstallObject(dagql.NewClass[*core.GitRef](srv))
	srv.InstallObject(dagql.NewClass[*core.GitCommit](srv))
	s := &gitSchema{}
	installGitTagSnapshot(srv)
	dagql.Fields[*core.GitRef]{
		dagql.NodeFuncWithDynamicInputs("tree", s.tree, s.treeCacheKey).FollowsFromInputs().View(AllVersion),
		dagql.NodeFuncWithDynamicInputs("__taggedCheckout", s.taggedCheckout, s.taggedCheckoutCacheKey),
	}.Install(srv)
	dagql.Fields[*core.GitCommit]{dagql.NodeFuncWithDynamicInputs("tree", s.commitTree, s.commitTreeCacheKey).FollowsFromInputs().View(AllVersion)}.Install(srv)

	sha := strings.Repeat("a", 40)
	u, err := gitutil.ParseURL("https://unreachable.invalid/repository.git")
	require.NoError(t, err)
	upstream := resolverAttach(t, ctx, srv, cache, "upstream", &core.GitRepository{Backend: &core.RemoteGitRepository{URL: u}, URL: dagql.NonNull(dagql.String(u.Remote()))})
	repo := resolverAttach(t, ctx, srv, cache, "owned", &core.GitRepository{
		Backend: &core.LocalGitRepository{Directory: resolverAttach(t, ctx, srv, cache, "storage", &core.Directory{}), Upstream: upstream},
		Remote:  &gitutil.Remote{Refs: []*gitutil.Ref{{Name: "refs/tags/local", SHA: sha}}},
	})
	backend, err := repo.Self().Backend.Get(ctx, &gitutil.Ref{SHA: sha})
	require.NoError(t, err)
	parents := []dagql.AnyObjectResult{
		resolverAttach(t, ctx, srv, cache, "ref", &core.GitRef{Repo: repo, Ref: &gitutil.Ref{SHA: sha, Name: sha}, Backend: backend}),
		resolverAttach(t, ctx, srv, cache, "commit", &core.GitCommit{Repo: repo, Ref: &gitutil.Ref{SHA: sha}, Backend: backend}),
	}
	tagsOf := func(parent dagql.AnyObjectResult, args ...dagql.NamedInput) (names []string, follows bool) {
		t.Helper()
		var tree dagql.ObjectResult[*core.Directory]
		require.NoError(t, srv.Select(ctx, parent, &tree, dagql.Selector{Field: "tree", Args: args}))
		var listed *core.JSONValue
		switch lazy := tree.Self().Lazy.(type) {
		case *core.DirectoryGitTreeLazy:
			listed = lazy.Tags.Self()
		case *core.DirectoryGitCommitTreeLazy:
			listed = lazy.Tags.Self()
		}
		tags, err := core.GitTagsFromJSONValue(listed)
		require.NoError(t, err)
		for _, tag := range tags {
			names = append(names, tag.Name)
		}
		frame, err := tree.ResultCall()
		require.NoError(t, err)
		return names, frame.FollowsFromInputs
	}
	// The remote can't be reached, so a tree that lists its tags would fail here.
	for _, parent := range parents {
		names, follows := tagsOf(parent)
		require.Equal(t, []string{"refs/tags/local"}, names, parent.Type().Name())
		require.True(t, follows, parent.Type().Name())
	}
	cacheGitRemoteListing(t, ctx, cache, u, &gitutil.Remote{Refs: []*gitutil.Ref{{Name: "refs/tags/remote", SHA: sha}}})
	for _, parent := range parents {
		for name, arg := range map[string]dagql.NamedInput{
			"tags asked":   followsArg("includeTags", dagql.Boolean(true)),
			"full history": followsArg("depth", dagql.Int(0)),
		} {
			names, follows := tagsOf(parent, arg)
			require.Equal(t, []string{"refs/tags/local", "refs/tags/remote"}, names, "%s %s", parent.Type().Name(), name)
			require.False(t, follows, "%s %s", parent.Type().Name(), name)
		}
	}
}

// The fields that dispatch a module function inside their resolver, of checks,
// generators, comparisons of artifacts and SDK modules, declare that a call of them
// pins the module function that makes it. The fields that don't dispatch one declare
// nothing.
func TestFieldsThatRunModuleFunctionsPinTheirCaller(t *testing.T) {
	t.Parallel()
	e := newTransferTestEngine(t, transferTestSalt(t))
	for _, tc := range []struct {
		typ, field string
		pins       bool
	}{
		{"Check", "sync", true},
		{"Check", "__run", true},
		{"Check", "pass", true},
		{"Check", "error", true},
		{"Generator", "changeset", true},
		{"Generator", "sync", true},
		{"Check", "__reads", false},
		{"Check", "__withAddress", false},
		{"Generator", "stale", false},
		{"Workspace", "withInitModule", true},
		{"Workspace", "detectScope", true},
		{"Workspace", "withoutClient", true},
		{"Workspace", "sdk", false},
		{"Artifacts", "changes", true},
		{"Container", "withExec", false},
	} {
		typ, ok := e.dag.ObjectType(tc.typ)
		require.True(t, ok, tc.typ)
		spec, ok := typ.FieldSpec(tc.field, "")
		require.True(t, ok, tc.typ+"."+tc.field)
		require.Equal(t, tc.pins, spec.ReadMetadata.PinCaller, tc.typ+"."+tc.field)
	}

	// The field of older views generates, and that of later ones returns a generator.
	sdk, ok := e.dag.ObjectType("WorkspaceSDK")
	require.True(t, ok)
	for view, pins := range map[call.View]bool{"v1.0.0-beta.20": true, "": false} {
		spec, ok := sdk.FieldSpec("generate", view)
		require.True(t, ok, view)
		require.Equal(t, pins, spec.ReadMetadata.PinCaller, "WorkspaceSDK.generate at %q", view)
	}
}
