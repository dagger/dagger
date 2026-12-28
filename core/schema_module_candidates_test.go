package core

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

type installedPreferenceServer struct {
	*persistedFamiliesTestQueryServer
	served *SchemaBuilder
}

func (s *installedPreferenceServer) CurrentServedDeps(context.Context) (*SchemaBuilder, error) {
	return s.served, nil
}

// installPreferenceScope installs _implementationScoped as the schema has it: the
// implementation digest finds the module, whatever name it is installed as, and
// joins no two loads of it.
func installPreferenceScope(t *testing.T, srv *dagql.Server) {
	t.Helper()
	dagql.Fields[*Module]{dagql.NodeFunc("_implementationScoped", func(ctx context.Context, self dagql.ObjectResult[*Module], _ struct{}) (dagql.ObjectResult[*Module], error) {
		value, err := dagql.NewObjectResultForCurrentCall(ctx, srv, self.Self().Clone())
		if err != nil {
			return value, err
		}
		return value.WithContentDigest(ctx, digest.FromString("implementation:"+self.Self().OriginalName), call.ExtraDigestLabelLookupOnly)
	})}.Install(srv)
}
func preferenceModule(t *testing.T, env *persistedFamiliesTestEnv, ctx context.Context, cache *dagql.Cache, srv *dagql.Server, field, name string, dependencies ...dagql.ObjectResult[*Module]) dagql.ObjectResult[*Module] {
	t.Helper()
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	source := env.attach(t, ctx, cache, srv, field+"-source", &ModuleSource{Kind: ModuleSourceKindLocal, ModuleName: name, ModuleOriginalName: name, SourceRootSubpath: ".", Local: &LocalModuleSource{ContextDirectoryPath: "/" + field}}).(dagql.ObjectResult[*ModuleSource])
	mods := make([]Mod, len(dependencies))
	for i, dep := range dependencies {
		mods[i] = NewUserMod(dep)
	}
	module := &Module{NameField: name, OriginalName: name, Source: dagql.NonNull(source), Deps: NewSchemaBuilder(query, mods)}
	return env.attach(t, ctx, cache, srv, field, module).(dagql.ObjectResult[*Module])
}

func TestModDepsForCallInstalledPreference(t *testing.T) {
	for _, before := range []bool{true, false} {
		name := "import after installation"
		if before {
			name = "import before installation"
		}
		t.Run(name, func(t *testing.T) {
			a := newPersistedFamiliesTestEnv(t, "a")
			actx, ac, asrv := a.open(t)
			installPreferenceScope(t, asrv)
			amod := preferenceModule(t, a, actx, ac, asrv, "producer", "probe")
			scoped, err := ImplementationScopedModule(actx, amod)
			require.NoError(t, err)
			var bundle dagql.ValueBundle
			require.NoError(t, ac.WithExportedValues(actx, dagql.ValueSelection{Roots: []dagql.AnyResult{scoped}}, config.RefConfig{}, func(_ context.Context, v *dagql.ExportedValues) error { bundle = v.Bundle; return nil }))
			b := newPersistedFamiliesTestEnv(t, "b")
			ctx, cache, srv := b.open(t)
			installPreferenceScope(t, srv)
			query, err := CurrentQuery(ctx)
			require.NoError(t, err)
			facade := &installedPreferenceServer{persistedFamiliesTestQueryServer: query.Server.(*persistedFamiliesTestQueryServer)}
			query.Server = facade
			var mapping []dagql.ImportedValue
			if before {
				merged, err := cache.MergeValues(ctx, dagql.CloudCacheID, protocoltest.Download(bundle))
				require.NoError(t, err)
				mapping = merged.Imported()
			}
			dep := preferenceModule(t, b, ctx, cache, srv, "consumer-dep", "dependency")
			installed := preferenceModule(t, b, ctx, cache, srv, "consumer", "probe", dep)
			facade.served = NewSchemaBuilder(query, []Mod{NewUserMod(installed), NewUserMod(dep)})
			if !before {
				merged, err := cache.MergeValues(ctx, dagql.CloudCacheID, protocoltest.Download(bundle))
				require.NoError(t, err)
				mapping = merged.Imported()
			}
			recorded := mapping[0].ResultID
			candidates, err := query.installedSchemaModuleCandidates(ctx, cache, "")
			require.NoError(t, err)
			require.Len(t, candidates, 2, "direct modules and their transitive duplicates appear only once")
			installedID, err := cache.PersistedResultID(installed)
			require.NoError(t, err)
			require.Equal(t, installedID, candidates[0].ModuleResultID)
			loaded, err := cache.LoadResultByResultIDForSchema(ctx, b.session, srv, recorded, candidates)
			require.NoError(t, err)
			loadedID, err := cache.PersistedResultID(loaded)
			require.NoError(t, err)
			require.Equal(t, installedID, loadedID, "comparison must retain the operational Module")

			// A process that another client recorded runs as the installed module too.
			theirs, err := cache.LoadResultByResultID(ctx, b.session, srv, recorded)
			require.NoError(t, err)
			own, err := query.ProcessModuleContext(ctx, theirs.(dagql.ObjectResult[*Module]))
			require.NoError(t, err)
			ownID, err := cache.PersistedResultID(own)
			require.NoError(t, err)
			require.Equal(t, installedID, ownID)
			for _, position := range []string{"module", "receiver", "argument", "implicit", "ancestor"} {
				t.Run(position, func(t *testing.T) {
					ref := &dagql.ResultCallRef{ResultID: recorded}
					frame := &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "report", Type: dagql.NewResultCallType(dagql.String("").Type())}
					arg := &dagql.ResultCallArg{Name: "module", Value: &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindResultRef, ResultRef: ref}}
					switch position {
					case "module":
						frame.Module = &dagql.ResultCallModule{Name: "probe", ResultRef: ref}
					case "receiver":
						frame.Receiver = ref
					case "argument":
						frame.Args = []*dagql.ResultCallArg{arg}
					case "implicit":
						frame.ImplicitInputs = []*dagql.ResultCallArg{arg}
					case "ancestor":
						frame.Receiver = &dagql.ResultCallRef{Call: &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "ancestor", Type: frame.Type, Args: []*dagql.ResultCallArg{arg}}}
					}
					recovered, err := query.ModDepsForCall(ctx, frame)
					require.NoError(t, err)
					found := false
					for _, mod := range recovered.Mods() {
						if mod.ModuleResult().Self() != nil {
							id, err := cache.PersistedResultID(mod.ModuleResult())
							require.NoError(t, err)
							if id == installedID {
								found = true
							}
						}
					}
					require.True(t, found)
					require.Equal(t, recorded, ref.ResultID, "schema recovery leaves the recorded frame exact")
				})
			}
		})
	}
}

// One module is installed under two names, which have one implementation digest. A
// process runs as the one that it was made over, and as the one of that name where
// it was made over another session's copy.
func TestProcessModuleContextKeepsTheNameOfTheModule(t *testing.T) {
	alias := func(t *testing.T, env *persistedFamiliesTestEnv, ctx context.Context, cache *dagql.Cache, srv *dagql.Server) dagql.ObjectResult[*Module] {
		module := preferenceModule(t, env, ctx, cache, srv, "source-of-alias", "probe").Self().Clone()
		module.NameField = "alias"
		return env.attach(t, ctx, cache, srv, "alias", module).(dagql.ObjectResult[*Module])
	}
	a := newPersistedFamiliesTestEnv(t, "a")
	actx, ac, asrv := a.open(t)
	installPreferenceScope(t, asrv)
	theirs, err := ImplementationScopedModule(actx, alias(t, a, actx, ac, asrv))
	require.NoError(t, err)
	var bundle dagql.ValueBundle
	require.NoError(t, ac.WithExportedValues(actx, dagql.ValueSelection{Roots: []dagql.AnyResult{theirs}}, config.RefConfig{}, func(_ context.Context, v *dagql.ExportedValues) error { bundle = v.Bundle; return nil }))

	b := newPersistedFamiliesTestEnv(t, "b")
	ctx, cache, srv := b.open(t)
	installPreferenceScope(t, srv)
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	original, renamed := preferenceModule(t, b, ctx, cache, srv, "original", "probe"), alias(t, b, ctx, cache, srv)
	query.Server = &installedPreferenceServer{
		persistedFamiliesTestQueryServer: query.Server.(*persistedFamiliesTestQueryServer),
		served:                           NewSchemaBuilder(query, []Mod{NewUserMod(original), NewUserMod(renamed)}),
	}
	merged, err := cache.MergeValues(ctx, dagql.CloudCacheID, protocoltest.Download(bundle))
	require.NoError(t, err)
	imported, err := cache.LoadResultByResultID(ctx, b.session, srv, merged.Imported()[0].ResultID)
	require.NoError(t, err)
	scopedOriginal, err := ImplementationScopedModule(ctx, original)
	require.NoError(t, err)
	scopedRenamed, err := ImplementationScopedModule(ctx, renamed)
	require.NoError(t, err)

	for name, tc := range map[string]struct{ recorded, want dagql.ObjectResult[*Module] }{
		"the first":                {scopedOriginal, original},
		"the second":               {scopedRenamed, renamed},
		"another session's second": {imported.(dagql.ObjectResult[*Module]), renamed},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := query.ProcessModuleContext(ctx, tc.recorded)
			require.NoError(t, err)
			gotID, err := cache.PersistedResultID(got)
			require.NoError(t, err)
			wantID, err := cache.PersistedResultID(tc.want)
			require.NoError(t, err)
			require.Equal(t, wantID, gotID, "it runs as %q", got.Self().Name())
		})
	}
}

func TestModDepsForCallInstalledPreferenceTraversal(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "traversal")
	ctx, cache, srv := env.open(t)
	installPreferenceScope(t, srv)
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	dependency := preferenceModule(t, env, ctx, cache, srv, "dependency", "dependency")
	first := preferenceModule(t, env, ctx, cache, srv, "first", "first", dependency)
	second := preferenceModule(t, env, ctx, cache, srv, "second", "second", dependency)
	facade := &installedPreferenceServer{persistedFamiliesTestQueryServer: query.Server.(*persistedFamiliesTestQueryServer), served: NewSchemaBuilder(query, []Mod{NewUserMod(first), NewUserMod(second), NewUserMod(first)})}
	query.Server = facade
	candidates, err := query.installedSchemaModuleCandidates(ctx, cache, "")
	require.NoError(t, err)
	require.Len(t, candidates, 3)
	for i, module := range []dagql.ObjectResult[*Module]{first, second, dependency} {
		id, err := cache.PersistedResultID(module)
		require.NoError(t, err)
		require.Equal(t, id, candidates[i].ModuleResultID)
		scoped, err := ImplementationScopedModule(ctx, module)
		require.NoError(t, err)
		scopedID, err := cache.PersistedResultID(scoped)
		require.NoError(t, err)
		require.Equal(t, scopedID, candidates[i].ScopedResultID)
	}
}

// A call that references no module doesn't resolve the session's installed
// modules; a call that references one does.
func TestModDepsForCallResolvesInstalledOnlyWhenNeeded(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "only-when-needed")
	ctx, cache, srv := env.open(t)
	sentinel := errors.New("installed modules resolved")
	var resolved atomic.Int32
	dagql.Fields[*Module]{dagql.NodeFunc("_implementationScoped", func(context.Context, dagql.ObjectResult[*Module], struct{}) (dagql.ObjectResult[*Module], error) {
		resolved.Add(1)
		return dagql.ObjectResult[*Module]{}, sentinel
	})}.Install(srv)
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	installed := preferenceModule(t, env, ctx, cache, srv, "installed", "installed")
	query.Server = &installedPreferenceServer{
		persistedFamiliesTestQueryServer: query.Server.(*persistedFamiliesTestQueryServer),
		served:                           NewSchemaBuilder(query, []Mod{NewUserMod(installed)}),
	}
	typ := dagql.NewResultCallType(dagql.String("").Type())

	_, err = query.ModDepsForCall(ctx, &dagql.ResultCall{Kind: dagql.ResultCallKindField, Field: "report", Type: typ})
	require.NoError(t, err)
	require.Zero(t, resolved.Load(), "a call without module references resolved the installed modules")

	id, err := cache.PersistedResultID(installed)
	require.NoError(t, err)
	_, err = query.ModDepsForCall(ctx, &dagql.ResultCall{
		Kind: dagql.ResultCallKindField, Field: "report", Type: typ,
		Module: &dagql.ResultCallModule{Name: "installed", ResultRef: &dagql.ResultCallRef{ResultID: id}},
	})
	require.ErrorContains(t, err, sentinel.Error())
	require.NotZero(t, resolved.Load())
}

// A function that loads a result by its ID reads no commit by it. Loading it
// still recovers a schema, which reads the modules the session serves to
// choose the installed copy of each module the ID references. That is the
// cache's own work, so it runs under no read state: otherwise every function
// whose code loads an object of a module by its ID, as the code a generated
// entrypoint runs does, would leave no record of its reads.
func TestRecoveringTheSchemaOfAHandleIsNoReadOfTheCommit(t *testing.T) {
	env := newPersistedFamiliesTestEnv(t, "schema-recovery-read")
	ctx, cache, srv := env.open(t)
	var scoped atomic.Int32
	dagql.Fields[*Module]{dagql.NodeFunc("_implementationScoped", func(ctx context.Context, self dagql.ObjectResult[*Module], _ struct{}) (dagql.ObjectResult[*Module], error) {
		scoped.Add(1)
		value, err := dagql.NewObjectResultForCurrentCall(ctx, srv, self.Self().Clone())
		if err != nil {
			return value, err
		}
		return value.WithContentDigest(ctx, digest.FromString("implementation:"+self.Self().OriginalName), call.ExtraDigestLabelLookupOnly)
	})}.Install(srv)
	query, err := CurrentQuery(ctx)
	require.NoError(t, err)
	installed := preferenceModule(t, env, ctx, cache, srv, "installed", "installed")
	served := &readStateServer{inner: &installedPreferenceServer{
		persistedFamiliesTestQueryServer: query.Server.(*persistedFamiliesTestQueryServer),
		served:                           NewSchemaBuilder(query, []Mod{NewUserMod(installed)}),
	}}
	query.Server = served
	id, err := cache.PersistedResultID(installed)
	require.NoError(t, err)
	call := &dagql.ResultCall{
		Kind: dagql.ResultCallKindField, Field: "report", Type: dagql.NewResultCallType(dagql.String("").Type()),
		Module: &dagql.ResultCallModule{Name: "installed", ResultRef: &dagql.ResultCallRef{ResultID: id}},
	}

	collecting := dagql.ContextWithReadCollector(ctx, &dagql.ReadCollector{})
	for name, load := range map[string]func() error{
		"the dependencies of a call": func() error {
			_, err := query.ModDepsForCall(collecting, call)
			return err
		},
		"the server of a result's call": func() error {
			_, err := serverForResultCall(collecting, call)
			return err
		},
	} {
		askedBefore := served.asked.Load()
		require.NoError(t, load(), name)
		require.Greater(t, served.asked.Load(), askedBefore, "%s asked which modules are served", name)
	}
	require.NotZero(t, scoped.Load(), "no implementation was selected")
	require.Zero(t, served.underReadState.Load(), "the served modules were asked under the function's read state")
}
