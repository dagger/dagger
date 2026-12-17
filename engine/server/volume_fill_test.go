package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/cachevolumedir"
	"github.com/dagger/dagger/engine/remotecache"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/volumecopy"
)

// savedCopy saves a small tree and returns the copy the service would send for
// it, with the tree. The addresses of its objects are paths of files.
func savedCopy(t *testing.T, name protocol.VolumeName) (protocol.VolumeCopy, string) {
	t.Helper()
	src := t.TempDir()
	for i := range 20 {
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("file%d", i)), bytes.Repeat([]byte{byte(i)}, 1000*(i+1)), 0o644))
	}
	require.NoError(t, os.Mkdir(filepath.Join(src, "dir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "dir", "nested"), []byte("nested"), 0o600))
	objects := t.TempDir()
	res, err := volumecopy.Save(t.Context(), src, nil, volumecopy.SaveOptions{Name: name.Key, Dir: objects})
	require.NoError(t, err)
	c := protocol.VolumeCopy{Volume: name, From: "run 7"}
	for _, o := range res.Objects {
		c.Objects = append(c.Objects, protocol.VolumeObject{Digest: o.Digest, Size: o.Size, Address: &dagql.BlobAddress{URL: filepath.Join(objects, o.Digest.Encoded())}})
	}
	return c, src
}

// fileGetter reads an object from the file its address names, once gate, if
// there is one, is closed, unless down is set. It counts the reads of each
// object.
type fileGetter struct {
	gate  chan struct{}
	down  atomic.Bool
	mu    sync.Mutex
	reads map[string]int
}

func (g *fileGetter) get(ctx context.Context, address dagql.BlobAddress, off int64, p []byte) error {
	g.mu.Lock()
	if g.reads == nil {
		g.reads = map[string]int{}
	}
	g.reads[address.URL]++
	g.mu.Unlock()
	if g.gate != nil {
		select {
		case <-g.gate:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	if g.down.Load() {
		return errors.New("the blob store is down")
	}
	f, err := os.Open(address.URL)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.ReadAt(p, off)
	return err
}

func (g *fileGetter) readsOf(address string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reads[address]
}

type fillerEnv struct {
	store  *cachevolumedir.Store
	filler *volumeFiller
	ctx    context.Context
	cancel context.CancelFunc
}

func newFillerEnv(t *testing.T) *fillerEnv {
	t.Helper()
	store, err := cachevolumedir.Open(t.TempDir(), cachevolumedir.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	pool := volumecopy.NewPool(volumecopy.PoolOptions{Connections: 4, Workers: 2, Idle: 10 * time.Second})
	return &fillerEnv{store: store, filler: newVolumeFiller(ctx, store, "linux/amd64", pool), ctx: ctx, cancel: cancel}
}

type stepResult struct {
	pin *cachevolumedir.Pin
	err error
}

// step mounts the volume as a step does, in the background.
func (e *fillerEnv) step(name protocol.VolumeName, populated *atomic.Bool) chan stepResult {
	ch := make(chan stepResult, 1)
	go func() {
		pin, err := e.store.Acquire(e.ctx, volumeIdentity(name), true, func(context.Context, string) error {
			if populated != nil {
				populated.Store(true)
			}
			return nil
		})
		ch <- stepResult{pin, err}
	}()
	return ch
}

func requireSameFiles(t *testing.T, want, got string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(want, func(p string, d fs.DirEntry, err error) error {
		require.NoError(t, err)
		rel, err := filepath.Rel(want, p)
		require.NoError(t, err)
		if d.IsDir() {
			require.DirExists(t, filepath.Join(got, rel))
			return nil
		}
		a, err := os.ReadFile(p)
		require.NoError(t, err)
		b, err := os.ReadFile(filepath.Join(got, rel))
		require.NoError(t, err)
		require.Equal(t, a, b, rel)
		return nil
	}))
}

func TestCacheVolumeFillerFillsAndTheStepWaits(t *testing.T) {
	t.Parallel()
	name := protocol.VolumeName{Key: "go-build", Sharing: "SHARED", Platform: "linux/amd64"}
	c, src := savedCopy(t, name)
	e := newFillerEnv(t)
	g := &fileGetter{gate: make(chan struct{})}
	e.filler.fill([]protocol.VolumeCopy{c}, g.get)

	step := e.step(name, nil)
	select {
	case r := <-step:
		t.Fatalf("a step mounted the volume while it was being filled: %v", r.err)
	case <-time.After(150 * time.Millisecond):
	}

	close(g.gate)
	r := <-step
	require.NoError(t, r.err)
	defer r.pin.Release()
	require.False(t, r.pin.Created())
	from, filled := r.pin.FilledFrom()
	require.True(t, filled)
	require.Equal(t, "run 7", from)
	requireSameFiles(t, src, r.pin.Path())

	require.NoError(t, e.filler.wait(e.ctx))
	state, err := e.store.ReadState(volumeIdentity(name))
	require.NoError(t, err)
	st, err := volumecopy.ParseState(state)
	require.NoError(t, err)
	require.Equal(t, c.Objects[0].Digest, st.ManifestDigest, "the volume keeps the state a save builds on")
}

// savedCopyOf saves the files, which are path to contents, and returns the copy
// the service would send for them, from the run it names. The addresses of its
// objects are paths of files.
func savedCopyOf(t *testing.T, name protocol.VolumeName, from string, files map[string]string) protocol.VolumeCopy {
	t.Helper()
	src := t.TempDir()
	for p, data := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(src, p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(src, p), []byte(data), 0o644))
	}
	objects := t.TempDir()
	res, err := volumecopy.Save(t.Context(), src, nil, volumecopy.SaveOptions{Name: name.Key, Dir: objects})
	require.NoError(t, err)
	c := protocol.VolumeCopy{Volume: name, From: from}
	for _, o := range res.Objects {
		c.Objects = append(c.Objects, protocol.VolumeObject{Digest: o.Digest, Size: o.Size, Address: &dagql.BlobAddress{URL: filepath.Join(objects, o.Digest.Encoded())}})
	}
	return c
}

// A mergeable volume is filled from all its copies: it has the files of all,
// and the first's version of a file they share. The copies of a volume that is
// not mergeable after its first are left out.
func TestCacheVolumeFillerMergesTheCopiesOfAMergeableVolume(t *testing.T) {
	t.Parallel()
	for _, mergeable := range []bool{true, false} {
		t.Run(fmt.Sprintf("mergeable=%v", mergeable), func(t *testing.T) {
			name := protocol.VolumeName{Key: "go-build", Sharing: "SHARED", Platform: "linux/amd64", Mergeable: mergeable}
			first := savedCopyOf(t, name, "run 1", map[string]string{"shared": "first's", "first-only": "1", "dir/first": "1"})
			second := savedCopyOf(t, name, "run 2", map[string]string{"shared": "second's", "second-only": "2", "dir/second": "2"})
			e := newFillerEnv(t)
			e.filler.fill([]protocol.VolumeCopy{first, second}, (&fileGetter{}).get)
			require.NoError(t, e.filler.wait(e.ctx))

			r := <-e.step(name, nil)
			require.NoError(t, r.err)
			defer r.pin.Release()
			from, filled := r.pin.FilledFrom()
			require.True(t, filled)
			require.Equal(t, "run 1", from, "the volume is the first copy's")
			read := func(p string) (string, error) {
				data, err := os.ReadFile(filepath.Join(r.pin.Path(), p))
				return string(data), err
			}
			got, err := read("shared")
			require.NoError(t, err)
			require.Equal(t, "first's", got, "a file the volume has is not replaced")
			got, err = read("dir/first")
			require.NoError(t, err)
			require.Equal(t, "1", got)
			for _, p := range []string{"second-only", "dir/second"} {
				got, err := read(p)
				if mergeable {
					require.NoError(t, err, p)
					require.Equal(t, "2", got, p)
				} else {
					require.ErrorIs(t, err, os.ErrNotExist, p)
				}
			}

			// The volume's state is of the merge, so that a save builds on both.
			state, err := e.store.ReadState(volumeIdentity(name))
			require.NoError(t, err)
			st, err := volumecopy.ParseState(state)
			require.NoError(t, err)
			if mergeable {
				require.Empty(t, st.ManifestDigest)
				require.Len(t, st.Manifest.Objects, 2)
			} else {
				require.Equal(t, first.Objects[0].Digest, st.ManifestDigest)
			}
		})
	}
}

// A volume marked mergeable and the volume of the same key without the mark are
// two volumes: each is filled from its own copies, and the copies of one are not
// merged into the other.
func TestCacheVolumeFillerKeepsMarkedAndUnmarkedVolumesApart(t *testing.T) {
	t.Parallel()
	unmarked := protocol.VolumeName{Key: "go-build", Platform: "linux/amd64"}
	marked := unmarked
	marked.Mergeable = true
	cu := savedCopyOf(t, unmarked, "run 1", map[string]string{"unmarked": "1"})
	cm := savedCopyOf(t, marked, "run 2", map[string]string{"marked": "2"})
	e := newFillerEnv(t)
	e.filler.fill([]protocol.VolumeCopy{cu, cm}, (&fileGetter{}).get)
	require.NoError(t, e.filler.wait(e.ctx))
	ru, rm := <-e.step(unmarked, nil), <-e.step(marked, nil)
	require.NoError(t, ru.err)
	require.NoError(t, rm.err)
	defer ru.pin.Release()
	defer rm.pin.Release()
	require.NotEqual(t, ru.pin.Path(), rm.pin.Path())
	require.FileExists(t, filepath.Join(ru.pin.Path(), "unmarked"))
	require.NoFileExists(t, filepath.Join(ru.pin.Path(), "marked"))
	require.FileExists(t, filepath.Join(rm.pin.Path(), "marked"))
	require.NoFileExists(t, filepath.Join(rm.pin.Path(), "unmarked"))
}

// A copy with no objects, or without an address for one, is left out of the
// merge when it follows the first, and fails the fill when it is the first: the
// volume then starts as a step makes it.
func TestCacheVolumeFillerLeavesOutACopyWithNoObjects(t *testing.T) {
	t.Parallel()
	name := protocol.VolumeName{Key: "go-build", Sharing: "SHARED", Platform: "linux/amd64", Mergeable: true}
	empty := func(from string) protocol.VolumeCopy {
		return protocol.VolumeCopy{Volume: name, From: from}
	}

	t.Run("after the first", func(t *testing.T) {
		first := savedCopyOf(t, name, "run 1", map[string]string{"first-only": "1"})
		e := newFillerEnv(t)
		e.filler.fill([]protocol.VolumeCopy{first, empty("run 2")}, (&fileGetter{}).get)
		require.NoError(t, e.filler.wait(e.ctx))
		r := <-e.step(name, nil)
		require.NoError(t, r.err)
		defer r.pin.Release()
		from, filled := r.pin.FilledFrom()
		require.True(t, filled)
		require.Equal(t, "run 1", from)
		require.FileExists(t, filepath.Join(r.pin.Path(), "first-only"))
	})

	t.Run("first", func(t *testing.T) {
		second := savedCopyOf(t, name, "run 2", map[string]string{"second-only": "2"})
		e := newFillerEnv(t)
		e.filler.fill([]protocol.VolumeCopy{empty("run 1"), second}, (&fileGetter{}).get)
		var populated atomic.Bool
		r := <-e.step(name, &populated)
		require.NoError(t, r.err, "a failed fill fails no step")
		defer r.pin.Release()
		require.True(t, populated.Load())
		_, filled := r.pin.FilledFrom()
		require.False(t, filled)
		require.NoError(t, e.filler.wait(e.ctx))
	})
}

// A copy of another volume is not merged into a volume.
func TestCacheVolumeFillerKeepsVolumesApart(t *testing.T) {
	t.Parallel()
	one := protocol.VolumeName{Key: "one", Platform: "linux/amd64"}
	two := protocol.VolumeName{Key: "two", Platform: "linux/amd64"}
	other := protocol.VolumeName{Key: "one", Platform: "linux/arm64"}
	c1 := savedCopyOf(t, one, "run 1", map[string]string{"a": "1"})
	c2 := savedCopyOf(t, two, "run 2", map[string]string{"b": "2"})
	c3 := savedCopyOf(t, other, "run 3", map[string]string{"c": "3"})
	e := newFillerEnv(t)
	e.filler.fill([]protocol.VolumeCopy{c1, c2, c3}, (&fileGetter{}).get)
	require.NoError(t, e.filler.wait(e.ctx))
	r1, r2 := <-e.step(one, nil), <-e.step(two, nil)
	require.NoError(t, r1.err)
	require.NoError(t, r2.err)
	defer r1.pin.Release()
	defer r2.pin.Release()
	require.FileExists(t, filepath.Join(r1.pin.Path(), "a"))
	require.NoFileExists(t, filepath.Join(r1.pin.Path(), "b"))
	require.NoFileExists(t, filepath.Join(r1.pin.Path(), "c"), "a copy of another platform is not filled")
	require.FileExists(t, filepath.Join(r2.pin.Path(), "b"))
}

func TestCacheVolumeFillerFailureStartsTheVolumeEmpty(t *testing.T) {
	t.Parallel()
	name := protocol.VolumeName{Key: "go-build", Platform: "linux/amd64"}
	c, _ := savedCopy(t, name)
	e := newFillerEnv(t)
	g := &fileGetter{}
	g.down.Store(true)
	e.filler.fill([]protocol.VolumeCopy{c}, g.get)

	var populated atomic.Bool
	r := <-e.step(name, &populated)
	require.NoError(t, r.err, "a failed fill fails no step")
	defer r.pin.Release()
	require.True(t, r.pin.Created(), "the step makes the volume as it would have")
	require.True(t, populated.Load())
	_, filled := r.pin.FilledFrom()
	require.False(t, filled)
	ents, err := os.ReadDir(r.pin.Path())
	require.NoError(t, err)
	require.Empty(t, ents)
	require.NoError(t, e.filler.wait(e.ctx))
}

func TestCacheVolumeFillerLeavesWhatItShouldNot(t *testing.T) {
	t.Parallel()
	e := newFillerEnv(t)
	g := &fileGetter{}

	// A copy for another platform.
	other := protocol.VolumeName{Key: "arm", Platform: "linux/arm64"}
	c, _ := savedCopy(t, other)
	e.filler.fill([]protocol.VolumeCopy{c}, g.get)
	var populated atomic.Bool
	r := <-e.step(other, &populated)
	require.NoError(t, r.err)
	r.pin.Release()
	require.True(t, populated.Load(), "a volume of another platform is not filled")

	// A volume that is there.
	there := protocol.VolumeName{Key: "there", Platform: "linux/amd64"}
	c, _ = savedCopy(t, there)
	r = <-e.step(there, nil)
	require.NoError(t, r.err)
	r.pin.Release()
	e.filler.fill([]protocol.VolumeCopy{c}, g.get)
	require.NoError(t, e.filler.wait(e.ctx))
	require.Zero(t, g.readsOf(c.Objects[0].Address.URL), "a volume that is there is not filled")

	// A volume twice in a message is filled once.
	twice := protocol.VolumeName{Key: "twice", Platform: "linux/amd64"}
	c, src := savedCopy(t, twice)
	e.filler.fill([]protocol.VolumeCopy{c, c}, g.get)
	require.NoError(t, e.filler.wait(e.ctx))
	require.Equal(t, 1, g.readsOf(c.Objects[0].Address.URL), "its manifest was downloaded once")
	r = <-e.step(twice, nil)
	require.NoError(t, r.err)
	defer r.pin.Release()
	requireSameFiles(t, src, r.pin.Path())

	// A copy with an object that has no address fails, and the volume starts empty.
	missing := protocol.VolumeName{Key: "missing", Platform: "linux/amd64"}
	c, _ = savedCopy(t, missing)
	c.Objects[0].Address = nil
	e.filler.fill([]protocol.VolumeCopy{c}, g.get)
	populated.Store(false)
	r2 := <-e.step(missing, &populated)
	require.NoError(t, r2.err)
	defer r2.pin.Release()
	require.True(t, populated.Load())
}

// A stop that runs out of time leaves a read in flight, and the read can end
// after the stop line was written. The engine.stop event, which comes after,
// says what the stop line said.
func TestCacheVolumeFillerCountsAfterATimedOutStopAreTheStopLines(t *testing.T) {
	logs := captureLogs(t, nil)
	name := protocol.VolumeName{Key: "go-build", Platform: "linux/amd64"}
	c, _ := savedCopy(t, name)
	e := newFillerEnv(t)
	g := &fileGetter{}
	entered, release := make(chan struct{}), make(chan struct{})
	var once, releaseOnce sync.Once
	// The getter is let go however the test ends, so that no fill is stranded.
	releaseGetter := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseGetter)
	e.filler.fill([]protocol.VolumeCopy{c}, func(ctx context.Context, a dagql.BlobAddress, off int64, p []byte) error {
		once.Do(func() { close(entered) })
		<-release
		return g.get(ctx, a, off, p)
	})
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no fill began reading")
	}
	stopCtx, cancel := context.WithTimeout(e.ctx, 50*time.Millisecond)
	defer cancel()
	require.Error(t, e.filler.stop(stopCtx), "the fill is still reading")
	atStop := e.filler.counts()
	require.Equal(t, telemetryattrs.EngineVolumeFills{Offered: 1, Started: 1}, atStop)

	releaseGetter()
	require.NoError(t, e.filler.wait(e.ctx))
	require.Positive(t, e.filler.downloaded.Load(), "the read that was in flight at the stop ended after it")
	require.Equal(t, atStop, e.filler.counts(), "the event says what the stop line said")
	stops := logs.records(t, "cache volume copies at the engine's stop")
	require.Len(t, stops, 1)
	require.EqualValues(t, atStop.DownloadedBytes, stops[0]["downloadedBytes"])
}

func TestCacheVolumeFillerStopsWithTheEngine(t *testing.T) {
	t.Parallel()
	name := protocol.VolumeName{Key: "go-build", Platform: "linux/amd64"}
	c, _ := savedCopy(t, name)
	e := newFillerEnv(t)
	g := &fileGetter{gate: make(chan struct{})}
	e.filler.fill([]protocol.VolumeCopy{c}, g.get)
	require.ErrorIs(t, e.filler.wait(shortContext(t, 100*time.Millisecond)), context.DeadlineExceeded, "the fill goes on")

	e.cancel()
	require.NoError(t, e.filler.wait(shortContext(t, 10*time.Second)), "and ends with the engine's context")
	require.NoError(t, e.store.Close(), "leaving nothing that keeps the directory owned")
	require.NoDirExists(t, filepath.Join(e.store.Dir(), "v1", "volumes", volumeIdentity(name).ID()))
}

// A copy that arrives after the filler stopped reserves nothing: a reservation
// made after the stop waited for the fills would keep the directory from being
// given up.
func TestCacheVolumeFillerRefusesCopiesOnceStopped(t *testing.T) {
	t.Parallel()
	name := protocol.VolumeName{Key: "go-build", Platform: "linux/amd64"}
	c, _ := savedCopy(t, name)
	e := newFillerEnv(t)
	require.NoError(t, e.filler.stop(t.Context()))

	// A fill that began would wait on the gate, holding its reservation.
	g := &fileGetter{gate: make(chan struct{})}
	e.filler.fill([]protocol.VolumeCopy{c}, g.get)
	require.NoError(t, e.store.Close(), "nothing is reserved")
	require.Zero(t, g.readsOf(c.Objects[0].Address.URL))
}

// The integration's stop ends the fills, so that the directory can be given up,
// and a step that waited for one goes on.
func TestCacheVolumeFillsEndWhenTheIntegrationStops(t *testing.T) {
	t.Parallel()
	name := protocol.VolumeName{Key: "go-build", Platform: "linux/amd64"}
	c, _ := savedCopy(t, name)
	store, err := cachevolumedir.Open(t.TempDir(), cachevolumedir.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	shutdownCtx, shutdown := context.WithCancelCause(t.Context())
	defer shutdown(nil)
	srv := &Server{engineCache: newGCTestCache(t), shutdownCtx: shutdownCtx, cacheVolumeDir: store,
		defaultPlatform: ocispecs.Platform{OS: "linux", Architecture: "amd64"}}
	adapters := make(chan *RemoteCacheAdapter, 1)
	require.NoError(t, srv.startRemoteCacheIntegration(&RemoteCacheIntegrationConfig{Run: func(ctx context.Context, adapter *RemoteCacheAdapter) error {
		adapters <- adapter
		<-ctx.Done()
		return context.Cause(ctx)
	}}))
	adapter := <-adapters
	require.NotNil(t, adapter.fills, "an engine with the directory fills it")

	g := &fileGetter{gate: make(chan struct{})}
	adapter.FillVolumes([]protocol.VolumeCopy{c}, g.get)
	step := make(chan stepResult, 1)
	go func() {
		pin, err := store.Acquire(t.Context(), volumeIdentity(name), true, nil)
		step <- stepResult{pin, err}
	}()
	select {
	case <-step:
		t.Fatal("a step mounted the volume while it was being filled")
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, srv.stopRemoteCacheIntegration(boundedContext(t)))
	r := <-step
	require.NoError(t, r.err)
	defer r.pin.Release()
	require.True(t, r.pin.Created(), "the fill ended without the volume, and the step made it")
}

// The engine's stop cancels the fills before it waits for the exports: a fill
// does not compete with them for the disk, and has the whole of the stop's time
// to end in.
func TestRemoteCacheStopCancelsTheFillsBeforeTheExportsEnd(t *testing.T) {
	t.Parallel()
	name := protocol.VolumeName{Key: "go-build", Platform: "linux/amd64"}
	c, _ := savedCopy(t, name)
	store, err := cachevolumedir.Open(t.TempDir(), cachevolumedir.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	shutdownCtx, shutdown := context.WithCancelCause(t.Context())
	defer shutdown(nil)
	srv := &Server{engineCache: newGCTestCache(t), shutdownCtx: shutdownCtx, cacheVolumeDir: store,
		defaultPlatform: ocispecs.Platform{OS: "linux", Architecture: "amd64"}}
	release, started := make(chan struct{}), make(chan struct{})
	adapters := make(chan *RemoteCacheAdapter, 1)
	require.NoError(t, srv.startRemoteCacheIntegration(&RemoteCacheIntegrationConfig{Run: func(ctx context.Context, a *RemoteCacheAdapter) error {
		adapters <- a
		_ = a.Export(ctx, protocol.Export{Roots: []uint64{goneNumber}}, nil, func(ctx context.Context, _ remotecache.Export) error {
			close(started)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		})
		<-ctx.Done()
		return nil
	}}))
	adapter := <-adapters
	within(t, started)
	g := &fileGetter{gate: make(chan struct{})}
	adapter.FillVolumes([]protocol.VolumeCopy{c}, g.get)

	// The stop has no deadline, so it waits for the export as long as it lasts.
	stopped := make(chan error, 1)
	go func() { stopped <- srv.stopRemoteCacheIntegration(t.Context()) }()
	require.NoError(t, adapter.fills.wait(shortContext(t, 5*time.Second)), "the fill ends while the export is in progress")
	select {
	case err := <-stopped:
		t.Fatalf("the stop ended with its export in progress: %v", err)
	default:
	}

	close(release)
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the stop did not end once its export did")
	}
	require.NoError(t, store.Close(), "nothing is reserved")
}

func shortContext(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestAdapterFillsCacheVolumesOnlyWithTheDirectory(t *testing.T) {
	t.Parallel()
	a := &RemoteCacheAdapter{}
	name := protocol.VolumeName{Key: "k", Platform: "linux/amd64"}
	c, _ := savedCopy(t, name)
	a.FillVolumes([]protocol.VolumeCopy{c}, (&fileGetter{}).get)

	e := newFillerEnv(t)
	a.fills = e.filler
	g := &fileGetter{}
	a.FillVolumes([]protocol.VolumeCopy{c}, g.get)
	require.NoError(t, e.filler.wait(e.ctx))
	require.Equal(t, 1, g.readsOf(c.Objects[0].Address.URL))

	a.stopped.Store(true)
	other := protocol.VolumeName{Key: "other", Platform: "linux/amd64"}
	c, _ = savedCopy(t, other)
	a.FillVolumes([]protocol.VolumeCopy{c}, g.get)
	require.NoError(t, e.filler.wait(e.ctx))
	require.Zero(t, g.readsOf(c.Objects[0].Address.URL), "a stopped adapter fills nothing")
}
