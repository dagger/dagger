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
			// ask has an engine make its run of the step, with the layer it
			// writes, and compute copy over it.
			ask := func(engine *runsTest, layer string) (runsTestRead, string) {
				ctx := engine.session("s")
				source := engine.selectIn(ctx, nil, "source")
				got := runsTestRead{step: engine.selectIn(ctx, source, "step")}
				file := engine.file(ctx, got.step)
				engine.c.snapshotManager.(*runsTestManager).layerHashes = map[string]digest.Digest{file: digest.FromString(layer)}
				return got, file
			}

			first := newRunsTest(t, "first", files)
			firstGot, firstFile := ask(first, "written")
			firstGot.copied = first.selectIn(first.session("s"), firstGot.step, "copy")
			require.Equal(t, "copy of "+firstFile, first.file(first.session("s"), firstGot.copied))
			first.upload(store, firstGot.step, firstGot.copied)

			second := newRunsTest(t, "second", files)
			secondGot, secondFile := ask(second, test.second)
			require.NotEqual(t, firstFile, secondFile)
			second.upload(store, secondGot.step)

			// The second engine gets what the first computed, and asks for it
			// over its own run.
			second.merge(store, store.numberOf(first.c, firstGot.copied))
			ctx := second.session("s")
			copied := second.file(ctx, second.selectIn(ctx, secondGot.step, "copy"))
			if test.equal {
				require.Equal(t, "copy of "+firstFile, copied, "the runs wrote the same")
			} else {
				require.Equal(t, "copy of "+secondFile, copied, "the runs wrote other bytes")
			}

			// An engine that has neither run learns the same from the records.
			third := newRunsTest(t, "third", files)
			third.merge(store, store.numberOf(second.c, secondGot.step))
			ctx = third.session("s")
			step := third.selectIn(ctx, third.selectIn(ctx, nil, "source"), "step")
			require.Equal(t, secondFile, third.file(ctx, step))
			third.merge(store, store.numberOf(first.c, firstGot.copied))
			copied = third.file(ctx, third.selectIn(ctx, step, "copy"))
			if test.equal {
				require.Equal(t, "copy of "+firstFile, copied, "the runs wrote the same")
			} else {
				require.Equal(t, "copy of "+secondFile, copied, "the runs wrote other bytes")
			}
		})
	}
}
