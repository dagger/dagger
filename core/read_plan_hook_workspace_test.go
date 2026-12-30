package core

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
)

// workspaceOnlyServer is a Server that knows the workspace its client is
// served, and nothing else (inner is the Server, under a name that is no method
// of it).
type workspaceOnlyServer struct {
	inner
	ws  *Workspace
	err error
}

func (srv workspaceOnlyServer) CurrentWorkspace(context.Context) (*Workspace, error) {
	return srv.ws, srv.err
}

// A module that carries no revision is called by a client whose workspace is
// read without taking it for the function that makes the call: only a
// workspace identified by its content is one a commit can differ in.
func TestAClientsWorkspaceIsIdentifiedByContentWhenItsSourceIs(t *testing.T) {
	t.Parallel()
	f := newWorkspaceRelationFixture(t)
	gitWorkspace := gitRefWorkspace(f.gitRef("https://example.com/repo.git", "main", shaA))
	hostWorkspace := localWorkspace("/src/api", "c1", "github.com/acme/api")
	dirWorkspace := directoryWorkspace(f.directory("root"), "dir://root")

	served := func(ws *Workspace, err error) context.Context {
		return ContextWithQuery(f.ctx, &Query{Server: workspaceOnlyServer{ws: ws, err: err}})
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"a Git ref", served(gitWorkspace, nil), true},
		{"a directory of the engine", served(dirWorkspace, nil), true},
		{"edits on a Git ref", served(withOverlay(gitWorkspace), nil), true},
		{"a checkout on the client's disk", served(hostWorkspace, nil), false},
		{"edits on a checkout on the client's disk", served(withOverlay(hostWorkspace), nil), false},
		{"no workspace", served(nil, ErrNoCurrentWorkspace), false},
		// a client that cannot say keeps what it would have had
		{"a failure to tell", served(nil, errors.New("boom")), true},
		{"no query", f.ctx, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, clientWorkspaceHasContentIdentity(tc.ctx))
		})
	}

	t.Run("a workspace bound into the context is the one the client is served", func(t *testing.T) {
		f.srv.InstallObject(dagql.NewClass(f.srv, dagql.ClassOpts[*Workspace]{}))
		bind := func(ws *Workspace, op string) context.Context {
			res, err := dagql.NewObjectResultForCall(ws, f.srv, volumeTestCall("bound:"+op, ws))
			require.NoError(t, err)
			// what the session serves is another workspace than the bound one
			return WorkspaceToContext(served(hostWorkspace, nil), res)
		}
		require.True(t, clientWorkspaceHasContentIdentity(bind(gitWorkspace, "git")))

		// The function's own requests don't have it, and a plan makes them again.
		replay := ReplayContext(dagql.ObjectResult[*Module]{}, NewSchemaBuilder(nil, nil))(bind(gitWorkspace, "replayed"))
		_, ok := WorkspaceFromContext(replay)
		require.False(t, ok)
		require.False(t, clientWorkspaceHasContentIdentity(bind(localWorkspace("/src/web", "c1", ""), "host")))
	})
}
