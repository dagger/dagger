package core

// These tests cover the settings of a workspace module that its declared
// clients get: the client's schema serves every setting-backed constructor
// argument as optional, and the engine fills an omitted one from dagger.toml.

import (
	"context"
	"crypto/rand"
	"strings"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

const clientSettingsShopSource = `type Shop {
  let region: String! = ""
  let jobs: Int! = 0
  let tokenState: String! = ""

  new(region: String!, jobs: Int! = 1, token: Secret) {
    self.region = region
    self.jobs = jobs
    let t = token
    self.tokenState = if (t == null) { "null" } else { if (t.plaintext == "s3cr3t") { "ok" } else { "wrong" } }
    self
  }

  pub describe: String! { region + " " + JSON.encode(jobs) + " " + tokenState }

  pub greet(name: String!): String! { "hi " + name }
}
`

const clientSettingsShopModule = `[modules.shop]
source = "shop"
`

const clientSettingsAll = `
[modules.shop.settings]
region = "eu-west-7"
jobs = 4
token = "env://SHOP_TOKEN"
`

func clientSettingsBase(t *testctx.T, c *dagger.Client, config string) *core.Container {
	return goGitBase(t, c).
		WithNewFile("dagger.toml", config).
		WithNewFile("shop/dagger-module.toml", strings.Replace(schemaOverlayPrefsManifest, `"prefs"`, `"shop"`, 1)).
		WithNewFile("shop/main.dang", clientSettingsShopSource).
		WithEnvVariable("SHOP_TOKEN", "s3cr3t")
}

const clientSettingsCallerSource = `package main

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

type Caller struct{}

func (m *Caller) Describe(
	ctx context.Context,
	// +optional
	region string,
	// +optional
	ownToken string,
) (string, error) {
	if err := dag.ServeModule(ctx, "/shop"); err != nil {
		return "", err
	}
	q := dag.QueryBuilder().Select("shop")
	if region != "" {
		q = q.Arg("region", region)
	}
	if ownToken != "" {
		q = q.Arg("token", dag.SetSecret("own-"+ownToken, ownToken))
	}
	var out string
	err := q.Select("describe").Bind(&out).Execute(ctx)
	return out, err
}

func (m *Caller) Hello(
	ctx context.Context,
	// +optional
	style string,
) (string, error) {
	if err := dag.ServeModule(ctx, "/greetings"); err != nil {
		return "", err
	}
	q := dag.QueryBuilder().Select("greetings")
	if style != "" {
		q = q.Arg("style", greetingsStyle(style))
	}
	var out string
	err := q.Select("hello").Arg("name", "foo").Bind(&out).Execute(ctx)
	return out, err
}

func (m *Caller) Say(
	ctx context.Context,
	// +optional
	style string,
) (string, error) {
	if err := dag.ServeModule(ctx, "/greetings"); err != nil {
		return "", err
	}
	// The constructor's own style keeps the setting out of this call.
	q := dag.QueryBuilder().Select("greetings").Arg("style", greetingsStyle("NORMAL")).
		Select("say").Arg("name", "foo")
	if style != "" {
		q = q.Arg("style", greetingsStyle(style))
	}
	var out string
	err := q.Bind(&out).Execute(ctx)
	return out, err
}

type greetingsStyle string

func (greetingsStyle) IsEnum() {}

func (s greetingsStyle) Name() string { return string(s) }

// Stamped adds the time the call ran, which a cache hit repeats.
func (m *Caller) Stamped(ctx context.Context, region string) (string, error) {
	out, err := m.Describe(ctx, region, "")
	return out + " at " + strconv.FormatInt(time.Now().UnixNano(), 10), err
}

// Probe compares the recipe of a Shop whose token is the setting's with one
// the caller gave its own token, and of two Shops the caller gave each its
// own token. It returns the plaintext of every secret that it can load from
// the handles the comparison returns.
func (m *Caller) Probe(ctx context.Context) (string, error) {
	if err := dag.ServeModule(ctx, "/shop"); err != nil {
		return "", err
	}
	var ids []string
	for _, token := range []string{"", "mine-a", "mine-b"} {
		q := dag.QueryBuilder().Select("shop")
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

// The Go SDK gives a member the name of its constant, which is not the
// member's name in the schema.
const clientSettingsGreetingsSource = `package main

import "strings"

type Greetings struct {
	Style Style
}

func New(style Style) *Greetings {
	return &Greetings{Style: style}
}

func (m *Greetings) Hello(name string) string {
	return say(m.Style, name)
}

func (m *Greetings) Say(name string, style Style) string {
	return say(style, name)
}

func say(style Style, name string) string {
	if style == Loud {
		return "HELLO " + strings.ToUpper(name) + "!"
	}
	return "Hello " + name
}

type Style string

const (
	Normal Style = "NORMAL"
	Loud   Style = "LOUD"
)
`

const clientSettingsGreetings = `
[modules.greetings]
source = "greetings"

[modules.greetings.settings]
style = "loud"

[[modules.greetings.schema-overlay]]
object = "Greetings"
function = "say"
argument = "style"
default-value = "loud"
`

func clientSettingsCallerConfig(settings string) string {
	return clientSettingsShopModule + settings + `
[modules.caller]
source = "caller"

[modules.go]
source = "go"

[sdks.go]
module = "go"

[sdks.go.scopes.caller]
is-module = true
clients = ["./shop"]
`
}

// A module that the workspace declares as a client of shop gets shop's
// settings when it serves shop.
func (ModuleLoadingSuite) TestClientSettings(ctx context.Context, t *testctx.T) {
	workdir := func(t *testctx.T, config string) *core.Container {
		return clientSettingsBase(t, connect(ctx, t), config).
			WithNewFile("caller/dagger.json", serveTreeCallerManifest).
			WithNewFile("caller/main.go", clientSettingsCallerSource).
			// A caller source of its own keeps earlier runs' cache entries out.
			WithNewFile("caller/subtest.go", "package main\n\n// "+t.Name()+"\n")
	}
	call := func(ctr *core.Container, args ...string) (string, error) {
		return ctr.With(daggerCallAt("caller", args...)).Stdout(ctx)
	}
	// stamped runs in a session of its own, so only the cache connects one
	// run to the next.
	stamped := func(ctr *core.Container, region string) string {
		out, err := ctr.
			WithEnvVariable("CACHE_BUST", rand.Text()).
			WithExec([]string{"dagger", "call", "-m", "caller", "stamped", "--region", region}, core.ContainerWithExecOpts{
				DaggerInDaggerNewSession: true,
			}).
			Stdout(ctx)
		require.NoError(t, err)
		return out
	}
	// The error reaches the CLI's stderr as the query's JSON response.
	const missingRegion = `argument \"region\" of type \"String!\" is required, but it was not provided.`

	t.Run("the client gets the settings, and its own values win", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t, clientSettingsCallerConfig(clientSettingsAll))
		out, err := call(ctr, "describe")
		require.NoError(t, err)
		require.Equal(t, "eu-west-7 4 ok", out)
		out, err = call(ctr, "describe", "--region", "us", "--own-token", "mine")
		require.NoError(t, err)
		require.Equal(t, "us 4 wrong", out)
	})

	t.Run("an enum setting or overlay reaches the module as the member it names", func(ctx context.Context, t *testctx.T) {
		config := strings.Replace(clientSettingsCallerConfig(clientSettingsGreetings), `clients = ["./shop"]`, `clients = ["./greetings"]`, 1)
		ctr := workdir(t, config).
			WithNewFile("greetings/dagger.json", strings.Replace(serveTreeCallerManifest, `"caller"`, `"greetings"`, 1)).
			WithNewFile("greetings/main.go", clientSettingsGreetingsSource)
		for args, want := range map[string]string{
			"hello":                "HELLO FOO!",
			"hello --style NORMAL": "Hello foo",
			"say":                  "HELLO FOO!",
			"say --style NORMAL":   "Hello foo",
		} {
			out, err := call(ctr, strings.Fields(args)...)
			require.NoError(t, err, args)
			require.Equal(t, want, out, args)
		}
		for _, function := range []string{"hello", "say"} {
			out, err := ctr.WithExec([]string{"dagger", "call", "greetings", function, "--name", "foo"}).Stdout(ctx)
			require.NoError(t, err, function)
			require.Equal(t, "HELLO FOO!", out, function)
		}
	})

	t.Run("a caller whose scope lists no client gets none", func(ctx context.Context, t *testctx.T) {
		config := strings.Replace(clientSettingsCallerConfig(clientSettingsAll), "clients = [\"./shop\"]\n", "", 1)
		_, err := call(workdir(t, config), "describe")
		requireErrOut(t, err, missingRegion+`",`)
	})

	t.Run("a required env:// setting whose variable is unset fails the call", func(ctx context.Context, t *testctx.T) {
		config := clientSettingsCallerConfig("\n[modules.shop.settings]\nregion = \"env://SHOP_REGION\"\n")
		_, err := call(workdir(t, config), "describe")
		requireErrOut(t, err, "(env://SHOP_REGION is not set)")
	})

	t.Run("a copy of the caller that a module loads itself gets none", func(ctx context.Context, t *testctx.T) {
		ctr := workdir(t, clientSettingsCallerConfig(clientSettingsAll)).WithNewFile("caller/forge.go", clientForgeSource)
		for _, route := range clientForgeRoutes {
			_, err := call(ctr, "forge", "--route", route, "--function", "describe")
			requireErrRegexp(t, err, `argument \\*"region\\*" of type \\*"String!\\*" is required`)
		}
	})

	t.Run("a caller cannot load the secret a setting resolved", func(ctx context.Context, t *testctx.T) {
		loaded, err := call(workdir(t, clientSettingsCallerConfig(clientSettingsAll)), "probe")
		require.NoError(t, err)
		require.Contains(t, loaded, "mine-a", "the probe must load a secret that is in a recipe")
		require.NotContains(t, loaded, "s3cr3t")
	})

	// Settings that cannot name an object key the caller on the config alone,
	// so a new session reuses its result; an edit of the config does not.
	t.Run("a number setting caches across sessions until dagger.toml changes", func(ctx context.Context, t *testctx.T) {
		numbers := "\n[modules.shop.settings]\njobs = 4\n"
		ctr := workdir(t, clientSettingsCallerConfig(numbers))
		first := stamped(ctr, "us")
		require.Regexp(t, `^us 4 null at \d+$`, first)
		require.Equal(t, first, stamped(ctr, "us"))
		edited := ctr.WithNewFile("dagger.toml", clientSettingsCallerConfig(strings.Replace(numbers, "4", "5", 1)))
		require.Regexp(t, `^us 5 null at \d+$`, stamped(edited, "us"))
	})
}

const clientSettingsGreetOverlay = `
[[modules.shop.schema-overlay]]
object = "Shop"
function = "greet"
argument = "name"
default-value = "overlaid"
`

const clientSettingsGoScope = `
[modules.go]
source = "dagger.io/sdk/go"

[sdks.go]
module = "go"

[sdks.go.scopes.app]
clients = ["./shop"]
`

const clientSettingsOtherScopes = `
[modules.typescript]
source = "dagger.io/sdk/typescript"

[modules.python]
source = "dagger.io/sdk/python"

[sdks.typescript]
module = "typescript"

[sdks.typescript.scopes.web]
clients = ["./shop"]

[sdks.python]
module = "python"

[sdks.python.scopes.tool]
clients = ["./shop"]
# A dev engine serves a core that no published client library holds.
settings.generateLibraries = true
`

// clientSettingsProgram describes a Shop that it builds from os.Args: a
// region, and jobs, which 0 omits. Then it greets with the overlay's name.
const clientSettingsProgram = `package main

import (
	"context"
	"fmt"
	"os"
	"strconv"

	"app/internal/dagger/clients/shop"
)

func main() {
	region := os.Args[1]
	jobs, err := strconv.Atoi(os.Args[2])
	if err != nil {
		panic(err)
	}
	s := shop.New(shop.ShopOpts{Region: region, Jobs: jobs})
	out, err := s.Describe(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	greeting, err := s.Greet(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Print(out + " " + greeting)
}
`

const clientSettingsTypeScript = `import { connection } from "@dagger.io/connect"
import { shop } from "@dagger.io/shop"

await connection(async () => {
  console.log(await shop().describe(), await shop().greet())
})
`

const clientSettingsTSConfig = `{
  "compilerOptions": {
    "module": "nodenext",
    "target": "esnext",
    "strict": true,
    "skipLibCheck": true,
    "types": []
  },
  "include": ["main.ts"]
}
`

const clientSettingsPython = `import anyio

from dagger_clients.shop import shop


async def main():
    print(await shop().describe(), await shop().greet(), end="")


anyio.run(main)
`

// A program's generated client takes every setting-backed constructor
// argument and every argument a schema overlay targets as optional, and holds
// none of their values.
func (ModuleLoadingSuite) TestGeneratedClientSettings(ctx context.Context, t *testctx.T) {
	t.Run("Go, TypeScript and Python clients omit a setting-backed or overlaid argument", func(ctx context.Context, t *testctx.T) {
		c := connect(ctx, t)
		ctr := clientSettingsBase(t, c, clientSettingsShopModule+clientSettingsAll+clientSettingsGreetOverlay+clientSettingsGoScope+clientSettingsOtherScopes).
			WithNewFile("app/go.mod", "module app\n\ngo 1.23\n").
			WithNewFile("app/main.go", "package main\n\nfunc main() {}\n").
			WithExec([]string{"dagger", "generate", "-y"})
		for path, shape := range map[string]string{
			"app/internal/dagger/clients/shop/shop.gen.go":          "func New(opts ...ShopOpts) *Shop",
			"web/clients/shop/shop.gen.ts":                          "export function shop(opts?: ClientShopOpts): Shop",
			"tool/clients/shop/src/dagger_clients/shop/__init__.py": "def shop(*, region: str | None = None, jobs: int | None = None, token: Secret | None = None,",
		} {
			code, err := ctr.File(path).Contents(ctx)
			require.NoError(t, err)
			require.Contains(t, code, shape)
			require.NotContains(t, code, "eu-west-7")
			require.NotContains(t, code, "overlaid")
		}

		program := ctr.
			With(goCache(c)).
			WithNewFile("app/main.go", clientSettingsProgram).
			WithWorkdir("/work/app")
		for args, want := range map[string]string{" 0": "eu-west-7 4 ok hi overlaid", "us 2": "us 2 ok hi overlaid"} {
			region, jobs, _ := strings.Cut(args, " ")
			out, err := program.WithExec([]string{"dagger", "api", "with-session", "go", "run", ".", region, jobs}).Stdout(ctx)
			require.NoError(t, err, args)
			require.Equal(t, want, out, args)
		}

		work := ctr.Directory("/work")
		out, err := core.NewQuery(c).Container().From(nodeImage).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithMountedCache("/root/.npm", core.NewQuery(c).CacheVolume("npm-cache")).
			WithDirectory("/work", work).
			WithWorkdir("/work/web").
			WithEnvVariable("SHOP_TOKEN", "s3cr3t").
			WithNewFile("main.ts", clientSettingsTypeScript).
			WithNewFile("tsconfig.json", clientSettingsTSConfig).
			WithExec([]string{"npm", "install", "--no-audit", "--no-fund"}).
			WithExec([]string{"npm", "install", "--no-audit", "--no-fund", "tsx@4.19.2"}).
			WithExec([]string{"npx", "--no-install", "tsc", "--noEmit", "-p", "tsconfig.json"}).
			WithExec([]string{"dagger", "api", "with-session", "npx", "--no-install", "tsx", "main.ts"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "eu-west-7 4 ok hi overlaid\n", out)

		out, err = core.NewQuery(c).Container().From(pythonImage).
			WithMountedFile(testCLIBinPath, daggerCliFile(t, c)).
			WithDirectory("/work", work).
			WithWorkdir("/work/tool").
			WithEnvVariable("SHOP_TOKEN", "s3cr3t").
			WithNewFile("main.py", clientSettingsPython).
			WithExec([]string{"pip", "install", "--root-user-action=ignore", "./sdk", "./clients/core", "./clients/shop"}).
			WithExec([]string{"dagger", "api", "with-session", "python", "main.py"}).
			Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, "eu-west-7 4 ok hi overlaid", out)
	})
}
