package schema

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// entrypointRuntimeTestSDK is the SDK of a module whose entrypoint declares a
// runtime. built counts the runtimes it has built, each unlike the others.
type entrypointRuntimeTestSDK struct {
	prebuildTestSDK
	built int
}

func (s *entrypointRuntimeTestSDK) AsRuntime() (core.Runtime, bool)                  { return s, true }
func (s *entrypointRuntimeTestSDK) CloneForModuleSource(*core.ModuleSource) core.SDK { return s }

func (s *entrypointRuntimeTestSDK) PrebuildFile(context.Context, dagql.ObjectResult[*core.Module], *core.Platform) (file dagql.ObjectResult[*core.File], _ bool, _ error) {
	return file, false, nil
}

func (s *entrypointRuntimeTestSDK) RuntimeImage(context.Context, dagql.ObjectResult[*core.Module], *core.Platform) (image dagql.ObjectResult[*core.Container], _ bool, _ error) {
	return image, false, nil
}

func (s *entrypointRuntimeTestSDK) RuntimeContainer(ctx context.Context, mod dagql.ObjectResult[*core.Module]) (ctr dagql.ObjectResult[*core.Container], _ bool, _ error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return ctr, false, err
	}
	s.built++
	return ctr, true, srv.Select(ctx, srv.Root(), &ctr, dagql.Selector{Field: "container"}, dagql.Selector{
		Field: "withEnvVariable",
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.NewString("BUILT_FOR")},
			{Name: "value", Value: dagql.NewString(fmt.Sprintf("%s-%d", mod.Self().Name(), s.built))},
		},
	})
}

// Every load of a module has one runtime for its calls, though each load is a
// run of its own and can hold another build of the module. Two names of one
// module have a runtime each, which can be built of the name.
func TestEntrypointRuntimeGoesByTheImplementation(t *testing.T) {
	t.Parallel()

	e := newTransferTestEngine(t, []byte("salt"))
	sdk := &entrypointRuntimeTestSDK{}
	loads := 0
	runtimeOf := func(session, name string) uint64 {
		t.Helper()
		ctx := e.session(t, session)
		var dir dagql.ObjectResult[*core.Directory]
		require.NoError(t, e.dag.Select(ctx, e.dag.Root(), &dir, dagql.Selector{Field: "directory"}))
		loads++
		src := attachDefinitionTestResult(t, ctx, e.cache, e.dag, session+"-session", fmt.Sprintf("source-%d", loads), &core.ModuleSource{
			Kind:               core.ModuleSourceKindDir,
			ModuleName:         name,
			ModuleOriginalName: "demo",
			EngineVersion:      engine.Version,
			ContextDirectory:   dir,
			SDKImpl:            sdk,
		})
		mod := attachDefinitionTestResult(t, ctx, e.cache, e.dag, session+"-session", fmt.Sprintf("module-%d", loads), &core.Module{
			NameField:    name,
			OriginalName: "demo",
			Source:       dagql.NonNull(src),
			Deps:         core.NewSchemaBuilder(core.NewRoot(e.srv), nil),
		})
		ctr, err := core.ModuleEntrypointRuntime(ctx, mod, nil)
		require.NoError(t, err)
		return scopedResultID(t, ctr)
	}

	first := runtimeOf("first", "demo")
	require.Equal(t, first, runtimeOf("second", "demo"), "another load of the module")
	require.Equal(t, 1, sdk.built)
	require.NotEqual(t, first, runtimeOf("third", "renamed"), "another name of the module")
	require.Equal(t, 2, sdk.built)
}
