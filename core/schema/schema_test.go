package schema

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"gotest.tools/v3/golden"

	codegenintrospection "github.com/dagger/dagger/cmd/codegen/introspection"
	"github.com/dagger/dagger/cmd/codegen/introspection/sdl"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

// TestReevaluateDirectiveGatedByView checks that @reevaluate, its declaration
// and its uses, appears only in the API views of engine versions from
// v1.0.0-beta.17. Module schemas use engine.ModuleAPIViewVersion, which gives
// every v1.0.0 prerelease before engine.PrereleaseViewsVersion one view past
// that gate: modules pinned to v0.x keep a schema without @reevaluate, and v1
// modules see it.
func TestReevaluateDirectiveGatedByView(t *testing.T) {
	ctx := context.Background()
	baseCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, baseCache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "reevaluate-view-client",
		SessionID: "reevaluate-view-session",
	})
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)

	uses := func(schema *ast.Schema) int {
		n := 0
		for _, def := range schema.Types {
			for _, field := range def.Fields {
				if field.Directives.ForName("reevaluate") != nil {
					n++
				}
			}
		}
		return n
	}
	for _, tc := range []struct {
		engineVersion string
		declared      bool
	}{
		{engineVersion: "v0.21.6", declared: false},
		{engineVersion: "v1.0.0-beta.16", declared: true},
		{engineVersion: "v1.0.0-beta.17", declared: true},
	} {
		view := call.View(engine.ModuleAPIViewVersion(tc.engineVersion))
		dag, err := coreSchemaBase.Fork(ctx, root, view)
		require.NoError(t, err)
		schema := dag.SchemaForView(view)
		if tc.declared {
			require.Contains(t, schema.Directives, "reevaluate", tc.engineVersion)
			require.NotNil(t, schema.Types["Address"].Fields.ForName("container").Directives.ForName("reevaluate"), tc.engineVersion)
		} else {
			require.NotContains(t, schema.Directives, "reevaluate", tc.engineVersion)
			require.Zero(t, uses(schema), tc.engineVersion)
		}
	}
}

func TestLLMSystemPromptViews(t *testing.T) {
	const released = "v1.0.0-beta.32"
	ctx, srv := newNestingTestServer(t, released)
	fields := srv.SchemaForView(released).Types["LLM"].Fields
	require.NotNil(t, fields.ForName("withoutDefaultSystemPrompt"))
	require.Equal(t, "Clear the user-added system prompts, keeping only the default system prompt.", fields.ForName("withoutSystemPrompts").Description)

	// The legacy toggle must leave explicit prompts intact.
	var llm dagql.ObjectResult[*core.LLM]
	require.NoError(t, srv.Select(ctx, srv.Root(), &llm,
		dagql.Selector{Field: "llm", View: released, Args: []dagql.NamedInput{{Name: "model", Value: dagql.Opt(dagql.NewString("test"))}}},
		dagql.Selector{Field: "withSystemPrompt", View: released, Args: []dagql.NamedInput{{Name: "prompt", Value: dagql.NewString("explicit")}}},
		dagql.Selector{Field: "withoutDefaultSystemPrompt", View: released},
	))
	require.Len(t, llm.Self().Messages, 1)
	require.Equal(t, "explicit", llm.Self().Messages[0].TextContent())

	fields = srv.SchemaForView("v1.0.0-beta.33").Types["LLM"].Fields
	require.Nil(t, fields.ForName("withoutDefaultSystemPrompt"))
	require.Equal(t, "Clear all system prompts.", fields.ForName("withoutSystemPrompts").Description)
}

func TestSearchArgumentDocsViews(t *testing.T) {
	for _, view := range []call.View{"v1.0.0-beta.32", "v1.0.0-beta.33"} {
		_, srv := newNestingTestServer(t, view)
		schema := srv.SchemaForView(view)
		for _, name := range []string{"Directory", "File", "Workspace"} {
			search := schema.Types[name].Fields.ForName("search")
			require.NotNil(t, search, "%s %s", view, name)
			pattern := search.Arguments.ForName("pattern")
			limit := search.Arguments.ForName("limit")
			require.NotNil(t, pattern, "%s %s", view, name)
			require.NotNil(t, limit, "%s %s", view, name)
			if view == "v1.0.0-beta.32" {
				require.Equal(t, "The text to match.", pattern.Description, name)
				require.Equal(t, "Limit the number of results to return", limit.Description, name)
			} else {
				for _, arg := range []*ast.ArgumentDefinition{pattern, limit} {
					require.Contains(t, arg.Description, "2000 results", "%s %s", name, arg.Name)
					require.Contains(t, arg.Description, "8 MiB", "%s %s", name, arg.Name)
				}
			}
		}
	}
}

// File.sync's keyByContent is in views from v1.0.0-beta.26, the version
// gobuild's generated entrypoint declares for its calls.
func TestFileSyncKeyByContentView(t *testing.T) {
	ctx := context.Background()
	baseCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, baseCache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "file-sync-view-client",
		SessionID: "file-sync-view-session",
	})
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	for _, tc := range []struct {
		engineVersion string
		has           bool
	}{
		{engineVersion: "v1.0.0-beta.25", has: false},
		{engineVersion: "v1.0.0-beta.26", has: true},
	} {
		view := call.View(engine.ModuleAPIViewVersion(tc.engineVersion))
		dag, err := coreSchemaBase.Fork(ctx, root, view)
		require.NoError(t, err)
		sync := dag.SchemaForView(view).Types["File"].Fields.ForName("sync")
		require.NotNil(t, sync, tc.engineVersion)
		if tc.has {
			require.NotNil(t, sync.Arguments.ForName("keyByContent"), tc.engineVersion)
		} else {
			require.Nil(t, sync.Arguments.ForName("keyByContent"), tc.engineVersion)
		}
	}
}

func TestBaseSchemaAllowlist(t *testing.T) {
	// base_schema.json is the public API surface visible to the oldest supported
	// module view. New APIs should not appear here unless they are intentionally
	// available to historical module versions.
	ctx := context.Background()
	baseCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, baseCache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "base-schema-client",
		SessionID: "base-schema-session",
	})
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	dag, err := coreSchemaBase.Fork(ctx, root, "")
	require.NoError(t, err)

	gotBytes, err := getSchemaJSON(nil, nil, baseSchemaView(), dag)
	require.NoError(t, err)
	var got strings.Builder
	sdl.Format(&got, decodeSchemaResponse(t, gotBytes).Schema)

	golden.Assert(t, got.String(), "base_schema.graphqls",
		"base schema allowlist mismatch. New public APIs must specify version visibility with "+
			"View(AfterVersion(<next release version from internal/version/VERSION>)). "+
			"For intentional changes to the base view, regenerate with "+
			"`go test ./core/schema -run TestBaseSchemaAllowlist -update`.")
}

func TestGitBundleSchema(t *testing.T) {
	ctx := context.Background()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "git-bundle-schema-client",
		SessionID: "git-bundle-schema-session",
	})
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	dag, err := coreSchemaBase.Fork(ctx, root, "v1.0.0")
	require.NoError(t, err)
	fullJSON, err := getSchemaJSON(nil, nil, dag.View, dag)
	require.NoError(t, err)
	schema := decodeSchemaResponse(t, fullJSON).Schema

	bundleType := schema.Types.Get("GitBundle")
	require.NotNil(t, bundleType)
	for _, name := range []string{"version", "objectFormat", "refs", "prerequisiteShas", "validate", "asFile"} {
		require.NotNil(t, schemaField(bundleType, name), name)
	}
	bundleRefType := schema.Types.Get("GitBundleRef")
	require.NotNil(t, bundleRefType)
	require.NotNil(t, schemaField(bundleRefType, "name"))
	require.NotNil(t, schemaField(bundleRefType, "sha"))
	require.NotNil(t, schemaField(schema.Types.Get("File"), "asGitBundle"))

	repositoryType := schema.Types.Get("GitRepository")
	bundleField := schemaField(repositoryType, "bundle")
	require.NotNil(t, bundleField)
	require.Equal(t, "GitRef", schemaArgument(t, bundleField, "base").Directives.ExpectedType())
	withBundleField := schemaField(repositoryType, "withBundle")
	require.NotNil(t, withBundleField)
	require.Equal(t, "GitBundle", schemaArgument(t, withBundleField, "bundle").Directives.ExpectedType())
}

func TestGitBranchFilteringSchema(t *testing.T) {
	ctx := context.Background()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.Close(context.Background())) })
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "branch-filtering", SessionID: "branch-filtering"})
	srv := &currentTypeDefsTestServer{}
	base, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	for _, view := range []call.View{baseSchemaView(), "v1.0.0"} {
		dag, err := base.Fork(ctx, core.NewRoot(srv), view)
		require.NoError(t, err)
		data, err := getSchemaJSON(nil, nil, view, dag)
		require.NoError(t, err)
		schema := decodeSchemaResponse(t, data).Schema
		if view == baseSchemaView() {
			require.Nil(t, schema.Types.Get("GitRemote"))
			require.Nil(t, schemaField(schema.Types.Get("GitRepository"), "defaultRemote"))
			require.Nil(t, schemaField(schema.Types.Get("GitRef"), "contains"))
			continue
		}
		remote := schema.Types.Get("GitRemote")
		require.NotNil(t, remote)
		for _, name := range []string{"id", "name", "repository"} {
			require.NotNil(t, schemaField(remote, name), name)
		}
		for _, name := range []string{"remotes", "remote", "defaultRemote"} {
			require.NotNil(t, schemaField(schema.Types.Get("GitRepository"), name), name)
		}
		contains := schemaField(schema.Types.Get("GitRef"), "contains")
		require.NotNil(t, contains)
		require.Equal(t, "GitRef", schemaArgument(t, contains, "other").Directives.ExpectedType())
	}
}

func schemaArgument(t *testing.T, field *codegenintrospection.Field, name string) *codegenintrospection.InputValue {
	t.Helper()
	for i := range field.Args {
		if field.Args[i].Name == name {
			return &field.Args[i]
		}
	}
	require.Failf(t, "missing GraphQL argument", "expected argument %q on field %q", name, field.Name)
	return nil
}

func TestWorkspaceSnapshotSchema(t *testing.T) {
	ctx := context.Background()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID: "snapshot-schema-client", SessionID: "snapshot-schema-session",
	})
	srv := &currentTypeDefsTestServer{}
	base, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	for _, view := range []call.View{baseSchemaView(), "v1.0.0"} {
		dag, err := base.Fork(ctx, core.NewRoot(srv), view)
		require.NoError(t, err)
		data, err := getSchemaJSON(nil, nil, view, dag)
		require.NoError(t, err)
		ws := decodeSchemaResponse(t, data).Schema.Types.Get("Workspace")
		if ws == nil {
			require.Equal(t, baseSchemaView(), view)
			continue
		}
		require.Nil(t, schemaField(ws, "sync"))
		for _, iface := range ws.Interfaces {
			require.NotEqual(t, "Syncer", iface.Name, "workspace capture must be explicit")
		}
		field := schemaField(ws, "snapshot")
		if view == baseSchemaView() {
			require.Nil(t, field)
			continue
		}
		require.NotNil(t, field)
		require.Empty(t, field.Args)
		require.Equal(t, codegenintrospection.TypeKindNonNull, field.TypeRef.Kind)
		require.Equal(t, "Workspace", field.TypeRef.OfType.Name)
	}
}

func TestWorkspaceClientSDKSchema(t *testing.T) {
	ctx := context.Background()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID: "client-sdk-schema-client", SessionID: "client-sdk-schema-session",
	})
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	base, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	for _, view := range []call.View{baseSchemaView(), "v1.0.0"} {
		dag, err := base.Fork(ctx, root, view)
		require.NoError(t, err)
		data, err := getSchemaJSON(nil, nil, view, dag)
		require.NoError(t, err)
		ws := decodeSchemaResponse(t, data).Schema.Types.Get("Workspace")
		if view == baseSchemaView() {
			if ws != nil {
				require.Nil(t, schemaField(ws, "withClient"))
				require.Nil(t, schemaField(ws, "withoutClient"))
			}
			continue
		}
		require.NotNil(t, ws)
		for _, name := range []string{"withClient", "withoutClient"} {
			field := schemaField(ws, name)
			require.NotNil(t, field)
			require.False(t, schemaArgument(t, field, "module").IsOptional())
			sdk := schemaArgument(t, field, "sdk")
			require.True(t, sdk.IsOptional())
			require.NotNil(t, sdk.DefaultValue)
			require.Equal(t, `""`, *sdk.DefaultValue)
		}
		require.True(t, schemaArgument(t, schemaField(ws, "withClient"), "settings").IsOptional())
	}
}

func TestSchemaJSONScrubbing(t *testing.T) {
	ctx := context.Background()
	baseCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, baseCache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "schema-scrubbing-client",
		SessionID: "schema-scrubbing-session",
	})
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	dag, err := coreSchemaBase.Fork(ctx, root, "v1.0.0")
	require.NoError(t, err)

	// Module object arguments are represented by their ID scalar in GraphQL.
	// Install one here to verify field scrubbing keeps Workspace-typed module
	// arguments and both of the schema types codegen needs for them.
	dagql.Fields[*core.Query]{
		dagql.Func("workspaceArgument", func(_ context.Context, _ *core.Query, _ struct {
			Workspace dagql.ID[*core.Workspace]
		}) (string, error) {
			return "", nil
		}).Args(dagql.Arg("workspace")),
	}.Install(dag)

	fullJSON, err := getSchemaJSON(nil, nil, dag.View, dag)
	require.NoError(t, err)
	full := decodeSchemaResponse(t, fullJSON)
	require.NotNil(t, schemaField(full.Schema.Query(), "currentWorkspace"))
	require.NotNil(t, full.Schema.Types.Get("Workspace"))
	require.NotNil(t, full.Schema.Types.Get("ID"))
	requireWorkspaceArgument(t, full.Schema)
	require.NotNil(t, full.Schema.Types.Get("Host"))
	require.NotNil(t, schemaField(full.Schema.Query(), "host"))
	require.NotNil(t, full.Schema.Types.Get("HostMachine"))
	require.NotNil(t, full.Schema.Types.Get("HostMachineCapacity"))
	require.NotNil(t, full.Schema.Types.Get("HostMachineInventory"))

	t.Run("module and client policies", func(t *testing.T) {
		moduleHiddenTypes := append([]string{}, core.TypesToIgnoreForModuleIntrospection...)
		for _, typed := range core.TypesHiddenFromModuleSDKs {
			moduleHiddenTypes = append(moduleHiddenTypes, typed.Type().Name())
		}
		moduleJSON, err := getSchemaJSON(
			moduleHiddenTypes,
			core.FieldsToIgnoreForModuleIntrospection,
			dag.View,
			dag,
		)
		require.NoError(t, err)
		require.NotEqual(t, fullJSON, moduleJSON)

		moduleSchema := decodeSchemaResponse(t, moduleJSON)
		require.Nil(t, schemaField(moduleSchema.Schema.Query(), "currentWorkspace"))
		require.NotNil(t, moduleSchema.Schema.Types.Get("Workspace"))
		require.NotNil(t, moduleSchema.Schema.Types.Get("ID"))
		requireWorkspaceArgument(t, moduleSchema.Schema)
		require.Nil(t, moduleSchema.Schema.Types.Get("Host"))
		require.Nil(t, schemaField(moduleSchema.Schema.Query(), "host"))
		require.Nil(t, moduleSchema.Schema.Types.Get("HostMachine"))
		require.Nil(t, moduleSchema.Schema.Types.Get("HostMachineCapacity"))
		require.Nil(t, moduleSchema.Schema.Types.Get("HostMachineInventory"))

		clientSchema := decodeSchemaResponse(t, fullJSON)
		require.NotNil(t, schemaField(clientSchema.Schema.Query(), "currentWorkspace"))
		require.NotNil(t, clientSchema.Schema.Types.Get("Workspace"))
		require.NotNil(t, clientSchema.Schema.Types.Get("Host"))
		require.NotNil(t, schemaField(clientSchema.Schema.Query(), "host"))
	})

	t.Run("individual field", func(t *testing.T) {
		scrubbedJSON, err := getSchemaJSON(nil, []string{"Query.currentWorkspace"}, dag.View, dag)
		require.NoError(t, err)
		require.NotEqual(t, fullJSON, scrubbedJSON)

		scrubbed := decodeSchemaResponse(t, scrubbedJSON)
		require.Nil(t, schemaField(scrubbed.Schema.Query(), "currentWorkspace"))
		require.NotNil(t, scrubbed.Schema.Types.Get("Workspace"))
		require.NotNil(t, scrubbed.Schema.Types.Get("ID"))
		requireWorkspaceArgument(t, scrubbed.Schema)
	})

	t.Run("different fields", func(t *testing.T) {
		currentWorkspaceJSON, err := getSchemaJSON(nil, []string{"Query.currentWorkspace"}, dag.View, dag)
		require.NoError(t, err)
		versionJSON, err := getSchemaJSON(nil, []string{"Query.version"}, dag.View, dag)
		require.NoError(t, err)
		require.NotEqual(t, currentWorkspaceJSON, versionJSON)

		versionScrubbed := decodeSchemaResponse(t, versionJSON)
		require.NotNil(t, schemaField(versionScrubbed.Schema.Query(), "currentWorkspace"))
		require.Nil(t, schemaField(versionScrubbed.Schema.Query(), "version"))
	})

	t.Run("whole type", func(t *testing.T) {
		scrubbedJSON, err := getSchemaJSON([]string{"Host"}, nil, dag.View, dag)
		require.NoError(t, err)
		scrubbed := decodeSchemaResponse(t, scrubbedJSON)

		require.Nil(t, scrubbed.Schema.Types.Get("Host"))
		require.Nil(t, schemaField(scrubbed.Schema.Query(), "host"))
		require.NotNil(t, schemaField(scrubbed.Schema.Query(), "currentWorkspace"))
	})

	t.Run("invalid field", func(t *testing.T) {
		_, err := getSchemaJSON(nil, []string{"currentWorkspace"}, dag.View, dag)
		require.EqualError(t, err, `invalid hidden field "currentWorkspace": expected Type.field`)
	})
}

func decodeSchemaResponse(t *testing.T, data []byte) *codegenintrospection.Response {
	t.Helper()
	var response codegenintrospection.Response
	require.NoError(t, json.Unmarshal(data, &response))
	require.NotNil(t, response.Schema)
	return &response
}

func schemaField(typ *codegenintrospection.Type, name string) *codegenintrospection.Field {
	if typ == nil {
		return nil
	}
	for _, field := range typ.Fields {
		if field.Name == name {
			return field
		}
	}
	return nil
}

func requireWorkspaceArgument(t *testing.T, schema *codegenintrospection.Schema) {
	t.Helper()
	field := schemaField(schema.Query(), "workspaceArgument")
	require.NotNil(t, field)
	require.Len(t, field.Args, 1)
	require.Equal(t, "workspace", field.Args[0].Name)
	require.True(t, field.Args[0].TypeRef.ReferencesType("ID"))
	require.Equal(t, "Workspace", field.Args[0].Directives.ExpectedType())
}

func baseSchemaView() call.View {
	if engine.MinimumModuleVersion == "" {
		return "v0.9.9"
	}
	return call.View(engine.MinimumModuleVersion)
}

func TestCoreModTypeDefs(t *testing.T) {
	ctx := context.Background()
	baseCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, baseCache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "coremod-typedefs-client",
		SessionID: "coremod-typedefs-session",
	})
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	dag, err := coreSchemaBase.Fork(ctx, root, "")
	require.NoError(t, err)
	coreMod := coreSchemaBase.CoreMod("")
	coreModDeps := core.NewSchemaBuilder(root, []core.Mod{coreMod})
	srv.deps = coreModDeps
	typeDefs, err := coreModDeps.TypeDefs(ctx, dag)
	require.NoError(t, err)

	typeByName := make(map[string]*core.TypeDef)
	for _, typeDef := range typeDefs {
		typeDefSelf := typeDef.Self()
		switch typeDefSelf.Kind {
		case core.TypeDefKindObject:
			typeByName[typeDefSelf.AsObject.Value.Self().Name] = typeDefSelf
		case core.TypeDefKindInput:
			typeByName[typeDefSelf.AsInput.Value.Self().Name] = typeDefSelf
		case core.TypeDefKindEnum:
			typeByName[typeDefSelf.AsEnum.Value.Self().Name] = typeDefSelf
		}
	}

	// just verify some subset of objects+functions as a sanity check

	// Container
	ctrTypeDef, ok := typeByName["Container"]
	require.True(t, ok)
	ctrObj := ctrTypeDef.AsObject.Value.Self()

	_, ok = ctrObj.FunctionByName("id")
	require.False(t, ok)

	fileFn, ok := ctrObj.FunctionByName("file")
	require.True(t, ok)
	require.Equal(t, core.TypeDefKindObject, fileFn.ReturnType.Self().Kind)
	require.Equal(t, "File", fileFn.ReturnType.Self().AsObject.Value.Self().Name)
	require.Len(t, fileFn.Args, 2)

	fileFnPathArg := fileFn.Args[0].Self()
	require.Equal(t, "path", fileFnPathArg.Name)
	require.Equal(t, core.TypeDefKindString, fileFnPathArg.TypeDef.Self().Kind)
	require.False(t, fileFnPathArg.TypeDef.Self().Optional)

	fileFnExpandArg := fileFn.Args[1].Self()
	require.Equal(t, "expand", fileFnExpandArg.Name)
	require.Equal(t, core.TypeDefKindBoolean, fileFnExpandArg.TypeDef.Self().Kind)

	withMountedDirectoryFn, ok := ctrObj.FunctionByName("withMountedDirectory")
	require.True(t, ok)

	withMountedDirectoryFnPathArg := withMountedDirectoryFn.Args[0].Self()
	require.Equal(t, "path", withMountedDirectoryFnPathArg.Name)
	require.Equal(t, core.TypeDefKindString, withMountedDirectoryFnPathArg.TypeDef.Self().Kind)
	require.False(t, withMountedDirectoryFnPathArg.TypeDef.Self().Optional)

	withMountedDirectoryFnSourceArg := withMountedDirectoryFn.Args[1].Self()
	require.Equal(t, "source", withMountedDirectoryFnSourceArg.Name)
	require.Equal(t, core.TypeDefKindObject, withMountedDirectoryFnSourceArg.TypeDef.Self().Kind)
	require.Equal(t, "Directory", withMountedDirectoryFnSourceArg.TypeDef.Self().AsObject.Value.Self().Name)
	require.False(t, withMountedDirectoryFnSourceArg.TypeDef.Self().Optional)

	withMountedDirectoryFnOwnerArg := withMountedDirectoryFn.Args[2].Self()
	require.Equal(t, "owner", withMountedDirectoryFnOwnerArg.Name)
	require.Equal(t, core.TypeDefKindString, withMountedDirectoryFnOwnerArg.TypeDef.Self().Kind)
	require.True(t, withMountedDirectoryFnOwnerArg.TypeDef.Self().Optional)

	// PortForward input type
	portForwardTypeDef, ok := typeByName["PortForward"]
	require.True(t, ok)
	require.Equal(t, core.TypeDefKindInput, portForwardTypeDef.Kind)
	require.Len(t, portForwardTypeDef.AsInput.Value.Self().Fields, 3)
	var frontendPortField *core.FieldTypeDef
	var backendPortField *core.FieldTypeDef
	var protocolField *core.FieldTypeDef
	for _, field := range portForwardTypeDef.AsInput.Value.Self().Fields {
		switch field.Self().Name {
		case "frontend":
			frontendPortField = field.Self()
		case "backend":
			backendPortField = field.Self()
		case "protocol":
			protocolField = field.Self()
		}
	}
	require.NotNil(t, frontendPortField)
	require.Equal(t, core.TypeDefKindInteger, frontendPortField.TypeDef.Self().Kind)
	require.True(t, frontendPortField.TypeDef.Self().Optional)
	require.NotNil(t, backendPortField)
	require.Equal(t, core.TypeDefKindInteger, backendPortField.TypeDef.Self().Kind)
	require.False(t, backendPortField.TypeDef.Self().Optional)
	require.NotNil(t, protocolField)
	require.Equal(t, core.TypeDefKindEnum, protocolField.TypeDef.Self().Kind)

	// File
	fileTypeDef, ok := typeByName["File"]
	require.True(t, ok)
	fileObj := fileTypeDef.AsObject.Value.Self()

	_, ok = fileObj.FunctionByName("id")
	require.False(t, ok)

	exportFn, ok := fileObj.FunctionByName("export")
	require.True(t, ok)
	require.Equal(t, core.TypeDefKindString, exportFn.ReturnType.Self().Kind)
	require.Len(t, exportFn.Args, 2)

	exportFnPathArg := exportFn.Args[0].Self()
	require.Equal(t, "path", exportFnPathArg.Name)
	require.Equal(t, core.TypeDefKindString, exportFnPathArg.TypeDef.Self().Kind)
	require.False(t, exportFnPathArg.TypeDef.Self().Optional)

	exportFnAllowParentDirPathArg := exportFn.Args[1].Self()
	require.Equal(t, "allowParentDirPath", exportFnAllowParentDirPathArg.Name)
	require.Equal(t, core.TypeDefKindBoolean, exportFnAllowParentDirPathArg.TypeDef.Self().Kind)
	require.True(t, exportFnAllowParentDirPathArg.TypeDef.Self().Optional)
}

func TestVolumeConstructorsHiddenFromModuleSchema(t *testing.T) {
	ctx := context.Background()
	baseCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, baseCache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "volume-schema-client",
		SessionID: "volume-schema-session",
	})
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	dag, err := coreSchemaBase.Fork(ctx, root, "")
	require.NoError(t, err)

	hiddenTypes := append([]string{}, core.TypesToIgnoreForModuleIntrospection...)
	for _, typed := range core.TypesHiddenFromModuleSDKs {
		hiddenTypes = append(hiddenTypes, typed.Type().Name())
	}
	moduleBytes, err := getSchemaJSON(hiddenTypes, core.FieldsToIgnoreForModuleIntrospection, "", dag)
	require.NoError(t, err)
	moduleSchema := decodeSchemaResponse(t, moduleBytes).Schema

	require.NotNil(t, moduleSchema.Types.Get("Volume"))
	require.NotNil(t, schemaField(moduleSchema.Types.Get("Container"), "withMountedVolume"))
	require.Nil(t, schemaField(moduleSchema.Query(), "engineVolume"))
	require.Nil(t, schemaField(moduleSchema.Query(), "sshfsVolume"))
	require.Nil(t, schemaField(moduleSchema.Types.Get("Address"), "volume"))

	clientBytes, err := getSchemaJSON(nil, nil, "", dag)
	require.NoError(t, err)
	clientSchema := decodeSchemaResponse(t, clientBytes).Schema
	require.NotNil(t, clientSchema.Types.Get("Volume"))
	require.NotNil(t, schemaField(clientSchema.Types.Get("Container"), "withMountedVolume"))
	require.NotNil(t, schemaField(clientSchema.Query(), "engineVolume"))
	require.NotNil(t, schemaField(clientSchema.Query(), "sshfsVolume"))
	require.NotNil(t, schemaField(clientSchema.Types.Get("Address"), "volume"))
}

func TestSchemaJSONRejectsInvalidHiddenFields(t *testing.T) {
	ctx := context.Background()
	baseCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, baseCache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "hidden-field-client",
		SessionID: "hidden-field-session",
	})
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	dag, err := coreSchemaBase.Fork(ctx, root, "")
	require.NoError(t, err)

	for _, hiddenField := range []string{"NoDot", "Query.", ".sshfsVolume"} {
		_, err := getSchemaJSON(nil, []string{hiddenField}, "", dag)
		require.Error(t, err, hiddenField)
	}
}

func TestCurrentTypeDefsReturnAllTypes(t *testing.T) {
	ctx := context.Background()
	baseCache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, baseCache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID:  "current-typedefs-client",
		SessionID: "current-typedefs-session",
	})
	srv := &currentTypeDefsTestServer{}
	coreSchemaBase, err := NewCoreSchemaBase(ctx, srv)
	require.NoError(t, err)
	coreMod := coreSchemaBase.CoreMod("")
	root := core.NewRoot(srv)
	coreModDeps := core.NewSchemaBuilder(root, []core.Mod{coreMod})
	srv.deps = coreModDeps
	dag, err := coreSchemaBase.Fork(ctx, root, "")
	require.NoError(t, err)

	var topLevel dagql.ObjectResultArray[*core.TypeDef]
	err = dag.Select(ctx, dag.Root(), &topLevel, dagql.Selector{Field: "currentTypeDefs"})
	require.NoError(t, err)

	var allTypeDefs dagql.ObjectResultArray[*core.TypeDef]
	err = dag.Select(ctx, dag.Root(), &allTypeDefs, dagql.Selector{
		Field: "currentTypeDefs",
		Args: []dagql.NamedInput{
			{Name: "returnAllTypes", Value: dagql.Boolean(true)},
		},
	})
	require.NoError(t, err)

	require.Greater(t, len(allTypeDefs), len(topLevel))

	topLevelIDs := make(map[uint64]struct{}, len(topLevel))
	allIDs := make(map[uint64]struct{}, len(allTypeDefs))
	allNames := make(map[string]struct{}, len(allTypeDefs))
	allKinds := make(map[string]core.TypeDefKind, len(allTypeDefs))
	extraTypeCount := 0

	for _, typeDef := range topLevel {
		id, err := typeDef.ID()
		require.NoError(t, err)
		topLevelIDs[id.EngineResultID()] = struct{}{}
	}
	for _, typeDef := range allTypeDefs {
		id, err := typeDef.ID()
		require.NoError(t, err)
		_, dup := allIDs[id.EngineResultID()]
		require.False(t, dup, "duplicate typedef result id %d", id.EngineResultID())
		allIDs[id.EngineResultID()] = struct{}{}
		require.False(t, typeDef.Self().Optional)
		require.NotEmpty(t, typeDef.Self().Name)
		_, dup = allNames[typeDef.Self().Name]
		require.False(t, dup, "duplicate typedef name %s", typeDef.Self().Name)
		allNames[typeDef.Self().Name] = struct{}{}
		allKinds[typeDef.Self().Name] = typeDef.Self().Kind
		if _, topLevel := topLevelIDs[id.EngineResultID()]; !topLevel {
			extraTypeCount++
		}
	}
	require.Greater(t, extraTypeCount, 0)
	require.Equal(t, core.TypeDefKindString, allKinds["String"])
	require.Equal(t, core.TypeDefKindBoolean, allKinds["Boolean"])
}

func TestCurrentTypeDefsReturnAllTypesAfterSessionRelease(t *testing.T) {
	baseCtx := context.Background()
	baseCache, err := dagql.NewCache(baseCtx, "", nil, nil)
	require.NoError(t, err)
	baseCtx = dagql.ContextWithCache(baseCtx, baseCache)

	ctxSessionA := engine.ContextWithClientMetadata(baseCtx, &engine.ClientMetadata{
		ClientID:  "current-typedefs-release-client-a",
		SessionID: "current-typedefs-release-session-a",
	})
	srv := &currentTypeDefsTestServer{}
	coreSchemaBase, err := NewCoreSchemaBase(ctxSessionA, srv)
	require.NoError(t, err)
	coreMod := coreSchemaBase.CoreMod("")
	root := core.NewRoot(srv)
	coreModDeps := core.NewSchemaBuilder(root, []core.Mod{coreMod})
	srv.deps = coreModDeps
	dagA, err := coreSchemaBase.Fork(ctxSessionA, root, "")
	require.NoError(t, err)

	var initial dagql.ObjectResultArray[*core.TypeDef]
	err = dagA.Select(ctxSessionA, dagA.Root(), &initial, dagql.Selector{
		Field: "currentTypeDefs",
		Args: []dagql.NamedInput{
			{Name: "returnAllTypes", Value: dagql.Boolean(true)},
		},
	})
	require.NoError(t, err)
	require.Greater(t, len(initial), 0)

	require.NoError(t, baseCache.ReleaseSession(ctxSessionA, "current-typedefs-release-session-a"))

	ctxSessionB := engine.ContextWithClientMetadata(baseCtx, &engine.ClientMetadata{
		ClientID:  "current-typedefs-release-client-b",
		SessionID: "current-typedefs-release-session-b",
	})
	dagB, err := coreSchemaBase.Fork(ctxSessionB, root, "")
	require.NoError(t, err)

	var afterRelease dagql.ObjectResultArray[*core.TypeDef]
	err = dagB.Select(ctxSessionB, dagB.Root(), &afterRelease, dagql.Selector{
		Field: "currentTypeDefs",
		Args: []dagql.NamedInput{
			{Name: "returnAllTypes", Value: dagql.Boolean(true)},
		},
	})
	require.NoError(t, err)
	require.Greater(t, len(afterRelease), 0)
}

// typeDefAccessorFields are the typedef accessors that return a stored field.
// The CLI selects them for every typedef on every start-up, so they must not
// leave session-owned cache results that a new session has to rebuild.
var typeDefAccessorFields = map[string][]string{
	"Function":         {"args", "returnType", "sourceModuleName"},
	"FunctionArg":      {"typeDef"},
	"TypeDef":          {"asList", "asObject", "asInterface", "asInput", "asScalar", "asEnum", "asCollection"},
	"ObjectTypeDef":    {"fields", "functions", "constructor"},
	"InterfaceTypeDef": {"functions"},
	"InputTypeDef":     {"fields"},
	"FieldTypeDef":     {"typeDef"},
	"ListTypeDef":      {"elementTypeDef"},
	"EnumTypeDef":      {"values", "members"},
}

// typeDefAccessorsQuery selects every typedef accessor, in the shape of the
// CLI's start-up query (internal/cmd/dagger/typedefs.graphql), plus IDs of an
// object typedef and its function arguments so they can be loaded back.
const typeDefAccessorsQuery = `
fragment TypeDefRefParts on TypeDef { name optional }
fragment FunctionParts on Function {
	name
	sourceModuleName
	returnType { ...TypeDefRefParts }
	args { id name typeDef { ...TypeDefRefParts } }
}
fragment FieldParts on FieldTypeDef { name typeDef { ...TypeDefRefParts } }
{
	typeDefs: currentTypeDefs(returnAllTypes: true) {
		name
		asObject {
			id
			name
			constructor { ...FunctionParts }
			functions { ...FunctionParts }
			fields { ...FieldParts }
		}
		asScalar { name }
		asEnum { name members { name } values { name } }
		asInterface { name functions { ...FunctionParts } }
		asInput { name fields { ...FieldParts } }
		asList { elementTypeDef { ...TypeDefRefParts } }
		asCollection { keyType { ...TypeDefRefParts } valueType { ...TypeDefRefParts } }
	}
}`

func TestCurrentTypeDefsAccessorsNotCached(t *testing.T) {
	baseCtx := context.Background()
	baseCache, err := dagql.NewCache(baseCtx, "", nil, nil)
	require.NoError(t, err)
	baseCtx = dagql.ContextWithCache(baseCtx, baseCache)
	srv := &currentTypeDefsTestServer{}
	root := core.NewRoot(srv)
	baseCtx = core.ContextWithQuery(baseCtx, root)

	sessionCtx := func(name string) context.Context {
		return engine.ContextWithClientMetadata(baseCtx, &engine.ClientMetadata{
			ClientID:  "typedef-accessors-client-" + name,
			SessionID: "typedef-accessors-session-" + name,
		})
	}
	ctxA := sessionCtx("a")
	coreSchemaBase, err := NewCoreSchemaBase(ctxA, srv)
	require.NoError(t, err)
	coreMod := coreSchemaBase.CoreMod("")
	srv.deps = core.NewSchemaBuilder(root, []core.Mod{coreMod})

	// Each CLI invocation is a new session: query once, release the session,
	// then query again from a fresh one.
	dagA, err := coreSchemaBase.Fork(ctxA, root, "")
	require.NoError(t, err)
	_, err = dagA.Query(ctxA, typeDefAccessorsQuery, nil)
	require.NoError(t, err)
	require.NoError(t, baseCache.ReleaseSession(ctxA, "typedef-accessors-session-a"))

	ctxB := sessionCtx("b")
	dagB, err := coreSchemaBase.Fork(ctxB, root, "")
	require.NoError(t, err)
	res, err := dagB.Query(ctxB, typeDefAccessorsQuery, nil)
	require.NoError(t, err)

	var snapshotJSON bytes.Buffer
	require.NoError(t, baseCache.WriteDebugCacheSnapshot(&snapshotJSON))
	var snapshot dagql.CacheDebugSnapshot
	require.NoError(t, json.Unmarshal(snapshotJSON.Bytes(), &snapshot))
	typeNames := make(map[uint64]string, len(snapshot.Results))
	for _, r := range snapshot.Results {
		typeNames[r.SharedResultID] = r.TypeName
	}
	cached := map[string]int{}
	for _, r := range snapshot.Results {
		if r.ResultCall == nil || r.ResultCall.Receiver == nil {
			continue
		}
		receiver := typeNames[r.ResultCall.Receiver.ResultID]
		if slices.Contains(typeDefAccessorFields[receiver], r.ResultCall.Field) {
			cached[receiver+"."+r.ResultCall.Field]++
		}
	}
	require.Empty(t, cached, "typedef accessor results stored in the cache, by field")

	// IDs of typedefs and of list items returned by the accessors still load.
	var out struct {
		TypeDefs []struct {
			AsObject *struct {
				ID        string
				Name      string
				Functions []struct {
					Args []struct {
						ID   string
						Name string
					}
				}
			}
		}
	}
	resJSON, err := json.Marshal(res)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(resJSON, &out))
	var objID, objName, argID, argName string
	for _, td := range out.TypeDefs {
		if td.AsObject == nil {
			continue
		}
		for _, fn := range td.AsObject.Functions {
			if len(fn.Args) > 0 {
				objID, objName = td.AsObject.ID, td.AsObject.Name
				argID, argName = fn.Args[0].ID, fn.Args[0].Name
				break
			}
		}
		if argID != "" {
			break
		}
	}
	require.NotEmpty(t, argID)
	for encoded, name := range map[string]string{objID: objName, argID: argName} {
		var id call.ID
		require.NoError(t, id.Decode(encoded))
		loaded, err := dagB.Load(ctxB, &id)
		require.NoError(t, err)
		var loadedName string
		require.NoError(t, dagB.Select(ctxB, loaded, &loadedName, dagql.Selector{Field: "name"}))
		require.Equal(t, name, loadedName)
	}
}

func TestPromptSchemaViews(t *testing.T) {
	for _, view := range []call.View{"v1.0.0-beta.32", "v1.0.0-beta.33"} {
		_, srv := newNestingTestServer(t, view)
		schema := srv.SchemaForView(view)
		visible := view == "v1.0.0-beta.33"
		require.Equal(t, visible, schema.Query.Fields.ForName("prompt") != nil, "%s Query.prompt", view)
		for _, name := range []string{"Prompt", "PromptAnswer"} {
			require.Equal(t, visible, schema.Types[name] != nil, "%s %s", view, name)
		}
	}
}

func TestWorkspaceCommitIdentityDocsViews(t *testing.T) {
	for _, view := range []call.View{"v1.0.0-beta.32", "v1.0.0-beta.33"} {
		_, srv := newNestingTestServer(t, view)
		fields := srv.SchemaForView(view).Types["Workspace"].Fields
		for _, name := range []string{"withCommit", "withCommitsFrom"} {
			field := fields.ForName(name)
			require.NotNil(t, field)
			require.Equal(t, view == "v1.0.0-beta.33", strings.Contains(field.Description, "owner's approval"), "%s %s", view, name)
		}
		for _, name := range []string{"authorName", "authorEmail"} {
			arg := fields.ForName("withCommit").Arguments.ForName(name)
			require.NotNil(t, arg)
			require.Equal(t, view == "v1.0.0-beta.33", strings.Contains(arg.Description, "owner's approval"), "%s %s", view, name)
		}
	}
}

func TestWorkspaceAddressViews(t *testing.T) {
	ctx := context.Background()
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	ctx = dagql.ContextWithCache(ctx, cache)
	ctx = engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{
		ClientID: "address-view-client", SessionID: "address-view-session",
	})
	server := &currentTypeDefsTestServer{}
	base, err := NewCoreSchemaBase(ctx, server)
	require.NoError(t, err)
	for _, view := range []string{"v0.21.5", "v1.0.0"} {
		t.Run(view, func(t *testing.T) {
			dag, err := base.Fork(ctx, core.NewRoot(server), call.View(view))
			require.NoError(t, err)
			var address dagql.ObjectResult[*core.Address]
			err = dag.Select(ctx, dag.Root(), &address, dagql.Selector{
				Field: "address", View: dag.View, Args: []dagql.NamedInput{{Name: "value", Value: dagql.String("provider:base")}},
			})
			require.NoError(t, err)
			require.Equal(t, view == "v1.0.0", address.Self().ExternalOnly)
		})
	}
}
