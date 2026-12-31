package dagql

import (
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// Two engines run a step over equal inputs before either sends it, so each has
// a run of its own. Where the runs wrote the same, the cache makes them one
// value: the second engine finds what the first computed over its run. Where
// they wrote different bytes, it never does.
func TestRunsThatWroteTheSameAreEqual(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		// second is the layer of the second engine's run. The first engine's
		// is "written".
		second string
		equal  bool
	}{
		{name: "same bytes", second: "written", equal: true},
		{name: "other bytes", second: "written otherwise"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			files := &runsTestFiles{names: map[digest.Digest]string{}, lost: map[string]bool{}}
			store := newTestStore(t)
			first := newRunsTest(t, "first", files)
			firstStep, firstFile := runStepWriting(first, "written")
			firstCopy := first.selectIn(first.session("s"), firstStep, "copy")
			require.Equal(t, "copy of "+firstFile, first.file(first.session("s"), firstCopy))
			first.upload(store, firstStep, firstCopy)

			second := newRunsTest(t, "second", files)
			secondStep, secondFile := runStepWriting(second, test.second)
			require.NotEqual(t, firstFile, secondFile)
			second.upload(store, secondStep)

			// The second engine gets what the first computed, and asks for it
			// over its own run.
			second.merge(store, store.numberOf(first.c, firstCopy))
			ctx := second.session("s")
			copied := second.file(ctx, second.selectIn(ctx, secondStep, "copy"))
			if test.equal {
				require.Equal(t, "copy of "+firstFile, copied, "the runs wrote the same")
			} else {
				require.Equal(t, "copy of "+secondFile, copied, "the runs wrote other bytes")
			}

			// An engine that has neither run learns the same from the records.
			third := newRunsTest(t, "third", files)
			third.merge(store, store.numberOf(second.c, secondStep))
			ctx = third.session("s")
			step := third.selectIn(ctx, third.selectIn(ctx, nil, "source"), "step")
			require.Equal(t, secondFile, third.file(ctx, step))
			third.merge(store, store.numberOf(first.c, firstCopy))
			copied = third.file(ctx, third.selectIn(ctx, step, "copy"))
			if test.equal {
				require.Equal(t, "copy of "+firstFile, copied, "the runs wrote the same")
			} else {
				require.Equal(t, "copy of "+secondFile, copied, "the runs wrote other bytes")
			}
		})
	}
}

// Once two runs that wrote the same are one value, a file of either stands for
// the other's: a result that holds one run is served what was computed over the
// other, and takes the other's file where it lost its own, as one and the same.
// Runs that wrote other bytes share only their call, so a file that one takes
// from the other marks the result and the session (cache_mixed_run.go).
func TestAFileLostAfterTwoRunsJoined(t *testing.T) {
	t.Parallel()
	const (
		firstRun  = "the first run"
		secondRun = "the second run"
		newRun    = "a new run"
	)
	for _, test := range []struct {
		name   string
		second string
		// lost names the runs whose files are lost.
		lost []string
		// step and copied say whose files the session gets for the step, and
		// for the copy of it.
		step, copied string
		// recopied says that the engine computes the copy itself, since no
		// copy of the run that the session holds is the same as its own.
		recopied, mixed bool
	}{
		{name: "nothing is lost", second: "written", step: secondRun, copied: firstRun},
		{name: "the held run's file is lost", second: "written", lost: []string{secondRun}, step: firstRun, copied: firstRun},
		{name: "both runs' files are lost", second: "written", lost: []string{firstRun, secondRun}, step: newRun, copied: firstRun, mixed: true},
		{name: "the held run's file is lost, and the runs wrote other bytes", second: "written otherwise", lost: []string{secondRun}, step: firstRun, copied: firstRun, recopied: true, mixed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			files := &runsTestFiles{names: map[digest.Digest]string{}, lost: map[string]bool{}}
			store := newTestStore(t)
			first := newRunsTest(t, "first", files)
			firstStep, firstFile := runStepWriting(first, "written")
			firstCopy := first.selectIn(first.session("s"), firstStep, "copy")
			first.file(first.session("s"), firstCopy)
			first.upload(store, firstStep, firstCopy)
			second := newRunsTest(t, "second", files)
			secondStep, secondFile := runStepWriting(second, test.second)
			second.upload(store, secondStep)

			// The session holds the second run before the first run's copy
			// lands.
			third := newRunsTest(t, "third", files)
			third.merge(store, store.numberOf(second.c, secondStep))
			holder := third.session("holder")
			step := third.selectIn(holder, third.selectIn(holder, nil, "source"), "step")
			third.merge(store, store.numberOf(first.c, firstCopy))
			copied := third.selectIn(holder, step, "copy")

			named := map[string]string{firstRun: firstFile, secondRun: secondFile}
			for _, run := range test.lost {
				third.lose(named[run])
			}

			stepFile := third.file(holder, step)
			if test.step == newRun {
				require.EqualValues(t, 1, third.steps.runs.Load())
				require.NotContains(t, []string{firstFile, secondFile}, stepFile)
			} else {
				require.Zero(t, third.steps.runs.Load())
				require.Equal(t, named[test.step], stepFile)
			}
			require.Equal(t, "copy of "+named[test.copied], third.file(holder, copied))
			value, ok := UnwrapAs[*adoptTestValue](copied)
			require.True(t, ok)
			require.Equal(t, test.recopied, value.ran.Load())
			require.Equal(t, test.mixed, testRowName(t, holder, third.c, step.cacheSharedResult()).Mixed)
			require.Equal(t, test.mixed, testRowName(t, holder, third.c, copied.cacheSharedResult()).Mixed)
			require.Equal(t, test.mixed, third.c.sessionTainted("holder"))
		})
	}
}

// runStepWriting has an engine make its own run of the step, which writes
// layer, and returns the step's result and the name of its file.
func runStepWriting(engine *runsTest, layer string) (AnyResult, string) {
	ctx := engine.session("s")
	step := engine.selectIn(ctx, engine.selectIn(ctx, nil, "source"), "step")
	file := engine.file(ctx, step)
	engine.c.snapshotManager.(*runsTestManager).layerHashes = map[string]digest.Digest{file: digest.FromString(layer)}
	return step, file
}
