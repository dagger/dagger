package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	workspacepkg "github.com/dagger/dagger/core/workspace"
)

// A workspace tells its lock apart by what holds it: a Git ref's lock is the
// file of its commit, a host's is the session's, and any other workspace has none
// for the engine to look up. Only a workspace the lists cannot read cannot be told.
func TestAWorkspaceTellsItsLockApartByWhatHoldsIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	locked := func(src WorkspaceSource) *Workspace {
		ws := &Workspace{LockFile: "dagger.lock"}
		ws.SetSource(src)
		return ws
	}

	for _, tc := range []struct {
		name string
		ws   *Workspace
		none bool
		fail string
	}{
		{name: "no workspace", ws: nil, none: true},
		{name: "a workspace with no lock file", ws: &Workspace{}, none: true},
		{name: "a workspace of a directory", ws: locked(&WorkspaceSourceDirectory{}), none: true},
		{name: "edits on a Git ref", ws: locked(overlayOn(&WorkspaceSourceGitRef{})), none: true},
		{name: "a Git ref with no sparse tree", ws: locked(&WorkspaceSourceGitRef{}), fail: "no sparse tree"},
		{name: "a Git ref whose sparse tree this engine does not hold", ws: locked(&WorkspaceSourceGitRef{Sparse: &GitSparseTree{}}), fail: "do not tell"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id, err := tc.ws.LockIdentity(ctx)
			if tc.fail != "" {
				require.ErrorContains(t, err, tc.fail)
				return
			}
			require.NoError(t, err)
			require.True(t, tc.none)
			require.Equal(t, workspaceLockNone, id)
		})
	}

	t.Run("a host's", func(t *testing.T) {
		t.Parallel()
		ws := locked(nil)
		ws.SetHostPath("/src")
		_, err := ws.LockIdentity(ctx)
		require.ErrorContains(t, err, "host")
		// whether or not it has a lock file: the host decides
		bare := &Workspace{}
		bare.SetHostPath("/src")
		_, err = bare.LockIdentity(ctx)
		require.ErrorContains(t, err, "host")
	})
}

// The lock of a workspace on a client's disk is identified by all that it pins as the
// session holds it: a lookup that the session pins changes it, and a session that
// starts with the same pins has the same.
func TestAHostsLockIsIdentifiedByWhatItPins(t *testing.T) {
	t.Parallel()
	const tag, other = "docker.io/library/alpine:3", "docker.io/library/debian:12"
	identity := func(lock *workspacepkg.Lock, writable bool) string {
		t.Helper()
		server := &mockServer{workspaceLock: lock, lockWritable: writable}
		ctx := ContextWithQuery(t.Context(), &Query{Server: hostLockServer{mockServer: server}})
		id, err := clientWorkspaceLockIdentity(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, id)
		return id
	}
	pin := func(lock *workspacepkg.Lock, ref, value string) *workspacepkg.Lock {
		t.Helper()
		require.NoError(t, lock.SetLookup(workspacepkg.CoreLockNamespace, workspacepkg.LockOperationOCISHA, []any{ref}, value))
		return lock
	}

	session := workspacepkg.NewLock()
	empty := identity(session, true)
	require.NotEqual(t, workspaceLockNone, empty, "a lookup writes to a lock that pins nothing yet")
	pin(session, tag, "sha256:a")
	pinned := identity(session, true)
	require.NotEqual(t, empty, pinned)
	require.Equal(t, pinned, identity(pin(workspacepkg.NewLock(), tag, "sha256:a"), true), "a later session that reads the same pins")
	require.NotEqual(t, pinned, identity(pin(workspacepkg.NewLock(), tag, "sha256:b"), true))
	require.NotEqual(t, pinned, identity(pin(session, other, "sha256:a"), true))
	require.Equal(t, workspaceLockNone, identity(nil, false), "a workspace that keeps no lock")
}

// hostLockServer serves its client a workspace on the client's disk, whose lock is
// the mock's.
type hostLockServer struct{ *mockServer }

func (hostLockServer) CurrentWorkspace(context.Context) (*Workspace, error) {
	ws := &Workspace{LockFile: "dagger.lock"}
	ws.SetHostPath("/src")
	return ws, nil
}
