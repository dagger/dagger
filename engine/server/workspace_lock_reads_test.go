package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
)

// A function can catch the failure of a call that can't have the lock of its client's
// workspace, and return something else. That answers neither another session nor another
// client of the same one, whose keys for the function can be the same and which can have the
// lock.
func TestFailedReadOfTheWorkspaceLockAnswersNoOtherClient(t *testing.T) {
	t.Parallel()

	reads := map[string]func(*Server, context.Context) error{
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
	}
	for what, read := range reads {
		for _, sameSession := range []bool{false, true} {
			name := what + " in another session"
			if sameSession {
				name = what + " in the same session"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				w := newLockTestWorld(t)
				broken, session := w.connect("session", "broken", false), "session"
				if !sameSession {
					session = "other-session"
				}
				repaired := w.connect(session, "repaired", true)

				runs := 0
				dag, err := dagql.NewServer(broken, &core.Query{})
				require.NoError(t, err)
				build := dagql.Func("build", func(ctx context.Context, _ *core.Query, _ struct{}) (dagql.String, error) {
					runs++
					var out dagql.String
					if err := dag.Select(ctx, dag.Root(), &out, dagql.Selector{Field: "pull"}); err != nil {
						return "fallback", nil //nolint:nilerr // the function goes on without the image
					}
					return out, nil
				})
				if sameSession {
					build = build.WithInput(dagql.PerSessionInput)
				}
				dagql.Fields[*core.Query]{
					// Like Container.from, it says that its result depends on nothing but its inputs.
					dagql.Func("pull", func(ctx context.Context, _ *core.Query, _ struct{}) (dagql.String, error) {
						return "pulled", read(w.srv, ctx)
					}).WithInput(dagql.PerSessionInput).World(dagql.WorldNeutral),
					build,
				}.Install(dag)
				built := func(ctx context.Context) string {
					var out dagql.String
					require.NoError(t, dag.Select(ctx, dag.Root(), &out, dagql.Selector{Field: "build"}))
					return out.String()
				}

				require.Equal(t, "fallback", built(broken))
				require.Equal(t, "pulled", built(repaired), "a client that can have the lock")
				require.Equal(t, "fallback", built(broken))
				require.Equal(t, 2, runs, "a client is answered with what its own run returned")
			})
		}
	}
}

// lockTestWorld is a server whose clients are each at a workspace on a host of their own.
type lockTestWorld struct {
	t     *testing.T
	srv   *Server
	cache *dagql.Cache
}

func newLockTestWorld(t *testing.T) *lockTestWorld {
	t.Helper()
	srv := &Server{daggerSessions: map[string]*daggerSession{}}
	cache, err := dagql.NewCache(t.Context(), "", nil, nil, dagql.WithExecutionWorld(srv.executionWorld))
	require.NoError(t, err)
	return &lockTestWorld{t: t, srv: srv, cache: cache}
}

// connect is the context of a client of the session. The session has read the lock of the
// client's workspace if it is readable, and finds that it can't otherwise.
func (w *lockTestWorld) connect(sessionID, clientID string, readable bool) context.Context {
	w.t.Helper()
	sess := w.srv.daggerSessions[sessionID]
	if sess == nil {
		sess = &daggerSession{
			sessionID:      sessionID,
			clientRuntimes: map[string]*clientRuntime{},
			lockFiles:      map[workspaceLockKey]*workspaceLockState{},
		}
		sess.state.Store(sessionStateInitialized)
		w.srv.daggerSessions[sessionID] = sess
	}
	ws := &core.Workspace{ClientID: clientID, LockFile: workspace.LockFileName}
	ws.SetHostPath(filepath.Join("/", clientID))
	client := &clientRuntime{clientRecord: &clientRecord{
		clientID:       clientID,
		clientMetadata: &engine.ClientMetadata{ClientID: clientID, SessionID: sessionID},
		metadataSealed: true, accepting: true,
	}, state: clientStateInitialized, lifecycleLeases: map[uint64]clientLifecycleLeaseRecord{}, workspace: ws}
	sess.clientRuntimes[clientID] = client
	installTestClientRecords(sess)
	if readable {
		_, key, _, ok, err := w.srv.currentWorkspaceLockBinding(client)
		require.NoError(w.t, err)
		require.True(w.t, ok)
		sess.lockFiles[key] = &workspaceLockState{
			ws: ws, lock: workspace.NewLock(), delta: workspace.NewLock(), readDigest: "read", loaded: true,
		}
	}
	scope, err := sess.acquireRootClientScope(client, engine.ClientLeaseRequest, "workspace lock test")
	require.NoError(w.t, err)
	w.t.Cleanup(scope.Lease().Release)
	ctx, err := engine.ContextWithClientScope(dagql.ContextWithCache(w.t.Context(), w.cache), scope)
	require.NoError(w.t, err)
	return ctx
}
