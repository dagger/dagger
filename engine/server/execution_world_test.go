package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// The world of a call is what it can read of the workspaces and clients it runs
// with. Two calls of a session have the same one exactly when they would read the
// same.
func TestExecutionWorld(t *testing.T) {
	t.Parallel()

	sess := &daggerSession{sessionID: "session"}
	sess.state.Store(sessionStateInitialized)
	newClient := func(id string, parents ...string) *clientRuntime {
		return &clientRuntime{clientRecord: &clientRecord{
			clientID: id, daggerSession: sess,
			clientMetadata:  &engine.ClientMetadata{ClientID: id, SessionID: "session"},
			parentClientIDs: parents, metadataSealed: true, accepting: true,
		}, state: clientStateInitialized, lifecycleLeases: make(map[uint64]clientLifecycleLeaseRecord)}
	}
	cli := newClient("cli")
	module := newClient("module", "cli")
	module.mod = sessionTestModuleResult(t, "module")
	dep := newClient("dep", "cli", "module")
	dep.mod = sessionTestModuleResult(t, "dep")
	exec := newClient("exec", "cli", "module")
	execModule := newClient("exec-module", "cli", "module", "exec")
	execModule.mod = sessionTestModuleResult(t, "module")
	sess.clientRuntimes = map[string]*clientRuntime{}
	sibling := newClient("sibling", "cli")
	// A module that declares a workspace of its own, as a process of it can, and
	// what runs under it.
	declaring := newClient("declaring", "cli")
	declaring.mod = sessionTestModuleResult(t, "module")
	ref := "github.com/dagger/dagger"
	declaring.clientMetadata.Workspace = &ref
	declaringDep := newClient("declaring-dep", "cli", "declaring")
	declaringDep.mod = sessionTestModuleResult(t, "dep")
	for _, client := range []*clientRuntime{cli, module, dep, exec, execModule, sibling, declaring, declaringDep} {
		sess.clientRuntimes[client.clientID] = client
	}
	installTestClientRecords(sess)
	srv := &Server{daggerSessions: map[string]*daggerSession{"session": sess}}

	cache, err := dagql.NewCache(t.Context(), "", nil, nil)
	require.NoError(t, err)
	as := func(client *clientRuntime) context.Context {
		scope, err := sess.acquireRootClientScope(client, engine.ClientLeaseRequest, "execution world test")
		require.NoError(t, err)
		t.Cleanup(scope.Lease().Release)
		ctx, err := engine.ContextWithClientScope(dagql.ContextWithCache(t.Context(), cache), scope)
		require.NoError(t, err)
		return ctx
	}
	dag, err := dagql.NewServer(as(cli), &core.Query{})
	require.NoError(t, err)
	dag.InstallObject(dagql.NewClass[*core.Workspace](dag))
	dagql.Fields[*core.Query]{
		dagql.Func("testWorkspace", func(_ context.Context, _ *core.Query, _ struct{ Edit string }) (*core.Workspace, error) {
			return &core.Workspace{ClientID: "cli"}, nil
		}),
	}.Install(dag)
	bind := func(ctx context.Context, edit string) context.Context {
		var ws dagql.ObjectResult[*core.Workspace]
		require.NoError(t, dag.Select(as(cli), dag.Root(), &ws, dagql.Selector{
			Field: "testWorkspace",
			Args:  []dagql.NamedInput{{Name: "edit", Value: dagql.NewString(edit)}},
		}))
		return core.WorkspaceToContext(ctx, ws)
	}
	world := func(ctx context.Context) string {
		name := srv.executionWorld(ctx)
		require.NotEmpty(t, name)
		return name
	}

	// A module has no workspace or host of its own: it reads those of the nearest
	// client that is not one, whichever module it is.
	require.Equal(t, world(as(cli)), world(as(module)))
	require.Equal(t, world(as(cli)), world(as(dep)))
	require.Equal(t, world(as(exec)), world(as(execModule)))
	require.NotEqual(t, world(as(cli)), world(as(exec)), "a client nested in an exec has a host of its own")

	// It has one when it declares it, and the modules under it inherit that one.
	require.NotEqual(t, world(as(cli)), world(as(declaring)))
	require.Equal(t, world(as(declaring)), world(as(declaringDep)))

	// The workspace bound into the context counts with its edits.
	require.Equal(t, world(bind(as(cli), "a")), world(bind(as(module), "a")))
	require.NotEqual(t, world(as(cli)), world(bind(as(cli), "a")))
	require.NotEqual(t, world(bind(as(cli), "a")), world(bind(as(cli), "b")))
	// One that the cache holds no entry for is still not the lack of one.
	detached, err := dagql.NewObjectResultForCall(&core.Workspace{ClientID: "cli"}, dag, &dagql.ResultCall{
		Kind: dagql.ResultCallKindField, Field: "detachedWorkspace", Type: dagql.NewResultCallType((&core.Workspace{}).Type()),
	})
	require.NoError(t, err)
	require.NotEqual(t, world(as(cli)), world(core.WorkspaceToContext(as(cli), detached)))
	bound := core.WorkspaceToContext(as(cli), detached)
	require.Equal(t, world(bound), world(bound), "it is the same for each call it is bound for")
	require.NotEqual(t, world(bound), world(core.WorkspaceToContext(as(cli), detached)),
		"and has a name of its own where it is bound again, since nothing says that it is the same one")

	// Host reads can be sent to a client above the one that runs the call.
	require.NotEqual(t, world(as(exec)), world(engine.ContextWithClientMetadata(as(exec), cli.clientMetadata)))
	require.Equal(t, world(as(module)), world(engine.ContextWithClientMetadata(as(module), cli.clientMetadata)),
		"a module's host reads go to that client already")

	// An export changes what is read on the exporting client's host, by it and by
	// the clients under it, and nothing on the hosts of others.
	ofCLI, ofExec := world(as(cli)), world(as(exec))
	require.NoError(t, srv.bumpClientWorkspaceReadEpoch(as(exec)))
	require.Equal(t, ofCLI, world(as(cli)))
	require.NotEqual(t, ofExec, world(as(exec)))
	require.Equal(t, world(as(exec)), world(as(execModule)))
	ofExec = world(as(exec))
	require.NoError(t, srv.bumpClientWorkspaceReadEpoch(as(cli)))
	require.NotEqual(t, ofCLI, world(as(cli)))
	require.NotEqual(t, ofExec, world(as(exec)))
	require.Equal(t, world(as(cli)), world(as(module)))
	ofCLI = world(as(cli))
	require.NoError(t, srv.bumpClientWorkspaceReadEpoch(as(module)))
	require.Equal(t, ofCLI, world(as(module)), "a module's export writes to no host that is read")

	before := world(as(declaringDep))
	require.NoError(t, srv.bumpClientWorkspaceReadEpoch(as(declaring)))
	require.NotEqual(t, before, world(as(declaringDep)), "a module's export to a workspace of its own is read")

	// So does an export by a client that host reads are sent to and that is not
	// above the caller.
	toSibling := engine.ContextWithClientMetadata(as(exec), sibling.clientMetadata)
	before = world(toSibling)
	require.NoError(t, srv.bumpClientWorkspaceReadEpoch(as(sibling)))
	require.NotEqual(t, before, world(toSibling))

	require.Empty(t, srv.executionWorld(t.Context()), "a context with no client")
}
