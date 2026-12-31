package core

import (
	"context"
	"time"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// handleCallsSource tells where each call ran by whether two of it answered
// alike: a call through the engine is cached, one in place mints again.
const handleCallsSource = `enum Color { RED GREEN }

interface Named {
  label: String!
}

type View {
  pub child: Thing!

  new() {
    self.child = Thing(label: "stored")
    self
  }

  mint: String! { UUID.v7 }

  @cache(policy: FunctionCachePolicy.NEVER)
  fresh: String! { UUID.v7 }

  make: Thing! { Thing(label: "made") }

  labeled(label: String!): Thing! { Thing(label: label) }

  takes(thing: Thing!): String! { thing.label + " " + UUID.v7 }

  takesAll(things: [Thing!]!): String! { things.map { thing => thing.label }.join(",") + " " + UUID.v7 }

  ignores(a: Container!, b: Container!, c: Container!, thing: Thing!): String! { UUID.v7 }

  secret: Secret! { Secret() }

  bad: Void @check { raise "bad check" }

  let hidden: String! { UUID.v7 }

  yielded(&body(minted: String!): String!): String! { body(UUID.v7) }

  paint(color: Color!, times: Int! = 1): Color! { color }

  several: [Thing!]! { [Thing(label: "one"), Thing(label: "two")] }

  maybe(there: Boolean!): Thing { if (there) { Thing(label: "there") } else { null } }

  named: Named! { Thing(label: "named") }

  boxed: Boxed! { Boxed(thing: Thing(label: "boxed")) }

  wrap: Wrapper! { Wrapper(files: directory.withNewFile("a", "b"), kept: directory.withNewFile("c", "d")) }

  selfCalls: Void {
    if (self.mint == self.mint) { raise "a call through self went through the engine" }
    if (mint == mint) { raise "a bare call went through the engine" }
    if (self.{{minted: mint}}.minted == self.{{minted: mint}}.minted) { raise "a selection through self went through the engine" }
    null
  }

  handleCalls: Void {
    let me = self
    if (me.mint != me.mint) { raise "a call on a handle ran in place" }
    if (me.{{minted: mint}}.minted != me.mint) { raise "a selection on a handle ran in place" }
    if (me.fresh == me.fresh) { raise "a function that is never cached was cached" }
    let minted = me.mint
    if (minted != minted) { raise "a result read twice ran twice" }
    if (me.hidden == me.hidden) { raise "a private function went through the engine" }
    null
  }

  # A function that takes a block gets it: it runs in place.
  blockCalls: Void {
    let me = self
    let got = me.yielded { minted => "got " + minted }
    if (got.hasPrefix("got ") == false) { raise "the block was not given: " + got }
    if (got == me.yielded { minted => "got " + minted }) { raise "a call with a block went through the engine" }
    null
  }

  announced: String! emits Announced! {
    let minted = UUID.v7
    emit Announced(minted)
    minted
  }

  # What a function emits reaches the caller's handler: it runs in place.
  handlerCalls: Void {
    let me = self
    let heard: [String!]! = []
    let got = me.announced handle {
      a: Announced! => heard += [a.text]
    }
    if (heard != [got]) { raise "the handler heard " + heard.join(",") }
    null
  }

  plainFrame: Frame! { Frame("x") }

  customFrame: Frame! { Frame("x") { text => "<" + text + ">" } }

  # The engine can't store a callback, so what returns one runs in place.
  callbackCalls: Void {
    let me = self
    if (me.plainFrame.show != "x") { raise "wrong default: " + me.plainFrame.show }
    if (me.customFrame.show != "<x>") { raise "the callback was lost: " + me.customFrame.show }
    null
  }

  hooked: Hooked! { Hooked("h") }

  hold: Hold! { Hold }

  nest: Nest! { Nest(n: 2) }

  pick: Pick! { Pick }

  outer: Outer! { Outer }

  grow: Grow! { Grow }

  # Each result is stored apart from the other calls'.
  reports: Reports! {
    let files = directory.withNewFile("f", "hello")
    Reports(Report("a", files), Report("b", files), Report("c", directory.withNewFile("f", "bye")))
  }

  # What an object holds that the engine would lose or change is as it is when
  # nothing goes through the engine.
  heldCalls: Void {
    let me = self
    let same(what: String!, onHandle: String!, direct: String!, want: String!): Void {
      if (direct != want) { raise what + " called directly: " + direct }
      if (onHandle != want) { raise what + " called on a handle: " + onHandle }
      null
    }
    same("a function written", me.hooked.asking.show, Hooked("h").asking.show, "h?")
    same("a nested type's callback", toString(me.hold.total), toString(Hold.total), "1003")
    same("a nested type reading a changed field", toString(me.nest.withN(n: 5).got), toString(Nest(n: 2).withN(n: 5).got), "6")
    same("a default reading a changed field", me.pick.withLoud.show, Pick.withLoud.show, "x?")
    let outer = me.outer
    if (outer.mint != outer.mint) { raise "a call returning a type with a self-contained nested type ran in place" }
    if (outer.got != 6) { raise "wrong nested object: " + toString(outer.got) }
    null
  }

  growCalls: Void {
    let me = self
    let grow = me.grow
    if (grow.mint != grow.mint) { raise "a call returning a type with a growing generic ran in place" }
    if (grow.got != 1) { raise "called on a handle: " + toString(grow.got) }
    if (Grow.got != 1) { raise "called directly: " + toString(Grow.got) }
    null
  }

  answers: Void {
    let me = self
    if (me.paint(color: Color.GREEN) != Color.GREEN) { raise "wrong enum" }
    let two = me.several
    if (two.map { thing => thing.label }.join(",") != "one,two") { raise "wrong list" }
    if (two[1].mint != two[1].mint) { raise "a call on a listed result ran in place" }
    if (me.maybe(there: false) != null) { raise "a null result is not null" }
    if (me.maybe(there: true) == null) { raise "a result is null" }
    # Built objects in interface slots would not come back from the engine, so
    # these run in place.
    if (me.named.label != "named") { raise "wrong interface result: " + me.named.label }
    if (me.boxed.label != "boxed") { raise "wrong boxed interface: " + me.boxed.label }
    if (me.wrap.files.file("a").contents != "b") { raise "wrong directory" }
    null
  }

  returned: Void {
    let me = self
    let made = me.make
    if (made.label != "made") { raise "wrong object: " + made.label }
    if (made.mint != made.mint) { raise "a call on a returned object ran in place" }
    if (me.takes(thing: made) != me.takes(thing: made)) { raise "a call given a handle ran in place" }
    let two = me.several
    if (me.takesAll(things: two) != me.takesAll(things: two)) { raise "a call given a list of handles ran in place" }
    let shadowing = me.secret
    if (shadowing.mint != shadowing.mint) { raise "a call on a type shadowing a core type ran in place" }
    null
  }

  keeper: Keeper! {
    let me = self
    Keeper(
      held: me.labeled(label: "held"),
      kept: me.labeled(label: "kept"),
      list: me.several,
      box: Box(inner: me.labeled(label: "boxed")),
      built: Thing(label: "built"),
    )
  }

  encodes: Void {
    let files = directory.withNewFile("a", "b")
    if (JSON.encode({{files: files}}).contains("files") == false) { raise "directory not encoded as JSON" }
    if (YAML.encode({{files: files}}).contains("files") == false) { raise "directory not encoded as YAML" }
    if (TOML.encode({{files: files}}).contains("files") == false) { raise "directory not encoded as TOML" }
    null
  }

  plainValues: Void {
    let built = Thing(label: "built")
    if (built.mint == built.mint) { raise "a call on a built object went through the engine" }
    let me = self
    let made = me.make
    let changed = made
    changed.label = "changed"
    if (changed.mint == changed.mint) { raise "a call on a changed object went through the engine" }
    if (child.mint == child.mint) { raise "a call on an object built into a handle went through the engine" }
    if (me.takes(thing: built) == me.takes(thing: built)) { raise "a call given a built object went through the engine" }
    if (me.takesAll(things: [made, built]) == me.takesAll(things: [made, built])) { raise "a call given a list with a built object went through the engine" }
    # A call that runs in place asks no argument for its ID, which here fails,
    # in whatever order it looks at them.
    let broken = container.from("!!")
    let ran = [1, 2, 3, 4, 5, 6, 7, 8].map { i => me.ignores(a: broken, b: broken, c: broken, thing: built) }
    if (ran.length != 8) { raise "not every call ran" }
    null
  }

  failingCheck: String! {
    let me = self
    {
      me.bad
      "no error"
    } rescue {
      err: Error! => err.message
    }
  }

  packages: Packages! { Packages(names: ["kept", "dropped"]) }

  stamped(name: String! = "stamp"): Changeset! @generate {
    directory.withNewFile(name, UUID.v7).changes(directory)
  }

  generatorCalls: Void {
    let me = self
    let changes = me.stamped
    let first = changes.layer.file("stamp").contents
    if (changes.layer.file("stamp").contents != first) { raise "a generator's result read twice ran twice" }
    if (me.stamped.layer.file("stamp").contents != first) { raise "a generator call on a handle ran in place" }
    if (me.stamped(name: "other").layer.file("other").contents != me.stamped(name: "other").layer.file("other").contents) {
      raise "a generator call with an argument ran in place"
    }
    null
  }

  scoped(ws: Workspace): String! { UUID.v7 }

  # The engine gives ws to a caller outside the module that leaves it out.
  workspaceCalls(ws: Workspace): Void {
    let me = self
    if (me.scoped == me.scoped) { raise "a call that left out a Workspace went through the engine" }
    if (me.scoped(ws: null) != me.scoped(ws: null)) { raise "a call given a null Workspace ran in place" }
    if (me.scoped(ws: ws) != me.scoped(ws: ws)) { raise "a call given a Workspace ran in place" }
    null
  }
}

type Thing implements Named {
  pub label: String!
  mint: String! { UUID.v7 }
}

type Announced {
  text: String!
}

type Frame {
  text: String!
  &render(text: String!): String! = { text => text }

  show: String! { render(text) }
}

let shout(s: String!): String! { s + "!" }

let ask(s: String!): String! { s + "?" }

type Hooked {
  text: String!
  let hook = &shout

  asking: Hooked! { hook = &ask; self }
  show: String! { hook(text) }
}

type Hold {
  type Adder {
    &add(x: Int!): Int! = { x => x }
    f: Int! { add(3) }
  }

  let held = Adder { x => x + 1000 }

  total: Int! { held.f }
}

type Nest {
  n: Int!
  label: String! = ""

  type Inner {
    x: Int!
    scaled: Int! { x * n }
  }

  let held = Inner(3)

  withN(n: Int!): Nest! { self.n = n; self }
  withLabel(label: String!): Nest! { self.label = label; self }
  got: Int! { held.scaled }
}

# Its nested type reads none of its fields.
type Outer {
  n: Int! = 5

  type Inner {
    x: Int!
    n: Int! = 2
    scaled: Int! { x * n }
  }

  let held = Inner(3)

  mint: String! { UUID.v7 }
  got: Int! { held.scaled }
}

# Its nested type has no end of instances.
type Grow {
  type Tree[a] {
    value: a
    more: Tree[[a]] = null
    depth: Int! { if (more == null) { 1 } else { 1 + more.depth } }
  }

  let held = Tree(3)

  mint: String! { UUID.v7 }
  got: Int! { held.depth }
}

# Its sections read its files.
type Report {
  title: String!
  let files: Directory!

  type Section {
    title: String!
    text: String! { title + " " + files.file("f").contents }
  }

  let sections = [Section(title)]

  merge(other: Report!): Report! { sections += other.sections; self }
  got: String! { sections.map { section => section.text }.join(",") }
}

type Reports {
  let a: Report!
  let b: Report!
  let c: Report!

  got: String! { a.merge(b).got }
  gotOther: String! { a.merge(c).got }
  merged: Report! { a.merge(b) }
  mergedOther: Report! { a.merge(c) }
  mergedAtOnce: Report! {
    let files = directory.withNewFile("f", "hello")
    Report("a", files).merge(Report("b", files))
  }
}

type Pick {
  let loud = false
  let label = ""
  let hook = if (loud) { &shout } else { &ask }

  withLoud: Pick! { loud = true; self }
  withLabel: Pick! { label = "y"; self }
  show: String! { hook("x") }
}

type Boxed {
  let thing: Named!

  label: String! { thing.label }
}

# A name that shadows a core type's.
type Secret {
  mint: String! { UUID.v7 }
}

# A handle stored in a field is still a handle; an object built into one is
# part of its data.
type Keeper {
  pub held: Thing!
  let kept: Thing!
  pub list: [Thing!]!
  pub box: Box!
  pub built: Thing!

  stored: Void {
    if (held.mint != held.mint) { raise "a call on a handle kept in a public field ran in place" }
    if (kept.mint != kept.mint) { raise "a call on a handle kept in a private field ran in place" }
    if (list[1]!.mint != list[1]!.mint) { raise "a call on a handle kept in a list ran in place" }
    if (box.inner.mint != box.inner.mint) { raise "a call on a handle kept in a built object ran in place" }
    if (built.mint == built.mint) { raise "a call on an object built into a handle went through the engine" }
    null
  }
}

type Box {
  pub inner: Thing!
}

type Wrapper {
  pub files: Directory!
  let kept: Directory!

  inner: String! { kept.file("c").contents }
}

type Packages @collection {
  pub names: [String!]! @keys
  lookup(name: String!): Package! @get { Package(name: name) }
}

type Package {
  pub name: String!

  verify(selection: Packages!): Void @check {
    let found = selection.lookup(name: name)
    if (found.name != name) { raise "wrong package: " + found.name }
    let refused = {
      selection.lookup(name: "dropped").name
    } rescue {
      err: Error! => err.message
    }
    if (refused.contains("does not contain key") == false) { raise "left out key answered: " + refused }
    null
  }
}
`

// A module's code calls the public functions of the objects the engine can
// name through the engine, and everything else in place.
func (DangSuite) TestModuleObjectCalls(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, handleCallsSource)

	out, err := base.With(daggerQuery(`{ selfCalls handleCalls blockCalls handlerCalls callbackCalls heldCalls returned plainValues answers encodes failingCheck }`)).Stdout(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "bad check")

	out, err = base.With(daggerQuery(`{ keeper { stored } }`)).Stdout(ctx)
	require.NoError(t, err, out)

	// A default callback is made again for each call. One the engine would
	// lose is an error.
	out, err = base.With(daggerQuery(`{ plainFrame { show } }`)).Stdout(ctx)
	require.NoError(t, err, out)
	require.JSONEq(t, `{"plainFrame":{"show":"x"}}`, out)
	_, err = base.With(daggerQuery(`{ customFrame { show } }`)).Stdout(ctx)
	requireErrOut(t, err, "is a function, which the engine cannot store")

	// Each stored between calls: as it was, or refused.
	out, err = base.With(daggerQuery(`{
	  hooked { show }
	  nest { got withLabel(label: "y") { got } }
	  pick { show withLabel { show } }
	  reports { got gotOther mergedAtOnce { got } }
	}`)).Stdout(ctx)
	require.NoError(t, err, out)
	require.JSONEq(t, `{
	  "hooked": {"show": "h!"},
	  "nest": {"got": 6, "withLabel": {"got": 6}},
	  "pick": {"show": "x?", "withLabel": {"show": "x?"}},
	  "reports": {"got": "a hello,b hello", "gotOther": "a hello,c bye", "mergedAtOnce": {"got": "a hello,b hello"}}
	}`, out)
	for query, refused := range map[string]string{
		`{ hooked { asking { show } } }`:   `is a function, which the engine cannot store`,
		`{ hold { total } }`:               `is a function, which the engine cannot store`,
		`{ nest { withN(n: 5) { got } } }`: `reads "n", which has changed since the object was made, so the engine cannot store it`,
		`{ pick { withLoud { show } } }`:   `reads "loud", which has changed since the object was made, so the engine cannot store it`,
		// Reports stored apart may hold the same directory, which isn't
		// known without asking the engine.
		`{ reports { merged { got } } }`:      `it belongs to another Report, whose "files" its methods read, so the engine cannot store it here`,
		`{ reports { mergedOther { got } } }`: `it belongs to another Report, whose "files" its methods read, so the engine cannot store it here`,
	} {
		out, err := base.With(daggerQuery(query)).Stdout(ctx)
		require.Error(t, err, "%s: %s", query, out)
		requireErrOut(t, err, refused)
	}

	// An object the module built, holding engine values not run yet.
	out, err = base.With(daggerQuery(`{ wrap { files { entries } inner } }`)).Stdout(ctx)
	require.NoError(t, err, out)
	require.JSONEq(t, `{"wrap":{"files":{"entries":["a"]},"inner":"d"}}`, out)

	out, err = base.With(daggerExec("--progress=report", "check", "--generated=false", "packages/verify", "--view-package=kept")).CombinedOutput(ctx)
	require.NoError(t, err, out)
	require.Contains(t, out, "1 passed")

	out, err = base.With(daggerQuery(`{ generatorCalls workspaceCalls }`)).Stdout(ctx)
	require.NoError(t, err, out)

	// Before core.GeneratorProjectionVersion a generator's own field returns
	// its Changeset.
	out, err = base.
		WithNewFile("view/dagger-module.toml", "name = \"view\"\nengineVersion = \"v1.0.0-beta.31\"\n[runtime]\nsource = \"dang\"\n").
		With(daggerQuery(`{ generatorCalls }`)).Stdout(ctx)
	require.NoError(t, err, out)
}

// Whether a call goes through the engine is settled in the end for a type with
// no end of instances. It once wasn't, so this has a time to finish in.
func (DangSuite) TestModuleObjectCallsGrowingGeneric(ctx context.Context, t *testctx.T) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, handleCallsSource)

	out, err := base.With(daggerQuery(`{ grow { got } }`)).Stdout(ctx)
	require.NoError(t, err, out)
	require.JSONEq(t, `{"grow":{"got":1}}`, out)

	out, err = base.With(daggerQuery(`{ growCalls }`)).Stdout(ctx)
	require.NoError(t, err, out)
}

// A check of a module from before the v1 API runs its own field, which returns
// the container as written: calling it runs nothing the caller didn't ask for.
func (DangSuite) TestModuleObjectCallsOlderCheck(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	base := artifactViewWorkspace(t, c, `type View {
  broken: Container! @check { container.from("`+alpineImage+`").withExec(["false"]) }

  discard: String! {
    let me = self
    let unused = me.broken
    "not run"
  }
}
`).WithNewFile("view/dagger-module.toml", "name = \"view\"\nengineVersion = \"v0.19.0\"\n[runtime]\nsource = \"dang\"\n")

	out, err := base.With(daggerQuery(`{ discard }`)).Stdout(ctx)
	require.NoError(t, err, out)
	require.JSONEq(t, `{"discard":"not run"}`, out)
}
