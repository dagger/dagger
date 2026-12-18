package cachevolumedir

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mib = 1 << 20

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func openStore(t *testing.T, dir string, clock *fakeClock) *Store {
	t.Helper()
	opts := Options{EngineVersion: "test"}
	if clock != nil {
		opts.Now = clock.Now
	}
	s, err := Open(dir, opts)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = s.Close()
		// A successful fill can leave read-only directories in t.TempDir().
		makeWritable(dir)
	})
	return s
}

func writeFile(t *testing.T, path string, size int) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, make([]byte, size), 0o644))
}

func emptyPopulate(context.Context, string) error { return nil }

// use acquires the volume, optionally writes a file into it, and releases it.
func use(t *testing.T, s *Store, ident Identity, writable bool, file string, size int) {
	t.Helper()
	pin, err := s.Acquire(t.Context(), ident, writable, emptyPopulate)
	require.NoError(t, err)
	defer pin.Release()
	if file != "" {
		writeFile(t, filepath.Join(pin.Path(), file), size)
	}
}

func volumeDir(dir string, ident Identity) string {
	return filepath.Join(dir, "v1", "volumes", ident.ID())
}

func entryByKey(entries []Entry, key string) (Entry, bool) {
	for _, e := range entries {
		if e.Identity.Key == key {
			return e, true
		}
	}
	return Entry{}, false
}

func TestIdentityID(t *testing.T) {
	base := Identity{Namespace: "mainClient", Key: "go-build", Sharing: "SHARED", Owner: "1000:1000", Source: "sha256:abc"}
	id := base.ID()
	require.Len(t, id, 64)
	require.Regexp(t, "^[0-9a-f]{64}$", id)
	require.Equal(t, id, base.ID(), "deterministic")

	for name, changed := range map[string]Identity{
		"namespace": {Namespace: "mod(x)", Key: base.Key, Sharing: base.Sharing, Owner: base.Owner, Source: base.Source},
		"key":       {Namespace: base.Namespace, Key: "go-mod", Sharing: base.Sharing, Owner: base.Owner, Source: base.Source},
		"sharing":   {Namespace: base.Namespace, Key: base.Key, Sharing: "LOCKED", Owner: base.Owner, Source: base.Source},
		"owner":     {Namespace: base.Namespace, Key: base.Key, Sharing: base.Sharing, Owner: "0:0", Source: base.Source},
		"source":    {Namespace: base.Namespace, Key: base.Key, Sharing: base.Sharing, Owner: base.Owner, Source: "sha256:def"},
		"mergeable": {Namespace: base.Namespace, Key: base.Key, Sharing: base.Sharing, Owner: base.Owner, Source: base.Source, Mergeable: true},
	} {
		require.NotEqual(t, id, changed.ID(), name)
	}
	// A volume that is not marked mergeable keeps the ID it had before the mark
	// existed, which is the hash of this encoding, so that no volume of an
	// engine that is upgraded is lost.
	require.Equal(t, "1746970e5618b22924e7f8f91d828de4a9ee588a916c560ad698652579ffa0f7", id)
	// Field boundaries matter: moving text between fields changes the ID.
	require.NotEqual(t,
		Identity{Namespace: "ab", Key: "c"}.ID(),
		Identity{Namespace: "a", Key: "bc"}.ID())
}

func TestPinnedPath(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, nil)
	ident := Identity{Key: "k"}
	_, err := s.PinnedPath(ident)
	require.Error(t, err, "an unpinned volume has no safe path")

	pin, err := s.Acquire(t.Context(), ident, false, emptyPopulate)
	require.NoError(t, err)
	path, err := s.PinnedPath(ident)
	require.NoError(t, err)
	require.Equal(t, pin.Path(), path)

	pin.Release()
	_, err = s.PinnedPath(ident)
	require.Error(t, err)
}

func TestOpenOwnership(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Options{})
	require.NoError(t, err)

	_, err = Open(dir, Options{})
	require.ErrorIs(t, err, ErrOwned, "a second owner is refused")

	require.NoError(t, s.Close())
	s2, err := Open(dir, Options{})
	require.NoError(t, err, "ownership is free again after Close")
	require.NoError(t, s2.Close())
}

func TestOpenDeletesLeftoversInTheBackground(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// A previous owner stopped while deleting a measured volume and while
	// creating another.
	gone := filepath.Join(dir, "v1", "trash", "half-gone", "volume")
	require.NoError(t, os.MkdirAll(filepath.Join(gone, "fs"), 0o755))
	writeFile(t, filepath.Join(gone, "fs", "f"), 2*mib)
	size := int64(2 * mib)
	dt, err := json.Marshal(meta{Format: FormatVersion, ID: "half-gone", SizeBytes: &size})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(gone, "meta.json"), dt, 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "v1", "tmp", "half-made", "fs"), 0o755))
	writeFile(t, filepath.Join(dir, "v1", "tmp", "half-made", "fs", "f"), 10)

	gate := make(chan struct{})
	opened := make(chan *Store, 1)
	go func() {
		s, err := Open(dir, Options{EngineVersion: "test", RemoveAll: func(path string) error {
			<-gate
			return os.RemoveAll(path)
		}})
		assert.NoError(t, err)
		opened <- s
	}()
	var s *Store
	select {
	case s = <-opened:
	case <-time.After(10 * time.Second):
		close(gate)
		t.Fatal("Open waited for the previous owner's leftovers to be deleted")
	}
	t.Cleanup(func() { _ = s.Close() })

	ents, err := os.ReadDir(filepath.Join(dir, "v1", "tmp"))
	require.NoError(t, err)
	require.Empty(t, ents, "a volume the previous owner was creating moves to trash")
	require.DirExists(t, gone, "leftovers are deleted in the background")

	use(t, s, Identity{Key: "k"}, true, "f", mib)
	_, used, err := s.Usage(t.Context())
	require.NoError(t, err)
	require.GreaterOrEqual(t, used, int64(3*mib), "leftovers being deleted count as used")
	report, err := s.Collect(t.Context(), Policy{MaxUsedSpace: mib + mib/2})
	require.NoError(t, err)
	require.Empty(t, report.Removed, "leftovers being deleted count as freed")

	close(gate)
	require.NoError(t, s.WaitRemovals(t.Context()))
	ents, err = os.ReadDir(filepath.Join(dir, "v1", "trash"))
	require.NoError(t, err)
	require.Empty(t, ents)
	_, used, err = s.Usage(t.Context())
	require.NoError(t, err)
	require.Less(t, used, int64(mib+mib/2))
}

func TestAcquireCreatesOnceAndReuses(t *testing.T) {
	dir := t.TempDir()
	ident := Identity{Namespace: "mainClient", Key: "k"}
	var populated atomic.Int32
	populate := func(_ context.Context, fsDir string) error {
		populated.Add(1)
		writeFile(t, filepath.Join(fsDir, "seed"), 3)
		return nil
	}

	s := openStore(t, dir, nil)
	pin, err := s.Acquire(t.Context(), ident, true, populate)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(volumeDir(dir, ident), "fs"), pin.Path())
	writeFile(t, filepath.Join(pin.Path(), "written"), 5)
	pin.Release()
	pin.Release() // only the first release counts

	pin, err = s.Acquire(t.Context(), ident, false, populate)
	require.NoError(t, err)
	pin.Release()
	require.EqualValues(t, 1, populated.Load())

	// Another owner of the same directory, later, finds the same volume.
	require.NoError(t, s.Close())
	s2 := openStore(t, dir, nil)
	pin, err = s2.Acquire(t.Context(), ident, false, populate)
	require.NoError(t, err)
	defer pin.Release()
	require.EqualValues(t, 1, populated.Load())
	require.FileExists(t, filepath.Join(pin.Path(), "seed"))
	require.FileExists(t, filepath.Join(pin.Path(), "written"))
}

// A pin says whether its Acquire created the volume, and whether it is the
// store's first pin on the volume, so a caller can tell a new volume, one an
// earlier owner of the directory left, and one this store already had.
func TestAcquireSaysHowItGotTheVolume(t *testing.T) {
	dir := t.TempDir()
	ident := Identity{Namespace: "mainClient", Key: "k"}
	acquire := func(s *Store) (created, first bool) {
		pin, err := s.Acquire(t.Context(), ident, false, emptyPopulate)
		require.NoError(t, err)
		defer pin.Release()
		return pin.Created(), pin.FirstPin()
	}

	s := openStore(t, dir, nil)
	created, first := acquire(s)
	require.True(t, created, "a new volume is created")
	require.True(t, first)
	created, first = acquire(s)
	require.False(t, created)
	require.False(t, first, "the store already pinned it")

	require.NoError(t, s.Close())
	s2 := openStore(t, dir, nil)
	created, first = acquire(s2)
	require.False(t, created, "the volume came with the directory")
	require.True(t, first, "the new owner hadn't pinned it")
	created, first = acquire(s2)
	require.False(t, created)
	require.False(t, first)
}

func TestAcquireConcurrentCreatesOnce(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	ident := Identity{Key: "k"}
	var populated atomic.Int32
	populate := func(ctx context.Context, _ string) error {
		populated.Add(1)
		time.Sleep(20 * time.Millisecond)
		return ctx.Err()
	}
	var wg sync.WaitGroup
	pins := make([]*Pin, 8)
	errs := make([]error, 8)
	for i := range pins {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pins[i], errs[i] = s.Acquire(t.Context(), ident, true, populate)
		}()
	}
	wg.Wait()
	for i := range pins {
		require.NoError(t, errs[i])
		pins[i].Release()
	}
	require.EqualValues(t, 1, populated.Load())
}

func TestAcquireFailedPopulateLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, nil)
	ident := Identity{Key: "k"}
	boom := errors.New("boom")
	_, err := s.Acquire(t.Context(), ident, true, func(_ context.Context, fsDir string) error {
		writeFile(t, filepath.Join(fsDir, "partial"), 10)
		return boom
	})
	require.ErrorIs(t, err, boom)
	require.NoDirExists(t, volumeDir(dir, ident))
	ents, err := os.ReadDir(filepath.Join(dir, "v1", "tmp"))
	require.NoError(t, err)
	require.Empty(t, ents)

	pin, err := s.Acquire(t.Context(), ident, true, emptyPopulate)
	require.NoError(t, err, "the next use creates it again")
	defer pin.Release()
	require.NoFileExists(t, filepath.Join(pin.Path(), "partial"))
}

// fillFiles is what a fill writes: a file and a read-only directory, as Go's
// module cache makes them.
func fillFiles(t *testing.T, state string) func(context.Context, string) ([]byte, error) {
	return func(_ context.Context, fsDir string) ([]byte, error) {
		writeFile(t, filepath.Join(fsDir, "file"), 10)
		require.NoError(t, os.MkdirAll(filepath.Join(fsDir, "ro"), 0o755))
		writeFile(t, filepath.Join(fsDir, "ro", "file"), 10)
		require.NoError(t, os.Chmod(filepath.Join(fsDir, "ro"), 0o555))
		return []byte(state), nil
	}
}

func TestFillCreatesTheVolumeAndTheFirstPinSaysSo(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	ident := Identity{Key: "k"}
	fill, ok := s.ReserveFill(ident, "run 1")
	require.True(t, ok)
	require.NoError(t, fill.Run(t.Context(), fillFiles(t, "the state")))
	state, err := s.ReadState(ident)
	require.NoError(t, err)
	require.Equal(t, "the state", string(state))

	notCreated := func(context.Context, string) error {
		t.Error("a filled volume is not populated")
		return nil
	}
	pin, err := s.Acquire(t.Context(), ident, true, notCreated)
	require.NoError(t, err)
	require.False(t, pin.Created(), "the fill created it")
	require.True(t, pin.FirstPin())
	from, filled := pin.FilledFrom()
	require.True(t, filled)
	require.Equal(t, "run 1", from)
	require.FileExists(t, filepath.Join(pin.Path(), "file"))
	require.FileExists(t, filepath.Join(pin.Path(), "ro", "file"))
	pin.Release()

	pin, err = s.Acquire(t.Context(), ident, false, notCreated)
	require.NoError(t, err)
	_, filled = pin.FilledFrom()
	require.False(t, filled, "only the first pin says it")
	pin.Release()

	require.NoError(t, s.WriteState(ident, []byte("a later state")))
	state, err = s.ReadState(ident)
	require.NoError(t, err)
	require.Equal(t, "a later state", string(state))
	require.ErrorIs(t, s.WriteState(Identity{Key: "other"}, nil), os.ErrNotExist)
	_, err = s.ReadState(Identity{Key: "other"})
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestAcquireWaitsForAFillAndLeavingEndsOnlyItsWait(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	ident := Identity{Key: "k"}
	fill, ok := s.ReserveFill(ident, "run 1")
	require.True(t, ok)
	finish := make(chan struct{})
	fillEnded := make(chan error, 1)
	go func() {
		fillEnded <- fill.Run(context.Background(), func(ctx context.Context, fsDir string) ([]byte, error) {
			select {
			case <-finish:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return fillFiles(t, "s")(ctx, fsDir)
		})
	}()

	type acquired struct {
		pin *Pin
		err error
	}
	acquire := func(ctx context.Context) chan acquired {
		ch := make(chan acquired, 1)
		go func() {
			pin, err := s.Acquire(ctx, ident, true, emptyPopulate)
			ch <- acquired{pin, err}
		}()
		return ch
	}
	leaves, leave := context.WithCancel(t.Context())
	gone := acquire(leaves)
	stays := acquire(t.Context())
	select {
	case r := <-stays:
		t.Fatalf("a step took the volume while it was being filled: %v", r.err)
	case <-time.After(100 * time.Millisecond):
	}

	leave()
	require.ErrorIs(t, (<-gone).err, context.Canceled)
	select {
	case err := <-fillEnded:
		t.Fatalf("the step that left ended the fill: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(finish)
	require.NoError(t, <-fillEnded)
	r := <-stays
	require.NoError(t, r.err)
	defer r.pin.Release()
	require.False(t, r.pin.Created())
	from, filled := r.pin.FilledFrom()
	require.True(t, filled)
	require.Equal(t, "run 1", from)
	require.FileExists(t, filepath.Join(r.pin.Path(), "file"))
}

// UnmountedFills counts the fills that no pin was taken on, and the bytes they
// downloaded: a volume that a pin was taken on and a fill that failed are not in
// it, and a volume that a collection removed first is.
func TestUnmountedFillsCountsTheFillsNoStepHasMounted(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	require.Zero(t, s.UnmountedFills())
	fillVolume := func(ident Identity, downloaded int64) {
		t.Helper()
		fill, ok := s.ReserveFill(ident, "run 1")
		require.True(t, ok)
		fill.AddDownloaded(downloaded)
		require.NoError(t, fill.Run(t.Context(), fillFiles(t, "s")))
	}
	// The fills differ in size, so that the totals say which of them they
	// count.
	mounted, unmounted := Identity{Key: "mounted"}, Identity{Key: "unmounted"}
	fillVolume(mounted, 1000)
	fillVolume(unmounted, 20)
	require.Equal(t, FillTotals{Fills: 2, DownloadedBytes: 1020}, s.UnmountedFills())

	failed, ok := s.ReserveFill(Identity{Key: "failed"}, "run 1")
	require.True(t, ok)
	failed.AddDownloaded(7)
	require.Error(t, failed.Run(t.Context(), func(context.Context, string) ([]byte, error) { return nil, errors.New("boom") }))
	require.Equal(t, FillTotals{Fills: 2, DownloadedBytes: 1020}, s.UnmountedFills(), "a fill that failed leaves no volume")

	pin, err := s.Acquire(t.Context(), mounted, true, emptyPopulate)
	require.NoError(t, err)
	require.Equal(t, FillTotals{Fills: 1, DownloadedBytes: 20}, s.UnmountedFills(), "the first pin takes the volume's fill out of the totals")
	pin.Release()
	pin, err = s.Acquire(t.Context(), mounted, true, emptyPopulate)
	require.NoError(t, err)
	pin.Release()
	require.Equal(t, FillTotals{Fills: 1, DownloadedBytes: 20}, s.UnmountedFills())

	// A collection removes both volumes. The mounted one's download was of use
	// and the other's was not, so that one stays in the totals.
	_, err = s.Collect(t.Context(), Policy{All: true})
	require.NoError(t, err)
	require.NoError(t, s.WaitRemovals(t.Context()))
	require.Equal(t, FillTotals{Fills: 1, DownloadedBytes: 20}, s.UnmountedFills(), "a collection leaves an unused fill in the totals")

	// Filled again after the collection, and mounted: the new fill is of use,
	// and the first one is still counted as it was.
	fillVolume(unmounted, 3)
	require.Equal(t, FillTotals{Fills: 2, DownloadedBytes: 23}, s.UnmountedFills())
	pin, err = s.Acquire(t.Context(), unmounted, true, emptyPopulate)
	require.NoError(t, err)
	pin.Release()
	require.Equal(t, FillTotals{Fills: 1, DownloadedBytes: 20}, s.UnmountedFills())
}

// The totals are read without the store's mutex: a fill that publishes its
// volume holds it across the move, and a reader that waited would hold the
// engine's stop past its deadline.
func TestUnmountedFillsDoesNotWaitForTheStore(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	fill, ok := s.ReserveFill(Identity{Key: "k"}, "run 1")
	require.True(t, ok)
	fill.AddDownloaded(5)
	require.NoError(t, fill.Run(t.Context(), fillFiles(t, "s")))

	s.mu.Lock()
	done := make(chan FillTotals, 1)
	go func() { done <- s.UnmountedFills() }()
	select {
	case n := <-done:
		s.mu.Unlock()
		require.Equal(t, FillTotals{Fills: 1, DownloadedBytes: 5}, n)
	case <-time.After(10 * time.Second):
		s.mu.Unlock()
		t.Fatal("UnmountedFills waited for the store's mutex")
	}
}

func TestFailedFillLeavesNoVolume(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, nil)
	ident := Identity{Key: "k"}
	boom := errors.New("boom")
	fill, ok := s.ReserveFill(ident, "run 1")
	require.True(t, ok)
	err := fill.Run(t.Context(), func(ctx context.Context, fsDir string) ([]byte, error) {
		if _, err := fillFiles(t, "s")(ctx, fsDir); err != nil {
			return nil, err
		}
		return nil, boom
	})
	require.ErrorIs(t, err, boom)
	require.NoDirExists(t, volumeDir(dir, ident))
	ents, err := os.ReadDir(filepath.Join(dir, "v1", "tmp"))
	require.NoError(t, err)
	require.Empty(t, ents, "what the fill had made, read-only directories included, is removed")

	var populated bool
	pin, err := s.Acquire(t.Context(), ident, true, func(context.Context, string) error {
		populated = true
		return nil
	})
	require.NoError(t, err, "the step starts the volume as it would have")
	defer pin.Release()
	require.True(t, populated)
	require.True(t, pin.Created())
	_, filled := pin.FilledFrom()
	require.False(t, filled)
}

// A fill that fails returns while its tree is still being deleted. The tree is
// in trash/, so the reservation has ended: a step creates the volume, and the
// directory can be given up. A fill that the engine's stop cancelled may have
// written many files, and a slow disk unlinks them slowly.
func TestFailedFillReturnsWhileItsTreeIsBeingDeleted(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, nil)
	gate := make(chan struct{})
	var open sync.Once
	t.Cleanup(func() { open.Do(func() { close(gate) }) })
	s.beforeRemove = func() { <-gate }
	ident := Identity{Key: "k"}
	boom := errors.New("boom")
	fill, ok := s.ReserveFill(ident, "run 1")
	require.True(t, ok)
	err := fill.Run(t.Context(), func(ctx context.Context, fsDir string) ([]byte, error) {
		if _, err := fillFiles(t, "s")(ctx, fsDir); err != nil {
			return nil, err
		}
		return nil, boom
	})
	require.ErrorIs(t, err, boom)

	tmp, err := os.ReadDir(filepath.Join(dir, "v1", "tmp"))
	require.NoError(t, err)
	require.Empty(t, tmp)
	trash, err := os.ReadDir(filepath.Join(dir, "v1", "trash"))
	require.NoError(t, err)
	require.Len(t, trash, 1, "the tree waits in trash/ to be deleted")
	require.FileExists(t, filepath.Join(dir, "v1", "trash", trash[0].Name(), "volume", fsName, "file"))

	pin, err := s.Acquire(t.Context(), ident, true, emptyPopulate)
	require.NoError(t, err, "the reservation has ended, though the tree is not deleted")
	require.True(t, pin.Created())
	pin.Release()
	require.NoError(t, s.Close(), "the directory is given up, though the tree is not deleted")

	open.Do(func() { close(gate) })
	require.NoError(t, s.WaitRemovals(t.Context()))
	trash, err = os.ReadDir(filepath.Join(dir, "v1", "trash"))
	require.NoError(t, err)
	require.Empty(t, trash, "the tree is deleted, its read-only directories included")
}

// writableChecker is a RemoveAll that fails if a directory of the tree it is
// asked to remove is not writable by its owner, as Go's module cache makes
// them, and counts the directories it saw. An owner that has no override of
// directory modes cannot unlink what is in such a directory, which a root owner
// can, so the check looks at the modes.
func writableChecker(dirs *atomic.Int64) func(string) error {
	return func(path string) error {
		err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if info.Mode().Perm()&0o200 == 0 {
				return fmt.Errorf("the directory %s is read-only (%v) when its tree is removed", p, info.Mode().Perm())
			}
			dirs.Add(1)
			return nil
		})
		if err != nil {
			return err
		}
		return os.RemoveAll(path)
	}
}

// Every deletion of a tree in trash/ makes its directories writable first, so
// that none is left behind by an owner that has no override of directory modes:
// a removed volume, a creation that failed, and what a previous owner left.
func TestDeletionsMakeTheirDirectoriesWritable(t *testing.T) {
	readOnlyTree := func(t *testing.T, root string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "ro"), 0o755))
		writeFile(t, filepath.Join(root, "ro", "file"), 10)
		require.NoError(t, os.Chmod(filepath.Join(root, "ro"), 0o555))
	}
	requireDeleted := func(t *testing.T, s *Store, dir string, dirs *atomic.Int64) {
		t.Helper()
		require.NoError(t, s.WaitRemovals(t.Context()), "a directory was read-only when its tree was removed")
		require.Positive(t, dirs.Load(), "the remover saw the tree")
		trash, err := os.ReadDir(filepath.Join(dir, "v1", "trash"))
		require.NoError(t, err)
		require.Empty(t, trash)
	}

	t.Run("a previous owner's leftovers", func(t *testing.T) {
		dir := t.TempDir()
		// A tree that an owner moved to trash/ and did not delete: a creation
		// that failed, or a volume removed, when the engine stopped.
		readOnlyTree(t, filepath.Join(dir, "v1", "trash", "left", "volume", "fs"))
		var dirs atomic.Int64
		s, err := Open(dir, Options{EngineVersion: "test", RemoveAll: writableChecker(&dirs)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		requireDeleted(t, s, dir, &dirs)
	})
	t.Run("a volume that is removed", func(t *testing.T) {
		dir := t.TempDir()
		var dirs atomic.Int64
		s, err := Open(dir, Options{EngineVersion: "test", RemoveAll: writableChecker(&dirs)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		pin, err := s.Acquire(t.Context(), Identity{Key: "k"}, true, func(_ context.Context, fsDir string) error {
			readOnlyTree(t, fsDir)
			return nil
		})
		require.NoError(t, err)
		pin.Release()
		report, err := s.Collect(t.Context(), Policy{All: true})
		require.NoError(t, err)
		require.Len(t, report.Removed, 1)
		requireDeleted(t, s, dir, &dirs)
	})
	t.Run("a creation that failed", func(t *testing.T) {
		dir := t.TempDir()
		var dirs atomic.Int64
		s, err := Open(dir, Options{EngineVersion: "test", RemoveAll: writableChecker(&dirs)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		boom := errors.New("boom")
		_, err = s.Acquire(t.Context(), Identity{Key: "k"}, true, func(_ context.Context, fsDir string) error {
			readOnlyTree(t, fsDir)
			return boom
		})
		require.ErrorIs(t, err, boom)
		requireDeleted(t, s, dir, &dirs)
	})
}

// A tree that cannot be moved to trash/ is deleted before the fill returns.
func TestFailedFillDeletesItsTreeInPlaceWhenTrashIsUnusable(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, nil)
	trash := filepath.Join(dir, "v1", "trash")
	require.NoError(t, os.Remove(trash))
	require.NoError(t, os.WriteFile(trash, nil, 0o644), "trash/ is a file")
	boom := errors.New("boom")
	fill, ok := s.ReserveFill(Identity{Key: "k"}, "run 1")
	require.True(t, ok)
	err := fill.Run(t.Context(), func(ctx context.Context, fsDir string) ([]byte, error) {
		if _, err := fillFiles(t, "s")(ctx, fsDir); err != nil {
			return nil, err
		}
		return nil, boom
	})
	require.ErrorIs(t, err, boom)
	tmp, err := os.ReadDir(filepath.Join(dir, "v1", "tmp"))
	require.NoError(t, err)
	require.Empty(t, tmp, "what the fill had made, read-only directories included, is removed")
}

func TestReserveFillLeavesWhatIsThere(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, nil)

	existing := Identity{Key: "existing"}
	use(t, s, existing, true, "file", 1)
	_, ok := s.ReserveFill(existing, "run 1")
	require.False(t, ok, "a volume that is there is not filled")

	creating := Identity{Key: "creating"}
	populating, finish := make(chan struct{}), make(chan struct{})
	done := make(chan *Pin, 1)
	go func() {
		pin, _ := s.Acquire(t.Context(), creating, true, func(context.Context, string) error {
			close(populating)
			<-finish
			return nil
		})
		done <- pin
	}()
	<-populating
	_, ok = s.ReserveFill(creating, "run 1")
	require.False(t, ok, "nor is one a step is creating, and nothing waits for it")
	close(finish)
	(<-done).Release()

	fresh := Identity{Key: "fresh"}
	fill, ok := s.ReserveFill(fresh, "run 1")
	require.True(t, ok)
	_, ok = s.ReserveFill(fresh, "run 2")
	require.False(t, ok, "a volume is reserved once")
	require.ErrorIs(t, s.Close(), ErrPinned, "a reservation keeps the directory owned")
	fill.Cancel()
	fill.Cancel()
	require.NoDirExists(t, volumeDir(dir, fresh))
	fill, ok = s.ReserveFill(fresh, "run 3")
	require.True(t, ok, "a cancelled reservation frees the volume")
	fill.Cancel()
	require.NoError(t, s.Close(), "and lets the directory go")
}

// A collection that starts as the fill moves the volume in place cannot take it
// before the fill has marked it as filled, since the mark would then outlive the
// volume and be taken for the mark of the volume a step makes next.
func TestCollectionRacingTheEndOfAFillLeavesNoMark(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	ident := Identity{Key: "k"}
	collected := make(chan struct{})
	s.afterRename = func() {
		go func() {
			defer close(collected)
			_, err := s.Collect(t.Context(), Policy{All: true})
			assert.NoError(t, err)
		}()
		select {
		case <-collected:
		case <-time.After(100 * time.Millisecond):
		}
	}
	fill, ok := s.ReserveFill(ident, "run 1")
	require.True(t, ok)
	require.NoError(t, fill.Run(t.Context(), fillFiles(t, "state")))
	<-collected
	require.NoError(t, s.WaitRemovals(t.Context()))
	s.afterRename = nil

	pin, err := s.Acquire(t.Context(), ident, true, emptyPopulate)
	require.NoError(t, err)
	defer pin.Release()
	require.True(t, pin.Created(), "the collection took the filled volume")
	_, filled := pin.FilledFrom()
	require.False(t, filled, "a volume a step made is not one that was filled")
}

func TestCollectedFilledVolumeForgetsWhereItCameFrom(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	ident := Identity{Key: "k"}
	fill, ok := s.ReserveFill(ident, "run 1")
	require.True(t, ok)
	require.NoError(t, fill.Run(t.Context(), fillFiles(t, "s")))
	_, err := s.Collect(t.Context(), Policy{All: true})
	require.NoError(t, err)
	require.NoError(t, s.WaitRemovals(t.Context()))

	pin, err := s.Acquire(t.Context(), ident, true, emptyPopulate)
	require.NoError(t, err)
	defer pin.Release()
	require.True(t, pin.Created(), "the collected volume is made again")
	_, filled := pin.FilledFrom()
	require.False(t, filled)
}

func TestUsageMeasuresWrites(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, nil)
	ident := Identity{Key: "k"}
	dirty := filepath.Join(volumeDir(dir, ident), "dirty")

	use(t, s, ident, true, "a", mib)
	require.FileExists(t, dirty, "a writable pin marks the size stale")

	entries, used, err := s.Usage(t.Context())
	require.NoError(t, err)
	e, ok := entryByKey(entries, "k")
	require.True(t, ok)
	require.GreaterOrEqual(t, e.SizeBytes, int64(mib))
	require.GreaterOrEqual(t, used, int64(mib))
	require.NoFileExists(t, dirty, "a measurement with no writer clears the marker")

	use(t, s, ident, true, "b", 2*mib)
	entries, _, err = s.Usage(t.Context())
	require.NoError(t, err)
	e, _ = entryByKey(entries, "k")
	require.GreaterOrEqual(t, e.SizeBytes, int64(3*mib))

	use(t, s, ident, false, "", 0)
	require.NoFileExists(t, dirty, "a read-only pin doesn't mark it")
}

func TestUsageDuringWriteKeepsMarker(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, nil)
	ident := Identity{Key: "k"}
	dirty := filepath.Join(volumeDir(dir, ident), "dirty")

	pin, err := s.Acquire(t.Context(), ident, true, emptyPopulate)
	require.NoError(t, err)
	writeFile(t, filepath.Join(pin.Path(), "a"), mib)
	_, _, err = s.Usage(t.Context())
	require.NoError(t, err)
	require.FileExists(t, dirty, "a measurement taken while a writer holds the volume stays provisional")

	writeFile(t, filepath.Join(pin.Path(), "b"), 2*mib)
	pin.Release()
	entries, _, err := s.Usage(t.Context())
	require.NoError(t, err)
	e, _ := entryByKey(entries, "k")
	require.GreaterOrEqual(t, e.SizeBytes, int64(3*mib), "the writes made during the first measurement are counted")
	require.NoFileExists(t, dirty)
}

func TestSizeSurvivesCrash(t *testing.T) {
	dir := t.TempDir()
	ident := Identity{Key: "k"}

	s, err := Open(dir, Options{})
	require.NoError(t, err)
	use(t, s, ident, true, "small", 1)
	_, _, err = s.Usage(t.Context())
	require.NoError(t, err)

	// A writer pins, writes, and the engine dies before releasing.
	pin, err := s.Acquire(t.Context(), ident, true, emptyPopulate)
	require.NoError(t, err)
	writeFile(t, filepath.Join(pin.Path(), "big"), 2*mib)
	s.abandon()

	s2 := openStore(t, dir, nil)
	entries, _, err := s2.Usage(t.Context())
	require.NoError(t, err)
	e, ok := entryByKey(entries, "k")
	require.True(t, ok)
	require.GreaterOrEqual(t, e.SizeBytes, int64(2*mib), "the next owner remeasures")
}

func TestCollectLRUUnderCap(t *testing.T) {
	clock := newFakeClock()
	s := openStore(t, t.TempDir(), clock)
	for _, key := range []string{"old", "mid", "new"} {
		use(t, s, Identity{Key: key}, true, "f", mib)
		clock.Advance(time.Minute)
	}

	report, err := s.Collect(t.Context(), Policy{MaxUsedSpace: 2*mib + mib/2})
	require.NoError(t, err)
	require.Len(t, report.Removed, 1)
	require.Equal(t, "old", report.Removed[0].Identity.Key)
	require.GreaterOrEqual(t, report.ReclaimedBytes, int64(mib))
	require.NoError(t, s.WaitRemovals(t.Context()))

	entries, _, err := s.Usage(t.Context())
	require.NoError(t, err)
	require.Len(t, entries, 2)
	_, ok := entryByKey(entries, "old")
	require.False(t, ok)
}

func TestCollectReportsWhatItMeasured(t *testing.T) {
	t.Parallel()
	s := openStore(t, t.TempDir(), nil)
	use(t, s, Identity{Key: "written"}, true, "f", mib)
	use(t, s, Identity{Key: "read"}, false, "", 0)
	report, err := s.Collect(t.Context(), Policy{})
	require.NoError(t, err)
	require.Equal(t, 2, report.Measured, "volumes never measured are walked")

	use(t, s, Identity{Key: "written"}, true, "g", mib)
	use(t, s, Identity{Key: "read"}, false, "", 0)
	report, err = s.Collect(t.Context(), Policy{})
	require.NoError(t, err)
	require.Empty(t, report.Removed)
	require.Equal(t, 1, report.Measured, "only the volume written since its last measurement is walked")
	require.GreaterOrEqual(t, report.MeasuredBytes, int64(2*mib))
	require.GreaterOrEqual(t, report.MeasuredFiles, int64(3), "its root and both files")
	require.Positive(t, report.MeasureTime)
	require.GreaterOrEqual(t, report.UsedBytes, int64(2*mib))

	report, err = s.Collect(t.Context(), Policy{})
	require.NoError(t, err)
	require.Zero(t, report.Measured, "a measured volume keeps its size until it is written again")
	require.Zero(t, report.MeasuredBytes)
}

func TestCollectFreesSpaceBelowTheReserve(t *testing.T) {
	clock := newFakeClock()
	s := openStore(t, t.TempDir(), clock)
	for _, key := range []string{"old", "mid", "new"} {
		use(t, s, Identity{Key: key}, true, "f", mib)
		clock.Advance(time.Minute)
	}

	// The filesystem is 2 MiB short of its free-space minimum, and the
	// reserve covers every volume: free space wins over the reserve.
	report, err := s.Collect(t.Context(), Policy{
		ReservedSpace:    10 * mib,
		MinFreeSpace:     4 * mib,
		CurrentFreeSpace: 2 * mib,
	})
	require.NoError(t, err)
	require.Len(t, report.Removed, 2)
	require.Equal(t, "old", report.Removed[0].Identity.Key)
	require.Equal(t, "mid", report.Removed[1].Identity.Key)
	require.NoError(t, s.WaitRemovals(t.Context()))

	entries, _, err := s.Usage(t.Context())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "new", entries[0].Identity.Key)
}

func TestCollectSkipsPinned(t *testing.T) {
	clock := newFakeClock()
	s := openStore(t, t.TempDir(), clock)
	for _, key := range []string{"a", "b", "c"} {
		use(t, s, Identity{Key: key}, true, "f", mib)
		clock.Advance(time.Hour)
	}
	pinned, err := s.Acquire(t.Context(), Identity{Key: "a"}, false, emptyPopulate)
	require.NoError(t, err)
	defer pinned.Release()

	report, err := s.Collect(t.Context(), Policy{MaxUsedSpace: 2*mib + mib/2})
	require.NoError(t, err)
	require.Len(t, report.Removed, 1)
	require.Equal(t, "b", report.Removed[0].Identity.Key, "the pinned oldest volume is skipped")
}

func TestCollectAllRemovesEverythingUnpinned(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	for _, key := range []string{"a", "b", "c"} {
		use(t, s, Identity{Key: key}, true, "f", 1)
	}
	pinned, err := s.Acquire(t.Context(), Identity{Key: "c"}, false, emptyPopulate)
	require.NoError(t, err)
	defer pinned.Release()

	report, err := s.Collect(t.Context(), Policy{All: true})
	require.NoError(t, err)
	require.Len(t, report.Removed, 2)
	require.NoError(t, s.WaitRemovals(t.Context()))
	entries, _, err := s.Usage(t.Context())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "c", entries[0].Identity.Key)
}

func TestPolicyTargetBytes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy Policy
		used   int64
		want   int64
	}{
		{name: "under every limit", policy: Policy{MaxUsedSpace: 100, MinFreeSpace: 10, CurrentFreeSpace: 50}, used: 80, want: 0},
		{name: "over the maximum", policy: Policy{MaxUsedSpace: 100}, used: 130, want: 30},
		{name: "over the maximum, down to the reserve at most", policy: Policy{MaxUsedSpace: 100, ReservedSpace: 110}, used: 130, want: 20},
		{name: "free space low", policy: Policy{MinFreeSpace: 50, CurrentFreeSpace: 20}, used: 80, want: 30},
		{name: "free space low, past the reserve", policy: Policy{MinFreeSpace: 50, CurrentFreeSpace: 20, ReservedSpace: 60}, used: 80, want: 30},
		{name: "both, the larger wins", policy: Policy{MaxUsedSpace: 100, MinFreeSpace: 50, CurrentFreeSpace: 10}, used: 110, want: 40},
		{name: "free space low, used below the reserve", policy: Policy{MinFreeSpace: 50, CurrentFreeSpace: 20, ReservedSpace: 100}, used: 80, want: 30},
		{name: "all", policy: Policy{All: true}, used: 1, want: math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.policy.targetBytes(tc.used))
		})
	}
}

func TestCollectCountsPendingRemovals(t *testing.T) {
	clock := newFakeClock()
	dir := t.TempDir()
	s := openStore(t, dir, clock)
	gate := make(chan struct{})
	s.beforeRemove = func() { <-gate }
	for _, key := range []string{"a", "b", "c", "d"} {
		use(t, s, Identity{Key: key}, true, "f", mib)
		clock.Advance(time.Minute)
	}
	policy := Policy{MaxUsedSpace: 3*mib + mib/2}

	report, err := s.Collect(t.Context(), policy)
	require.NoError(t, err)
	require.Len(t, report.Removed, 1)

	_, used, err := s.Usage(t.Context())
	require.NoError(t, err)
	require.GreaterOrEqual(t, used, int64(4*mib), "bytes still being removed count as used")

	report, err = s.Collect(t.Context(), policy)
	require.NoError(t, err)
	require.Empty(t, report.Removed, "removal already pending meets the target; no more victims")

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, s.WaitRemovals(ctx), context.DeadlineExceeded)

	close(gate)
	require.NoError(t, s.WaitRemovals(t.Context()))
	ents, err := os.ReadDir(filepath.Join(dir, "v1", "trash"))
	require.NoError(t, err)
	require.Empty(t, ents)
	_, used, err = s.Usage(t.Context())
	require.NoError(t, err)
	require.Less(t, used, int64(3*mib+mib/2))
}

func TestCollectStopsWhenCancelled(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	for _, key := range []string{"a", "b"} {
		use(t, s, Identity{Key: key}, true, "f", 1)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	report, err := s.Collect(ctx, Policy{All: true})
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, report.Removed)

	entries, _, err := s.Usage(t.Context())
	require.NoError(t, err)
	require.Len(t, entries, 2, "a cut collection leaves the directory as it was")
}

func TestHandOffToAnotherEngine(t *testing.T) {
	dirA := t.TempDir()
	ident := Identity{Namespace: "mainClient", Key: "go-build", Source: "sha256:abc"}
	a := openStore(t, dirA, nil)
	use(t, a, ident, true, "cached", 10)
	require.NoError(t, a.Close())

	// The next engine gets a copy of the whole directory, as from a
	// Namespace fork, including A's lock file.
	dirB := filepath.Join(t.TempDir(), "copy")
	out, err := exec.Command("cp", "-a", dirA, dirB).CombinedOutput()
	require.NoError(t, err, string(out))

	b := openStore(t, dirB, nil)
	pin, err := b.Acquire(t.Context(), ident, false, func(context.Context, string) error {
		return errors.New("must not recreate a volume that came with the directory")
	})
	require.NoError(t, err)
	defer pin.Release()
	require.FileExists(t, filepath.Join(pin.Path(), "cached"))
}

func TestCloseKeepsOwnershipWhilePinned(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Options{})
	require.NoError(t, err)
	pin, err := s.Acquire(t.Context(), Identity{Key: "k"}, true, emptyPopulate)
	require.NoError(t, err)

	require.ErrorIs(t, s.Close(), ErrPinned, "a mounted volume keeps the directory owned")
	_, err = Open(dir, Options{})
	require.ErrorIs(t, err, ErrOwned, "so no other owner can collect it")

	pin.Release()
	require.NoError(t, s.Close())
	s2, err := Open(dir, Options{})
	require.NoError(t, err)
	require.NoError(t, s2.Close())
}

// A writer that pins while a measurement is clearing the dirty marker must
// keep its marker: otherwise its writes hide behind the old size.
func TestClearingDirtyDoesNotLoseANewWriter(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir, nil)
	ident := Identity{Key: "k"}
	use(t, s, ident, true, "a", 1)

	var writer sync.WaitGroup
	s.beforeClearDirty = func() {
		s.beforeClearDirty = nil
		writer.Add(1)
		go func() {
			defer writer.Done()
			pin, err := s.Acquire(context.Background(), ident, true, emptyPopulate)
			if err == nil {
				pin.Release()
			}
		}()
		// Give the writer every chance to get in before the marker goes.
		time.Sleep(100 * time.Millisecond)
	}
	_, _, err := s.Usage(t.Context())
	require.NoError(t, err)
	writer.Wait()
	require.FileExists(t, filepath.Join(volumeDir(dir, ident), "dirty"), "the new writer's marker survives the measurement")
}

// A removal that finishes while Collect decides must not count twice: the
// bytes it freed were in the usage Collect read.
func TestCollectDoesNotOvershootWhenARemovalFinishes(t *testing.T) {
	clock := newFakeClock()
	s := openStore(t, t.TempDir(), clock)
	gate := make(chan struct{})
	s.beforeRemove = func() { <-gate }
	for _, key := range []string{"a", "b", "c", "d"} {
		use(t, s, Identity{Key: key}, true, "f", mib)
		clock.Advance(time.Minute)
	}
	policy := Policy{MaxUsedSpace: 3*mib + mib/2}
	report, err := s.Collect(t.Context(), policy)
	require.NoError(t, err)
	require.Len(t, report.Removed, 1)

	// The pending removal finishes after the next Collect read its usage.
	s.afterUsage = func() {
		s.afterUsage = nil
		close(gate)
		require.NoError(t, s.WaitRemovals(context.Background()))
	}
	report, err = s.Collect(t.Context(), policy)
	require.NoError(t, err)
	require.Empty(t, report.Removed, "the usage it read already counted the finished removal as pending")
}

// Two collections at once, as a stop's and a garbage collection's that it
// didn't wait for, remove what one would: neither decides from a usage that
// the other's removals are about to change.
func TestConcurrentCollectsDoNotOvershoot(t *testing.T) {
	clock := newFakeClock()
	s := openStore(t, t.TempDir(), clock)
	for _, key := range []string{"a", "b", "c", "d"} {
		use(t, s, Identity{Key: key}, true, "f", mib)
		clock.Advance(time.Minute)
	}
	policy := Policy{MaxUsedSpace: 3*mib + mib/2}

	// each collection, once it has read the usage, waits for the other to
	// read it too, or for a second if the other can't yet
	var reads atomic.Int32
	both := make(chan struct{})
	s.afterUsage = func() {
		if reads.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(time.Second):
		}
	}
	removed := make(chan int, 2)
	for range 2 {
		go func() {
			report, err := s.Collect(context.Background(), policy)
			assert.NoError(t, err)
			removed <- len(report.Removed)
		}()
	}
	require.Equal(t, 1, <-removed+<-removed, "the collections removed more than one volume")
}

// A collection waiting for another to finish gives up at its own deadline:
// a stop's collection mustn't wait out a garbage collection's past the stop's
// budget.
func TestCollectWaitingForAnotherEndsWithItsContext(t *testing.T) {
	s := openStore(t, t.TempDir(), nil)
	use(t, s, Identity{Key: "a"}, true, "f", mib)
	release := make(chan struct{})
	held := make(chan struct{})
	s.afterUsage = func() {
		close(held)
		<-release
	}
	first := make(chan error, 1)
	go func() {
		_, err := s.Collect(context.Background(), Policy{})
		first <- err
	}()
	<-held

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	waited := make(chan error, 1)
	go func() {
		_, err := s.Collect(ctx, Policy{})
		waited <- err
	}()
	select {
	case err := <-waited:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		close(release)
		<-first
		<-waited
		t.Fatal("the collection waited for the other past its deadline")
	}
	close(release)
	require.NoError(t, <-first)
}

func TestFailedRemovalStaysCounted(t *testing.T) {
	clock := newFakeClock()
	dir := t.TempDir()
	s := openStore(t, dir, clock)
	s.removeAll = func(string) error { return errors.New("disk on fire") }
	for _, key := range []string{"a", "b"} {
		use(t, s, Identity{Key: key}, true, "f", mib)
		clock.Advance(time.Minute)
	}
	report, err := s.Collect(t.Context(), Policy{MaxUsedSpace: mib + mib/2})
	require.NoError(t, err)
	require.Len(t, report.Removed, 1)

	err = s.WaitRemovals(t.Context())
	require.ErrorContains(t, err, "disk on fire", "a failed removal is reported")
	_, used, err := s.Usage(t.Context())
	require.NoError(t, err)
	require.GreaterOrEqual(t, used, int64(2*mib), "what it couldn't remove still counts")
	require.NoError(t, s.WaitRemovals(t.Context()), "reported once")
}

// An acquisition still creating its volume holds the directory like a pin:
// another owner's open would otherwise sweep the volume being made.
func TestCloseWaitsOutAcquisitionInProgress(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Options{})
	require.NoError(t, err)

	populating := make(chan struct{})
	finish := make(chan struct{})
	type result struct {
		pin *Pin
		err error
	}
	done := make(chan result, 1)
	go func() {
		pin, err := s.Acquire(context.Background(), Identity{Key: "k"}, true, func(context.Context, string) error {
			close(populating)
			<-finish
			return nil
		})
		done <- result{pin, err}
	}()
	<-populating

	require.ErrorIs(t, s.Close(), ErrPinned, "the volume being created keeps the directory owned")
	_, err = Open(dir, Options{})
	require.ErrorIs(t, err, ErrOwned)

	close(finish)
	r := <-done
	require.NoError(t, r.err)
	r.pin.Release()
	require.NoError(t, s.Close())
	require.True(t, s.Closed())

	_, err = s.Acquire(t.Context(), Identity{Key: "k"}, false, emptyPopulate)
	require.ErrorIs(t, err, ErrClosed, "a closed store takes no new acquisitions")
}

// Space a failed removal left behind is stuck, not about to be freed: later
// collections still evict to get under the cap.
func TestFailedRemovalDoesNotStopLaterEviction(t *testing.T) {
	clock := newFakeClock()
	s := openStore(t, t.TempDir(), clock)
	s.removeAll = func(string) error { return errors.New("disk on fire") }
	for _, key := range []string{"a", "b", "c"} {
		use(t, s, Identity{Key: key}, true, "f", mib)
		clock.Advance(time.Minute)
	}
	policy := Policy{MaxUsedSpace: 2*mib + mib/2}

	report, err := s.Collect(t.Context(), policy)
	require.NoError(t, err)
	require.Len(t, report.Removed, 1)
	require.Error(t, s.WaitRemovals(t.Context()))

	report, err = s.Collect(t.Context(), policy)
	require.NoError(t, err)
	require.Len(t, report.Removed, 1, "usage is still over the cap, and nothing is being removed")
	require.Equal(t, "b", report.Removed[0].Identity.Key)
}

// If what a failed removal left can't be measured, none of it counts as freed.
func TestUnmeasurableFailedRemovalCountsInFull(t *testing.T) {
	clock := newFakeClock()
	s := openStore(t, t.TempDir(), clock)
	s.removeAll = func(string) error { return errors.New("disk on fire") }
	s.trashSize = func(context.Context, string) (int64, error) { return 0, errors.New("unreadable") }
	for _, key := range []string{"a", "b"} {
		use(t, s, Identity{Key: key}, true, "f", mib)
		clock.Advance(time.Minute)
	}
	report, err := s.Collect(t.Context(), Policy{MaxUsedSpace: mib + mib/2})
	require.NoError(t, err)
	require.Len(t, report.Removed, 1)

	err = s.WaitRemovals(t.Context())
	require.ErrorContains(t, err, "disk on fire")
	require.ErrorContains(t, err, "unreadable", "the measurement failure is reported too")
	_, used, err := s.Usage(t.Context())
	require.NoError(t, err)
	require.GreaterOrEqual(t, used, int64(2*mib), "the removed volume still counts in full")
}

// blocksOf is the disk space path takes, as stat reports it.
func blocksOf(t *testing.T, path string) int64 {
	t.Helper()
	var st syscall.Stat_t
	require.NoError(t, syscall.Lstat(path, &st))
	return st.Blocks * 512
}

func TestTreeWalkCountsEachInodeOnce(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "fs")
	var paths []string
	var entries int64
	add := func(path string) {
		paths = append(paths, path)
		entries++
	}
	require.NoError(t, os.Mkdir(root, 0o755))
	add(root)
	// Wide, as a Go build cache is, and deep.
	for i := range 64 {
		sub := filepath.Join(root, fmt.Sprintf("%02x", i))
		require.NoError(t, os.Mkdir(sub, 0o755))
		add(sub)
		for j := range 8 {
			f := filepath.Join(sub, fmt.Sprintf("f%d", j))
			writeFile(t, f, 4096*(j+1))
			add(f)
		}
	}
	deep := root
	for i := range 12 {
		deep = filepath.Join(deep, fmt.Sprintf("d%d", i))
		require.NoError(t, os.Mkdir(deep, 0o755))
		add(deep)
	}
	writeFile(t, filepath.Join(deep, "leaf"), mib)
	add(filepath.Join(deep, "leaf"))
	// Hard links in other subdirectories are entries, but take no more space.
	for i := range 16 {
		link := filepath.Join(root, fmt.Sprintf("%02x", 63-i), "link")
		require.NoError(t, os.Link(filepath.Join(deep, "leaf"), link))
		entries++
	}
	require.NoError(t, os.Symlink("leaf", filepath.Join(deep, "symlink")))
	add(filepath.Join(deep, "symlink"))

	// Measure each inode once the tree is complete, because a directory can
	// take more space as entries are added to it: on XFS an empty directory
	// takes no block, and fs takes one of 4096 bytes once it holds its 64
	// subdirectories.
	var want int64
	for _, path := range paths {
		want += blocksOf(t, path)
	}

	size, files, err := treeWalk(t.Context(), root)
	require.NoError(t, err)
	require.Equal(t, want, size)
	require.Equal(t, entries, files)

	size, err = treeSize(t.Context(), root)
	require.NoError(t, err)
	require.Equal(t, want, size)
}

func TestTreeWalkOfAMissingTreeIsEmpty(t *testing.T) {
	t.Parallel()
	size, files, err := treeWalk(t.Context(), filepath.Join(t.TempDir(), "missing"))
	require.NoError(t, err)
	require.Zero(t, size)
	require.Zero(t, files)
}

func TestTreeWalkStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for i := range 32 {
		sub := filepath.Join(root, fmt.Sprintf("%02x", i))
		require.NoError(t, os.Mkdir(sub, 0o755))
		writeFile(t, filepath.Join(sub, "f"), 1)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := treeWalk(ctx, root)
	require.ErrorIs(t, err, context.Canceled)
}

func TestTreeWalkCountsAnInodeOnceWhenItsLinksChange(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	writeFile(t, a, mib)
	require.NoError(t, os.Link(a, b))

	// The walk reaches a while both names exist, a writer removes a, and
	// then the walk reaches b, which now has a single link.
	w := newTreeWalker()
	infoA, err := os.Lstat(a)
	require.NoError(t, err)
	w.count(infoA)
	require.NoError(t, os.Remove(a))
	infoB, err := os.Lstat(b)
	require.NoError(t, err)
	w.count(infoB)

	require.Equal(t, blocksOf(t, b), w.size.Load(), "one inode's space, counted once")
	require.Equal(t, int64(2), w.files.Load())
}

func TestFailedDeletionIsReported(t *testing.T) {
	t.Parallel()
	failed := make(chan error, 1)
	s, err := Open(t.TempDir(), Options{
		EngineVersion:   "test",
		RemoveAll:       func(string) error { return errors.New("disk on fire") },
		OnDeletionError: func(err error) { failed <- err },
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	use(t, s, Identity{Key: "k"}, true, "f", mib)
	report, err := s.Collect(t.Context(), Policy{All: true})
	require.NoError(t, err)
	require.Len(t, report.Removed, 1)

	select {
	case err := <-failed:
		require.ErrorContains(t, err, "disk on fire")
	case <-time.After(10 * time.Second):
		t.Fatal("a failed deletion wasn't reported")
	}
}

func TestOpenReportsLeftoverDeletion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gone := filepath.Join(dir, "v1", "trash", "half-gone", "volume")
	require.NoError(t, os.MkdirAll(filepath.Join(gone, "fs"), 0o755))
	writeFile(t, filepath.Join(gone, "fs", "f"), 2*mib)
	size := int64(2 * mib)
	dt, err := json.Marshal(meta{Format: FormatVersion, ID: "half-gone", SizeBytes: &size})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(gone, "meta.json"), dt, 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "v1", "tmp", "half-made", "fs"), 0o755))

	type found struct {
		count      int
		recorded   int64
		unmeasured int
	}
	var leftovers []found
	deleted := make(chan int, 1)
	s, err := Open(dir, Options{
		EngineVersion: "test",
		OnLeftovers: func(count int, recorded int64, unmeasured int) {
			leftovers = append(leftovers, found{count, recorded, unmeasured})
		},
		OnLeftoversDeleted: func(count int, took time.Duration) {
			assert.Positive(t, took)
			deleted <- count
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.Equal(t, []found{{2, 2 * mib, 1}}, leftovers, "Open reports what it found before it returns")
	select {
	case count := <-deleted:
		require.Equal(t, 2, count)
	case <-time.After(10 * time.Second):
		t.Fatal("the end of the leftovers' deletion wasn't reported")
	}

	// A directory with nothing left over reports nothing.
	require.NoError(t, s.Close())
	reported := false
	again, err := Open(dir, Options{
		EngineVersion:      "test",
		OnLeftovers:        func(int, int64, int) { reported = true },
		OnLeftoversDeleted: func(int, time.Duration) { reported = true },
	})
	require.NoError(t, err)
	require.NoError(t, again.WaitRemovals(t.Context()))
	require.NoError(t, again.Close())
	require.False(t, reported)
}
