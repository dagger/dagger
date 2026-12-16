package dagql

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The answer a member gives for itself, which decides whether a class named
// for an addition names it (answersBelowLocked), is what heldPartLocked counts
// for the entry asked before any other member: here an entry alone in its class,
// in each state its own copy and record can leave it in, answers a part as
// the ledger says it does.
func TestNamingAnEntrysOwnAnswerIsWhatItAnswersAloneInItsClass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(c *namingCache, id sharedResultID)
		state PartAvailabilityState
	}{
		{"nothing", func(*namingCache, sharedResultID) {}, PartUnavailable},
		{"a stored copy", func(c *namingCache, id sharedResultID) { c.store(id, "a") }, PartStored},
		{"a stored copy that expired", func(c *namingCache, id sharedResultID) { c.store(id, "a"); c.expire(id, 900) }, PartUnavailable},
		{"a mark of the part absent", func(c *namingCache, id sharedResultID) { c.mark(id, "a") }, PartAbsent},
		{"a mark of the part absent, expired", func(c *namingCache, id sharedResultID) { c.mark(id, "a"); c.expire(id, 900) }, PartAbsent},
		{"a stored copy that expired and a mark", func(c *namingCache, id sharedResultID) {
			c.store(id, "a")
			c.mark(id, "a")
			c.expire(id, 900)
		}, PartAbsent},
		{"a stored copy and a mark", func(c *namingCache, id sharedResultID) { c.store(id, "a"); c.mark(id, "a") }, PartStored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newNamingCache()
			id := c.entry("", c.class())
			tc.setup(c, id)
			res := c.resultsByID[id]
			av, _ := c.heldPartLocked(res, namingKey("a"), c.now)
			require.Equal(t, tc.state, av.State, "what heldPartLocked answers for the entry")
			for _, state := range []PartAvailabilityState{PartStored, PartAbsent, PartUploading} {
				require.Equal(t, av.State.rank() < state.rank(), c.answersBelowLocked(id, []namedPart{{key: namingKey("a"), state: state}}, c.now), "below %v", state)
			}
		})
	}
}
