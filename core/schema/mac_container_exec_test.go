package schema

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/macexec"
	"github.com/dagger/dagger/engine/session/mac"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

func TestMacContainerExecBranches(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	installMacSyncTestWorkspace(srv)
	var initial, workspace, system, child dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(ctx, srv.Root(), &initial, dagql.Selector{Field: "mac"}))
	require.True(t, mac.ValidContainerRoot(initial.Self().Root))
	require.Nil(t, initial.Self().SystemState.Self())
	require.Nil(t, initial.Self().LastAction.Self())

	other := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "other-mac", SessionID: "other-mac"})
	var sameBase dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(other, srv.Root(), &sameBase, dagql.Selector{Field: "mac"}))
	require.Equal(t, initial.Self().Root, sameBase.Self().Root)

	args := []dagql.NamedInput{{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}}}
	require.NoError(t, srv.Select(ctx, initial, &workspace, dagql.Selector{Field: "withExec", Args: args}))
	action := workspace.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.False(t, action.Spec.CaptureMachine)
	require.False(t, action.Spec.AsRoot)
	require.True(t, action.Spec.NestedSession)
	require.True(t, action.Spec.AllowSharedMachine)
	require.Nil(t, workspace.Self().SystemState.Self())
	frame, err := workspace.ResultCall()
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(frame.ImplicitInputs, func(input *dagql.ResultCallArg) bool {
		return input.Name == "macContainerExecVersion"
	}), "withExec must use a different key from the old API")

	systemArgs := append([]dagql.NamedInput{}, args...)
	systemArgs = append(systemArgs,
		dagql.NamedInput{Name: "disableDaggerInDagger", Value: dagql.Boolean(true)},
		dagql.NamedInput{Name: "timeoutSeconds", Value: dagql.Int(90)},
	)
	require.NoError(t, srv.Select(ctx, initial, &system, dagql.Selector{Field: "withSystemExec", Args: systemArgs}))
	captured := system.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.True(t, captured.Spec.CaptureMachine)
	require.True(t, captured.Spec.AsRoot)
	require.False(t, captured.Spec.NestedSession)
	require.False(t, captured.Spec.AllowSharedMachine)
	require.Equal(t, 90, captured.Spec.Action.TimeoutSeconds)
	require.Equal(t, initial.Self().Root, captured.Spec.Action.Root)
	require.Same(t, system.Self().LastAction.Self(), system.Self().SystemState.Self())

	require.NoError(t, srv.Select(ctx, system, &child, dagql.Selector{Field: "withExec", Args: args}))
	require.Same(t, system.Self().SystemState.Self(), child.Self().SystemState.Self())
	require.True(t, child.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy).Spec.AllowSharedMachine)
	require.Equal(t, system.Self().Root, child.Self().Root)
	require.Nil(t, initial.Self().SystemState.Self())
}

func TestMacContainerExecProjectsWorkspace(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	var result dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(ctx, srv.Root(), &result,
		dagql.Selector{Field: "mac"},
		dagql.Selector{Field: "withWorkdir", Args: []dagql.NamedInput{macPathArg("src")}},
		dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{
			{Name: "args", Value: dagql.ArrayInput[dagql.String]{"false"}},
		}},
	))
	action := result.Self().LastAction

	var subtree dagql.ObjectResult[*core.Directory]
	require.NoError(t, srv.Select(ctx, result, &subtree,
		dagql.Selector{Field: "directory", Args: []dagql.NamedInput{macPathArg("build")}},
	))
	projection := subtree.Self().Lazy.(*core.MacWorkspaceLazy)
	require.Equal(t, "src/build", projection.ProjectionPath)
	require.False(t, projection.ProjectFile)
	require.Same(t, action.Self(), projection.Output.Self())

	var file dagql.ObjectResult[*core.File]
	require.NoError(t, srv.Select(ctx, result, &file,
		dagql.Selector{Field: "file", Args: []dagql.NamedInput{macPathArg("build/binary")}},
	))
	fileParent := file.Self().Lazy.(*core.FileSubfileLazy).Parent
	projection = fileParent.Self().Lazy.(*core.MacWorkspaceLazy)
	require.Equal(t, "src/build/binary", projection.ProjectionPath)
	require.True(t, projection.ProjectFile)
	require.Same(t, action.Self(), projection.Output.Self())

	require.NoError(t, srv.Select(ctx, subtree, &file,
		dagql.Selector{Field: "directory", Args: []dagql.NamedInput{macPathArg("nested")}},
		dagql.Selector{Field: "file", Args: []dagql.NamedInput{macPathArg("relative-link")}},
	))
	fileParent = file.Self().Lazy.(*core.FileSubfileLazy).Parent
	projection = fileParent.Self().Lazy.(*core.MacWorkspaceLazy)
	require.Equal(t, "src/build/nested/relative-link", projection.ProjectionPath)
	require.True(t, projection.ProjectFile)
	require.Same(t, action.Self(), projection.Output.Self())

}

func TestMacContainerSystemExecRejectsSecrets(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	var initial dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(ctx, srv.Root(), &initial, dagql.Selector{Field: "mac"}))
	container := *initial.Self()
	container.Secrets = map[string]dagql.ObjectResult[*core.Secret]{"TOKEN": {}}
	_, err := core.MacContainerSystemExec(ctx, &container, core.MacContainerExecArgs{Args: []string{"true"}})
	require.ErrorContains(t, err, "withSystemExec cannot use secret variables")
}

func TestMacContainerExecSharedMachineEligibility(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	installMacSyncTestWorkspace(srv)
	var base, retained, outside dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, dagql.Selector{Field: "mac"}))
	args := dagql.NamedInput{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}}
	require.NoError(t, srv.Select(ctx, base, &retained, dagql.Selector{Field: "withSystemExec", Args: []dagql.NamedInput{args}}))
	require.NoError(t, srv.Select(ctx, base, &outside, dagql.Selector{
		Field: "withWorkdir", Args: []dagql.NamedInput{macPathArg("/Users/dagger")},
	}))

	for _, tt := range []struct {
		name    string
		field   string
		parent  dagql.ObjectResult[*core.MacContainer]
		options []dagql.NamedInput
		shared  bool
	}{
		{name: "nested by default", parent: base, shared: true},
		{name: "no cache", parent: base, shared: true, options: []dagql.NamedInput{{Name: "noCache", Value: dagql.Boolean(true)}}},
		{name: "no nested Dagger", parent: base, shared: true, options: []dagql.NamedInput{{Name: "disableDaggerInDagger", Value: dagql.Boolean(true)}}},
		{name: "system command", parent: base, field: "withSystemExec"},
		{name: "retained state", parent: retained, shared: true},
		{name: "outside workspace", parent: outside},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var executed dagql.ObjectResult[*core.MacContainer]
			field := tt.field
			if field == "" {
				field = "withExec"
			}
			require.NoError(t, srv.Select(ctx, tt.parent, &executed, dagql.Selector{
				Field: field, Args: append([]dagql.NamedInput{args}, tt.options...),
			}))
			action := executed.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
			require.True(t, action.Spec.PrivateMachine)
			require.Equal(t, tt.shared, action.Spec.AllowSharedMachine)
		})
	}
}

func TestMacContainerExecKeepsWorkspaceRootAcrossActions(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	installMacSyncTestWorkspace(srv)
	var base dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, dagql.Selector{Field: "mac"}))
	run := func(ctx context.Context, parent dagql.ObjectResult[*core.MacContainer], field string, args ...dagql.String) dagql.ObjectResult[*core.MacContainer] {
		var out dagql.ObjectResult[*core.MacContainer]
		require.NoError(t, srv.Select(ctx, parent, &out, dagql.Selector{
			Field: field, Args: []dagql.NamedInput{
				{Name: "args", Value: dagql.ArrayInput[dagql.String](args)},
			},
		}))
		require.Equal(t, out.Self().Root, out.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy).Spec.Action.Root)
		return out
	}

	first := run(ctx, base, "withExec", "/bin/sh", "-c", `printf '%s\n' "$PWD/tool" > tool-path`)
	sibling := run(ctx, base, "withExec", "true")
	require.True(t, mac.ValidContainerRoot(first.Self().Root))
	require.NotEqual(t, base.Self().Root, first.Self().Root)
	require.NotEqual(t, sibling.Self().Root, first.Self().Root)
	require.Equal(t, sibling.Self().Root, run(ctx, base, "withExec", "true").Self().Root)

	next := run(ctx, first, "withExec", "/bin/sh", "-c", `test "$(cat tool-path)" = "$PWD/tool"`)
	require.Equal(t, first.Self().Root, next.Self().Root)
	captured := run(ctx, next, "withSystemExec", "true")
	require.Equal(t, first.Self().Root, captured.Self().Root)

	dagql.Fields[*core.Query]{dagql.NodeFunc("macClientDirectory", func(ctx context.Context, _ dagql.ObjectResult[*core.Query], args struct{ Content string }) (dagql.ObjectResult[*core.Directory], error) {
		src := core.NewMacDirectory(base.Self().Workspace, nil)
		res, err := dagql.NewObjectResultForCurrentCall(ctx, srv, src)
		if err != nil {
			return res, err
		}
		return res.WithContentDigest(ctx, digest.FromString(args.Content))
	}).WithInput(dagql.PerClientInput)}.Install(srv)
	withInput := func(ctx context.Context, content string) dagql.ObjectResult[*core.MacContainer] {
		var input dagql.ObjectResult[*core.Directory]
		require.NoError(t, srv.Select(ctx, srv.Root(), &input, dagql.Selector{Field: "macClientDirectory", Args: []dagql.NamedInput{
			{Name: "content", Value: dagql.String(content)},
		}}))
		id, err := input.ID()
		require.NoError(t, err)
		var out dagql.ObjectResult[*core.MacContainer]
		require.NoError(t, srv.Select(ctx, srv.Root(), &out, dagql.Selector{Field: "mac"}, dagql.Selector{
			Field: "withDirectory", Args: []dagql.NamedInput{
				macPathArg("."), {Name: "directory", Value: dagql.NewID[*core.Directory](id)},
			},
		}))
		return out
	}
	other := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "other-root", SessionID: "other-root"})
	withFiles := run(ctx, withInput(ctx, "same input"), "withExec", "true")
	require.Equal(t, withFiles.Self().Root, run(other, withInput(other, "same input"), "withExec", "true").Self().Root)
	require.NotEqual(t, withFiles.Self().Root, run(other, withInput(other, "other input"), "withExec", "true").Self().Root)

	uncachedExec := dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{
		{Name: "args", Value: dagql.ArrayInput[dagql.String]{"true"}},
		{Name: "noCache", Value: dagql.Boolean(true)},
	}}
	var uncached, uncachedRepeat dagql.ObjectResult[*core.MacContainer]
	require.NoError(t, srv.Select(ctx, base, &uncached, uncachedExec))
	require.NoError(t, srv.Select(ctx, base, &uncachedRepeat, uncachedExec))
	firstSpec := uncached.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy).Spec
	repeatSpec := uncachedRepeat.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy).Spec
	require.Equal(t, firstSpec.Action.Root, repeatSpec.Action.Root)
	require.NotEmpty(t, firstSpec.Nonce)
	require.NotEmpty(t, repeatSpec.Nonce)
	require.NotEqual(t, firstSpec.Nonce, repeatSpec.Nonce)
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

	ctx = dagql.ContextWithServer(ctx, srv)
	args := core.MacContainerExecArgs{Args: []string{"true"}}
	out, err := core.MacContainerExec(ctx, outside, args)
	require.NoError(t, err)
	require.False(t, out.LastAction.Self().Lazy.(*core.MacWorkspaceLazy).Spec.AllowSharedMachine)

	captured, err := core.MacContainerSystemExec(ctx, outside, args)
	require.NoError(t, err)
	out, err = core.MacContainerExec(ctx, captured, args)
	require.NoError(t, err)
	action := out.LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.True(t, action.Spec.AllowSharedMachine)
	require.Same(t, captured.SystemState.Self(), action.SystemState.Self())
	require.Equal(t, captured.Root, action.Spec.Action.Root)
}

func TestMacContainerSyncEvaluatesWorkspaceCommand(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	installMacSyncTestWorkspace(srv)
	_, err := srv.Query(ctx, `{
		mac {
			withExec(args: ["true"]) {
				sync { id }
			}
		}
	}`, nil)
	require.ErrorContains(t, err, "Mac VMs require an attached client")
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
	}}
	firstBoundExec := func(ctx context.Context, serviceName string) core.MacWorkspaceSpec {
		t.Helper()
		var target dagql.ObjectResult[*core.Service]
		var result dagql.ObjectResult[*core.MacContainer]
		require.NoError(t, srv.Select(ctx, srv.Root(), &target, selectService(serviceName)))
		require.NoError(t, srv.Select(ctx, srv.Root(), &result, dagql.Selector{Field: "mac"}, bind("docker", target), exec))
		return result.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy).Spec
	}
	other := engine.ContextWithClientMetadata(ctx, &engine.ClientMetadata{ClientID: "other-mac-service", SessionID: "other-mac-service"})
	firstSpec := firstBoundExec(ctx, "dockerd")
	repeatSpec := firstBoundExec(other, "dockerd")
	require.Equal(t, firstSpec.Action.Root, repeatSpec.Action.Root)
	require.NotEmpty(t, firstSpec.Nonce)
	require.NotEmpty(t, repeatSpec.Nonce)
	require.NotEqual(t, firstSpec.Nonce, repeatSpec.Nonce)
	require.NotEqual(t, firstSpec.Action.Root, firstBoundExec(ctx, "registry").Action.Root)

	require.NoError(t, srv.Select(ctx, grouped, &next, exec))
	action := next.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy)
	require.Len(t, action.Services, 1)
	require.Equal(t, "dockerd", action.Services[0].Hostname)
	require.Equal(t, core.AliasSet{"docker", "engine"}, action.Services[0].Aliases)
	require.Equal(t, []string{"docker", "engine"}, action.Spec.ServiceAliases)
	require.NotEmpty(t, action.Spec.Nonce)
	require.True(t, action.Spec.Action.SkipCache)
	require.True(t, action.Spec.AllowSharedMachine)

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
	require.False(t, copyAction.Spec.AllowSharedMachine)
}

func TestMacContainerExclusive(t *testing.T) {
	env := &persistedSchemaTestEnv{dbPath: filepath.Join(t.TempDir(), "cache.db")}
	ctx, _, srv := env.open(t)
	installMacSyncTestWorkspace(srv)
	var base, private, system, child dagql.ObjectResult[*core.MacContainer]
	exec := dagql.Selector{Field: "withExec", Args: []dagql.NamedInput{{Name: "args", Value: dagql.ArrayInput[dagql.String]{"id", "-u"}}}}
	require.NoError(t, srv.Select(ctx, srv.Root(), &base, dagql.Selector{Field: "mac"}, exec))
	require.NoError(t, srv.Select(ctx, srv.Root(), &private, dagql.Selector{Field: "mac", Args: []dagql.NamedInput{{Name: "exclusive", Value: dagql.Boolean(true)}}}, exec))
	require.NoError(t, srv.Select(ctx, private, &system, dagql.Selector{Field: "withSystemExec", Args: exec.Args}))
	require.NoError(t, srv.Select(ctx, system, &child, exec))
	spec := func(c dagql.ObjectResult[*core.MacContainer]) core.MacWorkspaceSpec {
		return c.Self().LastAction.Self().Lazy.(*core.MacWorkspaceLazy).Spec
	}
	require.True(t, spec(base).AllowSharedMachine)
	for _, c := range []dagql.ObjectResult[*core.MacContainer]{private, system, child} {
		require.True(t, spec(c).PrivateMachine)
		require.False(t, spec(c).AllowSharedMachine)
		require.Equal(t, c.Self() == system.Self(), spec(c).AsRoot)
		require.Equal(t, spec(c).AsRoot, spec(c).CaptureMachine)
	}
	require.NotSame(t, base.Self().LastAction.Self(), private.Self().LastAction.Self())
}
