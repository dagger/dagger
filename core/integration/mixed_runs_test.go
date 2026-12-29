package core

// A container's stdout is the stdout of the command that wrote the
// container's files. Two containers run the same command, which writes a new
// random value to its stdout and to a file, over two directories. When the
// cache learns that the directories are equal only after both commands are
// named, both commands run, and each container must still answer with its own
// command's stdout.

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"

	"github.com/dagger/testctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type MixedRunsSuite struct{}

func TestMixedRuns(t *testing.T) {
	testctx.New(t, Middleware()...).RunTests(MixedRunsSuite{})
}

// TestCommandOverInputsLearnedEqual calls the fixture's checkPair twice: with
// a removal that is a no-op, so the two directories are equal and the cache
// learns it late, and with a removal that takes the directory's file away, so
// they differ. Either way, what a container says its command printed must be
// what that command wrote into the container.
func (MixedRunsSuite) TestCommandOverInputsLearnedEqual(ctx context.Context, t *testctx.T) {
	c := connect(ctx, t)
	for _, tc := range []struct{ name, remove string }{
		{name: "the directories are equal", remove: "absent"},
		{name: "the directories differ", remove: "marker"},
	} {
		t.Run(tc.name, func(ctx context.Context, t *testctx.T) {
			out, err := dangModule(t, c, "pair").
				With(daggerCall("check-pair", "--seed", rand.Text(), "--remove", tc.remove)).
				Stdout(ctx)
			require.NoError(t, err)
			got := map[string]string{}
			for _, line := range strings.Split(out, "\n") {
				for _, key := range []string{"A file", "B file", "A stdout", "B stdout"} {
					if v, ok := strings.CutPrefix(line, key+" "); ok {
						got[key] = v
					}
				}
			}
			require.Len(t, got, 4, "checkPair's four values: %q", out)
			t.Logf("remove=%s: A file %s, B file %s, A stdout %s, B stdout %s",
				tc.remove, got["A file"], got["B file"], got["A stdout"], got["B stdout"])
			assert.Equal(t, got["A file"], got["A stdout"], "A's stdout is what A's command wrote to A's file")
			assert.Equal(t, got["B file"], got["B stdout"], "B's stdout is what B's command wrote to B's file")
		})
	}
}
