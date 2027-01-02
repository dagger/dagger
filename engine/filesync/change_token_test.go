package filesync

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/fsutil"
	"github.com/dagger/dagger/internal/fsutil/types"
	"github.com/stretchr/testify/require"
)

// Drive the mirror with controlled tokens so this also covers stable files,
// independent of clock resolution and how quickly the test runs.
func TestMirrorSourceChangeToken(t *testing.T) {
	root := writeTree(t, map[string]string{"file": "old"})
	stamp := time.Unix(1700000000, 0)
	path := filepath.Join(root, "file")
	require.NoError(t, os.Chtimes(path, stamp, stamp))
	base, err := fsutil.NewFS(root)
	require.NoError(t, err)
	dir := t.TempDir()
	store := testutil.NewStore(t)
	digests := map[string]string{}
	sync := func(token uint64, racy bool, reads int64, want string) {
		t.Helper()
		client, err := fsutil.NewFilterFS(base, &fsutil.FilterOpt{
			Map: func(_ string, st *types.Stat) fsutil.MapResult {
				st.SourceChangeToken, st.SourceChangeRacy = token, racy
				return fsutil.MapResultKeep
			},
		})
		require.NoError(t, err)
		remote := &countingRemote{ReadFS: readFS{client}}
		local, err := newLocalFS(NewMirrorSharedState(dir), "", nil, nil, nil, "")
		require.NoError(t, err)
		ctx, release, err := bkcache.WithLazyLease(t.Context(), store.Leases, bkcache.MakeTemporary)
		require.NoError(t, err)
		defer func() { require.NoError(t, release(context.Background())) }()
		ref, dgst, err := local.Sync(ctx, remote, store.Manager, false)
		require.NoError(t, err)
		defer func() { require.NoError(t, ref.Release(context.Background())) }()
		require.Equal(t, reads, remote.requests.Load())
		assertSyncedFile(t, ref, "file", want)
		if prev, ok := digests[want]; ok {
			require.Equal(t, prev, dgst.String())
		}
		digests[want] = dgst.String()
	}

	sync(0, false, 1, "old") // old client
	sync(0, false, 0, "old")
	sync(1, false, 1, "old") // establish a trustworthy baseline
	sync(1, false, 0, "old")
	require.NoError(t, os.WriteFile(path, []byte("new"), 0o644))
	require.NoError(t, os.Chtimes(path, stamp, stamp))
	sync(2, false, 1, "new")
	sync(2, false, 0, "new")
	sync(2, true, 1, "new") // never trust a same-tick match
	require.NoError(t, os.WriteFile(path, []byte("end"), 0o644))
	require.NoError(t, os.Chtimes(path, stamp, stamp))
	sync(2, false, 1, "end") // never persist a same-tick match either
	sync(2, false, 0, "end")
	sync(0, false, 0, "end") // a legacy client still works
}

func TestConcurrentSourceChangeConflict(t *testing.T) {
	stat := &types.Stat{Mode: 0o644, SourceChangeToken: 1}
	applied := &ChangeWithStat{kind: ChangeKindNone, stat: &HashedStatInfo{StatInfo: StatInfo{stat}}}
	next := *stat
	next.SourceChangeToken++
	var conflict *ErrConflict
	require.ErrorAs(t, verifyExpectedChange("file", applied, ChangeKindModify, &next), &conflict)
	require.Equal(t, "source change token", conflict.FieldName)
}
