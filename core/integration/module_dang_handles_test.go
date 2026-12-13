package core

import (
	"context"
	"strings"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// handlesSource has the shape of a test module: a collection of packages, each
// with a nested collection of cases, whose items keep objects privately, the
// module's main object among them.
const handlesSource = `type View {
  pub prefix: String!

  new(prefix: String! = "unset") {
    self.prefix = prefix
    self
  }

  packages: Packages! {
    Packages(names: ["left", "right", "unused"], module: self)
  }

  let label(package: String!, case: String!): String! {
    prefix + "/" + package + "/" + case
  }
}

type Packages @collection {
  pub names: [String!]! @keys
  let module: View!

  lookup(name: String!): Package! @get {
    Package(name: name, module: module, files: directory.withNewFile("name", name))
  }
}

type Package {
  pub name: String!
  let module: View!
  let files: Directory!

  tests: Cases! {
    if (name == "unused") { raise "excluded parent evaluated" }
    Cases(names: ["Bar", "Foo", "Other"], package: self)
  }
}

type Cases @collection {
  pub names: [String!]! @keys
  let package: Package!

  lookup(name: String!): Case! @get {
    Case(name: name, package: package, cases: self)
  }
}

type Case {
  pub name: String!
  let package: Package!
  let cases: Cases!

  verify: Void @check {
    let got = package.files.file("name").contents
    if (got != package.name) { raise "wrong directory: " + got }
    if (JSON.encode({{files: package.files}}).contains("files") == false) { raise "directory not encoded" }
    if (cases.names.join(",") != "Bar,Foo") { raise "case view lost: " + cases.names.join(",") }
    let label = package.module.label(package: package.name, case: name)
    if (name == "Bar") { raise label + " failed" }
    if (label != "chosen/" + package.name + "/" + name) { raise "wrong label: " + label }
    null
  }
}
`

// A module's own objects reach its functions as engine objects, read where
// they run: selected collections stay selected, private fields and functions
// work on them, and concurrent checks sharing them each make their own engine
// requests.
func (DangSuite) TestModuleObjectHandles(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, handlesSource).
		WithNewFile("dagger.toml", "[modules.view]\nsource = \"./view\"\nentrypoint = true\n[modules.view.settings]\nprefix = \"chosen\"\n")

	out, err := base.With(daggerExecFail("--progress=report", "check", "--generated=false", "packages/tests/verify",
		"--view-package=left", "--view-package=right", "--view-case=Foo", "--view-case=Bar")).CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "chosen/left/Bar failed")
	require.Contains(t, out, "chosen/right/Bar failed")
	require.Contains(t, out, "2 passed")
	require.Contains(t, out, "2 failed")
	require.NotContains(t, out, "view lost")
	require.NotContains(t, out, "wrong ")
	require.NotContains(t, out, "excluded parent evaluated")
}

// privateObjectSource has a function that takes a Workspace, so that its
// result is keyed by what it holds, and that returns an object keeping one of
// the module's own objects in a private field.
const privateObjectSource = `type View {
  # Its label says only how the object was made: the object doesn't hold it.
  inner(label: String!, name: String! = "inner"): Inner! { Inner(name: name) }
}

type Inner {
  pub name: String!

  outer(ws: Workspace!): Outer! { Outer(inner: self) }
}

type Outer {
  let inner: Inner!

  # Run once for each Outer the engine takes for a different one, and not again
  # for one it takes for the same.
  minted: String! { UUID.v7 }
}
`

// An object of the module held in a private field is keyed by its fields, as
// it is in a public field, and not by the call that made it. Calls on the
// result of a function with a Workspace argument are keyed by what it holds, so
// the same object made by another call is the same key, and an object with
// other fields is not.
func (DangSuite) TestModuleObjectPrivateFieldKeys(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, privateObjectSource)

	// Each call is a session of its own on the same engine, so two calls
	// answer alike only when the second was taken from the first's.
	minted := func(args ...string) string {
		out, err := base.With(daggerCall(append(args, "outer", "minted")...)).Stdout(ctx)
		require.NoError(t, err)
		return strings.TrimSpace(out)
	}
	first := minted("inner", "--label=first")
	require.Len(t, first, 36)
	require.Equal(t, first, minted("inner", "--label=again"),
		"an object made by another call, with the same fields, is the same key")
	require.NotEqual(t, first, minted("inner", "--label=first", "--name=other"),
		"an object with other fields is another key")
}
