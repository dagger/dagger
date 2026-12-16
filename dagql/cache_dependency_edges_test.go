package dagql

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"gotest.tools/v3/assert"
)

// walkedDependencyEdges counts the edges as the results list them, by a walk:
// the numbers in their lists of dependencies and the numbers in their lists of
// parents, which are two ways of counting the same edges.
func walkedDependencyEdges(c *Cache) (deps, parents int) {
	c.egraphMu.RLock()
	defer c.egraphMu.RUnlock()
	for _, res := range c.resultsByID {
		deps += len(res.deps)
		parents += len(res.depParents)
	}
	return deps, parents
}

// assertEdgeCountInStep checks that the estimate's count of edges, which the
// cache keeps as edges are made and forgotten, is what a walk of the results'
// lists finds, and returns it.
func assertEdgeCountInStep(t *testing.T, c *Cache) int {
	t.Helper()
	deps, parents := walkedDependencyEdges(c)
	assert.Equal(t, deps, parents, "each edge is in its parent's list of dependencies and its dependency's list of parents")
	assert.Equal(t, deps, c.MetadataEstimate().EdgeCount, "the estimate's count of edges against the lists of the results")
	return deps
}

// The estimate counts dependency edges as they are made and forgotten, and the
// count is what the results' lists hold: an edge made twice is one, a result's
// edge to itself is none, and the edges of the results a prune collects go.
func TestMetadataEstimateCountsDependencyEdges(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, c.CloseDiscardingPersistence()) })

	newResult := func(name string) AnyResult {
		call := cacheTestIntCall(name)
		res, err := c.GetOrInitCall(ctx, "s", noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: true}, ValueFunc(cacheTestIntResult(call, 1)))
		assert.NilError(t, err)
		return res
	}
	a, b, d, e := newResult("edges-a"), newResult("edges-b"), newResult("edges-d"), newResult("edges-e")
	assert.Equal(t, 0, assertEdgeCountInStep(t, c))

	assert.NilError(t, c.AddExplicitDependency(ctx, a, b, "test"))
	assert.Equal(t, 1, assertEdgeCountInStep(t, c))
	assert.NilError(t, c.AddExplicitDependency(ctx, a, b, "test again"))
	assert.NilError(t, c.AddExplicitDependency(ctx, a, a, "to itself"))
	assert.Equal(t, 1, assertEdgeCountInStep(t, c), "an edge made twice, and an edge to itself, add none")

	assert.NilError(t, c.AddExplicitDependency(ctx, a, d, "test"))
	assert.NilError(t, c.AddExplicitDependency(ctx, b, d, "test"))
	assert.NilError(t, c.AddExplicitDependency(ctx, d, e, "test"))
	assert.Equal(t, 4, assertEdgeCountInStep(t, c))

	// Every result is collected once its session is released and a prune takes
	// its roots, and with them its edges.
	assert.NilError(t, c.ReleaseSession(ctx, "s"))
	before := c.MetadataEstimate()
	assert.Equal(t, 4, before.EdgeCount)
	report, err := c.PruneMetadataEstimate(ctx, before.EstimatedBytes-1, 1)
	assert.NilError(t, err)
	assert.Equal(t, 4, report.Before.EdgeCount)
	assert.Assert(t, report.SimulatedCollectedResultCount > 0)
	assert.Equal(t, assertEdgeCountInStep(t, c), report.AfterPrune.EdgeCount, "the report's count after the prune is the lists'")
	assert.Assert(t, report.AfterPrune.EdgeCount < report.Before.EdgeCount, "the prune took edges with the results it removed")
}

// The count stays what the lists hold through a run of random edges, and
// through the prune that takes the results and their edges.
func TestDependencyEdgeCountStaysInStepThroughRandomOperations(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, c.CloseDiscardingPersistence()) })

	rng := rand.New(rand.NewPCG(3, 4))
	var results []AnyResult
	for i := range 40 {
		call := cacheTestIntCall(fmt.Sprintf("random-edges-%d", i))
		res, err := c.GetOrInitCall(ctx, "s", noopTypeResolver{}, &CallRequest{ResultCall: call, IsPersistable: true}, ValueFunc(cacheTestIntResult(call, i)))
		assert.NilError(t, err)
		results = append(results, res)
	}
	for step := range 300 {
		// A result depends on one later in the list, so the edges make no cycle,
		// which a prune could not collect. Some pick the same result twice, an edge
		// to itself, and some repeat an edge.
		i, j := rng.IntN(len(results)), rng.IntN(len(results))
		if j < i {
			i, j = j, i
		}
		assert.NilError(t, c.AddExplicitDependency(ctx, results[i], results[j], "random"))
		assertEdgeCountInStep(t, c)
		if t.Failed() {
			t.Fatalf("diverged at step %d", step)
		}
	}
	made := assertEdgeCountInStep(t, c)
	assert.Assert(t, made > 40, "the run made many edges: %d", made)

	assert.NilError(t, c.ReleaseSession(ctx, "s"))
	before := c.MetadataEstimate()
	report, err := c.PruneMetadataEstimate(ctx, before.EstimatedBytes-1, 1)
	assert.NilError(t, err)
	assert.Equal(t, made, report.Before.EdgeCount)
	assert.Equal(t, assertEdgeCountInStep(t, c), report.AfterPrune.EdgeCount)
	assert.Assert(t, report.AfterPrune.EdgeCount < made, "the prune took edges with the results it removed")
}
