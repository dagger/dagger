package schema

import (
	"bytes"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	codegenintrospection "github.com/dagger/dagger/cmd/codegen/introspection"
	"github.com/dagger/dagger/core"
)

func TestParseSourceMapGitBases(t *testing.T) {
	t.Parallel()
	demo := core.SourceMapGitBase{Module: "demo", HTMLRepoURL: "https://github.com/acme/demo", Commit: "c1"}
	azure := core.SourceMapGitBase{Module: "azure", HTMLRepoURL: "https://dev.azure.com/acme/proj/_git/azure", Commit: "c2"}

	bases, err := parseSourceMapGitBases([]string{demo.String(), azure.String()})
	require.NoError(t, err)
	require.Equal(t, []core.SourceMapGitBase{demo, azure}, bases)
	require.Equal(t, "demo\thttps://github.com/acme/demo\tc1", demo.String())

	bases, err = parseSourceMapGitBases(nil)
	require.NoError(t, err)
	require.Empty(t, bases)

	// A base that is not exactly a module, a URL and a commit, separated by
	// tabs, is an error and is not read as other values.
	for _, malformed := range []string{
		"",
		"demo",
		"demo\thttps://github.com/acme/demo",
		"demo\thttps://github.com/acme/demo\tc1\tc2",
		"\thttps://github.com/acme/demo\tc1",
		"demo https://github.com/acme/demo c1",
	} {
		_, err := parseSourceMapGitBases([]string{demo.String(), malformed})
		require.ErrorContains(t, err, "invalid source map git base", "%q", malformed)
	}

	_, err = parseSourceMapGitBases([]string{demo.String(), "demo\thttps://github.com/acme/fork\tc3"})
	require.ErrorContains(t, err, `two source map git bases for module "demo"`)
}

// sourceMapDirective is a @sourceMap directive as a schema JSON file writes
// it: its arguments are GraphQL text, and the ones a source map does not have
// are left out.
func sourceMapDirective(module, filename string, line, column int) *codegenintrospection.Directive {
	directive := &codegenintrospection.Directive{Name: "sourceMap"}
	add := func(name, value string) {
		directive.Args = append(directive.Args, &codegenintrospection.DirectiveArg{Name: name, Value: &value})
	}
	add("module", strconv.Quote(module))
	if filename != "" {
		add("filename", strconv.Quote(filename))
	}
	if line != 0 {
		add("line", strconv.Itoa(line))
	}
	if column != 0 {
		add("column", strconv.Itoa(column))
	}
	return directive
}

func TestAddSourceMapLinks(t *testing.T) {
	t.Parallel()
	demo := core.SourceMapGitBase{Module: "demo", HTMLRepoURL: "https://github.com/acme/demo", Commit: "c1"}
	azure := core.SourceMapGitBase{Module: "azure", HTMLRepoURL: "https://dev.azure.com/acme/proj/_git/azure", Commit: "c2"}

	experimental := `"because"`

	newSchema := func() *codegenintrospection.Schema {
		return &codegenintrospection.Schema{Types: codegenintrospection.Types{
			{
				Name: "Demo",
				Directives: codegenintrospection.Directives{
					{Name: "experimental", Args: []*codegenintrospection.DirectiveArg{{Name: "reason", Value: &experimental}}},
					sourceMapDirective("demo", "mod/main.go", 3, 1),
				},
				Fields: []*codegenintrospection.Field{{
					Name:       "greet",
					Directives: codegenintrospection.Directives{sourceMapDirective("demo", "mod/main.go", 5, 2)},
					Args: codegenintrospection.InputValues{{
						Name:       "who",
						Directives: codegenintrospection.Directives{sourceMapDirective("demo", "mod/main.go", 5, 20)},
					}},
				}},
				InputFields: []codegenintrospection.InputValue{{
					Name:       "in",
					Directives: codegenintrospection.Directives{sourceMapDirective("demo", "mod/main.go", 7, 2)},
				}},
				EnumValues: []codegenintrospection.EnumValue{{
					Name:       "FAST",
					Directives: codegenintrospection.Directives{sourceMapDirective("demo", "mod/main.go", 9, 2)},
				}},
			},
			{
				Name:       "Elsewhere", // a module that has no base
				Directives: codegenintrospection.Directives{sourceMapDirective("other", "mod/main.go", 1, 1)},
				Fields: []*codegenintrospection.Field{
					{Name: "madeUp", Directives: codegenintrospection.Directives{sourceMapDirective("demo", "", 0, 0)}},
				},
			},
			{
				Name:       "Azure",
				Directives: codegenintrospection.Directives{sourceMapDirective("azure", "pkg/x.go", 4, 3)},
			},
		}}
	}
	urls := func(schema *codegenintrospection.Schema) map[string]string {
		urls := map[string]string{}
		walkDirectives(schema, func(on string, directives codegenintrospection.Directives) {
			if sourceMap := directives.SourceMap(); sourceMap != nil {
				urls[on] = sourceMap.URL
			}
		})
		return urls
	}

	schema := newSchema()
	require.NoError(t, addSourceMapLinks(schema, []core.SourceMapGitBase{demo, azure}))
	require.Equal(t, map[string]string{
		"Demo":             "https://github.com/acme/demo/tree/c1/mod/main.go#L3",
		"Demo.greet":       "https://github.com/acme/demo/tree/c1/mod/main.go#L5",
		"Demo.greet(who)":  "https://github.com/acme/demo/tree/c1/mod/main.go#L5",
		"Demo.in":          "https://github.com/acme/demo/tree/c1/mod/main.go#L7",
		"Demo.FAST":        "https://github.com/acme/demo/tree/c1/mod/main.go#L9",
		"Elsewhere":        "", // no base for its module
		"Elsewhere.madeUp": "", // points into no file
		"Azure":            "https://dev.azure.com/acme/proj/_git/azure/commit/c2?path=/pkg/x.go",
	}, urls(schema))

	// The link is the last argument, as a source map wrote it, and only a
	// directive that gets one has it.
	demoDirective := schema.Types[0].Directives[1]
	require.Equal(t, "url", demoDirective.Args[len(demoDirective.Args)-1].Name)
	require.Len(t, demoDirective.Args, 5)
	require.Len(t, schema.Types[1].Directives[0].Args, 4, "no base for its module")
	require.Len(t, schema.Types[1].Fields[0].Directives[0].Args, 1, "points into no file")
	require.Len(t, schema.Types[0].Directives[0].Args, 1, "another directive")

	// A link survives the file that holds it: the reader that follows it finds
	// the URL, with the query string of an Azure DevOps one, as it was written.
	var written bytes.Buffer
	require.NoError(t, json.NewEncoder(&written).Encode(codegenintrospection.Response{Schema: schema}))
	var read codegenintrospection.Response
	require.NoError(t, json.Unmarshal(written.Bytes(), &read))
	for _, typ := range read.Schema.Types {
		if typ.Name == "Azure" {
			require.Equal(t, "https://dev.azure.com/acme/proj/_git/azure/commit/c2?path=/pkg/x.go", typ.Directives.SourceMap().Filelink())
		}
	}

	// With no bases the schema is as it was.
	untouched := newSchema()
	require.NoError(t, addSourceMapLinks(untouched, nil))
	require.Equal(t, newSchema(), untouched)

	// A base that makes no link is an error that names its module, not a
	// schema without it.
	broken := newSchema()
	err := addSourceMapLinks(broken, []core.SourceMapGitBase{{Module: "demo", HTMLRepoURL: "http://[::1", Commit: "c1"}})
	require.ErrorContains(t, err, `module "demo"`)
}

// The schema JSON file of the introspectionSchemaJson fields is the one a
// module's SDK is given, with the links of the client's, and its call names the
// commits as the client's does.
func TestCodegenSchemaJSONLinksTheCommitOfAGitModule(t *testing.T) {
	t.Parallel()
	f := newSourceMapLinkFixture(t)
	builder := f.builder(f.module("demo", gitModuleSourceAt("demo", "c1")))

	codegen, err := builder.SchemaIntrospectionJSONFileForCodegen(f.ctx)
	require.NoError(t, err)
	module, err := builder.SchemaIntrospectionJSONFileForModule(f.ctx)
	require.NoError(t, err)
	client, err := builder.SchemaIntrospectionJSONFileForClient(f.ctx)
	require.NoError(t, err)

	require.Equal(t, moduleSourceMapURLs("demo", "Demo", "demo", "c1"), sourceMapURLs(t, schemaFile(t, codegen), "demo"))
	require.ElementsMatch(t, frameArgNames(t, client), frameArgNames(t, codegen))
	require.NotEqual(t, schemaFile(t, client), schemaFile(t, codegen), "the client's file holds what modules do not see")

	// Without its links, it is the file the module's SDK is given.
	withoutLinks := func(contents []byte) []byte {
		var response codegenintrospection.Response
		require.NoError(t, json.Unmarshal(contents, &response))
		walkDirectives(response.Schema, func(_ string, directives codegenintrospection.Directives) {
			for _, directive := range directives {
				if directive.Name != "sourceMap" {
					continue
				}
				var args []*codegenintrospection.DirectiveArg
				for _, arg := range directive.Args {
					if arg.Name != "url" {
						args = append(args, arg)
					}
				}
				directive.Args = args
			}
		})
		out, err := json.Marshal(response)
		require.NoError(t, err)
		return out
	}
	require.True(t, bytes.Equal(withoutLinks(schemaFile(t, module)), withoutLinks(schemaFile(t, codegen))),
		"the file for code generation differs from the module's by more than the links")
}

// A builder's bases are its own modules that are loaded from git, by name, and
// the first of two modules with a name is the one its schema serves.
func TestSchemaBuilderSourceMapGitBases(t *testing.T) {
	t.Parallel()
	f := newSourceMapLinkFixture(t)
	builder := f.builder(
		f.module("zeta", gitModuleSourceAt("zeta", "z1")),
		f.module("alpha", &core.ModuleSource{Kind: core.ModuleSourceKindDir}),
		f.module("beta", gitModuleSourceAt("beta", "b1")),
		f.module("zeta", gitModuleSourceAt("fork", "z2")),
	)
	require.Equal(t, []core.SourceMapGitBase{
		{Module: "beta", HTMLRepoURL: "https://github.com/acme/beta", Commit: "b1"},
		{Module: "zeta", HTMLRepoURL: "https://github.com/acme/zeta", Commit: "z1"},
	}, builder.SourceMapGitBases())
	require.Empty(t, f.builder().SourceMapGitBases(), "the core API has no module source")
	var none *core.SchemaBuilder
	require.Empty(t, none.SourceMapGitBases())
}
