package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A workspace tells its lock apart by what holds it: a Git ref's lock is the
// file of its commit, a host's is a file no commit decides, and any other
// workspace has none for the engine to look up. Only a workspace the lists
// cannot read, or a host's, cannot be told.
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
