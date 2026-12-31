package dangv2

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vito/dang/v2/pkg/dang"

	"github.com/dagger/dagger/core"
)

// A locked function is called on an object with no fields, and runs unless it reads one.
func TestLockedFunctionReadsNoField(t *testing.T) {
	t.Parallel()
	const probe = `
type Probe {
  arch: String! = "amd64"
  let sources: String!
  let containerSources: String
  let upper: String! = arch.toUpper

  new(sources: String!, containerSources: String = null) {
    self.sources = sources
    self.containerSources = containerSources
    self
  }

  let helper: String! { "helper" }
  let through: String! { sources }

  plan(packages: [String!]!): String! { helper + ":" + packages.join(",") }
  required: String! { sources }
  throughHelper: String! { through }
  throughSelf: String! { self.sources }
  nullable: String! { containerSources ?? "none" }
  defaulted: String! { arch }
  computed: String! { upper }
}
`
	ctx := dang.ContextWithVersion(t.Context(), dang.CurrentVersion)
	env, err := dang.RunDir(ctx, writeDangFiles(t, map[string]string{"main.dang": probe}), false)
	require.NoError(t, err)
	call := func(fn string, args ...*core.FunctionCallArgValue) (dang.Value, error) {
		return callDangFunction(ctx, env, &core.FunctionCall{
			ParentName: "Probe",
			Name:       fn,
			Parent:     core.JSON("{}"),
			InputArgs:  args,
			Locked:     true,
		}, dangModule{name: "probe", originalName: "probe"}, nil)
	}

	value, err := call("plan", &core.FunctionCallArgValue{Name: "packages", Value: core.JSON(`["git","curl"]`)})
	require.NoError(t, err)
	require.Equal(t, dang.StringValue{Val: "helper:git,curl"}, value)

	for fn, field := range map[string]string{
		"required":      "sources",
		"throughHelper": "sources",
		"throughSelf":   "sources",
		"nullable":      "containerSources",
		"defaulted":     "arch",
		"computed":      "upper",
	} {
		_, err := call(fn)
		require.ErrorContains(t, err, `function "`+fn+`" has the cache policy LOCK, so it can't read the field "`+field+`"`, fn)
	}
}

// The engine is told the defaults of a locked function's arguments, so it can be
// one only if they are literals.
func TestLiteralDefault(t *testing.T) {
	t.Parallel()
	const probe = `
enum Arch { AMD64 ARM64 }

let elsewhere: String! { "computed" }

type Probe {
  arch: Arch! { Arch.ARM64 }

  plan(
    branch: String! = "edge",
    none: String = null,
    count: Int! = 3,
    ratio: Float! = 0.5,
    all: Boolean! = true,
    packages: [String!]! = ["git", "curl"],
    empty: [String!]! = [],
    on: Arch! = Arch.AMD64,
    computed: String! = elsewhere,
    template: String! = "v${branch}",
    computedList: [String!]! = ["git", elsewhere],
    computedEnum: Arch! = self.arch,
    required: String!,
  ): String! { branch }
}
`
	ctx := dang.ContextWithVersion(t.Context(), dang.CurrentVersion)
	env, err := dang.RunDir(ctx, writeDangFiles(t, map[string]string{"main.dang": probe}), false)
	require.NoError(t, err)
	value, found, err := env.Lookup(ctx, "Probe")
	require.NoError(t, err)
	require.True(t, found)
	var params []*dang.FieldDecl
	for _, form := range value.(*dang.ConstructorFunction).ObjectBodyForms {
		if slot, ok := form.(*dang.FieldDecl); ok && slot.Name.Name == "plan" {
			params = functionParams(slot)
		}
	}
	require.Len(t, params, 13)

	for name, want := range map[string]string{
		"branch":   `"edge"`,
		"none":     `null`,
		"count":    `3`,
		"ratio":    `0.5`,
		"all":      `true`,
		"packages": `["git","curl"]`,
		"empty":    `[]`,
		"on":       `"AMD64"`,
	} {
		value, err := literalDefault(params, name)
		require.NoError(t, err, name)
		require.Equal(t, want, value.String(), name)
	}
	for _, name := range []string{"computed", "template", "computedList", "computedEnum"} {
		_, err := literalDefault(params, name)
		require.ErrorContains(t, err, `the default of its argument "`+name+`" must be a literal`)
	}
}
