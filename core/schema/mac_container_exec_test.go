package schema

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/session/mac"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/stretchr/testify/require"
)

func TestMacContainerExecBranches(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	var initial, both, discardBoth dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(ctx, srv.Root(), &initial, dagql.Selector{Field: "mac"}))
	require.True(t, mac.ValidContainerRoot(initial.Self().Root))
	require.Nil(t, initial.Self().SystemState.Self())
	require.Nil(t, initial.Self().LastAction.Self())

	other := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "other-mac", SessionID: "other-mac"})
	var sameBase dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(other, srv.Root(), &sameBase, dagql.Selector{Field: "mac"}))
	require.Equal(t, initial.Self().Root, sameBase.Self().Root)

	execArgs := dagql.NamedInput{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}}
	require.NoError(t, srv.Select(ctx, initial, &both, dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{execArgs}}))
	combined := both.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.True(t, combined.Spec.Action.FullWorkspace)
	require.True(t, combined.Spec.CaptureMachine)
	require.True(t, combined.Spec.NestedSession)
	require.Equal(t, initial.Self().Root, combined.Spec.Action.Root)
	require.Equal(t, both.Self().LastAction.Self(), both.Self().SystemState.Self())
	require.True(t, both.Self().Workspace.Self().Lazy.(*core.MacWorkspaceLazy).ReplaceWorkspace)

	require.NoError(t, srv.Select(ctx, both, &discardBoth, dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{
		execArgs,
		{Name: "discardMachineChanges", Value: dagql.Boolean(true)},
		{Name: "discardContainerChanges", Value: dagql.Boolean(true)},
		{Name: "asRoot", Value: dagql.Boolean(true)},
		{Name: "disableDaggerInDagger", Value: dagql.Boolean(true)},
	}}))
	discarded := discardBoth.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.False(t, discarded.Spec.Action.FullWorkspace)
	require.False(t, discarded.Spec.CaptureMachine)
	require.False(t, discarded.Spec.NestedSession)
	require.True(t, discarded.Spec.AsRoot)
	require.Equal(t, both.Self().SystemState.Self(), discarded.SystemState.Self())
	require.Equal(t, both.Self().SystemState.Self(), discardBoth.Self().SystemState.Self())
	require.False(t, discardBoth.Self().Workspace.Self().Lazy.(*core.MacWorkspaceLazy).ReplaceWorkspace)
	require.Nil(t, initial.Self().SystemState.Self())
}

func TestMacContainerAbsoluteCopiesFollowWorkspaceBoundary(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	var base dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, dagql.Selector{Field: "mac"}))
	var file dagql.ObjectResult[*core.File]
	require.NoError(t, srv.Select(ctx, srv.Root(), &file,
		dagql.Selector{Field: "directory"},
		dagql.Selector{Field: "withNewFile", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.String("payload")},
			{Name: "contents", Value: dagql.String("sample")},
		}},
		dagql.Selector{Field: "file", Args: []dagql.NamedInput{macPathArg("payload")}},
	))
	id, err := file.ID()
	require.NoError(t, err)
	copyAt := func(name string) *core.MacContainer {
		var out dagql.ObjectResult[*core.MacContainer]
		require.NoError(t, srv.Select(ctx, base, &out, dagql.Selector{Field: "withFile", Args: []dagql.NamedInput{
			macPathArg(name), {Name: "file", Value: dagql.NewID[*core.File](id)},
		}}))
		return out.Self()
	}
	inside := copyAt(base.Self().Root + "/payload")
	require.NotSame(t, base.Self().Workspace.Self(), inside.Workspace.Self())
	require.Empty(t, inside.Machine.Self().SystemCopies)
	outside := copyAt("/Users/dagger/Desktop/payload")
	require.Same(t, base.Self().Workspace.Self(), outside.Workspace.Self())
	require.Len(t, outside.Machine.Self().SystemCopies, 1)
	require.False(t, outside.Machine.Self().SystemCopies[0].Home)
	require.Empty(t, base.Self().Machine.Self().SystemCopies)
}

func TestMacContainerSyncEvaluatesWhenDiscardingBothChanges(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	installMacSyncTestWorkspace(srv)
	_, err := srv.Query(ctx, `{
		mac {
			withExec(args: ["true"], discardMachineChanges: true, discardContainerChanges: true) {
				sync { id }
			}
		}
	}`, nil)
	require.ErrorContains(t, err, "Mac machines require an attached client")
}

func installMacSyncTestWorkspace(srv *dagql.Server) {
	// This fixture has no Engine, so supply an already evaluated empty workspace.
	dagql.Fields[*core.Query]{dagql.Func("directory", func(context.Context, *core.Query, struct{}) (*core.Directory, error) {
		dir := &core.Directory{
			Dir:      new(core.LazyAccessor[string, *core.Directory]),
			Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
		}
		dir.SetPath("/")
		dir.SetSnapshot(nil)
		return dir, nil
	})}.Install(srv)
}

type failingMacCopySource struct{ core.LazyState }

func (*failingMacCopySource) Evaluate(context.Context, *core.Directory) error {
	return errors.New("Mac copy source failed")
}

func (*failingMacCopySource) AttachDependencies(context.Context, func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	return nil, nil
}

func (*failingMacCopySource) EncodePersisted(context.Context, *dagql.PersistEncodeContext) (json.RawMessage, error) {
	return nil, errors.New("test copy source is not persistable")
}

func TestMacContainerSyncEvaluatesAbsoluteCopySource(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	installMacSyncTestWorkspace(srv)
	dagql.Fields[*core.Query]{dagql.Func("failingMacInput", func(context.Context, *core.Query, struct{}) (*core.Directory, error) {
		return &core.Directory{
			Dir:      new(core.LazyAccessor[string, *core.Directory]),
			Snapshot: new(core.LazyAccessor[bkcache.ImmutableRef, *core.Directory]),
			Lazy:     &failingMacCopySource{core.NewLazyState()},
		}, nil
	})}.Install(srv)

	var source dagql.ObjectResult[*core.Directory]
	require.NoError(t, srv.Select(ctx, srv.Root(), &source, dagql.Selector{Field: "failingMacInput"}))
	id, err := source.ID()
	require.NoError(t, err)
	var staged, synced dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(ctx, srv.Root(), &staged,
		dagql.Selector{Field: "mac"},
		dagql.Selector{Field: "withDirectory", Args: []dagql.NamedInput{
			macPathArg("/Users/dagger/Desktop/files"), {Name: "directory", Value: dagql.NewID[*core.Directory](id)},
		}},
	))
	require.True(t, dagql.HasPendingLazyEvaluation(source))
	err = srv.Select(ctx, staged, &synced, dagql.Selector{Field: "sync"})
	require.ErrorContains(t, err, "Mac copy source failed")
}

func TestMacContainerServiceBinding(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	dagql.Fields[*core.Query]{
		dagql.Func("macTestService", func(context.Context, *core.Query, struct{}) (*core.Service, error) {
			return &core.Service{}, nil
		}),
	}.Install(srv)
	var base, bound, rebound, next dagql.ObjectResult[*core.MacContainer]
	var service dagql.ObjectResult[*core.Service]
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, dagql.Selector{Field: "mac"}))
	require.NoError(t, srv.Select(ctx, srv.Root(), &service, dagql.Selector{Field: "macTestService"}))
	id, err := service.ID()
	require.NoError(t, err)
	bind := func(alias string) dagql.Selector {
		return dagql.Selector{Field: "withServiceBinding", Args: []dagql.NamedInput{
			{Name: "alias", Value: dagql.String(alias)}, {Name: "service", Value: dagql.NewID[*core.Service](id)},
		}}
	}
	require.ErrorContains(t, srv.Select(ctx, base, &bound, bind("invalid alias")), "invalid Mac service alias")
	require.NoError(t, srv.Select(ctx, base, &bound, bind("docker")))
	require.Empty(t, base.Self().Services)
	require.NoError(t, srv.Select(ctx, bound, &rebound, bind("Docker")))
	require.Len(t, rebound.Self().Services, 1)
	require.NoError(t, srv.Select(ctx, rebound, &next, dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{
		{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}},
		{Name: "discardMachineChanges", Value: dagql.Boolean(true)},
	}}))
	action := next.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.Len(t, action.Services, 1)
	require.Equal(t, "docker", action.Services[0].Hostname)
	require.NotEmpty(t, action.Spec.Nonce)
	require.True(t, action.Spec.Action.SkipCache)
}
