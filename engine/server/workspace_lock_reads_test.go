package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// A function can catch the failure of a call that can't have the lock of the workspace, and
// return something else. That answers the session it happened in, and no session that can
// have the lock, whose key for the function is the same.
func TestFailedReadOfTheWorkspaceLockAnswersNoOtherSession(t *testing.T) {
	t.Parallel()

	for name, read := range map[string]func(*Server, context.Context) error{
		"the lock": func(srv *Server, ctx context.Context) error {
			lock, _, err := srv.CurrentWorkspaceLock(ctx, true)
			if err == nil {
				core.NoteWorkspaceLookup(ctx, lock, workspace.LockOperationVanityURL, []any{"https://example.com"}, "")
			}
			return err
		},
		"its digest": func(srv *Server, ctx context.Context) error {
			_, err := srv.CurrentWorkspaceLockDigest(ctx)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv := &Server{daggerSessions: map[string]*daggerSession{}}
			cache, err := dagql.NewCache(t.Context(), "", nil, nil, dagql.WithExecutionWorld(srv.executionWorld))
			require.NoError(t, err)

			// connect is a client of a session of its own, at a workspace on its host. The
			// session has read the lock there, or finds that it can't.
			connect := func(id string, readable bool) context.Context {
				ws := &core.Workspace{ClientID: id, LockFile: workspace.LockFileName}
				ws.SetHostPath("/repo")
				client := &clientRuntime{clientRecord: &clientRecord{
					clientID:       id,
					clientMetadata: &engine.ClientMetadata{ClientID: id, SessionID: id},
					metadataSealed: true, accepting: true,
				}, state: clientStateInitialized, lifecycleLeases: map[uint64]clientLifecycleLeaseRecord{}, workspace: ws}
				sess := &daggerSession{sessionID: id, clientRuntimes: map[string]*clientRuntime{id: client}}
				sess.state.Store(sessionStateInitialized)
				installTestClientRecords(sess)
				srv.daggerSessions[id] = sess
				if readable {
					_, key, _, ok, err := srv.currentWorkspaceLockBinding(client)
					require.NoError(t, err)
					require.True(t, ok)
					sess.lockFiles = map[workspaceLockKey]*workspaceLockState{key: {
						ws: ws, lock: workspace.NewLock(), delta: workspace.NewLock(), readDigest: "read", loaded: true,
					}}
				}
				scope, err := sess.acquireRootClientScope(client, engine.ClientLeaseRequest, "workspace lock test")
				require.NoError(t, err)
				t.Cleanup(scope.Lease().Release)
				ctx, err := engine.ContextWithClientScope(dagql.ContextWithCache(t.Context(), cache), scope)
				require.NoError(t, err)
				return ctx
			}
			broken, repaired := connect("broken", false), connect("repaired", true)

			runs := 0
			dag, err := dagql.NewServer(broken, &core.Query{})
			require.NoError(t, err)
			dagql.Fields[*core.Query]{
				// Like Container.from, it says that its result depends on nothing but its inputs.
				dagql.Func("pull", func(ctx context.Context, _ *core.Query, _ struct{}) (dagql.String, error) {
					return "pulled", read(srv, ctx)
				}).WithInput(dagql.PerSessionInput).World(dagql.WorldNeutral),
				dagql.Func("build", func(ctx context.Context, _ *core.Query, _ struct{}) (dagql.String, error) {
					runs++
					var out dagql.String
					if err := dag.Select(ctx, dag.Root(), &out, dagql.Selector{Field: "pull"}); err != nil {
						return "fallback", nil //nolint:nilerr // the function goes on without the image
					}
					return out, nil
				}),
			}.Install(dag)
			build := func(ctx context.Context) string {
				var out dagql.String
				require.NoError(t, dag.Select(ctx, dag.Root(), &out, dagql.Selector{Field: "build"}))
				return out.String()
			}

			require.Equal(t, "fallback", build(broken))
			require.Equal(t, "pulled", build(repaired), "a session that can have the lock")
			require.Equal(t, "fallback", build(broken))
			require.Equal(t, 2, runs, "a session is answered with what its own run returned")
		})
	}
}
