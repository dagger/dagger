package dagql

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/wcprof"
)

// TestGraphReadHoldsAreRecordedUnderTheLocksName: a read of the graph lock
// that lasts long enough is recorded with the kind of work it was for, the
// lock's name, and the code that ended it, whether its take had a context
// (readGraph) or not (readGraphAs). That a read that is quick is not recorded
// is the wcprof package's test: here, a host that stalls between a take and
// its release makes any read long.
func TestGraphReadHoldsAreRecordedUnderTheLocksName(t *testing.T) {
	// Set before the cache starts goroutines that take the lock, and restored
	// after it is closed.
	t.Cleanup(wcprof.SetReadHoldMinForTest(time.Millisecond))
	rec := wcprof.NewRecorder(1 << 16)
	t.Cleanup(wcprof.SetActiveForTest(rec, true))
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, filepath.Join(t.TempDir(), "cache.db"), nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })

	// Reads from the cache's own start are in the dump: only those of the
	// test's own code count.
	//
	// The read with a context names the kind its context names, as it would
	// with an observer, though only recording times it: the kind the caller
	// gave as its fallback is workLookup.
	long := 5 * time.Millisecond
	withContext := c.readGraph(wcprof.WithLockHolder(ctx, graphHolders[workExport]), workLookup)
	time.Sleep(long)
	withContext.Unlock()
	withoutContext := c.readGraphAs(workUpkeep)
	time.Sleep(long)
	withoutContext.Unlock()

	var buf bytes.Buffer
	require.NoError(t, rec.WriteDump(&buf, false))
	header, events, err := wcprof.ReadDump(&buf)
	require.NoError(t, err)
	kinds := map[string]bool{}
	for _, ev := range events {
		if ev.Type != wcprof.DumpTypeReadHold {
			continue
		}
		stack := header.Strings[ev.MetaID]
		if !strings.HasPrefix(stack, "dagql.TestGraphReadHoldsAreRecordedUnderTheLocksName") {
			continue
		}
		require.Equal(t, egraphLockIdent, header.Strings[ev.IdentID])
		require.GreaterOrEqual(t, ev.EndNS-ev.StartNS, int64(long))
		kinds[header.Strings[ev.ClassID]] = true
	}
	require.Equal(t, map[string]bool{"export": true, "upkeep": true}, kinds, "the two long reads, by their kinds of work: the one the context named, not the fallback")
}
