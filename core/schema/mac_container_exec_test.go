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
	"github.com/dagger/dagger/engine/macexec"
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
	installMacSyncTestWorkspace(srv)
	dagql.Fields[*core.Query]{
		dagql.Func("macTestService", func(_ context.Context, _ *core.Query, args struct{ Name string }) (*core.Service, error) {
			return &core.Service{CustomHostname: args.Name}, nil
		}),
		dagql.Func("macTestTunnel", func(ctx context.Context, _ *core.Query, args struct{ Service core.ServiceID }) (*core.Service, error) {
			upstream, err := args.Service.Load(ctx, dagql.CurrentDagqlServer(ctx))
			return &core.Service{TunnelUpstream: upstream}, err
		}),
	}.Install(srv)
	var base, bound, rebound, grouped, replaced, canonical, next dagql.ObjectResult[*core.MacContainer]
	var service, replacement, tunnel dagql.ObjectResult[*core.Service]
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, dagql.Selector{Field: "mac"}))
	selectService := func(name string) dagql.Selector {
		return dagql.Selector{Field: "macTestService", Args: []dagql.NamedInput{{Name: "name", Value: dagql.String(name)}}}
	}
	require.NoError(t, srv.Select(ctx, srv.Root(), &service, selectService("dockerd")))
	require.NoError(t, srv.Select(ctx, srv.Root(), &replacement, selectService("registry")))
	id, err := service.ID()
	require.NoError(t, err)
	require.NoError(t, srv.Select(ctx, srv.Root(), &tunnel, dagql.Selector{Field: "macTestTunnel", Args: []dagql.NamedInput{{Name: "service", Value: dagql.NewID[*core.Service](id)}}}))
	bind := func(alias string, service dagql.ObjectResult[*core.Service]) dagql.Selector {
		id, err := service.ID()
		require.NoError(t, err)
		return dagql.Selector{Field: "withServiceBinding", Args: []dagql.NamedInput{
			{Name: "alias", Value: dagql.String(alias)}, {Name: "service", Value: dagql.NewID[*core.Service](id)},
		}}
	}
	require.ErrorContains(t, srv.Select(ctx, base, &bound, bind("invalid alias", service)), "invalid Mac service alias")
	require.ErrorContains(t, srv.Select(ctx, base, &bound, bind("docker", tunnel)), "a host.tunnel service listens on the client host")
	require.NoError(t, srv.Select(ctx, base, &bound, bind("docker", service)))
	require.Empty(t, base.Self().Services)
	require.NoError(t, srv.Select(ctx, bound, &rebound, bind("Docker", service)))
	require.Len(t, rebound.Self().Services, 1)
	require.NoError(t, srv.Select(ctx, rebound, &grouped, bind("engine", service)))
	exec := dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{
		{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}},
		{Name: "discardMachineChanges", Value: dagql.Boolean(true)},
	}}
	require.NoError(t, srv.Select(ctx, grouped, &next, exec))
	action := next.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.Len(t, action.Services, 1)
	require.Equal(t, "dockerd", action.Services[0].Hostname)
	require.Equal(t, core.AliasSet{"docker", "engine"}, action.Services[0].Aliases)
	require.Equal(t, []string{"docker", "engine"}, action.Spec.ServiceAliases)
	require.NotEmpty(t, action.Spec.Nonce)
	require.True(t, action.Spec.Action.SkipCache)

	require.NoError(t, srv.Select(ctx, grouped, &replaced, bind("Docker", replacement)))
	require.NoError(t, srv.Select(ctx, replaced, &next, exec))
	action = next.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.Len(t, action.Services, 2)
	require.Equal(t, "registry", action.Services[0].Hostname)
	require.Equal(t, core.AliasSet{"docker"}, action.Services[0].Aliases)
	require.Equal(t, "dockerd", action.Services[1].Hostname)
	require.Equal(t, core.AliasSet{"engine"}, action.Services[1].Aliases)
	require.Equal(t, "dockerd", grouped.Self().Services[0].Hostname)

	require.NoError(t, srv.Select(ctx, base, &canonical, bind("", service)))
	require.NoError(t, srv.Select(ctx, canonical, &next, bind("", service), exec))
	action = next.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.Len(t, action.Services, 1)
	require.Equal(t, "dockerd", action.Services[0].Hostname)
	require.Empty(t, action.Services[0].Aliases)

	endpoint := func(name, alias string, port int, scheme string) dagql.Selector {
		return dagql.Selector{Field: "withServiceEndpointVariable", Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(name)}, {Name: "alias", Value: dagql.String(alias)},
			{Name: "port", Value: dagql.Int(port)}, {Name: "scheme", Value: dagql.String(scheme)},
		}}
	}
	require.ErrorContains(t, srv.Select(ctx, grouped, &next, endpoint("invalid key", "docker", 2375, "")), "invalid environment variable name")
	require.ErrorContains(t, srv.Select(ctx, grouped, &next, endpoint("ADDR", "invalid alias", 2375, "")), "invalid Mac service alias")
	require.ErrorContains(t, srv.Select(ctx, grouped, &next, endpoint("ADDR", "docker", 0, "")), "invalid Mac service TCP port")
	require.ErrorContains(t, srv.Select(ctx, grouped, &next, endpoint("ADDR", "docker", 2375, "tcp://")), "invalid Mac service endpoint scheme")
	require.ErrorContains(t, srv.Select(ctx, base, &next, endpoint("ADDR", "docker", 2375, ""), exec), "require a service binding")
	literal := dagql.Selector{Field: "withEnvVariable", Args: []dagql.NamedInput{
		{Name: "name", Value: dagql.String("ADDR")}, {Name: "value", Value: dagql.String("localhost")},
	}}
	var configured dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(ctx, grouped, &configured, literal,
		endpoint("ADDR", "Docker", 2375, "tcp"), endpoint("ADMIN", "engine", 2376, "")))
	require.NotContains(t, configured.Self().Env, "ADDR")
	require.Empty(t, grouped.Self().ServiceEndpoints)
	require.NoError(t, srv.Select(ctx, configured, &next, exec))
	action = next.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.Equal(t, map[string]macexec.ServiceEndpoint{
		"ADDR":  {Alias: "docker", Port: 2375, Scheme: "tcp"},
		"ADMIN": {Alias: "engine", Port: 2376},
	}, action.Spec.Action.ServiceEndpoints)
	require.True(t, action.Spec.Action.SkipCache)
	require.NoError(t, srv.Select(ctx, configured, &next, literal, exec))
	action = next.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.Equal(t, "localhost", action.Spec.Action.Env["ADDR"])
	require.NotContains(t, action.Spec.Action.ServiceEndpoints, "ADDR")
	require.Contains(t, configured.Self().ServiceEndpoints, "ADDR")
	guestPath, err := core.MacContainerGuestPath(dagql.ContextWithServer(ctx, srv), configured.Self(), "/etc/hosts")
	require.NoError(t, err)
	copyAction := guestPath.Self().Lazy.(*core.MacWorkspaceLazy).Output.Self().Lazy.(*core.MacWorkspaceLazy)
	require.Empty(t, copyAction.Services)
	require.Empty(t, copyAction.Spec.Action.ServiceEndpoints)
}
