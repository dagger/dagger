package schema

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	codegenintrospection "github.com/dagger/dagger/cmd/codegen/introspection"
	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

func TestMacContainerSelectionsStayLazy(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, dag := env.open(t)
	result, err := dag.Query(ctx, `{
		mac(arch: "arm64") {
			withWorkdir(path: "build") {
				withExec(args: ["false"]) {
					directory(path: ".") { id }
					file(path: "out") { id }
					guestFile: file(path: "/Users/dagger/payload") { id }
				}
			}
		}
	}`, nil)
	require.NoError(t, err)
	require.NotEmpty(t, result)
}

func TestMacProvisioningResourceProtectsExecOutputs(t *testing.T) {
	env := &persistedSchemaTestEnv{
		dbPath:   filepath.Join(t.TempDir(), "cache.db"),
		platform: core.Platform{OS: "linux", Architecture: "arm64"},
	}
	ctx, cache, dag := env.open(t)
	var newLease func(engine.ClientLeaseKind, string) *engine.ClientLifecycleLease
	newLease = func(kind engine.ClientLeaseKind, owner string) *engine.ClientLifecycleLease {
		return engine.NewClientLifecycleLease(kind, owner, nil, func(kind engine.ClientLeaseKind, owner string) (*engine.ClientLifecycleLease, error) {
			return newLease(kind, owner), nil
		})
	}
	caller := func(client, authority string) context.Context {
		t.Helper()
		lease := newLease(engine.ClientLeaseRequest, client)
		t.Cleanup(lease.Release)
		metadata := &engine.ClientMetadata{SessionID: persistedSchemaTestSession, ClientID: client}
		scope, err := engine.NewClientScope(metadata, lease)
		require.NoError(t, err)
		callerCtx, err := engine.ContextWithClientScope(ctx, scope.WithMacProvisioningAuthority(authority))
		require.NoError(t, err)
		return callerCtx
	}
	owner := caller("owner", "provider-a")
	other := caller("other", "provider-b")
	var exec dagql.ObjectResult[*core.Container]
	require.NoError(t, dag.Select(owner, dag.Root(), &exec,
		dagql.Selector{Field: "container"},
		dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}}}},
	))
	var output dagql.ObjectResult[*core.File]
	require.NoError(t, dag.Select(owner, exec, &output,
		dagql.Selector{Field: "file", Args: []dagql.NamedInput{macPathArg("/test-result")}},
	))
	outputID, err := output.ID()
	require.NoError(t, err)
	_, err = cache.LoadResultByResultID(other, persistedSchemaTestSession, dag, outputID.EngineResultID())
	require.NoError(t, err)

	require.NoError(t, exec.Self().RequireMacProvisioningAuthority(owner))
	_, err = cache.LoadResultByResultID(owner, persistedSchemaTestSession, dag, outputID.EngineResultID())
	require.NoError(t, err)
	_, err = cache.LoadResultByResultID(other, persistedSchemaTestSession, dag, outputID.EngineResultID())
	require.Error(t, err)
}

func TestMacContainerGuestCopies(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, dag := env.open(t)
	root := dag.Root()
	var file dagql.ObjectResult[*core.File]
	require.NoError(t, dag.Select(ctx, root, &file, dagql.Selector{Field: "file", Args: []dagql.NamedInput{
		{Name: "name", Value: dagql.String("input.txt")},
		{Name: "contents", Value: dagql.String("hello")},
	}}))
	id, err := file.ID()
	require.NoError(t, err)

	var base, relative, absolute, escaped dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, dag.Select(ctx, root, &base, dagql.Selector{Field: "mac"}))
	copyAt := func(src dagql.ObjectResult[*core.MacContainer], dst *dagql.ObjectResult[*core.MacContainer], name string) {
		t.Helper()
		require.NoError(t, dag.Select(ctx, src, dst, dagql.Selector{Field: "withFile", Args: []dagql.NamedInput{
			macPathArg(name), {Name: "file", Value: dagql.NewID[*core.File](id)},
		}}))
	}
	copyAt(base, &relative, "relative.txt")
	require.Empty(t, relative.Self().Machine.Self().SystemCopies)
	copyAt(relative, &absolute, "/Users/dagger/Desktop/hello.txt")
	copyAt(absolute, &escaped, "../escaped.txt")
	require.Empty(t, base.Self().Machine.Self().SystemCopies)
	require.Len(t, absolute.Self().Machine.Self().SystemCopies, 1)
	require.Len(t, escaped.Self().Machine.Self().SystemCopies, 2)
	first := escaped.Self().Machine.Self().SystemCopies[0].Overlay.Self().Lazy.(*core.DirectoryWithFileLazy)
	second := escaped.Self().Machine.Self().SystemCopies[1].Overlay.Self().Lazy.(*core.DirectoryWithFileLazy)
	require.Equal(t, "Users/dagger/Desktop/hello.txt", first.DestPath)
	require.Equal(t, filepath.ToSlash(filepath.Join(strings.TrimPrefix(filepath.Dir(base.Self().Root), "/"), "escaped.txt")), second.DestPath)
}

func TestMacContainerNoCacheMakesNewAction(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, dag := env.open(t)
	var tenant, regular, repeat, bypass, bypassRepeat dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, dag.Select(ctx, dag.Root(), &tenant, dagql.Selector{Field: "mac"}))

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

func TestMacExecSeparatesHeldParents(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, dag := env.open(t)
	owner, err := engine.ClientMetadataFromContext(ctx)
	require.NoError(t, err)
	var base dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, dag.Select(ctx, dag.Root(), &base, dagql.Selector{Field: "mac"}))
	command := func(parent string) uint64 {
		t.Helper()
		var newLease func(engine.ClientLeaseKind, string) *engine.ClientLifecycleLease
		newLease = func(kind engine.ClientLeaseKind, ownerID string) *engine.ClientLifecycleLease {
			return engine.NewClientLifecycleLease(kind, ownerID, nil, func(kind engine.ClientLeaseKind, ownerID string) (*engine.ClientLifecycleLease, error) {
				return newLease(kind, ownerID), nil
			})
		}
		lease := newLease(engine.ClientLeaseRequest, parent)
		defer lease.Release()
		scope, err := engine.NewClientScope(&engine.ClientMetadata{SessionID: owner.SessionID, ClientID: parent}, lease)
		require.NoError(t, err)
		ctx, err := engine.ContextWithClientScope(ctx, scope)
		require.NoError(t, err)
		ctx = engine.ContextWithClientMetadata(ctx, owner)
		var result dagql.ObjectResult[*core.MacContainer]
		require.NoError(t, dag.Select(ctx, base, &result, dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{
			{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}},
		}}))
		id, err := result.Self().LastAction.ID()
		require.NoError(t, err)
		return id.EngineResultID()
	}
	first := command("mac-first-parent")
	require.Equal(t, first, command("mac-first-parent"))
	require.NotEqual(t, first, command("mac-second-parent"))
}

func TestMacWorkspaceHandleIsSessionScoped(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, dag := env.open(t)
	var file dagql.ObjectResult[*core.File]
	require.NoError(t, dag.Select(ctx, dag.Root(), &file,
		dagql.Selector{Field: "mac"},
		dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{
			{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}},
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

func TestMacHelperCallsAreTelemetryPassthrough(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	_, _, dag := env.open(t)
	for _, tc := range []struct {
		object, field string
		view          call.View
	}{
		{"Query", "__macAction", ""},
		{"Query", "__macPrivateWorkspace", ""},
		{"Query", "__macMachine", call.View(macMachineInternalView)},
		{"Mac", "__macWithCopy", call.View(macMachineInternalView)},
		{"Directory", "__macContainerAction", ""},
		{"Directory", "__macContainerWorkspace", ""},
	} {
		object, ok := dag.ObjectType(tc.object)
		require.True(t, ok, tc.object)
		field, ok := object.FieldSpec(tc.field, tc.view)
		require.True(t, ok, tc.field)
		require.True(t, field.PassthroughTelemetry, tc.field)
	}
}

func TestMacWorkspacePath(t *testing.T) {
	const root = "/private/tmp/dagger-mac-container-0123456789abcdef0123456789abcdef/container"
	for _, tc := range []struct{ workdir, path, want string }{
		{"build", "", "build"},
		{"build", "/", "/"},
		{"build", "//Users", "/Users"},
		{"build", "../src", "src"},
		{"build", "../../src", "/private/tmp/dagger-mac-container-0123456789abcdef0123456789abcdef/src"},
		{".", root + "/src", "src"},
		{".", "/tmp/dagger-mac-container-0123456789abcdef0123456789abcdef/container/src", "src"},
		{"/Users", "dagger/Desktop", "/Users/dagger/Desktop"},
		{".", "file\x00name", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			got, err := workspacePath(root, tc.workdir, tc.path)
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
			dagql.NodeFunc("cachedMacContainer", func(ctx context.Context, root dagql.ObjectResult[*core.Query], _ struct{}) (result dagql.ObjectResult[*core.MacContainer], err error) {
				results++
				err = dag.Select(ctx, root, &result,
					dagql.Selector{Field: "mac"},
					dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}}}},
				)
				return
			}).IsPersistable(),
		}.Install(dag)
	}
	install(dag)
	var first dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, dag.Select(ctx, dag.Root(), &first, dagql.Selector{Field: "cachedMacContainer"}))
	require.True(t, dagql.HasPendingLazyEvaluation(first.Self().LastAction))
	_, err := first.Self().LastAction.ID()
	require.NoError(t, err)
	require.Equal(t, 1, results)

	ctx, _, dag = env.restart(t, ctx, cache)
	install(dag)
	other := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "other-mac-client", SessionID: "other-mac-session"})
	var second dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, dag.Select(other, dag.Root(), &second, dagql.Selector{Field: "cachedMacContainer"}))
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
		{engine.ServiceEndpointsVersion, true},
		{"v1.0.0", true},
	} {
		t.Run(test.version, func(t *testing.T) {
			view := call.View(engine.APIViewVersion(test.version))
			ctx, dag := newNestingTestServer(t, view)

			encoded, err := getSchemaJSON(core.TypesToIgnoreForModuleIntrospection, core.FieldsToIgnoreForModuleIntrospection, view, dag)
			require.NoError(t, err)
			schema := decodeSchemaResponse(t, encoded).Schema
			mac := schemaField(schema.Query(), "mac")
			provider := schemaField(schema.Query(), "macProvider")
			if serviceEndpointsView.Contains(view) {
				require.NotNil(t, provider)
				require.Equal(t, "Socket", schemaArgument(t, provider, "socket").Directives.ExpectedType())
				require.NotNil(t, schema.Types.Get("MacProvider"))
				require.NotNil(t, schemaField(schema.Types.Get("MacProvider"), "socket"))
				require.Equal(t, "MacProvider", schemaArgument(t, mac, "provider").Directives.ExpectedType())
				require.True(t, schemaArgument(t, mac, "provider").IsOptional())
			} else {
				require.Nil(t, provider)
				require.Nil(t, schema.Types.Get("MacProvider"))
				if mac != nil {
					require.False(t, slices.ContainsFunc(mac.Args, func(arg codegenintrospection.InputValue) bool { return arg.Name == "provider" }))
				}
			}
			require.Nil(t, schema.Types.Get("Mac"))
			require.Nil(t, schema.Types.Get("MacTenant"))
			require.Nil(t, schema.Types.Get("MacSession"))
			container := schema.Types.Get("MacContainer")
			if !test.available {
				require.Nil(t, mac)
				require.Nil(t, container)
				return
			}
			require.NotNil(t, mac)
			require.NotNil(t, container)
			require.Equal(t, "MacContainer", mac.TypeRef.OfType.Name)
			require.True(t, schemaArgument(t, mac, "macOSVersion").IsOptional())
			require.Equal(t, "false", *schemaArgument(t, mac, "exclusive").DefaultValue)
			require.False(t, slices.ContainsFunc(mac.Args, func(arg codegenintrospection.InputValue) bool { return arg.Name == "flavor" }))
			for _, field := range []string{"desktop", "terminal", "sync", "directory", "file", "stdout"} {
				require.NotNil(t, schemaField(container, field))
			}
			require.Equal(t, "MacContainer", schemaField(container, "sync").TypeRef.OfType.Name)
			for _, field := range []string{"tenant", "release"} {
				require.Nil(t, schemaField(container, field))
			}
			for _, name := range []string{"withExec", "withSystemExec"} {
				exec := schemaField(container, name)
				require.NotNil(t, exec)
				require.Equal(t, "MacContainer", exec.TypeRef.OfType.Name)
				require.Len(t, exec.Args, 4)
				require.False(t, schemaArgument(t, exec, "args").IsOptional())
				require.Equal(t, "false", *schemaArgument(t, exec, "noCache").DefaultValue)
				require.Equal(t, "0", *schemaArgument(t, exec, "timeoutSeconds").DefaultValue)
				require.Equal(t, "false", *schemaArgument(t, exec, "disableDaggerInDagger").DefaultValue)
			}
			require.Equal(t, "Directory", schemaArgument(t, schemaField(container, "withDirectory"), "directory").Directives.ExpectedType())
			require.Equal(t, "File", schemaArgument(t, schemaField(container, "withFile"), "file").Directives.ExpectedType())
			require.Equal(t, "Secret", schemaArgument(t, schemaField(container, "withSecretVariable"), "secret").Directives.ExpectedType())
			require.Nil(t, schemaField(schema.Query(), "__macAction"))
			require.Nil(t, schemaField(schema.Query(), "__macMachine"))
			require.Nil(t, schemaField(schema.Types.Get("Directory"), "__macContainerAction"))

			var source dagql.ObjectResult[*core.Directory]
			require.NoError(t, dag.Select(ctx, dag.Root(), &source, dagql.Selector{Field: "directory"}))
			id, err := source.ID()
			require.NoError(t, err)
			sourceID, err := id.Encode()
			require.NoError(t, err)
			_, err = dag.Query(ctx, `query($source: ID!) {
				mac(macOSVersion: "26.1") {
					desktop { id }
					withDirectory(path: "src", directory: $source) {
						withWorkdir(path: "src") {
							withExec(args: ["false"]) {
								directory(path: ".") { id }
							}
						}
					}
				}
			}`, map[string]any{"source": sourceID})
			require.NoError(t, err)
		})
	}
}

func TestMacProviderSelection(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	installMacSyncTestWorkspace(srv)
	var socket dagql.ObjectResult[*core.Socket]
	require.NoError(t, srv.Select(ctx, srv.Root(), &socket,
		dagql.Selector{Field: "__newSocketListener"}, dagql.Selector{Field: "socket"}))
	socketID, err := socket.ID()
	require.NoError(t, err)
	var provider dagql.ObjectResult[*core.MacProvider]
	require.NoError(t, srv.Select(ctx, srv.Root(), &provider, dagql.Selector{
		Field: "macProvider", Args: []dagql.NamedInput{{Name: "socket", Value: dagql.NewID[*core.Socket](socketID)}},
	}))
	var raw dagql.ObjectResult[*core.Socket]
	require.ErrorContains(t, srv.Select(ctx, provider, &raw, dagql.Selector{Field: "socket"}), "dedicated mac provider")
	id, err := provider.ID()
	require.NoError(t, err)
	var selected, implicit dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(ctx, srv.Root(), &selected, dagql.Selector{
		Field: "mac", Args: []dagql.NamedInput{{Name: "provider", Value: dagql.Opt(dagql.NewID[*core.MacProvider](id))}},
	}))
	require.NoError(t, srv.Select(ctx, srv.Root(), &implicit, dagql.Selector{Field: "mac"}))
	require.Nil(t, implicit.Self().Machine.Self().Provider.Self())
	require.Same(t, provider.Self(), selected.Self().Machine.Self().Provider.Self())

	// A provider must stay lazy and follow the selected machine into its action.
	var child dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(ctx, selected, &child, dagql.Selector{
		Field: "withExec", Args: []dagql.NamedInput{{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}}},
	}))
	action := child.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.Same(t, provider.Self(), action.Machine.Self().Provider.Self())
	require.True(t, action.Spec.Action.SkipCache)
	var desktop dagql.ObjectResult[*core.Service]
	require.ErrorContains(t, srv.Select(ctx, child, &desktop, dagql.Selector{Field: "desktop"}), "default client provider")
}
