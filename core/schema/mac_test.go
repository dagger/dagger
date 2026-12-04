package schema

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

func TestMacTenantSelectionsStayLazy(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, dag := env.open(t)
	result, err := dag.Query(ctx, `{
		mac(arch: "arm64") {
			withSystemExec(args: ["false"]) {
				tenant {
					withWorkdir(path: "build") {
						withExec(args: ["false"], outputPaths: ["out"]) {
							directory(path: ".") { id }
							file(path: "out") { id }
						}
					}
				}
			}
		}
	}`, nil)
	require.NoError(t, err)
	require.NotEmpty(t, result)
}

func TestMacTenantNoCacheMakesNewAction(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, dag := env.open(t)
	var tenant, regular, repeat, bypass, bypassRepeat dagql.ObjectResult[*core.MacTenant]
	require.NoError(t, dag.Select(ctx, dag.Root(), &tenant, dagql.Selector{Field: "mac"}, dagql.Selector{Field: "tenant"}))

	args := []dagql.NamedInput{{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}}}
	require.NoError(t, dag.Select(ctx, tenant, &regular, dagql.Selector{Field: "withExec", Args: args}))
	require.NoError(t, dag.Select(ctx, tenant, &repeat, dagql.Selector{Field: "withExec", Args: args}))
	a, err := regular.Self().LastAction.ID()
	require.NoError(t, err)
	b, err := repeat.Self().LastAction.ID()
	require.NoError(t, err)
	require.Equal(t, a.EngineResultID(), b.EngineResultID())

	args = append(args, dagql.NamedInput{Name: "noCache", Value: dagql.Boolean(true)})
	require.NoError(t, dag.Select(ctx, tenant, &bypass, dagql.Selector{Field: "withExec", Args: args}))
	require.NoError(t, dag.Select(ctx, tenant, &bypassRepeat, dagql.Selector{Field: "withExec", Args: args}))
	a, err = bypass.Self().LastAction.ID()
	require.NoError(t, err)
	b, err = bypassRepeat.Self().LastAction.ID()
	require.NoError(t, err)
	require.NotEqual(t, a.EngineResultID(), b.EngineResultID())
}

func TestMacExclusiveActionsUseTheirTenantLease(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, dag := env.open(t)
	var m dagql.ObjectResult[*core.Mac]
	require.NoError(t, dag.Select(ctx, dag.Root(), &m, dagql.Selector{Field: "mac"}))
	var first, second dagql.ObjectResult[*core.MacTenant]
	selector := dagql.Selector{Field: "tenant", Args: []dagql.NamedInput{{Name: "exclusive", Value: dagql.Boolean(true)}}}
	require.NoError(t, dag.Select(ctx, m, &first, selector))
	require.NoError(t, dag.Select(ctx, m, &second, selector))
	require.NotEmpty(t, first.Self().Affinity)
	require.NotEmpty(t, second.Self().Affinity)
	require.NotEqual(t, first.Self().Affinity, second.Self().Affinity)

	var chain dagql.ObjectResult[*core.MacTenant]
	args := []dagql.NamedInput{{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}}}
	for _, tenant := range []dagql.ObjectResult[*core.MacTenant]{first, second} {
		require.NoError(t, dag.Select(ctx, tenant, &chain, dagql.Selector{Field: "withExec", Args: args}))
		require.Equal(t, tenant.Self().Affinity, chain.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy).Spec.Affinity)
	}
	require.NoError(t, dag.Select(ctx, chain, &chain, dagql.Selector{Field: "withExec", Args: args}))
	require.Equal(t, second.Self().Affinity, chain.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy).Spec.Affinity)
}

func TestMacWorkspaceHandleIsSessionScoped(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, dag := env.open(t)
	var file dagql.ObjectResult[*core.File]
	require.NoError(t, dag.Select(ctx, dag.Root(), &file,
		dagql.Selector{Field: "mac"},
		dagql.Selector{Field: "tenant"},
		dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{
			{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}},
			{Name: "outputPaths", Value: dagql.ArrayInput[dagql.String]{"artifact"}},
		}},
		dagql.Selector{Field: "file", Args: []dagql.NamedInput{macPathArg("artifact")}},
	))
	id, err := file.ID()
	require.NoError(t, err)
	_, err = dag.Load(ctx, id)
	require.NoError(t, err)

	other := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "other-mac-client", SessionID: "other-mac-session"})
	_, err = dag.Load(other, id)
	require.Error(t, err)
}

func TestMacInternalActionArgumentsAreHidden(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, dag := env.open(t)
	_, err := dag.Query(ctx, `{ __macAction(spec: "{}") { id } }`, nil)
	require.ErrorContains(t, err, "cannot use internal argument")
	_, err = dag.Query(ctx, `{ __macPrivateWorkspace(marker: true) }`, nil)
	require.ErrorContains(t, err, "cannot use internal argument")
}

func TestMacWorkspacePath(t *testing.T) {
	for _, tc := range []struct{ workdir, path, want string }{
		{"build", "", "build"},
		{"build", "/", "."},
		{"build", "//src", "src"},
		{"build", "../src", "src"},
		{"build", "../../src", ""},
		{".", "a/../../b", ""},
		{".", "file\x00name", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			got, err := workspacePath(tc.workdir, tc.path)
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestMacModuleReturnRetentionKeepsSessionScope(t *testing.T) {
	env := &persistedSchemaTestEnv{
		dbPath:   filepath.Join(t.TempDir(), "cache.db"),
		platform: core.Platform{OS: "linux", Architecture: "arm64"},
	}
	ctx, cache, dag := env.open(t)
	results := 0
	install := func(dag *dagql.Server) {
		dagql.Fields[*core.Query]{
			dagql.NodeFunc("cachedMacTenant", func(ctx context.Context, root dagql.ObjectResult[*core.Query], _ struct{}) (result dagql.ObjectResult[*core.MacTenant], err error) {
				results++
				err = dag.Select(ctx, root, &result,
					dagql.Selector{Field: "mac"},
					dagql.Selector{Field: "tenant"},
					dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}}}},
				)
				return
			}).IsPersistable(),
		}.Install(dag)
	}
	install(dag)
	var first dagql.ObjectResult[*core.MacTenant]
	require.NoError(t, dag.Select(ctx, dag.Root(), &first, dagql.Selector{Field: "cachedMacTenant"}))
	require.True(t, dagql.HasPendingLazyEvaluation(first.Self().LastAction))
	_, err := first.Self().LastAction.ID()
	require.NoError(t, err)
	require.Equal(t, 1, results)

	ctx, _, dag = env.restart(t, ctx, cache)
	install(dag)
	other := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "other-mac-client", SessionID: "other-mac-session"})
	var second dagql.ObjectResult[*core.MacTenant]
	require.NoError(t, dag.Select(other, dag.Root(), &second, dagql.Selector{Field: "cachedMacTenant"}))
	require.True(t, dagql.HasPendingLazyEvaluation(second.Self().LastAction))
	require.Equal(t, 2, results)
}

func TestMacSchemaViewsAndCodegen(t *testing.T) {
	for _, test := range []struct {
		version   string
		available bool
	}{
		{"v0.18.0", false},
		{"v0.21.10", false},
		{engine.IdentifierCasingVersion, false},
		{"v1.0.0-beta.31", false},
		{macAPIViewVersion, true},
		{"v1.0.0", true},
	} {
		t.Run(test.version, func(t *testing.T) {
			view := call.View(engine.APIViewVersion(test.version))
			ctx, dag := newNestingTestServer(t, view)

			encoded, err := getSchemaJSON(core.TypesToIgnoreForModuleIntrospection, core.FieldsToIgnoreForModuleIntrospection, view, dag)
			require.NoError(t, err)
			schema := decodeSchemaResponse(t, encoded).Schema
			mac := schemaField(schema.Query(), "mac")
			if !test.available {
				require.Nil(t, mac)
				require.Nil(t, schema.Types.Get("Mac"))
				require.Nil(t, schema.Types.Get("MacTenant"))
				return
			}
			require.NotNil(t, mac)
			require.True(t, schemaArgument(t, mac, "macOSVersion").IsOptional())
			macType := schema.Types.Get("Mac")
			require.NotNil(t, schemaField(macType, "desktop"))
			require.NotNil(t, schemaField(macType, "terminal"))
			systemExec := schemaField(macType, "withSystemExec")
			require.Len(t, systemExec.Args, 3)
			require.Equal(t, "args", systemExec.Args[0].Name)
			require.Equal(t, "asRoot", systemExec.Args[1].Name)
			require.Equal(t, "cacheKey", systemExec.Args[2].Name)
			tenant := schema.Types.Get("MacTenant")
			require.NotNil(t, tenant)
			require.NotNil(t, schemaField(tenant, "terminal"))
			require.NotNil(t, schemaField(tenant, "desktop"))
			require.NotNil(t, schemaField(tenant, "release"))
			exec := schemaField(tenant, "withExec")
			require.Len(t, exec.Args, 4)
			require.Equal(t, "args", exec.Args[0].Name)
			require.Equal(t, "outputPaths", exec.Args[1].Name)
			require.Equal(t, "noCache", exec.Args[2].Name)
			require.Equal(t, "timeoutSeconds", exec.Args[3].Name)
			require.Equal(t, "Directory", schemaArgument(t, schemaField(tenant, "withDirectory"), "directory").Directives.ExpectedType())
			require.Equal(t, "File", schemaArgument(t, schemaField(tenant, "withFile"), "file").Directives.ExpectedType())
			require.Equal(t, "Secret", schemaArgument(t, schemaField(tenant, "withSecretVariable"), "secret").Directives.ExpectedType())
			require.Nil(t, schemaField(schema.Query(), "__macAction"))
			require.Nil(t, schemaField(schema.Types.Get("Directory"), "__macDeferredAction"))

			var source dagql.ObjectResult[*core.Directory]
			require.NoError(t, dag.Select(ctx, dag.Root(), &source, dagql.Selector{Field: "directory"}))
			id, err := source.ID()
			require.NoError(t, err)
			sourceID, err := id.Encode()
			require.NoError(t, err)
			_, err = dag.Query(ctx, `query($source: ID!) {
				mac(macOSVersion: "26.1") {
					desktop { id }
					tenant {
						withDirectory(path: "src", directory: $source) {
							withWorkdir(path: "src") {
								withExec(args: ["false"]) {
									directory(path: ".") { id }
								}
							}
						}
					}
				}
			}`, map[string]any{"source": sourceID})
			require.NoError(t, err)
		})
	}
}
