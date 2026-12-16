package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	stdslog "log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/cachevolumedir"
	"github.com/dagger/dagger/engine/remotecache"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/volumecopy"
)

type saverEnv struct {
	store   *cachevolumedir.Store
	adapter *RemoteCacheAdapter
	saver   *volumeSaver
	ctx     context.Context
	cancel  context.CancelFunc
}

func newSaverEnv(t *testing.T) *saverEnv {
	t.Helper()
	store, err := cachevolumedir.Open(t.TempDir(), cachevolumedir.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	adapter := &RemoteCacheAdapter{saves: make(chan *remotecache.VolumeSave)}
	adapter.saver = newVolumeSaver(ctx, store, "linux/amd64", adapter)
	return &saverEnv{store: store, adapter: adapter, saver: adapter.saver, ctx: ctx, cancel: cancel}
}

// mount makes the volume what files say, as a step of the session does.
func (e *saverEnv) mount(t *testing.T, session string, ident cachevolumedir.Identity, files map[string]string) {
	t.Helper()
	pin, err := e.store.Acquire(t.Context(), ident, true, nil)
	require.NoError(t, err)
	defer pin.Release()
	for name, data := range files {
		require.NoError(t, os.WriteFile(filepath.Join(pin.Path(), name), []byte(data), 0o644))
	}
	e.store.NoteUse(session, ident, true, false)
}

// take is what the service's connection does: it takes the next copy.
func (e *saverEnv) take(t *testing.T) *remotecache.VolumeSave {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	save, err := e.adapter.TakeVolumeSave(ctx)
	require.NoError(t, err)
	return save
}

// none checks that no copy is handed over for a while.
func (e *saverEnv) none(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	save, err := e.adapter.TakeVolumeSave(ctx)
	require.Nil(t, save)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// idle waits until no save is in progress.
func (e *saverEnv) idle(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, e.adapter.exports.wait(ctx))
}

func (e *saverEnv) state(t *testing.T, ident cachevolumedir.Identity) *volumecopy.State {
	t.Helper()
	data, err := e.store.ReadState(ident)
	require.NoError(t, err)
	state, err := volumecopy.ParseState(data)
	require.NoError(t, err)
	return state
}

func manyFiles(prefix string, n int) map[string]string {
	files := map[string]string{}
	for i := range n {
		files[fmt.Sprintf("file%02d", i)] = fmt.Sprintf("%s %d %s", prefix, i, string(make([]byte, 10000)))
	}
	return files
}

// A session that ends saves the volumes it mounted for writing, with its claim:
// the service gets a copy of the volume under its name, with the objects the
// save wrote as files. The save is counted as work in progress from the
// moment the session ends until the service has the copy, and the state the
// next save builds on is kept after that.
func TestVolumeSaverSavesTheVolumesASessionMounted(t *testing.T) {
	t.Parallel()
	e := newSaverEnv(t)
	ident := cachevolumedir.Identity{Namespace: "ns", Key: "go-build", Sharing: "SHARED"}
	e.mount(t, "s1", ident, manyFiles("a", 10))
	// A volume that is only read, and one a service mounted for writing, are
	// not saved.
	e.store.NoteUse("s1", cachevolumedir.Identity{Key: "read-only"}, false, false)
	serviceVolume := cachevolumedir.Identity{Key: "database"}
	e.mount(t, "s1", serviceVolume, map[string]string{"f": "x"})
	e.store.NoteUse("s2", serviceVolume, true, true)

	e.saver.sessionEnded("s1", "claim-1")
	require.Equal(t, 1, e.adapter.exports.count(), "counted before sessionEnded returns")

	save := e.take(t)
	e.none(t)
	require.Equal(t, protocol.VolumeName{Namespace: "ns", Key: "go-build", Sharing: "SHARED", Platform: "linux/amd64"}, save.Copy.Volume)
	require.Equal(t, []string{"claim-1"}, save.Claims)
	require.NotEmpty(t, save.Copy.Objects)
	require.Len(t, save.Files, len(save.Copy.Objects), "the first copy is all new")
	for _, o := range save.Copy.Objects {
		require.Nil(t, o.Address)
		info, err := os.Stat(save.Files[o.Digest])
		require.NoError(t, err)
		require.Equal(t, o.Size, info.Size())
	}
	_, err := e.store.ReadState(ident)
	require.ErrorIs(t, err, os.ErrNotExist, "nothing is built on a copy the service does not have yet")

	require.Equal(t, 1, e.adapter.exports.count(), "the save is work in progress until it ends")
	save.Done(nil)
	e.idle(t)
	require.Equal(t, save.Copy.Objects[0].Digest, e.state(t, ident).ManifestDigest)
	scratch, err := os.ReadDir(filepath.Join(e.store.Dir(), "v1", "tmp"))
	require.NoError(t, err)
	require.Empty(t, scratch, "what the save wrote is deleted once it has ended")
}

// A copy of a volume that is marked mergeable is named so, and the name makes
// the same volume when it comes back: a marked volume and an unmarked one with
// the same key are two names.
func TestVolumeSaverNamesAMergeableVolumeSo(t *testing.T) {
	t.Parallel()
	e := newSaverEnv(t)
	marked := cachevolumedir.Identity{Namespace: "ns", Key: "downloads", Sharing: "SHARED", Mergeable: true}
	unmarked := marked
	unmarked.Mergeable = false
	e.mount(t, "s1", marked, map[string]string{"a": "1"})
	e.mount(t, "s1", unmarked, map[string]string{"b": "2"})
	e.saver.sessionEnded("s1", "claim-1")

	names := map[bool]protocol.VolumeName{}
	for range 2 {
		save := e.take(t)
		names[save.Copy.Volume.Mergeable] = save.Copy.Volume
		save.Done(nil)
	}
	e.idle(t)
	require.Len(t, names, 2, "one save for each of the two volumes")
	require.Equal(t, marked, volumeIdentity(names[true]))
	require.Equal(t, unmarked, volumeIdentity(names[false]))
}

// A save requires a writable mount and a new or pending claim.
func TestVolumeSaverSavesNothingForASessionWithoutAClaimOrVolumes(t *testing.T) {
	t.Parallel()
	e := newSaverEnv(t)
	ident := cachevolumedir.Identity{Key: "go-build"}
	e.mount(t, "no claim", ident, manyFiles("a", 3))
	e.saver.sessionEnded("no claim", "")
	e.saver.sessionEnded("no volumes", "claim")
	e.none(t)
	require.Zero(t, e.adapter.exports.count())
	require.Empty(t, e.store.TakeUsed("no claim"), "the directory forgot what the session used")
}

// A save builds on the state the one before it left: it writes only what
// changed.
func TestVolumeSaverBuildsOnThePreviousCopy(t *testing.T) {
	t.Parallel()
	e := newSaverEnv(t)
	ident := cachevolumedir.Identity{Key: "go-build"}
	e.mount(t, "s1", ident, manyFiles("a", 10))
	e.saver.sessionEnded("s1", "claim-1")
	first := e.take(t)
	first.Done(nil)
	e.idle(t)

	e.mount(t, "s2", ident, map[string]string{"file03": "changed " + string(make([]byte, 10000))})
	e.saver.sessionEnded("s2", "claim-2")
	second := e.take(t)
	require.Equal(t, []string{"claim-2"}, second.Claims, "the claim the service has is not sent again")
	require.Less(t, len(second.Files), len(second.Copy.Objects), "the copy keeps objects of the one before it")
	require.Len(t, second.Files, 2, "a manifest and the changed file")
	require.Contains(t, second.Files, second.Copy.Objects[0].Digest)
	for dgst := range second.Files {
		require.NotContains(t, first.Files, dgst)
	}
	second.Done(nil)
	e.idle(t)
	require.Equal(t, second.Copy.Objects[0].Digest, e.state(t, ident).ManifestDigest)

	// Nothing changed: the copy is the same, and the service is told of it all
	// the same, for the claim.
	e.mount(t, "s3", ident, nil)
	e.saver.sessionEnded("s3", "claim-3")
	third := e.take(t)
	require.Empty(t, third.Files)
	require.Equal(t, second.Copy.Objects, third.Copy.Objects)
	third.Done(nil)
	e.idle(t)
}

// A volume that a step has mounted for writing is not read: the session that
// ends last saves it, with the claims of those that ended before.
func TestVolumeSaverLeavesABusyVolumeToTheLastSession(t *testing.T) {
	t.Parallel()
	e := newSaverEnv(t)
	ident := cachevolumedir.Identity{Key: "go-build"}
	e.mount(t, "s1", ident, manyFiles("a", 3))
	e.mount(t, "s2", ident, nil)
	step, err := e.store.Acquire(t.Context(), ident, true, nil)
	require.NoError(t, err)

	e.saver.sessionEnded("s1", "claim-1")
	e.none(t)
	e.idle(t)

	step.Release()
	e.saver.sessionEnded("s2", "claim-2")
	save := e.take(t)
	require.Equal(t, []string{"claim-1", "claim-2"}, save.Claims)
	save.Done(nil)
	e.idle(t)
}

func TestVolumeSaverRetriesWhenTheLastSessionHasNoClaim(t *testing.T) {
	t.Parallel()
	e := newSaverEnv(t)
	ident := cachevolumedir.Identity{Key: "go-build"}
	e.mount(t, "claimed", ident, manyFiles("a", 3))
	step, err := e.store.Acquire(t.Context(), ident, true, nil)
	require.NoError(t, err)
	defer step.Release()
	e.store.NoteUse("unclaimed", ident, true, false)

	e.saver.sessionEnded("claimed", "claim-1")
	e.idle(t)

	step.Release()
	e.saver.sessionEnded("unclaimed", "")
	require.Equal(t, 1, e.adapter.exports.count(), "the save is pending when the last session ends")
	save := e.take(t)
	save.Done(nil)
	e.idle(t)
	require.Equal(t, []string{"claim-1"}, save.Claims)
}

// A save that does not end well keeps nothing: the state stays as it was, and
// the claims go with the next save.
func TestVolumeSaverKeepsNothingOfASaveThatFailed(t *testing.T) {
	t.Parallel()
	for name, failure := range map[string]error{
		"declined": &remotecache.VolumeDeclined{Reason: "no such claim"},
		"failed":   errors.New("the store refused"),
	} {
		t.Run(name, func(t *testing.T) {
			e := newSaverEnv(t)
			ident := cachevolumedir.Identity{Key: "go-build"}
			e.mount(t, "s1", ident, manyFiles("a", 3))
			e.saver.sessionEnded("s1", "claim-1")
			e.take(t).Done(failure)
			e.idle(t)
			_, err := e.store.ReadState(ident)
			require.ErrorIs(t, err, os.ErrNotExist)

			e.mount(t, "s2", ident, nil)
			e.saver.sessionEnded("s2", "claim-2")
			save := e.take(t)
			require.Equal(t, []string{"claim-1", "claim-2"}, save.Claims)
			require.Len(t, save.Files, len(save.Copy.Objects), "the first copy never was the service's")
			save.Done(nil)
			e.idle(t)
		})
	}
}

// When the service lacks an object of an earlier copy, the state is forgotten,
// so that the next save is of the whole volume.
func TestVolumeSaverForgetsAStateTheServiceCannotBuildOn(t *testing.T) {
	t.Parallel()
	e := newSaverEnv(t)
	ident := cachevolumedir.Identity{Key: "go-build"}
	e.mount(t, "s1", ident, manyFiles("a", 10))
	e.saver.sessionEnded("s1", "claim-1")
	first := e.take(t)
	first.Done(nil)
	e.idle(t)
	e.state(t, ident)

	e.mount(t, "s2", ident, map[string]string{"file01": "changed"})
	e.saver.sessionEnded("s2", "claim-2")
	e.take(t).Done(fmt.Errorf("save: %w", remotecache.ErrVolumeObjectGone))
	e.idle(t)
	_, err := e.store.ReadState(ident)
	require.ErrorIs(t, err, os.ErrNotExist)

	e.mount(t, "s3", ident, nil)
	e.saver.sessionEnded("s3", "claim-3")
	third := e.take(t)
	require.Len(t, third.Files, len(third.Copy.Objects))
	third.Done(nil)
	e.idle(t)
}

// Sessions that end while an earlier save of the volume waits for its turn
// are sent together, by whichever save comes first, and the other has nothing
// to send. A save sends only the claims of the sessions it counted: one that
// ends while a save is in progress is saved after it, even under the same
// claim.
func TestVolumeSaverSendsEachSessionsClaimOnce(t *testing.T) {
	t.Parallel()
	e := newSaverEnv(t)
	ident := cachevolumedir.Identity{Key: "go-build"}
	e.mount(t, "s1", ident, manyFiles("a", 10))
	e.mount(t, "s2", ident, nil)

	// Both saves wait for the volume's turn, which a save in progress holds.
	turn := e.saver.turn(ident.ID())
	turn <- struct{}{}
	e.saver.sessionEnded("s1", "claim-1")
	e.saver.sessionEnded("s2", "claim-2")
	require.Equal(t, 2, e.adapter.exports.count())
	<-turn

	first := e.take(t)
	require.Equal(t, []string{"claim-1", "claim-2"}, first.Claims)
	e.none(t)
	first.Done(nil)
	e.idle(t)
	e.none(t)

	// A session of a claim the save sent ends while the next is in progress.
	e.mount(t, "s3", ident, map[string]string{"file03": "changed " + string(make([]byte, 10000))})
	e.saver.sessionEnded("s3", "claim-1")
	second := e.take(t)
	require.Equal(t, []string{"claim-1"}, second.Claims)
	e.mount(t, "s4", ident, map[string]string{"file04": "changed again " + string(make([]byte, 10000))})
	e.saver.sessionEnded("s4", "claim-1")
	e.none(t)
	second.Done(nil)
	third := e.take(t)
	require.Equal(t, []string{"claim-1"}, third.Claims, "the session that ended during the second save was not in it")
	require.Len(t, third.Files, 2, "and it builds on the second: a manifest and the file that changed")
	third.Done(nil)
	e.idle(t)
	e.none(t)
}

// With no connection to take a copy, the save ends when the engine gives up its
// remote-cache work, and leaves no state.
func TestVolumeSaverEndsWhenTheEngineGivesUp(t *testing.T) {
	t.Parallel()
	e := newSaverEnv(t)
	ident := cachevolumedir.Identity{Key: "go-build"}
	e.mount(t, "s1", ident, manyFiles("a", 3))
	e.saver.sessionEnded("s1", "claim-1")
	require.Equal(t, 1, e.adapter.exports.count())
	e.adapter.paused.pause()
	e.idle(t)
	_, err := e.store.ReadState(ident)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Until a session starts, no save begins.
	e.mount(t, "s2", ident, nil)
	e.saver.sessionEnded("s2", "claim-2")
	require.Zero(t, e.adapter.exports.count())
	e.none(t)

	// And a stopped adapter begins none.
	e.adapter.paused.resume()
	e.adapter.stopped.Store(true)
	e.mount(t, "s3", ident, nil)
	e.saver.sessionEnded("s3", "claim-3")
	require.Zero(t, e.adapter.exports.count())
}

// The engine's stop waits for the saves in progress, and refuses later ones.
func TestVolumeSaverIsCountedWithTheExportsTheStopDrains(t *testing.T) {
	t.Parallel()
	e := newSaverEnv(t)
	ident := cachevolumedir.Identity{Key: "go-build"}
	e.mount(t, "s1", ident, manyFiles("a", 3))
	e.saver.sessionEnded("s1", "claim-1")
	save := e.take(t)

	// What the stop's drain does with the exports in progress.
	drained := make(chan error, 1)
	go func() { drained <- e.adapter.exports.closeWhenIdle(t.Context()) }()
	select {
	case <-drained:
		t.Fatal("the stop did not wait for the save")
	case <-time.After(100 * time.Millisecond):
	}
	save.Done(nil)
	require.NoError(t, <-drained)

	e.mount(t, "s2", ident, nil)
	e.saver.sessionEnded("s2", "claim-2")
	require.Zero(t, e.adapter.exports.count(), "after the drain no save begins")
}

// logCapture keeps what the engine logs, as JSON lines.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// find returns the records with the message, for the volume with the key.
func (c *logCapture) find(t *testing.T, msg, key string) []map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	var found []map[string]any
	for _, line := range strings.Split(c.buf.String(), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		if rec["msg"] == msg && rec["key"] == key {
			found = append(found, rec)
		}
	}
	return found
}

// records returns the records with the message, whichever volume they are for.
func (c *logCapture) records(t *testing.T, msg string) []map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	var found []map[string]any
	for _, line := range strings.Split(c.buf.String(), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		if rec["msg"] == msg {
			found = append(found, rec)
		}
	}
	return found
}

// hookHandler tells hook each message before it logs it.
type hookHandler struct {
	stdslog.Handler
	hook func(msg string)
}

func (h hookHandler) Handle(ctx context.Context, r stdslog.Record) error {
	if h.hook != nil {
		h.hook(r.Message)
	}
	return h.Handler.Handle(ctx, r)
}

func (h hookHandler) WithAttrs(attrs []stdslog.Attr) stdslog.Handler {
	return hookHandler{h.Handler.WithAttrs(attrs), h.hook}
}

func (h hookHandler) WithGroup(name string) stdslog.Handler {
	return hookHandler{h.Handler.WithGroup(name), h.hook}
}

// captureLogs makes the engine's default logger keep what it logs, until the
// test ends. It sets the default, which also sends the standard log's output to
// the capture, so a test that uses it does not run in parallel with the others,
// and the standard log's writer and flags are put back when the test ends.
func captureLogs(t *testing.T, hook func(msg string)) *logCapture {
	t.Helper()
	prev := slog.Default()
	prevWriter, prevFlags := log.Writer(), log.Flags()
	c := &logCapture{}
	slog.SetDefault(slog.New(hookHandler{stdslog.NewJSONHandler(c, &stdslog.HandlerOptions{Level: stdslog.LevelDebug}), hook}))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		// Restoring the built-in default does not restore these.
		log.SetOutput(prevWriter)
		log.SetFlags(prevFlags)
	})
	return c
}

// A test that has captured the logs leaves the standard log as it found it.
func TestCaptureLogsRestoresTheStandardLog(t *testing.T) {
	writer, flags := log.Writer(), log.Flags()
	t.Run("capture", func(t *testing.T) {
		logs := captureLogs(t, nil)
		log.Print("while capturing")
		require.Contains(t, logs.buf.String(), "while capturing", "the standard log goes to the capture")
	})
	require.Equal(t, writer, log.Writer())
	require.Equal(t, flags, log.Flags())
}

const (
	copyBeginsMsg = "making a copy of a cache volume for the remote cache"
	copyMadeMsg   = "made a copy of a cache volume for the remote cache"
	copyFailedMsg = "making a copy of a cache volume failed"
)

// Each save logs, once, when its copy begins: whether there is a state to build
// on, and with how many workers, reads at once and pack buffers. The line that
// ends the copy says whether it was of the whole volume.
func TestVolumeSaverLogsWhenACopyBegins(t *testing.T) {
	logs := captureLogs(t, nil)
	e := newSaverEnv(t)
	ident := cachevolumedir.Identity{Key: "go-mod"}

	e.mount(t, "s1", ident, manyFiles("a", 3))
	e.saver.sessionEnded("s1", "claim-1")
	e.take(t).Done(nil)
	e.idle(t)
	e.mount(t, "s2", ident, map[string]string{"new": "file"})
	e.saver.sessionEnded("s2", "claim-2")
	e.take(t).Done(nil)
	e.idle(t)

	begins := logs.find(t, copyBeginsMsg, "go-mod")
	require.Len(t, begins, 2, "one line for each save")
	require.Equal(t, false, begins[0]["hasState"], "nothing to build on")
	require.Equal(t, true, begins[1]["hasState"], "the first copy is what the second builds on")
	for _, rec := range begins {
		require.Equal(t, float64(max(2, runtime.NumCPU())), rec["workers"], "one volume has the engine's processors to itself")
		require.Equal(t, float64(saveReadsBudget), rec["reads"], "one volume has the engine's budget of reads to itself")
		require.Equal(t, float64(max(2*max(2, runtime.NumCPU()), volumecopy.DefaultWindow)), rec["window"], "one volume has the window a save has by default")
	}
	made := logs.find(t, copyMadeMsg, "go-mod")
	require.Len(t, made, 2)
	require.Equal(t, true, made[0]["whole"])
	require.Equal(t, false, made[1]["whole"])
}

// The saves that start together share the engine's reads and its pack buffers:
// each has its share of the budgets, and never fewer reads than the fewest, nor
// fewer buffers than two for each worker, so that many volumes do not each get
// one read at a time, and no worker waits for a pack to be read.
func TestVolumeSaverDividesItsReadsAndBuffersAmongTheSavesThatStartTogether(t *testing.T) {
	logs := captureLogs(t, nil)
	e := newSaverEnv(t)
	for _, c := range []struct {
		volumes int
		// What the budgets give each save, before the least a save has.
		reads, buffers int
	}{
		{1, saveReadsBudget, volumecopy.DefaultWindow},
		{4, saveReadsBudget / 4, savePackBuffersBudget / 4},
		{saveReadsBudget/minSaveReads + 4, minSaveReads, savePackBuffersBudget / (saveReadsBudget/minSaveReads + 4)},
	} {
		workers := max(2, runtime.NumCPU()/c.volumes)
		window := max(2*workers, c.buffers)
		require.GreaterOrEqual(t, c.reads, minSaveReads)
		session := fmt.Sprintf("session of %d", c.volumes)
		keys := make([]string, c.volumes)
		for i := range keys {
			keys[i] = fmt.Sprintf("volume %d of %d", i, c.volumes)
			e.mount(t, session, cachevolumedir.Identity{Key: keys[i]}, map[string]string{"file": "contents"})
		}
		e.saver.sessionEnded(session, "claim")
		for range keys {
			e.take(t).Done(nil)
		}
		e.idle(t)
		for _, key := range keys {
			begins := logs.find(t, copyBeginsMsg, key)
			require.Len(t, begins, 1, key)
			require.Equal(t, float64(workers), begins[0]["workers"], "workers of %d volumes saved at once", c.volumes)
			require.Equal(t, float64(c.reads), begins[0]["reads"], "reads of %d volumes saved at once", c.volumes)
			require.Equal(t, float64(window), begins[0]["window"], "buffers of %d volumes saved at once", c.volumes)
			require.GreaterOrEqual(t, begins[0]["window"], float64(2*workers), "every worker is a pack ahead")
		}
	}

	// A few volumes each have the window that was measured, many have the least.
	require.Equal(t, volumecopy.DefaultWindow, savePackBuffersBudget/3)
	require.Less(t, savePackBuffersBudget/16, 4, "16 volumes get fewer buffers than two for each of two workers")
}

// A copy that ends in an error says in the same line how far it got.
func TestVolumeSaverSaysHowFarACopyGotWhenItFails(t *testing.T) {
	e := newSaverEnv(t)
	// The copy cannot write its packs once the directory for them is gone. The
	// hook runs in the save's goroutine, so it only counts what it removed.
	var removed atomic.Int64
	logs := captureLogs(t, func(msg string) {
		if msg == copyBeginsMsg {
			scratch, _ := filepath.Glob(filepath.Join(e.store.Dir(), "v1", "tmp", "save-*"))
			for _, dir := range scratch {
				if os.RemoveAll(dir) == nil {
					removed.Add(1)
				}
			}
		}
	})
	ident := cachevolumedir.Identity{Key: "go-build"}
	e.mount(t, "s1", ident, manyFiles("a", 3))
	e.saver.sessionEnded("s1", "claim-1")
	e.idle(t)
	e.none(t)

	require.EqualValues(t, 1, removed.Load(), "the save's directory was there when its copy began")
	require.Len(t, logs.find(t, copyBeginsMsg, "go-build"), 1)
	failed := logs.find(t, copyFailedMsg, "go-build")
	require.Len(t, failed, 1, "one line for the save")
	require.Contains(t, failed[0]["error"], "no such file")
	require.Equal(t, true, failed[0]["whole"], "the scan ended, and there was no state")
	require.Greater(t, failed[0]["entries"], float64(3), "the root and the files were scanned")
	require.Equal(t, float64(0), failed[0]["hashedBytes"], "the files are too small to be hashed")
	require.Greater(t, failed[0]["packedRawBytes"], float64(0))
	require.Greater(t, failed[0]["packedBytes"], float64(0))
	require.Contains(t, failed[0], "seconds")
	require.Empty(t, logs.find(t, copyMadeMsg, "go-build"))
}

// A copy that fails in its scan has not chosen what to build on, so its line
// does not say whether the copy is of the whole volume.
func TestVolumeSaverDoesNotSayWhetherACopyThatFailedItsScanIsWhole(t *testing.T) {
	e := newSaverEnv(t)
	var removed atomic.Int64
	logs := captureLogs(t, func(msg string) {
		if msg == copyBeginsMsg {
			volumes, _ := filepath.Glob(filepath.Join(e.store.Dir(), "v1", "volumes", "*", "fs"))
			for _, dir := range volumes {
				if os.RemoveAll(dir) == nil {
					removed.Add(1)
				}
			}
		}
	})
	e.mount(t, "s1", cachevolumedir.Identity{Key: "go-build"}, manyFiles("a", 3))
	e.saver.sessionEnded("s1", "claim-1")
	e.idle(t)
	e.none(t)

	require.EqualValues(t, 1, removed.Load(), "the volume was there when its copy began")
	failed := logs.find(t, copyFailedMsg, "go-build")
	require.Len(t, failed, 1)
	require.Equal(t, float64(0), failed[0]["entries"])
	require.NotContains(t, failed[0], "whole")
}
