package schema

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	codegenintrospection "github.com/dagger/dagger/cmd/codegen/introspection"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// sourceMapLinkFixture builds modules whose source maps point into their files
// and the schema JSON files that a SchemaBuilder writes for them.
type sourceMapLinkFixture struct {
	t     *testing.T
	ctx   context.Context
	cache *dagql.Cache
	root  *core.Query
	dag   *dagql.Server
	// coreMod is the core API, which every schema holds.
	coreMod core.Mod
	n       int
}

func newSourceMapLinkFixture(t *testing.T) *sourceMapLinkFixture {
	t.Helper()
	ctx := t.Context()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "source-map-links", SessionID: "source-map-links"})
	server := &memoGrowthServer{
		currentTypeDefsTestServer: &currentTypeDefsTestServer{platform: core.Platform{OS: "linux", Architecture: "arm64"}},
		session:                   core.NewSchemaBuilderMemo(),
	}
	root := core.NewRoot(server)
	ctx = core.ContextWithQuery(ctx, root)
	base, err := NewCoreSchemaBase(ctx, server)
	require.NoError(t, err)
	dag, err := base.Fork(ctx, root, "")
	require.NoError(t, err)
	server.dag = dag
	return &sourceMapLinkFixture{t: t, ctx: ctx, cache: cache, root: root, dag: dag, coreMod: base.CoreMod("")}
}

func (f *sourceMapLinkFixture) sourceMap(module, filename string, line, column int) dagql.ObjectResult[*core.SourceMap] {
	f.t.Helper()
	var sourceMap dagql.ObjectResult[*core.SourceMap]
	require.NoError(f.t, f.dag.Select(f.ctx, f.dag.Root(), &sourceMap, dagql.Selector{Field: "sourceMap", Args: []dagql.NamedInput{
		{Name: "module", Value: dagql.Opt(dagql.String(module))},
		{Name: "filename", Value: dagql.String(filename)},
		{Name: "line", Value: dagql.Int(line)},
		{Name: "column", Value: dagql.Int(column)},
	}}))
	return sourceMap
}

func detachedSourceMapLinkResult[T dagql.Typed](t *testing.T, dag *dagql.Server, op string, value T) dagql.ObjectResult[T] {
	t.Helper()
	res, err := dagql.NewObjectResultForCall(value, dag, implementationScopedTestSyntheticCall(op, value))
	require.NoError(t, err)
	return res
}

// module is the module called name, loaded from src. Its source maps point into
// mod/main.go, and into no file for the object the engine made up:
//
//   - the object Name (the module's name, capitalized), whose constructor is
//     Query.name, at line 10, with the field message at line 11,
//   - the enum NameMode at line 20, with the value FAST at line 21,
//   - the object NameSynth, whose source map points into no file.
//
// Each object and enum is named after the module, so that one schema can hold
// several of them.
func (f *sourceMapLinkFixture) module(name string, src *core.ModuleSource) core.Mod {
	f.t.Helper()
	f.n++
	dag, t := f.dag, f.t
	op := func(what string) string { return fmt.Sprintf("source-map-links-%s-%s-%d", name, what, f.n) }

	str := detachedSourceMapLinkResult(t, dag, op("string"), &core.TypeDef{Kind: core.TypeDefKindString})
	message := core.NewFieldTypeDef("message", str, "", nil)
	message.SourceMap = dagql.NonNull(f.sourceMap(name, "mod/main.go", 11, 2))
	obj := core.NewObjectTypeDef(name, "", nil)
	obj.SourceMap = dagql.NonNull(f.sourceMap(name, "mod/main.go", 10, 6))
	obj.Fields = dagql.ObjectResultArray[*core.FieldTypeDef]{detachedSourceMapLinkResult(t, dag, op("message"), message)}
	objType := (&core.TypeDef{}).WithObjectTypeDef(detachedSourceMapLinkResult(t, dag, op("object"), obj))

	synth := core.NewObjectTypeDef(name+"-synth", "", nil)
	synth.SourceMap = dagql.NonNull(f.sourceMap(name, "", 0, 0))
	synthType := (&core.TypeDef{}).WithObjectTypeDef(detachedSourceMapLinkResult(t, dag, op("synth"), synth))

	fast := core.NewEnumMemberTypeDef("FAST", "FAST", "", nil, f.sourceMap(name, "mod/main.go", 21, 2))
	mode := core.NewEnumTypeDef(name+"-mode", "", f.sourceMap(name, "mod/main.go", 20, 6))
	mode.Members = dagql.ObjectResultArray[*core.EnumMemberTypeDef]{detachedSourceMapLinkResult(t, dag, op("fast"), fast)}
	modeType := (&core.TypeDef{}).WithEnumTypeDef(detachedSourceMapLinkResult(t, dag, op("mode"), mode))

	const session = "source-map-links"
	srcRes := attachDefinitionTestResult(t, f.ctx, f.cache, dag, session, op("source"), src)
	mod := &core.Module{
		NameField:    name,
		OriginalName: name,
		Source:       dagql.NonNull(srcRes),
		Deps:         core.NewSchemaBuilder(f.root, nil),
		ObjectDefs: dagql.ObjectResultArray[*core.TypeDef]{
			detachedSourceMapLinkResult(t, dag, op("object-type"), objType),
			detachedSourceMapLinkResult(t, dag, op("synth-type"), synthType),
		},
		EnumDefs: dagql.ObjectResultArray[*core.TypeDef]{detachedSourceMapLinkResult(t, dag, op("mode-type"), modeType)},
	}
	return core.NewUserMod(attachDefinitionTestResult(t, f.ctx, f.cache, dag, session, op("module"), mod))
}

// moduleSourceMapURLs are the urls that a schema file has on the source maps of
// the module that f.module made, when the module is loaded from repo at
// commit, or, if repo is empty, when it has no links.
func moduleSourceMapURLs(module, object, repo, commit string) map[string]string {
	url := func(line int) string {
		if repo == "" {
			return ""
		}
		return fmt.Sprintf("https://github.com/acme/%s/tree/%s/mod/main.go#L%d", repo, commit, line)
	}
	return map[string]string{
		"Query." + module:    url(10), // the constructor, which the object's source map describes
		object:               url(10),
		object + ".message":  url(11),
		object + "Mode":      url(20),
		object + "Mode.FAST": url(21),
		object + "Synth":     "", // points into no file
	}
}

func gitModuleSourceAt(repo, commit string) *core.ModuleSource {
	return &core.ModuleSource{
		Kind: core.ModuleSourceKindGit,
		Git:  &core.GitModuleSource{HTMLRepoURL: "https://github.com/acme/" + repo, Commit: commit},
	}
}

func (f *sourceMapLinkFixture) builder(mods ...core.Mod) *core.SchemaBuilder {
	return core.NewSchemaBuilder(f.root, append([]core.Mod{f.coreMod}, mods...))
}

// schemaFile is the contents of a schema JSON file.
func schemaFile(t *testing.T, file dagql.Result[*core.File]) []byte {
	t.Helper()
	require.NotNil(t, file.Self())
	lazy, ok := file.Self().Lazy.(*core.FileBlobLazy)
	require.True(t, ok, "the schema file holds its contents: %T", file.Self().Lazy)
	return lazy.Contents
}

// walkDirectives calls fn with the directives of each type, field, field
// argument, input field and enum value of a schema, and what they are on.
func walkDirectives(schema *codegenintrospection.Schema, fn func(on string, directives codegenintrospection.Directives)) {
	for _, typ := range schema.Types {
		fn(typ.Name, typ.Directives)
		for _, field := range typ.Fields {
			fn(typ.Name+"."+field.Name, field.Directives)
			for _, arg := range field.Args {
				fn(typ.Name+"."+field.Name+"("+arg.Name+")", arg.Directives)
			}
		}
		for _, field := range typ.InputFields {
			fn(typ.Name+"."+field.Name, field.Directives)
		}
		for _, value := range typ.EnumValues {
			fn(typ.Name+"."+value.Name, value.Directives)
		}
	}
}

// sourceMapURLs are the url arguments of the @sourceMap directives of module's
// types, fields, field arguments and enum values in a schema JSON file, by what
// they are on. An empty one is a directive that has no url.
func sourceMapURLs(t *testing.T, contents []byte, module string) map[string]string {
	t.Helper()
	var response codegenintrospection.Response
	require.NoError(t, json.Unmarshal(contents, &response))
	urls := map[string]string{}
	walkDirectives(response.Schema, func(on string, directives codegenintrospection.Directives) {
		if sourceMap := directives.SourceMap(); sourceMap != nil && sourceMap.Module == module {
			require.NotContains(t, urls, on)
			urls[on] = sourceMap.URL
			if sourceMap.URL != "" {
				require.Equal(t, sourceMap.URL, sourceMap.Filelink(), on)
			}
		}
	})
	return urls
}

// frameArgNames are the names of the arguments a result's call holds.
func frameArgNames(t *testing.T, file dagql.Result[*core.File]) []string {
	t.Helper()
	frame, err := file.ResultCall()
	require.NoError(t, err)
	var names []string
	for _, arg := range frame.Args {
		names = append(names, arg.Name)
	}
	return names
}

// A schema JSON file for a client has a link in the @sourceMap directives of
// the modules loaded from git, which names the commit. The module's own file, the
// one its SDK is given, has none, so that a module at another commit is given
// the same file. Both are made in one session, where the call that asks for the
// links names the commit and the call that does not is the same at both commits.
func TestClientSchemaJSONLinksTheCommitOfAGitModule(t *testing.T) {
	t.Parallel()
	f := newSourceMapLinkFixture(t)

	one := f.builder(f.module("demo", gitModuleSourceAt("demo", "c1")))
	two := f.builder(f.module("demo", gitModuleSourceAt("demo", "c2")))
	clientOne, err := one.SchemaIntrospectionJSONFileForClient(f.ctx)
	require.NoError(t, err)
	clientTwo, err := two.SchemaIntrospectionJSONFileForClient(f.ctx)
	require.NoError(t, err)
	require.Equal(t, moduleSourceMapURLs("demo", "Demo", "demo", "c1"), sourceMapURLs(t, schemaFile(t, clientOne), "demo"))
	require.Equal(t, moduleSourceMapURLs("demo", "Demo", "demo", "c2"), sourceMapURLs(t, schemaFile(t, clientTwo), "demo"),
		"the same schema at another commit has the links of that commit, not the first's")
	clientOneAgain, err := one.SchemaIntrospectionJSONFileForClient(f.ctx)
	require.NoError(t, err)
	require.Equal(t, moduleSourceMapURLs("demo", "Demo", "demo", "c1"), sourceMapURLs(t, schemaFile(t, clientOneAgain), "demo"),
		"the first commit's links answer again")

	moduleOne, err := one.SchemaIntrospectionJSONFileForModule(f.ctx)
	require.NoError(t, err)
	moduleTwo, err := two.SchemaIntrospectionJSONFileForModule(f.ctx)
	require.NoError(t, err)
	require.Equal(t, moduleSourceMapURLs("demo", "Demo", "", ""), sourceMapURLs(t, schemaFile(t, moduleOne), "demo"))
	require.Equal(t, schemaFile(t, moduleOne), schemaFile(t, moduleTwo), "the file a module's SDK is given is the same at both commits")

	require.ElementsMatch(t, []string{"hiddenTypes", "hiddenFields"}, frameArgNames(t, moduleOne),
		"the call that asks for no links is the call it was before the links existed")
	require.ElementsMatch(t, []string{"hiddenTypes", "hiddenFields", "sourceMapGitBases"}, frameArgNames(t, clientOne))

	// Nothing links a module that is not loaded from git, whatever other
	// modules the schema holds.
	mixed := f.builder(
		f.module("demo", gitModuleSourceAt("demo", "c3")),
		f.module("local", &core.ModuleSource{Kind: core.ModuleSourceKindDir}),
	)
	clientMixed, err := mixed.SchemaIntrospectionJSONFileForClient(f.ctx)
	require.NoError(t, err)
	require.Equal(t, moduleSourceMapURLs("demo", "Demo", "demo", "c3"), sourceMapURLs(t, schemaFile(t, clientMixed), "demo"))
	require.Equal(t, moduleSourceMapURLs("local", "Local", "", ""), sourceMapURLs(t, schemaFile(t, clientMixed), "local"))
}
