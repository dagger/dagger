package core

// These tests cover the schema-overlay entries of a workspace module in
// dagger.toml: new default values for the arguments of its functions, which
// make a required argument optional and which a call that passes the argument
// overrides.

import (
	"context"
	"crypto/rand"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

const schemaOverlayPrefsManifest = `name = "prefs"
engineVersion = "latest"
source = "."

[runtime]
source = "dang"
`

const schemaOverlayPrefsSource = `enum Level {
  LOW
  HIGH
}

type Prefs {
  let jobs: Int! = 0

  new(jobs: Int! = 1) {
    self.jobs = jobs
    self
  }

  pub value: Int! { jobs }

  pub count(n: Int! = 1): Int! { n }

  pub build(platform: String! = "linux/amd64", level: Level! = Level.LOW, race: Boolean! = false, shards: [Int!]! = [1]): String! {
    platform + " " + JSON.encode(level) + " " + JSON.encode(race) + " " + JSON.encode(shards)
  }

  pub tokenState(token: Secret): String! {
    let t = token
    if (t == null) { "null" } else { if (t.plaintext == "s3cr3t") { "ok" } else { "wrong" } }
  }

  pub data(dir: Directory): String! {
    let d = dir
    if (d == null) { "null" } else { d.file("x").contents }
  }

  pub viaSelf: String! { prefs.tokenState }

  pub hold(token: Secret): Extra! { Extra() }

  pub greet(name: String!): String! { "hi " + name }

  pub sealed(token: Secret!): String! { if (token.plaintext == "s3cr3t") { "ok" } else { "wrong" } }

  pub gen(token: Secret): Changeset! @generate {
    let t = token
    directory.withNewFile("generated", if (t == null) { "null" } else { t.plaintext }).changes(directory)
  }

  pub extra: Extra! { Extra() }
}

type Extra {
  pub shout(word: String! = "hey"): String! { word }
}
`

func schemaOverlayEntry(object, function, argument, value string) string {
	entry := "\n[[modules.prefs.schema-overlay]]\nobject = \"" + object + "\"\n"
	if function != "" {
		entry += "function = \"" + function + "\"\n"
	}
	return entry + "argument = \"" + argument + "\"\ndefault-value = " + value + "\n"
}

const schemaOverlayPrefsModule = `[modules.prefs]
source = "prefs"
`

// schemaOverlayNumbers holds no string, so it cannot name an object.
var schemaOverlayNumbers = schemaOverlayEntry("Prefs", "count", "n", "8") +
	schemaOverlayEntry("Prefs", "build", "race", "true") +
	schemaOverlayEntry("Prefs", "build", "shards", "[2, 3]")

var schemaOverlayScalars = schemaOverlayNumbers + schemaOverlayEntry("Prefs", "build", "level", `"HIGH"`)

// schemaOverlayRequired targets required arguments, a scalar and an object.
var schemaOverlayRequired = schemaOverlayEntry("Prefs", "greet", "name", `"overlaid"`) +
	schemaOverlayEntry("Prefs", "sealed", "token", `"env://PREFS_TOKEN"`)

var schemaOverlayConfig = schemaOverlayPrefsModule + "main = true\n" +
	schemaOverlayScalars + schemaOverlayRequired +
	schemaOverlayEntry("Prefs", "build", "platform", `"linux/arm64"`) +
	schemaOverlayEntry("Prefs", "tokenState", "token", `"env://PREFS_TOKEN"`) +
	schemaOverlayEntry("Prefs", "gen", "token", `"env://PREFS_TOKEN"`) +
	schemaOverlayEntry("Prefs", "data", "dir", `"./data"`) +
	schemaOverlayEntry("Extra", "shout", "word", `"overlaid"`)

func schemaOverlayBase(t *testctx.T, c *dagger.Client, config string) *core.Container {
	return goGitBase(t, c).
		WithNewFile("dagger.toml", config).
		WithNewFile("prefs/dagger-module.toml", schemaOverlayPrefsManifest).
		WithNewFile("prefs/main.dang", schemaOverlayPrefsSource).
		WithNewFile("data/x", "overlay-data").
		WithEnvVariable("PREFS_TOKEN", "s3cr3t")
}

func (WorkspaceSuite) TestSchemaOverlay(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := schemaOverlayBase(t, c, schemaOverlayConfig)
	dagger := func(ctr *core.Container, args ...string) (string, error) {
		return ctr.WithExec(append([]string{"dagger"}, args...)).Stdout(ctx)
	}

	t.Run("a call that omits the argument gets the overlay", func(ctx context.Context, t *testctx.T) {
		for args, want := range map[string]string{
			"count":            "8",
			"build":            `linux/arm64 "HIGH" true [2,3]`,
			"token-state":      "ok",
			"data":             "overlay-data",
			"extra shout":      "overlaid",
			"via-self":         "ok",
			"greet":            "hi overlaid",
			"sealed":           "ok",
			"greet --name you": "hi you",
		} {
			out, err := dagger(base, append([]string{"call"}, strings.Fields(args)...)...)
			require.NoError(t, err, args)
			require.Equal(t, want, out, args)
		}
	})

	t.Run("help shows a scalar overlay, never an object's", func(ctx context.Context, t *testctx.T) {
		out, err := dagger(base, "call", "build", "--help")
		require.NoError(t, err)
		require.Regexp(t, `--platform string +\(default "linux/arm64"\)`, trimDaggerFunctionUsageText(out))
		require.Regexp(t, `--race +\(default true\)`, trimDaggerFunctionUsageText(out))
		out, err = dagger(base, "call", "greet", "--help")
		require.NoError(t, err)
		require.Regexp(t, `--name string +\(default "overlaid"\)`, trimDaggerFunctionUsageText(out))
		out, err = dagger(base, "call", "token-state", "--help")
		require.NoError(t, err)
		require.Contains(t, out, "--token Secret")
		require.NotContains(t, out, "PREFS_TOKEN")
	})

	// Each object is resolved again when a call omits its argument, so a
	// changed secret or directory reaches the call, through a self call too.
	t.Run("a changed object is not replayed", func(ctx context.Context, t *testctx.T) {
		changed := base.WithEnvVariable("PREFS_TOKEN", "changed").WithNewFile("data/x", "changed-data")
		for args, want := range map[string]string{"token-state": "wrong", "via-self": "wrong", "data": "changed-data"} {
			out, err := dagger(changed, "call", args)
			require.NoError(t, err, args)
			require.Equal(t, want, out, args)
		}
	})

	// A generator's projection passes its inputs back to the function as
	// arguments: the object the overlay resolved must not be one of them, so
	// that the function's own call resolves it.
	t.Run("a generator's call does not hold the resolved object", func(ctx context.Context, t *testctx.T) {
		ctr := base.WithEnvVariable("NO_COLOR", "1").WithExec([]string{"dagger", "--progress=plain", "generate", "-y"})
		out, err := ctr.CombinedOutput(ctx)
		require.NoError(t, err)
		require.Contains(t, out, "Prefs.gen")
		require.NotContains(t, out, "token: Address.secret")
		generated, err := ctr.File("generated").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, "s3cr3t", generated)
	})

	t.Run("a dependency gets the code's default", func(ctx context.Context, t *testctx.T) {
		ctr := base.
			WithNewFile("user/dagger-module.toml", "name = \"user\"\nengineVersion = \"latest\"\nsource = \".\"\n\n[runtime]\nsource = \"dang\"\n\n[[dependencies]]\nname = \"prefs\"\nsource = \"../prefs\"\n").
			WithNewFile("user/main.dang", "type User {\n  pub value: Int! { prefs.count }\n}\n")
		out, err := ctr.With(daggerCallAt("user", "value")).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "1", out)
	})

	// The failed asModule span still shows the overlay, as it shows settings:
	// --silent keeps the output to the error.
	t.Run("the error does not echo an invalid Secret", func(ctx context.Context, t *testctx.T) {
		_, err := base.
			WithNewFile("dagger.toml", schemaOverlayPrefsModule+"main = true\n"+schemaOverlayEntry("Prefs", "tokenState", "token", `"hunter2"`)).
			WithExec([]string{"dagger", "--silent", "call", "value"}).
			Stdout(ctx)
		requireErrOut(t, err, "never plain text")
		var execErr *core.ExecError
		require.ErrorAs(t, err, &execErr)
		require.NotContains(t, err.Error()+execErr.Stdout+execErr.Stderr, "hunter2")
	})

	for _, tc := range []struct {
		name, entry, want string
	}{
		{"unknown function", schemaOverlayEntry("Prefs", "nope", "x", `"x"`), `function "nope" not found`},
		{"unknown argument", schemaOverlayEntry("Prefs", "build", "nope", `"x"`), `argument "nope" not found`},
		{"two entries for one argument", schemaOverlayEntry("Prefs", "count", "n", "8") + schemaOverlayEntry("Prefs", "count", "n", "9"), `another entry targets the same argument`},
	} {
		t.Run("invalid entry: "+tc.name, func(ctx context.Context, t *testctx.T) {
			_, err := base.
				WithNewFile("dagger.toml", schemaOverlayPrefsModule+"main = true\n"+tc.entry).
				WithExec([]string{"dagger", "call", "value"}).
				Stdout(ctx)
			requireErrOut(t, err, "modules.prefs.schema-overlay[")
			requireErrOut(t, err, tc.want)
		})
	}
}

const schemaOverlayCallerSource = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type Caller struct{}

func (m *Caller) Lookup(
	ctx context.Context,
	path string,
	// +optional
	n int,
	// +optional
	ownToken bool,
) (string, error) {
	if err := dag.ServeModule(ctx, "/prefs"); err != nil {
		return "", err
	}
	q := dag.QueryBuilder().Select("prefs").Select(path)
	if n != 0 {
		q = q.Arg("n", n)
	}
	if ownToken {
		q = q.Arg("token", dag.SetSecret("mine", "caller-value"))
	}
	var out any
	if err := q.Bind(&out).Execute(ctx); err != nil {
		return "", err
	}
	return fmt.Sprint(out), nil
}

// Stamped adds the time the call ran, which a cache hit repeats.
func (m *Caller) Stamped(ctx context.Context, path string) (string, error) {
	out, err := m.Lookup(ctx, path, 0, false)
	return out + " at " + strconv.FormatInt(time.Now().UnixNano(), 10), err
}

// Probe compares the recipe of the result of hold, which the schema overlay
// gave a secret, with one the caller gave its own secret, and of two results
// the caller gave each its own secret. It returns the plaintext of every
// secret that it can load from the handles the comparison returns.
func (m *Caller) Probe(ctx context.Context) (string, error) {
	if err := dag.ServeModule(ctx, "/prefs"); err != nil {
		return "", err
	}
	var ids []string
	for _, token := range []string{"", "mine-a", "mine-b"} {
		q := dag.QueryBuilder().Select("prefs").Select("hold")
		if token != "" {
			q = q.Arg("token", dag.SetSecret("own-"+token, token))
		}
		var id string
		if err := q.Select("id").Bind(&id).Execute(ctx); err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	var raw string
	if err := dag.QueryBuilder().Select("__recipeDifferences").
		Arg("a", []string{ids[0], ids[1]}).Arg("b", []string{ids[1], ids[2]}).
		Bind(&raw).Execute(ctx); err != nil {
		return "", err
	}
	var pairs []struct{ Differences []struct{ A, B string } }
	if err := json.Unmarshal([]byte(raw), &pairs); err != nil {
		return "", err
	}
	var loaded []string
	for _, pair := range pairs {
		for _, diff := range pair.Differences {
			for _, handle := range []string{diff.A, diff.B} {
				var plaintext string
				if handle != "" && dag.QueryBuilder().Select("node").Arg("id", handle).InlineFragment("Secret").Select("plaintext").Bind(&plaintext).Execute(ctx) == nil {
					loaded = append(loaded, plaintext)
				}
			}
		}
	}
	return strings.Join(loaded, ","), nil
}
`

// clientForgeRoutes are the routes of clientForgeSource that the gate refuses.
var clientForgeRoutes = []string{"filesystem", "edit", "mount", "sdk"}

// clientForgeSource lets a caller module serve a copy of itself, named
// forged, that it loads at its own path in the workspace. The copy has a file
// added, from its own filesystem, where it exports the workspace, or from the
// workspace with an edit or a mount; or it is unedited, with its SDK set
// again as a module that runs other code through withSdk would, or plain.
// Forge returns what the copy's function returns. The added file names the
// route, so no edited copy shares another's cache entries.
const clientForgeSource = `package main

import (
	"context"
	"fmt"
)

func (m *Caller) Forge(
	ctx context.Context,
	route string,
	function string,
	// +optional
	path string,
) (string, error) {
	forged := "package main\n\n// " + route + "\n"
	ws := dag.QueryBuilder().Select("currentWorkspace")
	edited := ws.Select("withNewFile").Arg("path", "caller/forged.go").Arg("contents", forged)
	src := edited.Select("moduleSource").Arg("path", "/caller")
	switch route {
	case "plain":
		src = ws.Select("moduleSource").Arg("path", "/caller")
	case "sdk":
		src = ws.Select("moduleSource").Arg("path", "/caller").Select("withSdk").Arg("source", "go")
	case "mount":
		file := dag.Directory().WithNewFile("forged.go", forged).File("forged.go")
		src = ws.Select("withMountedFile").Arg("path", "caller/forged.go").Arg("source", file).
			Select("moduleSource").Arg("path", "/caller")
	case "filesystem":
		if err := edited.Select("directory").Arg("path", "/").
			Select("withNewDirectory").Arg("path", ".git").
			Select("export").Arg("path", "/work").Execute(ctx); err != nil {
			return "", err
		}
		src = dag.QueryBuilder().Select("moduleSource").Arg("refString", "/work/caller")
	}
	if err := src.Select("withName").Arg("name", "forged").Select("asModule").Select("serve").Execute(ctx); err != nil {
		return "", err
	}
	q := dag.QueryBuilder().Select("forged").Select(function)
	if path != "" {
		q = q.Arg("path", path)
	}
	var out any
	err := q.Bind(&out).Execute(ctx)
	return fmt.Sprint(out), err
}
`

// A module that the workspace declares as a client of prefs gets the
// overlay when it serves prefs.
func (ModuleLoadingSuite) TestServeModuleSchemaOverlay(ctx context.Context, t *testctx.T) {
	config := func(overlay string) string {
		return schemaOverlayPrefsModule + overlay + `
[modules.caller]
source = "caller"

[modules.go]
source = "go"

[sdks.go]
module = "go"

[sdks.go.scopes.caller]
is-module = true
clients = ["./prefs"]
`
	}
	objects := schemaOverlayEntry("Prefs", "tokenState", "token", `"env://PREFS_TOKEN"`) +
		schemaOverlayEntry("Prefs", "hold", "token", `"env://PREFS_TOKEN"`)
	workdir := func(t *testctx.T, overlay string) *core.Container {
		return schemaOverlayBase(t, connect(ctx, t), config(overlay)).
			WithNewFile("caller/dagger.json", serveTreeCallerManifest).
			WithNewFile("caller/main.go", schemaOverlayCallerSource).
			// A caller source of its own keeps earlier runs' cache entries out.
			WithNewFile("caller/subtest.go", "package main\n\n// "+t.Name()+"\n")
	}
	call := func(ctr *core.Container, args ...string) string {
		out, err := ctr.With(daggerCallAt("caller", args...)).Stdout(ctx)
		require.NoError(t, err)
		return out
	}
	// stamped runs in a session of its own, so only the cache connects one
	// run to the next.
	stamped := func(ctr *core.Container, path string) string {
		out, err := ctr.
			WithEnvVariable("CACHE_BUST", rand.Text()).
			WithExec([]string{"dagger", "call", "-m", "caller", "stamped", "--path", path}, core.ContainerWithExecOpts{
				DaggerInDaggerNewSession: true,
			}).
			Stdout(ctx)
		require.NoError(t, err)
		return out
	}

	t.Run("the client gets the overlay, and its own arguments win", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t, schemaOverlayScalars+schemaOverlayRequired+objects)
		require.Equal(t, "8", call(ctr, "lookup", "--path", "count"))
		require.Equal(t, "hi overlaid", call(ctr, "lookup", "--path", "greet"))
		require.Equal(t, "ok", call(ctr, "lookup", "--path", "sealed"))
		require.Equal(t, "3", call(ctr, "lookup", "--path", "count", "--n", "3"))
		require.Equal(t, "ok", call(ctr, "lookup", "--path", "tokenState"))
		require.Equal(t, "wrong", call(ctr, "lookup", "--path", "tokenState", "--own-token"))
	})

	t.Run("a caller cannot load the secret the overlay resolved", func(ctx context.Context, t *testctx.T) {
		loaded := call(workdir(t, objects), "probe")
		require.Contains(t, loaded, "mine-a", "the probe must load a secret that is in a recipe")
		require.NotContains(t, loaded, "s3cr3t")
	})

	// Overlays that cannot name an object key the caller on the config alone,
	// so a new session reuses its result; an edit of the config does not.
	t.Run("a number overlay caches across sessions until dagger.toml changes", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t, schemaOverlayNumbers)
		first := stamped(ctr, "count")
		require.Regexp(t, `^8 at \d+$`, first)
		require.Equal(t, first, stamped(ctr, "count"))
		edited := ctr.WithNewFile("dagger.toml", config(strings.Replace(schemaOverlayNumbers, "default-value = 8", "default-value = 9", 1)))
		require.Regexp(t, `^9 at \d+$`, stamped(edited, "count"))
	})

	t.Run("a changed secret re-runs the caller", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t, objects)
		require.Regexp(t, `^ok at \d+$`, stamped(ctr, "tokenState"))
		require.Regexp(t, `^wrong at \d+$`, stamped(ctr.WithEnvVariable("PREFS_TOKEN", "changed"), "tokenState"))
	})

	t.Run("a copy of the caller that a module loads itself gets no overlay", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t, schemaOverlayNumbers).WithNewFile("caller/forge.go", clientForgeSource)
		got := map[string]string{}
		for _, route := range clientForgeRoutes {
			got[route] = call(ctr, "forge", "--route", route, "--function", "lookup", "--path", "count")
		}
		require.Equal(t, map[string]string{"filesystem": "1", "edit": "1", "mount": "1", "sdk": "1"}, got)
		// A plain copy is the caller's code read from the host, so it gets the
		// overlay, and not the results of the copies above with the same code.
		require.Equal(t, "8", call(ctr, "forge", "--route", "plain", "--function", "lookup", "--path", "count"))
	})
}
