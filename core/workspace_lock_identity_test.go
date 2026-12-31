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

// The lock of a workspace on a client's disk is identified by what it pins, and by none
// of the lookups that the session has added since it read it.
func TestAHostsLockIsIdentifiedByWhatItPinned(t *testing.T) {
	t.Parallel()
	identity := func(lock *workspacepkg.Lock) string {
		t.Helper()
		id, err := clientWorkspaceLockIdentity(hostLockContext(t, lock))
		require.NoError(t, err)
		require.NotEmpty(t, id)
		return id
	}
	lockOf := func(ref, value string) *workspacepkg.Lock {
		t.Helper()
		lock := workspacepkg.NewLock()
		require.NoError(t, lock.SetLookup(workspacepkg.CoreLockNamespace, workspacepkg.LockOperationOCISHA, []any{ref}, value))
		return lock
	}
	pinned := identity(lockOf("alpine:3", "sha256:a"))
	require.Equal(t, pinned, identity(lockOf("alpine:3", "sha256:a")), "a later session that reads the same pins")
	for _, other := range []*workspacepkg.Lock{nil, workspacepkg.NewLock(), lockOf("alpine:3", "sha256:b"), lockOf("debian:12", "sha256:a")} {
		require.NotEqual(t, pinned, identity(other))
	}
}

// What a lookup is noted by finds its pin in the lock of a later call, whichever way its
// Git remote is written, and nothing where the lock has none.
func TestALookupIsFoundAgainByTheNameItWasNotedBy(t *testing.T) {
	t.Parallel()
	options := workspacepkg.LookupInputs([]any{"registry:5000/app:1"}, workspacepkg.LookupOption{Name: "insecureSkipTLSVerify", Value: true})
	for _, tc := range []struct {
		operation         string
		inputs, elsewhere []any
	}{
		{workspacepkg.LockOperationOCISHA, options, options},
		{workspacepkg.LockOperationGitSHA, []any{"https://github.com/dagger/dagger.git", "main"}, []any{"git@github.com:dagger/dagger", "main"}},
		{workspacepkg.LockOperationVanityURL, []any{"https://dagger.io/go"}, []any{"https://dagger.io/go"}},
	} {
		name, err := workspacepkg.LookupName(workspacepkg.CoreLockNamespace, tc.operation, tc.inputs)
		require.NoError(t, err)
		lock := workspacepkg.NewLock()
		_, pinned, err := clientWorkspaceLockPin(hostLockContext(t, lock), name)
		require.NoError(t, err)
		require.False(t, pinned, tc.operation)
		require.NoError(t, lock.SetLookup(workspacepkg.CoreLockNamespace, tc.operation, tc.elsewhere, "found"))
		pin, pinned, err := clientWorkspaceLockPin(hostLockContext(t, lock), name)
		require.NoError(t, err)
		require.True(t, pinned, tc.operation)
		require.Equal(t, "found", pin)
	}
	_, pinned, err := clientWorkspaceLockPin(hostLockContext(t, nil), `["oci-sha",["alpine:3"]]`)
	require.NoError(t, err, "a workspace that keeps no lock")
	require.False(t, pinned)
	_, _, err = clientWorkspaceLockPin(hostLockContext(t, workspacepkg.NewLock()), "alpine:3")
	require.Error(t, err)
}

// hostLockContext is the context of a client whose workspace is on its disk with the lock.
func hostLockContext(t *testing.T, lock *workspacepkg.Lock) context.Context {
	server := &mockServer{workspaceLock: lock, lockWritable: lock != nil}
	return ContextWithQuery(t.Context(), &Query{Server: hostLockServer{mockServer: server}})
}

// hostLockServer serves its client a workspace on the client's disk, whose lock is
// the mock's.
type hostLockServer struct{ *mockServer }

func (hostLockServer) CurrentWorkspace(context.Context) (*Workspace, error) {
	ws := &Workspace{LockFile: "dagger.lock"}
	ws.SetHostPath("/src")
	return ws, nil
}
