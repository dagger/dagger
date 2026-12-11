package core

// These tests cover the schema-overlay entries of a workspace module in
// dagger.toml: new default values for the optional arguments of its
// functions, which a call that passes the argument overrides.

import (
	"context"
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

  pub greet(name: String!): String! { "hi " + name }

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

var schemaOverlayNumbers = schemaOverlayEntry("Prefs", "count", "n", "8") +
	schemaOverlayEntry("Prefs", "build", "race", "true") +
	schemaOverlayEntry("Prefs", "build", "shards", "[2, 3]")

var schemaOverlayScalars = schemaOverlayNumbers + schemaOverlayEntry("Prefs", "build", "level", `"HIGH"`)

var schemaOverlayConfig = schemaOverlayPrefsModule + "main = true\n" +
	schemaOverlayScalars +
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
			"count":       "8",
			"build":       `linux/arm64 "HIGH" true [2,3]`,
			"token-state": "ok",
			"data":        "overlay-data",
			"extra shout": "overlaid",
			"via-self":    "ok",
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
		{"required argument", schemaOverlayEntry("Prefs", "greet", "name", `"x"`), `argument "name" is required`},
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
