package dagql

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// partGroupNames are the names of groups and of the parts each writes, made once,
// as the names of a value's groups and parts are strings that its type holds.
type partGroupNames struct {
	groups []LazyGroupKey
	parts  [][]PartKey
}

func newPartGroupNames(groups, partsPerGroup int) partGroupNames {
	var names partGroupNames
	for g := range groups {
		names.groups = append(names.groups, LazyGroupKey(fmt.Sprintf("group-%d", g)))
		var parts []PartKey
		for p := range partsPerGroup {
			parts = append(parts, PartKey(fmt.Sprintf("part-%d-%d", g, p)))
		}
		names.parts = append(names.parts, parts)
	}
	return names
}

// runPartGroups runs each of the groups on the row's host by a task of its own,
// as the lazy evaluation of a value does.
func runPartGroups(t testing.TB, host *PartHost, names partGroupNames) {
	t.Helper()
	runPartGroupsWith(t, host, names, func(context.Context) error { return nil })
}

// runPartGroupsWith is runPartGroups with the body that each group runs.
func runPartGroupsWith(t testing.TB, host *PartHost, names partGroupNames, body func(context.Context) error) {
	t.Helper()
	for g, group := range names.groups {
		// The token is made as an evaluation attempt makes it.
		token := &PartTaskToken{ownerSync: make(chan struct{}), row: host.row, key: group, generation: uint64(g + 1)}
		token.active.Store(true)
		ctx := context.WithValue(context.Background(), partTaskContextKey{}, token)
		require.NoError(t, host.RunNative(ctx, group, names.parts[g], body))
	}
}

// A row's part state counts what its gate holds as groups run: an unused cell, a
// gate with one group, and the gate of a row that ran more.
func TestPartStateBytesGrowWithTheGroupsThatRan(t *testing.T) {
	t.Parallel()
	c := new(Cache)
	row := &sharedResult{id: 1}
	host := c.partHostFor(row)
	inline := host.at(PersistedRefPath{{Field: "items"}, {Index: 2, IsIndex: true}})
	cellOnly, inlineOnly := host.StateBytes(), inline.StateBytes()
	require.Greater(t, cellOnly, int64(0), "a bound host holds a cell")
	require.Nil(t, row.writerGate(), "the cell does not make a gate")

	runPartGroups(t, host, newPartGroupNames(1, 1))
	one := host.StateBytes()
	require.Greater(t, one, cellOnly)

	runPartGroups(t, host, partGroupNames{groups: []LazyGroupKey{"more-1", "more-2"}, parts: [][]PartKey{{"a", "b"}, {"c"}}})
	require.Greater(t, host.StateBytes(), one, "more groups and parts are more entries")

	require.Zero(t, (*PartHost)(nil).StateBytes())
	require.Equal(t, inlineOnly, inline.StateBytes(), "the host of an inline value counts its own struct and path, and not the row's gate")
}

// What the model counts for a row's part state follows the heap it takes. Rows
// that ran groups through the host, as the engine's rows do, are built many at
// a time, and the sum of what each counts is compared with what a collection
// finds live. The model is meant to sit within a band of the heap: below it the
// engine holds more than the budget, above it it prunes what it could keep.
func TestPartStateBytesTrackTheHeap(t *testing.T) {
	// Not parallel: it reads the whole process's heap.
	scopePath := PersistedRefPath{{Field: "mounts"}, {Index: 3, IsIndex: true}}
	var scopeParts []PartKey
	for i := range 3 {
		scopeParts = append(scopeParts, PartKey("mount:/work/"+strings.Repeat(fmt.Sprint(i), 90)))
	}
	for _, shape := range []struct {
		groups, parts, rows int
		// scope is whether each row also records a completed scope of the parts of
		// scopeParts, whose keys are strings made for it.
		scope bool
		// gate is whether each row makes its gate and no group runs on it.
		gate bool
	}{
		{0, 0, 4000, false, false}, {0, 0, 4000, false, true},
		{1, 1, 4000, false, false}, {3, 1, 4000, false, false}, {2, 4, 4000, false, false}, {8, 2, 4000, false, false},
		// More tasks than a set of them holds without a map.
		{24, 1, 500, false, false},
		{1, 1, 4000, true, false},
	} {
		c := new(Cache)
		c.resultsByID = make(map[sharedResultID]*sharedResult, shape.rows)
		results := make([]*sharedResult, shape.rows)
		for i := range results {
			results[i] = &sharedResult{id: sharedResultID(i + 1)}
			c.resultsByID[results[i].id] = results[i]
		}
		hosts := make([]*PartHost, shape.rows)
		names := newPartGroupNames(shape.groups, shape.parts)
		base := heapAfterCollections()
		for i, row := range results {
			hosts[i] = c.partHostFor(row)
			if shape.gate {
				row.partGateCell().loadOrCreate()
			}
			runPartGroups(t, hosts[i], names)
			if shape.scope {
				keys, ok := scopePartKeys(scopePath, scopeParts)
				require.True(t, ok)
				seen := c.capturePartReuse(row)
				seen.parts = keys
				require.True(t, c.recordPartReuse(row, partScopeReuseKey(scopePath), seen))
			}
		}
		heap := int64(heapAfterCollections() - base)
		var counted int64
		for _, host := range hosts {
			counted += host.StateBytes()
		}
		runtime.KeepAlive(results)
		runtime.KeepAlive(hosts)
		runtime.KeepAlive(c)
		ratio := float64(counted) / float64(heap)
		t.Logf("%d groups of %d parts, scope %v, gate %v, %d rows: counted %d bytes (%d a row), heap %d (%d a row), ratio %.2f",
			shape.groups, shape.parts, shape.scope, shape.gate, shape.rows, counted, counted/int64(shape.rows), heap, heap/int64(shape.rows), ratio)
		require.InDelta(t, 1.0, ratio, 0.1, "%d groups of %d parts, scope %v, gate %v: counted against the live heap", shape.groups, shape.parts, shape.scope, shape.gate)
	}
}

// A set of tokens counts each token once, with a few of them and with many.
func TestTokenSetCountsEachTokenOnce(t *testing.T) {
	t.Parallel()
	var set tokenSet
	require.False(t, set.add(nil))
	tokens := make([]*PartTaskToken, 100)
	for i := range tokens {
		tokens[i] = &PartTaskToken{}
	}
	added := 0
	for round := range 3 {
		for _, token := range tokens {
			if set.add(token) {
				added++
			}
		}
		require.Equal(t, len(tokens), added, "round %d added only the tokens it had not seen", round)
	}
}

// Sizing a row reads its gate while groups run on it, and the bodies of the groups
// change what their tokens hold: the content identity a body publishes and the
// parts it also filled. The read takes the gate's lock and the token's, so under
// the race detector this fails if it reads anything that a writer changes
// without them.
func TestPartStateBytesReadDuringGroups(t *testing.T) {
	t.Parallel()
	c := new(Cache)
	row := &sharedResult{id: 1}
	host := c.partHostFor(row)

	done := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			var last int64
			for {
				select {
				case <-done:
					return
				default:
				}
				n := host.StateBytes()
				if n < last {
					t.Errorf("part state shrank from %d to %d bytes while groups ran", last, n)
					return
				}
				last = n
			}
		}()
	}
	runPartGroupsWith(t, host, newPartGroupNames(40, 3), func(ctx context.Context) error {
		token := PartTaskFromContext(ctx)
		for i := range 50 {
			if err := token.SetContentDigestAfterEvaluation(digest.FromString(fmt.Sprint(i)), "label-a", "label-b"); err != nil {
				return err
			}
			token.AlsoFilled(PartKey(fmt.Sprint("also-", i)))
		}
		return nil
	})
	close(done)
	readers.Wait()
}
