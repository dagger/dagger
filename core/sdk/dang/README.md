# Dang SDK version support

The engine embeds one Dang library, the `github.com/vito/dang/v2` line, and
evaluates every Dang module with it. A module's source is parsed as the Dang
language version it is written in: Dang keeps every language version since 1.0
in one interpreter, gating only the syntax that changed (see `dang.Version` in
`pkg/dang/version.go` upstream), so existing modules keep the semantics they
were written against. Dang 1.0 modules, once evaluated with the Dang v1 line
(vito/dang v1.0.1), run in Dang 1.0 mode (vito/dang v2.3.0 or later: earlier
releases reserved `rescue` and let the builtin `loop` win over a module's own).

## Versions

A Dang module has two versions, both on its `ModuleSource`:

- `EngineVersion`, its Dagger version: API view, naming rules, default
  function caching.
- `DangVersion`, its Dang language version, e.g. `"1.0"`, `"2.1"` or `"2.5"`.

Both come from the `dang.toml` governing the module's source, which the engine
reads itself (the runtime presets the Dagger import, so Dang skips the file's
`[imports]`). See `v2/version.go`:

- `[imports.Dagger] dagger = "vX.Y.Z"` is the engine version. It wins over the
  `engineVersion` of `dagger.json`; the engine warns when the two disagree.
  `dagger = true` keeps the `engineVersion`.
- `dang = "X.Y"` is the Dang version. Without one, it is pinned by the
  module's engine version (`DefaultModuleDangVersion`), to the Dang version
  engines of that version evaluated it as:

  | engine version                                               | Dang |
  | ------------------------------------------------------------ | ---- |
  | before `engine.MinimumDangV2ModuleVersion` (v0.21.5)         | 1.0  |
  | before `Dang25ModuleVersion` (v1.0.0-beta.28)                | 2.1  |
  | `Dang25ModuleVersion` and later                              | 2.5  |

  Dang 1.0 (`.{ }` is selection) is the language of the Dang v1 line these
  modules were written for. A manifest v2 entrypoint that declares no `dang`
  version is Dang 2.1 (`DefaultEntrypointDangVersion`), whatever its engine
  version.

Which `dang.toml`: the nearest one walking up from the source directory to the
module directory, never above it (`entrypoint.FindConfigFileInContext`), so the
result does not depend on how the module was loaded. Dang's own discovery walks
further, up to a `.git`; when it would reach a `dang.toml` above the module
directory, the source runs from an isolated copy (`dangSourceDir`), so the
engine's versions decide. For a manifest v2 module, the one governing its
entrypoint, with its own defaults (`ResolveEntrypointVersions`).

A config write (`dagger develop`, `install`, ...) keeps the manifest's own
`engineVersion` (`ModuleSource.ConfigEngineVersion`), not the one from
`dang.toml`, unless `withEngineVersion` explicitly overrides it. That override
survives source and SDK mutations within the API chain; a fresh load reads
`dang.toml` again.

A Dang 1.0 module builds its types with full inference (`dang.RunDir`) unless
it enables self calls explicitly, as the SDK of the Dang v1 line did; later
modules only declare them (`dang.DeclareDir`).

## Layout

- `../dang_sdk.go` (package `sdk`) — `dangSDK`, the `core.SDK` behavior, which
  scopes module sources before delegating to `dangv2.Impl`.
- `shared/` (package `dangshared`) — plumbing that does not depend on the Dang
  library (nested-client proxy server, client metadata, error conversion).
  Must never import `github.com/vito/dang` of any major.
- `v2/` (package `dangv2`) — the implementation, importing
  `github.com/vito/dang/v2`.

## What the engine can't hold

A module's top-level types and their public functions are its API, which has no
generics and gives a function no callbacks. So a module with a generic
top-level type, or a public function that takes a named block besides its last
one, does not load. A generic type declared in another type's body is not part
of the API, and works.

Between calls the engine keeps an object as its fields' values, from which the
SDK rebuilds it (`dangConverter.convertObject`), evaluating its type's body
again. What would not come back as it was is an error when the object is encoded
(`encodeDangResult`):

- A function held in a field, unless it is the field's default (`checkRebuilt`).
- A field's default function, even one never written, once a field it reads has
  changed. A default reads the fields its object was made with, so in
  `let hook = if (loud) { &shout } else { &ask }`, writing `loud` later doesn't
  change `hook`, where evaluating the default again would.
- An object whose type declares a type that reads a field which has changed
  since, for the same reason (`checkTypesUnchanged`). It is refused whether or
  not it holds an object of that type, since its methods can make one.
- An object of a type declared in another type's body, moved to another object
  of the latter, if its methods read a field that isn't certain to be the same
  in the two (`checkOwner`). It is rebuilt as part of the object it is in.

  Data, such as a string or a list of numbers, is compared. An object, a
  `Directory` say, counts as the same only if both hold the very same value,
  passed on from one variable (`sameValue`). Values rebuilt from two stored
  objects don't, even if their IDs match. So where `merge` moves such objects
  over, `Report(src).merge(Report(src))` can be stored, but storing `a.merge(b)`
  can fail for the same two reports once they have been stored themselves. What
  it answers within the function is right either way.

A field is written by an explicit `new()` too, so what `new()` sets has changed
from its default. Writing the value a field already has is no change. To be
stored, such a function or type has to be given what it needs instead of reading
the field: as an argument, a field of its own, or in a method.

An object of a type declared in another type's body that is held by an unrelated
type is rebuilt with its fields alone, and calling its methods is an error.

A call whose answer may not survive the engine runs in place instead
(`dangDispatcher`): one that takes a block, emits effects, or returns a type
that `survivesEngine` can't vouch for. A generic type can use a larger instance
of itself (`more: Tree[[a]]`), so anything that walks types, rather than a
value, has to look at a generic type's fields as declared and never instantiate
them in turn: it would not end, and nothing stops it but the engine's exit.

## A new Dang language version

Bump `github.com/vito/dang/v2`. Dang reads source whose version nothing
declares as its current version, so the engine pins every module that declares
none (see the table above): a module keeps the version it was written in when
Dang moves on. When the new version changes the meaning of existing source,
add a cut to `DefaultModuleDangVersion` at the first engine version that embeds
it, so modules written for that engine on default to it. The resolved version
keys the module source digest, so cached results built under one version never
answer for another.

A pin covers only what Dang gates on its language version. Changes Dang makes
to every version reach every module: from vito/dang v2.4.1, bare `JSON` in a
type is Dang's builtin JSON-text scalar, not Dagger's `JSON` scalar, which is
`Dagger.JSON` (convert between them with a cast). The module entrypoint
contract keeps bare `JSON`, as released engines declare it. Values display as
Dang literals (a Dagger object as its lazy query, not its ID) in `toString`,
interpolation and `print`. From vito/dang v2.5.0, interfaces declared in Dang
are structural, so a `case` or `rescue` arm after an arm on such an interface
may now be unreachable (an error), and a string holding `${` displays with the
`$` escaped inside a collection. Because a Dagger object of an interface's
shape satisfies it, a module can `raise` a `Dagger.Error!`: the function then
fails with that Error, values and all, as with `FunctionCall.returnError`, and
a rescued GraphQL error raised again as it was keeps its extensions (see
`v2/errors.go`). From vito/dang v2.6.0, which is still language version 2.5,
null passed for a field such as `n: Int! = 3` takes the default, methods can no
longer be assigned over, and `assert` takes a `Boolean!`.

In Go, a list or map is a `*dang.Type` from v2.6.0 on, as an object type is, and
a module can declare types of its own named `List` and `Map`. Ask
`dang.ListElem` and `dang.MapElem` before a `case *dang.Type`, and never go by
the name.

The Dang tools (`DangEval`, `DangCheck`) parse a snippet in the workspace
scope as `dang.CurrentVersion`, so their language moves with every bump; a
snippet in a module's scope is that module's version.

A new Dang major that breaks the v2 line's compatibility would need its own
package again; prefer a language version gate upstream.
