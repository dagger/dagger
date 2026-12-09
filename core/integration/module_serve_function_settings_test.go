package core

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

const serveFunctionSettings = `
[modules.prefs.functions.build.settings]
platform = "linux/arm64"
src = "./app"

[modules.prefs.functions.tokenState.settings]
token = "env://PREFS_TOKEN"

[modules.prefs.objects.Go.functions.test.settings]
race = true
`

// Through a generated client, a module's function settings replace the args
// the client passes and fill those it omits, as its constructor settings do.
func (ModuleLoadingSuite) TestServeModuleFunctionSettings(ctx context.Context, t *testctx.T) {
	// The callers pass the constructor a greeting.
	prefsSource := strings.Replace(functionSettingsPrefsSource, "type Prefs {\n",
		"type Prefs {\n  let greeting: String! = \"\"\n\n  new(greeting: String! = \"\") {\n    self.greeting = greeting\n    self\n  }\n\n", 1)
	const programScope = "\n[sdks.go.scopes.\".\"]\nclients = [\"./prefs\"]\n"
	config := func(settings string) string {
		return `[modules.caller]
source = "caller"

[modules.prefs]
source = "prefs"
` + settings + `
[modules.go]
source = "go"

[sdks.go]
module = "go"

[sdks.go.scopes.caller]
is-module = true
clients = ["./prefs"]
`
	}
	workdir := func(t *testctx.T, c *dagger.Client, config string) *core.Container {
		return goGitBase(t, c).
			WithNewFile("dagger.toml", config).
			WithNewFile("prefs/dagger-module.toml", functionSettingsPrefsManifest).
			WithNewFile("prefs/main.dang", prefsSource).
			WithNewFile("caller/dagger.json", serveTreeCallerManifest).
			WithNewFile("caller/main.go", serveSettingsGoCaller).
			WithNewFile("app/x", "app").
			WithEnvVariable("PREFS_TOKEN", "s3cr3t")
	}
	lookup := func(ctr *core.Container, path string) (string, error) {
		return ctr.With(daggerCallAt("caller", "lookup", "--path", path)).Stdout(ctx)
	}
	program := func(t *testctx.T, ctr *core.Container, queries ...string) string {
		args := []string{"run", "sh", "/program.sh"}
		for i, query := range queries {
			payload, err := json.Marshal(map[string]string{"query": query})
			require.NoError(t, err)
			path := fmt.Sprintf("/query-%d.json", i)
			ctr = ctr.WithNewFile(path, string(payload))
			args = append(args, path)
		}
		out, err := ctr.WithNewFile("/program.sh", serveSettingsProgramScript).With(daggerExec(args...)).Stdout(ctx)
		require.NoError(t, err)
		return out
	}
	const servePrefs = `{ serveModule(address: "./prefs") }`

	t.Run("client applies function settings", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t, connect(ctx, t), config(serveFunctionSettings))
		for path, want := range map[string]string{
			"tokenState": "ok",
			"go.test":    "race",
			// A self call of the served module gets its settings too.
			"viaSelf": "race ok",
		} {
			out, err := lookup(ctr, path)
			require.NoError(t, err, path)
			require.Equal(t, want, out, path)
		}
	})

	t.Run("function setting replaces the argument the client passes", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t, connect(ctx, t), config(serveFunctionSettings)+programScope)
		out := program(t, ctr, servePrefs, `{ prefs(greeting: "code") { go { test(race: false) } tokenState } }`)
		require.Contains(t, out, `"test":"race"`)
		require.Contains(t, out, `"tokenState":"ok"`)
	})

	t.Run("program outside a declaring scope keeps its values", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t, connect(ctx, t), config(serveFunctionSettings))
		require.Contains(t, program(t, ctr, servePrefs, `{ prefs(greeting: "code") { go { test(race: false) } } }`), `"test":"norace"`)
	})

	t.Run("caller whose scope lists no client gets no function settings", func(ctx context.Context, t *testctx.T) {
		undeclared := strings.Replace(config(serveFunctionSettings), "clients = [\"./prefs\"]\n", "", 1)
		ctr := workdir(t, connect(ctx, t), undeclared)
		for path, want := range map[string]string{"go.test": "norace", "tokenState": "null"} {
			out, err := lookup(ctr, path)
			require.NoError(t, err, path)
			require.Equal(t, want, out, path)
		}
	})

	t.Run("served schema shows no function setting", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t, connect(ctx, t), config(serveFunctionSettings)+programScope)
		out := program(t, ctr, servePrefs, `{ __type(name: "PrefsGo") { fields { name args { name defaultValue } } } }`)
		require.Contains(t, out, `{"defaultValue":null,"name":"race"}`)
		require.NotContains(t, out, `"defaultValue":"true"`)
	})

	t.Run("settings edit misses the cache", func(ctx context.Context, t *testctx.T) {
		// Only a scalar setting: a string one keys the caller per client
		// connection, so two calls would never share a result.
		const race = "\n[modules.prefs.objects.Go.functions.test.settings]\nrace = true\n"
		ctr := workdir(t, connect(ctx, t), config(race)).
			// A caller source of its own keeps earlier runs' cache entries out.
			WithNewFile("caller/subtest.go", "package main\n\n// "+t.Name()+"\n")
		stamped := func(ctr *core.Container, run string) string {
			out, err := ctr.
				WithEnvVariable("SERVE_SETTINGS_RUN", run).
				With(daggerCallAt("caller", "stamped", "--path", "go.test")).
				Stdout(ctx)
			require.NoError(t, err)
			return out
		}
		first := stamped(ctr, "1")
		require.Regexp(t, `^race at \d+$`, first)
		require.Equal(t, first, stamped(ctr, "2"), "an unchanged config must hit the cache")
		edited := strings.Replace(config(race), "race = true", "race = false", 1)
		require.Regexp(t, `^norace at \d+$`, stamped(ctr.WithNewFile("dagger.toml", edited), "3"))
	})

	// viaSelf reads the secret in a self call of the served module, which
	// keys its own calls per client too.
	for path, want := range map[string][2]string{"tokenState": {"ok", "wrong"}, "viaSelf": {"norace ok", "norace wrong"}} {
		t.Run("secret function setting change re-runs "+path, func(ctx context.Context, t *testctx.T) {
			ctr := workdir(t, connect(ctx, t), config("\n[modules.prefs.functions.tokenState.settings]\ntoken = \"env://PREFS_TOKEN\"\n")).
				// A caller source of its own keeps earlier runs' cache entries out.
				WithNewFile("caller/subtest.go", "package main\n\n// "+t.Name()+"\n")
			stamp := func(ctr *core.Container, run string) string {
				query := `{ caller { stamped(path: "` + path + `") } }`
				calls := regexp.MustCompile(`"stamped":"[^"]*"`).FindAllString(program(t, ctr.WithEnvVariable("SERVE_SETTINGS_RUN", run), `{ serveModule(address: "./caller") }`, query, query), -1)
				require.Len(t, calls, 2)
				require.Equal(t, calls[0], calls[1], "a second call in the same session must hit the cache")
				return calls[0]
			}
			require.Contains(t, stamp(ctr, "1"), `"stamped":"`+want[0]+` at `)
			// Both runs are clients of this test's session, so only a key per
			// client keeps the second from reusing the first's result.
			require.Contains(t, stamp(ctr.WithEnvVariable("PREFS_TOKEN", "changed"), "2"), `"stamped":"`+want[1]+` at `)
		})
	}
}
