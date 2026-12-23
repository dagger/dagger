package snapshots_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/leases"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/dagger/dagger/internal/buildkit/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sizeTestFile = 1 << 20

// sizeTestRef makes the mutable ref of a cache volume and a func that mounts it
// as one of the volume's users does, giving the mounted directory.
func sizeTestRef(t *testing.T, store *testutil.Store) (bkcache.MutableRef, func(readonly bool) (string, func() error)) {
	t.Helper()
	ctx := context.Background()
	lease, err := store.Leases.Create(ctx, leases.WithRandomID())
	require.NoError(t, err)
	ctx = leases.WithLease(ctx, lease.ID)

	ref, err := store.Manager.New(ctx, nil, bkcache.WithRecordType(client.UsageRecordTypeCacheMount))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ref.Release(context.Background())) })

	return ref, func(readonly bool) (string, func() error) {
		t.Helper()
		mountable, err := ref.Mount(ctx, readonly)
		require.NoError(t, err)
		mounts, release, err := mountable.Mount()
		require.NoError(t, err)
		require.Len(t, mounts, 1)
		return mounts[0].Source, release
	}
}

func writeSizeTestFile(t *testing.T, dir, name string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), bytes.Repeat([]byte{1}, sizeTestFile), 0o600))
}

func TestMutableRefSizeAfterWriterRelease(t *testing.T) {
	ctx := context.Background()
	store := testutil.NewStore(t)
	ref, mount := sizeTestRef(t, store)
	size := func() int64 {
		t.Helper()
		size, err := ref.Size(ctx)
		require.NoError(t, err)
		return size
	}

	first, releaseFirst := mount(false)
	second, releaseSecond := mount(false)
	writeSizeTestFile(t, first, "a")
	require.GreaterOrEqual(t, size(), int64(sizeTestFile))

	// One of two writers is done: the other's files count so far.
	writeSizeTestFile(t, second, "b")
	require.NoError(t, releaseFirst())
	require.GreaterOrEqual(t, size(), int64(2*sizeTestFile))

	// The other writes on, after that measurement.
	writeSizeTestFile(t, second, "c")
	require.NoError(t, releaseSecond())
	written := size()
	require.GreaterOrEqual(t, written, int64(3*sizeTestFile))

	// A reader leaves the kept size alone.
	reader, releaseReader := mount(true)
	writeSizeTestFile(t, reader, "d")
	require.NoError(t, releaseReader())
	require.Equal(t, written, size())
}

func TestMutableRefSizeWalkOvertakenByRelease(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	store := testutil.NewStore(t)
	ref, mount := sizeTestRef(t, store)

	// Hold the first walk between reading the files and returning. The context
	// ends the hold, so that a call that waits for the held walk fails the test
	// instead of hanging it.
	walked, proceed := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	store.AfterUsage = func(context.Context, string) {
		if !held.CompareAndSwap(false, true) {
			return
		}
		close(walked)
		select {
		case <-proceed:
		case <-ctx.Done():
		}
	}

	writer, release := mount(false)
	writeSizeTestFile(t, writer, "a")

	overtaken := make(chan struct{})
	go func() {
		defer close(overtaken)
		_, err := ref.Size(ctx)
		assert.NoError(t, err)
	}()
	<-walked

	writeSizeTestFile(t, writer, "b")
	require.NoError(t, release())

	// A call after the release walks again instead of joining the held walk.
	size, err := ref.Size(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, size, int64(2*sizeTestFile))

	// The held walk, which missed "b", does not replace the kept size.
	close(proceed)
	<-overtaken
	size, err = ref.Size(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, size, int64(2*sizeTestFile))
}
