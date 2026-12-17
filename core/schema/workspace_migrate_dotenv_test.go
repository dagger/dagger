package schema

import (
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/client/secretprovider"
)

func TestDotEnvModuleDefaults(t *testing.T) {
	names := func(name string, entry workspace.ModuleEntry) []string {
		defaults, err := dotEnvModuleDefaults(t.Context(), name, entry, "go-toolchain", "go")
		require.NoError(t, err)
		vars, err := defaults.Variables(t.Context(), true)
		require.NoError(t, err)
		var names []string
		for _, v := range vars {
			names = append(names, v.Name)
		}
		return names
	}
	require.Equal(t, []string{"TEST_RACE", "TOOLCHAIN_TEST_RACE"}, names("GO_TOOLCHAIN_TEST_RACE", workspace.ModuleEntry{}))
	require.Equal(t, []string{"TEST_RACE"}, names("goToolchain_TEST_RACE", workspace.ModuleEntry{}))
	require.Equal(t, []string{"TEST_RACE"}, names("GO_TEST_RACE", workspace.ModuleEntry{}))
	require.Empty(t, names("TEST_RACE", workspace.ModuleEntry{}))
	require.Equal(t, []string{"TEST_RACE"}, names("TEST_RACE", workspace.ModuleEntry{Main: true}))
	require.Equal(t, []string{"TEST_RACE"}, names("TEST_RACE", workspace.ModuleEntry{Source: "."}))
}

// dotEnvTestModule is the greeter module. Greeter, its main object, takes a
// greeting, a count and a token, and has hello(name, token).
func dotEnvTestModule(t *testing.T) (*dagql.Server, *core.Module) {
	t.Helper()
	dag := workspaceSettingHintTypeTestDag(t)
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*core.Function]{Typed: &core.Function{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*core.FunctionArg]{Typed: &core.FunctionArg{}}))
	secret := objectTypeDef(t, dag, "Secret")
	fn := func(name string, args map[string]*core.TypeDef, order ...string) dagql.ObjectResult[*core.Function] {
		f := &core.Function{Name: name, OriginalName: name}
		for _, arg := range order {
			op := name + "-" + arg
			f.Args = append(f.Args, objectResult(t, dag, "arg-"+op, &core.FunctionArg{
				Name: arg, OriginalName: arg, TypeDef: objectResult(t, dag, "type-"+op, args[arg]),
			}))
		}
		return objectResult(t, dag, "fn-"+name, f)
	}
	str := &core.TypeDef{Kind: core.TypeDefKindString}
	greeter := objectResult(t, dag, "greeter", &core.ObjectTypeDef{
		Name:         "Greeter",
		OriginalName: "Greeter",
		Constructor: dagql.NonNull(fn("", map[string]*core.TypeDef{
			"greeting": str, "count": {Kind: core.TypeDefKindInteger}, "token": secret,
		}, "greeting", "count", "token")),
		Functions: dagql.ObjectResultArray[*core.Function]{
			fn("hello", map[string]*core.TypeDef{"name": str, "token": secret}, "name", "token"),
		},
	})
	return dag, &core.Module{
		NameField:    "greeter",
		OriginalName: "greeter",
		ObjectDefs:   dagql.ObjectResultArray[*core.TypeDef]{objectResult(t, dag, "greeter-def", (&core.TypeDef{}).WithObject(greeter))},
	}
}

func TestDotEnvSecretSchemesClassified(t *testing.T) {
	committable := []string{"env", "op", "doppler", "vault", "gcp", "aws+sm", "aws+ps"}
	for _, scheme := range hostSecretSchemes {
		require.NotContains(t, committable, scheme)
	}
	for _, scheme := range secretprovider.Schemes() {
		require.True(t, slices.Contains(hostSecretSchemes, scheme) || slices.Contains(committable, scheme),
			"decide whether a %s:// Secret may move to dagger.toml", scheme)
	}
}

func TestPlanDotEnv(t *testing.T) {
	dag, mod := dotEnvTestModule(t)
	config := []byte("[modules.greeter]\nsource = \"./greeter\"\nmain = true\n")
	loaded := func(own string) func() (*core.Module, []byte, error) {
		return func() (*core.Module, []byte, error) { return mod, []byte(own), nil }
	}
	greeter := func(load func() (*core.Module, []byte, error), settings map[string]any) dotEnvModule {
		return dotEnvModule{name: "greeter", entry: workspace.ModuleEntry{Source: "./greeter", Main: true, Settings: settings}, load: load}
	}
	toolchain := dotEnvModule{name: "greeter", entry: workspace.ModuleEntry{Source: "./greeter"}}
	plan := func(contents string, modules ...dotEnvModule) *dotEnvPlan {
		plan, err := planDotEnv(t.Context(), dag, config, []byte(contents), modules)
		require.NoError(t, err)
		return plan
	}

	p := plan("# greeter\nGREETING=bonjour\nGREETER_HELLO_NAME=a\x1b\vb\n", greeter(loaded(""), nil))
	require.Empty(t, p.kept)
	require.Equal(t, []string{
		"`GREETER_HELLO_NAME`: argument `name` of `Greeter.hello` in module `greeter`",
		"`GREETING`: constructor argument `greeting` of module `greeter`",
	}, p.moved)
	cfg, err := workspace.ParseConfig(p.config)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"greeting": "bonjour"}, cfg.Modules["greeter"].Settings)
	require.Equal(t, []workspace.SchemaOverlayEntry{
		{Object: "Greeter", Function: "hello", Argument: "name", DefaultValue: "a\x1b\vb"},
	}, cfg.Modules["greeter"].SchemaOverlay)

	for _, tc := range []struct {
		contents string
		module   dotEnvModule
		kept     []string
	}{
		{"GREETING=\"bonjour\nHELLO_NAME=x\n", greeter(loaded(""), nil), []string{"Dagger cannot parse a line of `.env`, so all of it stays"}},
		{"HELLO_NAME=a\xffb\n", greeter(loaded(""), nil), []string{"`HELLO_NAME`: dagger.toml cannot hold its value"}},
		{"GREETING=a\xffb\nCOUNT=3\n", greeter(loaded(""), nil), []string{
			"`COUNT`: another constructor argument of the module stays in .env",
			"`GREETING`: dagger.toml cannot hold its value",
		}},
		{"GREETING=bonjour\n", greeter(func() (*core.Module, []byte, error) {
			return nil, nil, errors.New("no SDK")
		}, nil), []string{"`GREETING`: Dagger cannot inspect module `greeter`"}},
		{"HELLO_NAME=monde\n", greeter(loaded("HELLO_NAME=world\n"), nil), []string{
			"`HELLO_NAME`: the module's own .env sets it too, and would override a schema-overlay default",
		}},
		{"GREETER_HELLO_NAME=monde\n", greeter(loaded("KEY=\"-----BEGIN KEY\ns3cr3t\n-----END KEY-----\"\nNAME = s3cr3t\n"), nil), []string{
			"`GREETER_HELLO_NAME`: Dagger cannot parse the own `.env` of module `greeter`",
		}},
		{"TOKEN=hunter2\nGREETING=bonjour\n", greeter(loaded(""), map[string]any{"count": int64(1)}), []string{
			"`TOKEN`: a Secret needs a <provider>:// reference",
		}},
		{"TOKEN=cmd://cat key\nHELLO_TOKEN=file:///key\n", greeter(loaded(""), nil), []string{
			"`HELLO_TOKEN`: a file:// Secret reads the host, which a committed dagger.toml should not do",
			"`TOKEN`: a cmd:// Secret reads the host, which a committed dagger.toml should not do",
		}},
		{"GREETING=a\nGREETER_GREETING=b\nHELLO_NAME=$USER\n", greeter(loaded(""), nil), []string{
			"`GREETER_GREETING`: other variables set the same argument to another value",
			"`GREETING`: other variables set the same argument to another value",
			"`HELLO_NAME`: its value expands a variable, which dagger.toml cannot do",
		}},
		{"GREETING=bonjour\nCOUNT=many\n", greeter(loaded(""), nil), []string{
			"`COUNT`: its value is no valid Int!",
			"`GREETING`: another constructor argument of the module stays in .env",
		}},
		{"PORT=8080\nDB_URL=x\n", greeter(loaded(""), nil), []string{"no installed module reads `DB_URL`, `PORT`"}},
		{"GREETING=env://LANG\n", greeter(loaded(""), nil), []string{
			"`GREETING`: a setting reads an env:// value from the caller's environment, where .env passed the text",
		}},
	} {
		p := plan(tc.contents, tc.module)
		require.Equal(t, tc.kept, p.kept, tc.contents)
		require.Equal(t, string(config), string(p.config), tc.contents)
	}

	toolchain.load = loaded("GREETING=hi\n")
	p = plan("GREETER_COUNT=3\nGREETER_HELLO_NAME=monde\n", toolchain)
	require.Equal(t, []string{
		"`GREETER_COUNT`: the module's own .env sets a constructor argument, which the runtime stops reading once the module has settings",
	}, p.kept)
	require.Len(t, p.moved, 1)

	p = plan("TOKEN=hunter2\nGREETING=bonjour\n", greeter(loaded(""), map[string]any{"count": int64(1)}))
	require.Equal(t, []string{"`GREETING`: constructor argument `greeting` of module `greeter`"}, p.hidden)

	helper := dotEnvModule{name: "helper", entry: workspace.ModuleEntry{Source: "./helper"}, load: func() (*core.Module, []byte, error) {
		t.Fatal("helper has no variable, so it does not load")
		return nil, nil, nil
	}}
	require.Len(t, plan("GREETING=bonjour\n", greeter(loaded(""), nil), helper).moved, 1)

	require.Equal(t, []string{"greeter", "helper", "myapp"}, dotEnvModuleNames(&modules.ModuleConfig{
		Blueprint:  &modules.ModuleConfigDependency{Name: "greeter"},
		Toolchains: []*modules.ModuleConfigDependency{{Name: "helper"}, {Name: "gone"}},
	}, &workspace.Config{Modules: map[string]workspace.ModuleEntry{
		"greeter": {Source: "./greeter"},
		"helper":  {Source: "./helper"},
		"go":      {Source: "go"},
		"myapp":   {Source: "."},
	}}))
}

func TestDotEnvReport(t *testing.T) {
	require.Equal(t, "## `.env` defaults\n"+
		"\nDagger moved these variables to `dagger.toml`: a constructor argument's default to a module setting, a function argument's to a schema-overlay entry.\n\n"+
		"- `GREETER_HELLO_NAME`: argument `name` of `Greeter.hello` in module `greeter`\n"+
		"\nThese variables set a constructor argument of a module that has settings in `dagger.json`, so they had no effect. Dagger did not migrate them.\n\n"+
		"- `LINT_STRICT`: constructor argument `strict` of module `lint`\n"+
		"\nACTION: These variables stay in `.env`. Review each one.\n\n"+
		"- no installed module reads `UNRELATED`\n",
		dotEnvReport(&dotEnvPlan{
			moved:  []string{"`GREETER_HELLO_NAME`: argument `name` of `Greeter.hello` in module `greeter`"},
			hidden: []string{"`LINT_STRICT`: constructor argument `strict` of module `lint`"},
			kept:   []string{"no installed module reads `UNRELATED`"},
		}))
}
