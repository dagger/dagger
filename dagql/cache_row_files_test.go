package dagql

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/remotecache/protocoltest"
	"github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
)

// rowOf is the row of res, an entry of the cache that sent bundle.
func rowOf(t *testing.T, bundle ValueBundle, res AnyResult) *TransferredValue {
	t.Helper()
	i := slices.IndexFunc(bundle.Rows, func(row TransferredValue) bool { return row.Number == rowNumber(res) })
	require.GreaterOrEqual(t, i, 0, "the bundle carries no entry %d", rowNumber(res))
	return &bundle.Rows[i]
}

// imageTestBundle is bundle with res's row as an engine image carries it: its
// record holds no snapshot, and the image offers the part.
func imageTestBundle(t *testing.T, bundle ValueBundle, res AnyResult) ValueBundle {
	t.Helper()
	out := landingTestFromCloud(t, bundle, res, false)
	offer := WirePartOffer(imageTestLayerOffer(ImageBlobAddress))
	out.Outputs = append(slices.Clone(out.Outputs), TransferredOutput{Ordinal: rowOf(t, out, res).Ordinal, Address: offer.Address, State: "completed", Value: &offer.Value, Chain: &offer.Chain, Owner: &offer.Owner})
	return out
}

// imageTestMerge merges an image's bundle into w, and returns the entry that res,
// of the image's builder, landed on.
func imageTestMerge(t *testing.T, w *adoptTest, image ValueBundle, res AnyResult) sharedResultID {
	t.Helper()
	reply, err := w.c.MergeValues(w.ctx, ImageCacheID, image)
	require.NoError(t, err)
	for _, value := range reply.Values {
		if transferSenders(image)[uint64(value.Ordinal)] == rowNumber(res) {
			return sharedResultID(value.Number)
		}
	}
	require.Fail(t, "the image's merge didn't land the entry")
	return 0
}

// The files of an engine image's run stay in the image, and no store has them. So
// the run's name goes with a mark that says so, from the image's merge on: over a
// restart, in what an engine sends of the entry or of one that took the run, and
// from what an engine gets. An engine of the image that gets the run lands it on
// the image's own entry.
func TestAnImagesRunGoesWithItsMark(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "d.db")
	builder, d, e, f := landingTestEngine(t, "builder"), newAdoptTest(t, path), landingTestEngine(t, "e"), landingTestEngine(t, "f")
	builder.steps.name = "builder"
	xb := unboundTestStep(builder)
	builder.evaluate(xb)
	run := landingTestRunOf(builder, xb)
	image := imageTestBundle(t, exportTestBundle(t, builder.ctx, builder.c, xb), xb)
	require.False(t, rowOf(t, image, xb).RunOfImage)

	onD := imageTestMerge(t, d, image, xb)
	entry := landingTestEntry(t, d.c, onD)
	require.Equal(t, entryRan, entry.state)
	require.Equal(t, &run, entry.run)
	xd := unboundTestStep(d)
	require.Equal(t, onD, d.id(xd), "the image's entry answers the step")
	requireMarked := func(sent ValueBundle, res AnyResult) {
		t.Helper()
		row := rowOf(t, sent, res)
		require.Equal(t, &run, row.Run)
		require.True(t, row.RunOfImage)
	}
	requireMarked(uploadTestBundle(t, d.ctx, d.c, xd), xd)

	require.NoError(t, d.c.Close(d.ctx))
	d = newAdoptTest(t, path)
	require.Empty(t, d.c.PersistenceResetReason())
	xd = unboundTestStep(d)
	require.Zero(t, d.calls.Load(), "the image's entry answers the step")
	sent := exportTestBundle(t, d.ctx, d.c, xd)
	requireMarked(sent, xd)

	// e is of the image too.
	onE := imageTestMerge(t, e, image, xb)
	entries := len(e.c.resultsByID)
	require.Equal(t, onE, landingTestMerge(t, e.ctx, e.c, sent)[d.id(xd)], "the record lands on the image's own entry")
	require.Len(t, e.c.resultsByID, entries, "no second entry")

	// f takes the run. This one isn't of the image, so it is offered the file.
	xf := unboundTestStep(f)
	landed := landingTestMerge(t, f.ctx, f.c, landingTestFromCloud(t, sent, xd, true))
	require.NotEqual(t, f.id(xf), landed[d.id(xd)])
	require.Equal(t, entryAdopted, landingTestEntry(t, f.c, f.id(xf)).state)
	requireMarked(exportTestBundle(t, f.ctx, f.c, xf), xf)

	// The step of f's own is no image's.
	own := f.sel(f.sel(nil, "x"), "lazy")
	f.evaluate(own)
	row := rowOf(t, exportTestBundle(t, f.ctx, f.c, own), own)
	require.NotNil(t, row.Run)
	require.False(t, row.RunOfImage)
}

// A record that lands without every file of the run it names answers no call,
// and nor does what was computed over it: a session that took what was read out
// of the run would hold a second one as soon as it needed a file of the first.
// An image's entry has the files at hand, whether the image is merged before
// the record or after it.
func TestAnImagesRunAnswersNoCallWithoutTheImage(t *testing.T) {
	t.Parallel()
	builder, d := landingTestEngine(t, "builder"), landingTestEngine(t, "d")
	builder.steps.name = "builder"
	xb := unboundTestStep(builder)
	builder.evaluate(xb)
	image := imageTestBundle(t, exportTestBundle(t, builder.ctx, builder.c, xb), xb)
	made := func(res AnyResult) String {
		t.Helper()
		value, ok := UnwrapAs[String](res)
		require.True(t, ok)
		return value
	}

	imageTestMerge(t, d, image, xb)
	manager, ok := d.c.snapshotManager.(*partTestManager)
	require.True(t, ok)
	d.c.snapshotManager = imageBlobs{manager}
	xd := unboundTestStep(d)
	md := d.sel(xd, "made")
	// A record is sent with its parts pending, as the core codecs have it.
	sent := protocoltest.Download(landingTestFromCloud(t, exportTestBundle(t, d.ctx, d.c, md), xd, false))
	require.Empty(t, sent.Outputs, "a store has no file of the image's run")
	// engineWith is an engine that merged the store's records, and the image
	// after them where asked to.
	engineWith := func(name string, imageAfter bool) *adoptTest {
		t.Helper()
		w := landingTestEngine(t, name)
		w.steps.name = name
		_, err := w.c.MergeValues(w.ctx, CloudCacheID, sent)
		require.NoError(t, err)
		if imageAfter {
			imageTestMerge(t, w, image, xb)
		}
		return w
	}

	// Without the image the calls miss: the step runs once, and what is read
	// out of it is read out of that run.
	f := engineWith("f", false)
	xf := unboundTestStep(f)
	require.EqualValues(t, 1, f.calls.Load(), "the step's call misses")
	require.EqualValues(t, "of-f-1", made(f.sel(xf, "made")))
	require.Equal(t, "f-1", f.evaluate(xf))
	require.EqualValues(t, 1, f.steps.runs.Load())
	require.False(t, f.c.sessionTainted("test-session"))

	// Nor does loading what was read out of it by ID get past the step.
	g := engineWith("g", false)
	id, err := md.RecipeID(d.ctx)
	require.NoError(t, err)
	loaded, err := g.srv.LoadType(g.ctx, id)
	require.NoError(t, err)
	require.EqualValues(t, "of-g-1", made(loaded))
	require.EqualValues(t, 1, g.steps.runs.Load())
	require.False(t, g.c.sessionTainted("test-session"))

	// Nor after a restart: what the entry lacks isn't saved, so neither is the
	// entry, nor what was read out of it.
	path := filepath.Join(t.TempDir(), "k.db")
	k := newAdoptTest(t, path)
	_, err = k.c.MergeValues(k.ctx, CloudCacheID, sent)
	require.NoError(t, err)
	require.NoError(t, k.c.Close(k.ctx))
	k = newAdoptTest(t, path)
	require.Empty(t, k.c.PersistenceResetReason())
	k.steps.name = "k"
	xk := unboundTestStep(k)
	require.EqualValues(t, 1, k.calls.Load(), "the step's call misses")
	require.EqualValues(t, "of-k-1", made(k.sel(xk, "made")))
	require.Equal(t, "k-1", k.evaluate(xk))
	require.EqualValues(t, 1, k.steps.runs.Load())

	// With the image merged, before the store's records or after them, the
	// same calls hit.
	before := landingTestEngine(t, "before")
	imageTestMerge(t, before, image, xb)
	_, err = before.c.MergeValues(before.ctx, CloudCacheID, sent)
	require.NoError(t, err)
	for _, w := range []*adoptTest{before, engineWith("after", true)} {
		require.Equal(t, made(md), made(w.sel(unboundTestStep(w), "made")))
		require.Zero(t, w.calls.Load(), "the step's call hits")
		require.Zero(t, w.steps.runs.Load())
	}
}

// A run's metadata is no file of it: a record that comes with the run's file and
// without its metadata answers its call, though it gives the run to no other
// entry.
func TestARunWithoutItsMetadataAnswersItsCall(t *testing.T) {
	t.Parallel()
	a, b := landingTestEngine(t, "a"), landingTestEngine(t, "b")
	a.extra = "metadata"
	xa := unboundTestStep(a)
	a.evaluate(xa)
	sent := landingTestFromCloud(t, exportTestBundle(t, a.ctx, a.c, xa), xa, true)
	require.Len(t, sent.Outputs, 1)
	landed := landingTestMerge(t, b.ctx, b.c, sent)[a.id(xa)]
	require.Equal(t, entryAdopted, landingTestEntry(t, b.c, landed).state)
	require.Equal(t, landed, b.id(unboundTestStep(b)))
	require.Zero(t, b.calls.Load())
}

// A save leaves out what awaits a run's files, and the next one takes it once
// they have been offered: what was read out of the run too, which nothing else
// changed.
func TestASaveTakesWhatAwaitedARunsFiles(t *testing.T) {
	t.Parallel()
	a := landingTestEngine(t, "a")
	xa := unboundTestStep(a)
	read := a.sel(xa, "made")
	path := filepath.Join(t.TempDir(), "b.db")
	b := newAdoptTest(t, path)
	landingTestMerge(t, b.ctx, b.c, landingTestFromCloud(t, exportTestBundle(t, a.ctx, a.c, read), xa, false))
	require.Len(t, b.c.awaitingFiles, 2)
	require.NoError(t, b.c.persistCurrentState(b.ctx))
	landingTestMerge(t, b.ctx, b.c, landingTestFromCloud(t, exportTestBundle(t, a.ctx, a.c, xa), xa, true))
	require.Empty(t, b.c.awaitingFiles)
	require.NoError(t, b.c.Close(b.ctx))

	b = newAdoptTest(t, path)
	require.Empty(t, b.c.PersistenceResetReason())
	b.sel(unboundTestStep(b), "made")
	require.Zero(t, b.calls.Load())
	require.Zero(t, b.steps.runs.Load())
}

// An entry whose value has the same content as a run that awaits its files
// answers the call in its place: it has the file, unlike the entries equal to one
// whose file no source supplies (lostClassesLocked).
func TestAnEntryOfEqualContentAnswersForARunThatAwaitsItsFiles(t *testing.T) {
	t.Parallel()
	a, b := landingTestEngine(t, "a"), landingTestEngine(t, "b")
	content := digest.FromString("what both runs made")
	ran := a.sel(a.sel(nil, "x"), "lazy")
	a.evaluate(ran)
	require.NoError(t, a.c.TeachContentDigest(a.ctx, ran, content))
	landed := landingTestMerge(t, b.ctx, b.c, landingTestFromCloud(t, exportTestBundle(t, a.ctx, a.c, ran), ran, false))
	require.Contains(t, b.c.awaitingFiles, landed[a.id(ran)])

	own := b.sel(b.sel(nil, "y"), "lazy")
	b.evaluate(own)
	require.NoError(t, b.c.TeachContentDigest(b.ctx, own, content))
	require.Equal(t, b.id(own), b.id(b.made(b.session("other"), "x")))
	require.EqualValues(t, 1, b.calls.Load())
}

// An image ships the records below its results without their files, such as the
// command a build ran. Such a record answers no call, so what needs a file of it
// takes it from a run of the engine's own, as on an engine whose image ships no
// such record, and taints no session. What the image made of it, and has the
// files of, is found all the same, by the identity it is declared under. So it is
// after a restart, which merges the image again: what was computed over the
// image's entries before it is still found too.
func TestAnImagesRecordWithoutItsFileAnswersNoCall(t *testing.T) {
	t.Parallel()
	builder := landingTestEngine(t, "builder")
	builder.steps.name = "builder"
	xb := unboundTestStep(builder)
	shipped := builder.sel(xb, "declared")
	builder.evaluate(shipped)
	image := imageTestBundle(t, landingTestFromCloud(t, exportTestBundle(t, builder.ctx, builder.c, shipped), xb, false), shipped)
	require.Len(t, image.Outputs, 1, "the image has the file of its result alone")

	path := filepath.Join(t.TempDir(), "d.db")
	for _, engine := range []string{"first", "restarted"} {
		d := newAdoptTest(t, path)
		require.Empty(t, d.c.PersistenceResetReason())
		d.steps.name = engine
		manager, ok := d.c.snapshotManager.(*partTestManager)
		require.True(t, ok)
		d.c.snapshotManager = imageBlobs{manager}
		onD := imageTestMerge(t, d, image, shipped)

		xd := unboundTestStep(d)
		found := d.sel(xd, "declared")
		require.Equal(t, onD, d.id(found), "%s: the image's result is found", engine)
		d.sel(found, "made")
		require.Zero(t, d.steps.runs.Load(), "%s: with its file, so the step doesn't run", engine)

		other := d.sel(xd, "proj")
		if engine == "first" {
			require.EqualValues(t, 1, d.calls.Load(), "the step's call misses the image's record")
			require.Equal(t, "of-first-1", d.evaluate(other))
			require.EqualValues(t, 1, d.steps.runs.Load())
		} else {
			require.Zero(t, d.calls.Load(), "the step's call hits the engine's own run")
			require.Equal(t, "of-first-1", d.evaluate(other))
			require.Zero(t, d.steps.runs.Load())
		}
		require.False(t, d.c.sessionTainted("test-session"), engine)
		require.NoError(t, d.c.Close(d.ctx))
	}
}

// A value that takes the place of an image's keeps the mark where it is of the
// same run, whatever the record says that brings it, and loses it where the
// step runs again. A record from the image's builder names the run by another
// pool once its engine is upgraded.
func TestAReplacedImagesRunKeepsItsMark(t *testing.T) {
	t.Parallel()
	for _, upgraded := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgraded=%t", upgraded), func(t *testing.T) {
			t.Parallel()
			builder, d := landingTestEngine(t, "builder"), landingTestEngine(t, "d")
			builder.steps.name = "builder"
			xb := unboundTestStep(builder)
			builder.evaluate(xb)
			image := imageTestBundle(t, exportTestBundle(t, builder.ctx, builder.c, xb), xb)
			manager, ok := d.c.snapshotManager.(*partTestManager)
			require.True(t, ok)
			d.c.snapshotManager = imageBlobs{manager}
			onD := imageTestMerge(t, d, image, xb)

			was := landingTestRunOf(builder, xb)
			if upgraded {
				builder.c.pool = "v99.0.0+r99"
			}
			run := landingTestRunOf(builder, xb)
			require.Equal(t, upgraded, was != run)
			landingTestExpire(d.c, onD)
			stored := landingTestFromCloud(t, exportTestBundle(t, builder.ctx, builder.c, xb), xb, true)
			require.False(t, rowOf(t, stored, xb).RunOfImage)
			require.Equal(t, onD, landingTestMerge(t, d.ctx, d.c, stored)[builder.id(xb)])
			requireRow := func(session string, run RunName, ofImage bool) {
				t.Helper()
				ctx := d.session(session)
				xd := d.made(ctx, "base")
				require.Equal(t, onD, d.id(xd))
				d.snapshotIn(ctx, xd)
				row := rowOf(t, uploadTestBundle(t, d.ctx, d.c, xd), xd)
				require.Equal(t, &run, row.Run)
				require.Equal(t, ofImage, row.RunOfImage)
				cacheTestReleaseSession(t, d.c, ctx)
				landingTestExpire(d.c, onD)
			}
			requireRow("first", run, true)
			requireRow("second", RunName{Cache: CacheID(d.c.ReportedIdentity().ID), Number: uint64(onD), Replacements: 2}, false)
		})
	}
}

// A run's file can come with no offer: the store lost it, so a set file's table
// lists it as gone and the restore takes the offer away, leaving the run's
// record (engine/remotecache, leaveGoneUnoffered). The run answers no call
// until an offer for the file comes.
func TestARunWithAFileGoneFromTheStoreAnswersNoCallUntilItIsOffered(t *testing.T) {
	t.Parallel()
	c := landingTestEngine(t, "c")
	c.steps.name = "c"
	xc := unboundTestStep(c)
	c.evaluate(xc)
	sent := protocoltest.Download(landingTestFromCloud(t, exportTestBundle(t, c.ctx, c.c, xc), xc, true))
	require.Len(t, sent.Outputs, 1)

	// gone is the bundle as the restore hands it to the merge.
	gone := sent
	gone.Outputs = slices.Clone(sent.Outputs)
	out := &gone.Outputs[0]
	out.State, out.Value, out.Chain, out.Owner = "pending", nil, nil, nil
	restored := func(name string) *adoptTest {
		t.Helper()
		w := landingTestEngine(t, name)
		w.steps.name = name
		reply, err := w.c.RestoreValues(w.ctx, gone, nil, "file")
		require.NoError(t, err)
		require.NoError(t, reply.Release(w.ctx))
		return w
	}

	h := restored("h")
	xh := unboundTestStep(h)
	require.EqualValues(t, 1, h.calls.Load(), "the step's call misses")
	require.Equal(t, "h-1", h.evaluate(xh))

	i := restored("i")
	_, err := i.c.MergeValues(i.ctx, CloudCacheID, sent)
	require.NoError(t, err)
	unboundTestStep(i)
	require.Zero(t, i.calls.Load(), "the step's call hits")

	// Nothing of it stays once it is collected.
	j := restored("j")
	j.sel(nil, "base")
	require.Len(t, j.c.awaitingFiles, 1)
	for id := range j.c.awaitingFiles {
		_, _, err := j.c.removePersistedEdge(j.ctx, id)
		require.NoError(t, err)
		require.False(t, j.cached(id))
	}
	require.Empty(t, j.c.awaitingFiles)
	require.Empty(t, j.c.lackingParts)
}

// noImageBlobs is a partTestManager in an engine whose image holds none of a
// chain's blobs.
type noImageBlobs struct{ *partTestManager }

func (noImageBlobs) ImportChain(_ context.Context, chain *snapshots.ExportChain) (snapshots.ImmutableRef, error) {
	return nil, &snapshots.ChainContentError{Layer: chain.Layers[0].Descriptor.Digest, Stage: "read", Err: errors.New("the image holds no such blob")}
}

// imageBlobs is a partTestManager in an engine whose image holds a chain's
// blobs.
type imageBlobs struct{ *partTestManager }

func (m imageBlobs) ImportChain(context.Context, *snapshots.ExportChain) (snapshots.ImmutableRef, error) {
	return &partTestRef{id: "image", manager: m.partTestManager}, nil
}

// An engine of the image can't take x's file from it, so it runs the step: a
// second run beside the image's, which never goes to a store as the image's.
func TestARunForALostImageFileIsNotTheImages(t *testing.T) {
	t.Parallel()
	builder, f := landingTestEngine(t, "builder"), landingTestEngine(t, "f")
	builder.steps.name, f.steps.name = "builder", "f"
	xb := unboundTestStep(builder)
	builder.evaluate(xb)
	imageTestMerge(t, f, imageTestBundle(t, exportTestBundle(t, builder.ctx, builder.c, xb), xb), xb)
	manager, ok := f.c.snapshotManager.(*partTestManager)
	require.True(t, ok)
	f.c.snapshotManager = noImageBlobs{manager}

	xf := unboundTestStep(f)
	require.Equal(t, entryRan, landingTestEntry(t, f.c, f.id(xf)).state, "the image's entry answers the step")
	require.Equal(t, "f-1", f.evaluate(xf), "the image holds no such file")
	require.True(t, testRowName(t, f.ctx, f.c, xf.cacheSharedResult()).Mixed)
	err := f.c.WithExportedValues(f.ctx, ValueSelection{Roots: []AnyResult{xf}}, config.RefConfig{}, func(context.Context, *ExportedValues) error { return nil })
	require.ErrorContains(t, err, "closed for a mixed run")
}
