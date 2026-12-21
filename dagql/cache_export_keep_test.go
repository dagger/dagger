package dagql

import (
	"context"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
)

// keepTestCache is captureReadsCache with the manager its snapshots go
// through.
func keepTestCache(t *testing.T, chains map[string]*snapshots.ExportChain) (context.Context, *Cache, *Server, *exportChainTestManager) {
	t.Helper()
	mgr := &exportChainTestManager{fakeSnapshotManager: &fakeSnapshotManager{}, chains: chains}
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, filepath.Join(t.TempDir(), "cache.db"), mgr, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CloseDiscardingPersistence()) })
	srv := newDagqlServerForTest(t, &persistCodecRoot{})
	srv.InstallObject(NewClass(srv, ClassOpts[*heldPartTestValue]{}))
	return srvToContext(ContextWithCache(ctx, c), srv), c, srv, mgr
}

// keepTestKnown makes every row of roots' closures known to a recipient, as
// merged records-only exports of each would, and returns the exports.
func keepTestKnown(t *testing.T, ctx context.Context, c *Cache, roots ...AnyResult) (*KnownRows, []ValueBundle) {
	t.Helper()
	known := NewKnownRows()
	var firsts []ValueBundle
	for _, root := range roots {
		first, rows, _ := recordsOnlyCapture(t, ctx, c, known, root)
		known.Merged(rows)
		firsts = append(firsts, first)
	}
	return known, firsts
}

// keepTestParts selects the snapshot part of each of rows.
func keepTestParts(rows ...AnyResult) []SelectedValueOutput {
	var outputs []SelectedValueOutput
	for _, res := range rows {
		outputs = append(outputs, SelectedValueOutput{Result: res, Address: PersistedPartAddress{Part: "snapshot"}})
	}
	return outputs
}

// keepTestExport exports roots with outputs selected, against known.
func keepTestExport(t *testing.T, ctx context.Context, c *Cache, known *KnownRows, roots []AnyResult, outputs []SelectedValueOutput) *ExportedValues {
	t.Helper()
	var values *ExportedValues
	require.NoError(t, c.WithExportedValues(ctx, ValueSelection{Roots: roots, Outputs: outputs, Known: known}, config.RefConfig{Builds: config.LayerBuilds{Workers: 4}}, func(_ context.Context, v *ExportedValues) error {
		values = v
		return nil
	}))
	return values
}

// keepTestBoth exports roots as keepTestExport does, once leaving out the rows
// nothing in the bundle stands on, as an export does, and twice with every
// known row: once leaving them out of the built bundle (KeepNeededBundleRows),
// and once as it is. It returns the first, the second and the third.
func keepTestBoth(t *testing.T, ctx context.Context, c *Cache, known *KnownRows, roots []AnyResult, selected []SelectedValueOutput) (kept, exact *ExportedValues, whole ValueBundle) {
	t.Helper()
	kept = keepTestExport(t, ctx, c, known, roots, selected)
	c.testKeepEveryKnownRow = true
	exact = keepTestExport(t, ctx, c, known, roots, selected)
	whole = keepTestExport(t, ctx, c, known, roots, selected).Bundle
	c.testKeepEveryKnownRow = false
	require.Zero(t, exact.LeftOutHeld)
	leftOut, keptEveryRow := KeepNeededBundleRows(&exact.Bundle, exact.Chains)
	require.Empty(t, keptEveryRow)
	exact.LeftOutHeld = leftOut
	return kept, exact, whole
}

// keepTestLanding merges the exports that made rows known into a new Cloud,
// and then bundle, and describes what landed: each entry of the Cloud with its
// dependencies, holdings, value and retention, and what each output is.
func keepTestLanding(t *testing.T, firsts []ValueBundle, bundle ValueBundle) (state, outputs map[string]string) {
	t.Helper()
	cctx, cloud := storedPartTestCache(t, WithBlobStore())
	for _, first := range firsts {
		reply, err := cloud.MergeValues(cctx, "engine", first)
		require.NoError(t, err)
		require.True(t, reply.Committed)
	}
	storedTestCompress(cloud)
	reply, err := cloud.MergeValues(cctx, "engine", bundle)
	require.NoError(t, err)
	require.True(t, reply.Committed)
	require.Empty(t, reply.Stale)
	number := map[TransferOrdinal]uint64{}
	for _, v := range reply.Values {
		number[v.Ordinal] = v.Number
	}
	cloud.egraphMu.RLock()
	recipeOf := map[sharedResultID]string{}
	for recipe, id := range cloud.entriesByRecipe {
		recipeOf[id] = recipe.String()
	}
	cloud.egraphMu.RUnlock()
	outputs = map[string]string{}
	for _, o := range bundle.Outputs {
		key, err := partAddressKey(o.Address)
		require.NoError(t, err)
		outputs[recipeOf[sharedResultID(number[o.Ordinal])]+" "+key] = fmt.Sprintf("%s chain=%v prefix=%v", o.State, o.Chain != nil, o.Prefix != nil)
	}
	return cloudStateOf(t, cloud), outputs
}

// requireLandsAs checks that bundle, merged into a Cloud that merged firsts,
// lands what want does: the same entries with the same dependencies,
// holdings, values and stored roots, and each output on the same entry.
func requireLandsAs(t *testing.T, firsts []ValueBundle, bundle, want ValueBundle) {
	t.Helper()
	state, outputs := keepTestLanding(t, firsts, bundle)
	wantState, wantOutputs := keepTestLanding(t, firsts, want)
	require.NotEmpty(t, wantOutputs)
	require.Equal(t, wantOutputs, outputs, "each output lands on the same entry")
	require.Equal(t, wantState, state, "the same entries, dependencies, holdings, values and stored roots")
}

// heldRowOf is the bundle's held row of the entry res, or nil.
func heldRowOf(bundle ValueBundle, res AnyResult) *TransferredValue {
	for i, v := range bundle.Values {
		if v.SenderNumber == knownRowsTestNumber(res) && v.Held != "" {
			return &bundle.Values[i]
		}
	}
	return nil
}

// An export that leaves out the known rows nothing stands on releases them
// before it builds the chains, the work that takes most of an export's time:
// as a chain begins, the capture holds the rows its bundle carries and no
// others, and when the export ends it holds none. The root, with the top's
// dependency a, goes; b below a, and a side subtree, don't.
func TestExportReleasesTheRowsItLeavesOutBeforeItBuildsChains(t *testing.T) {
	t.Parallel()
	ctx, c, srv, mgr := keepTestCache(t, map[string]*snapshots.ExportChain{"top": captureReadsChain("top")})
	plain := func(name string) AnyResult {
		return persistedListTestResult(t, ctx, c, srv, "release-"+name, String(name))
	}
	b, a := plain("b"), plain("a")
	c1, c2, c3 := plain("c1"), plain("c2"), plain("c3")
	top := persistedListTestResult(t, ctx, c, srv, "release-top", &heldPartTestValue{SnapshotID: "top"})
	root := plain("root")
	for _, dep := range [][2]AnyResult{{a, b}, {c2, c1}, {c3, c2}, {top, a}, {root, top}, {root, c3}} {
		transferTestDependency(c, ctx, dep[0], dep[1])
	}
	known, _ := keepTestKnown(t, ctx, c, root)
	linkTestChange(c, top)

	kept, left := []AnyResult{root, top, a}, []AnyResult{b, c1, c2, c3}
	baseline := map[sharedResultID]int64{}
	for _, res := range append(slices.Clone(kept), left...) {
		baseline[res.cacheSharedResult().id] = res.cacheSharedResult().incomingOwnershipCount.Load()
	}
	var mu sync.Mutex
	var wrong []string
	var began int
	mgr.onChain = func(string) {
		mu.Lock()
		defer mu.Unlock()
		began++
		for _, res := range kept {
			id := res.cacheSharedResult().id
			if got := res.cacheSharedResult().incomingOwnershipCount.Load(); got != baseline[id]+1 {
				wrong = append(wrong, fmt.Sprintf("row %d held %d times by the capture, not once", id, got-baseline[id]))
			}
		}
		for _, res := range left {
			id := res.cacheSharedResult().id
			if got := res.cacheSharedResult().incomingOwnershipCount.Load(); got != baseline[id] {
				wrong = append(wrong, fmt.Sprintf("row %d left out and still held %d times by the capture", id, got-baseline[id]))
			}
		}
	}

	values := keepTestExport(t, ctx, c, known, []AnyResult{root}, keepTestParts(top))
	require.Equal(t, len(left), values.LeftOutHeld)
	require.Len(t, values.Bundle.Values, len(kept))
	require.Positive(t, began, "a chain began")
	require.Empty(t, wrong)
	for _, res := range append(slices.Clone(kept), left...) {
		id := res.cacheSharedResult().id
		require.Equal(t, baseline[id], res.cacheSharedResult().incomingOwnershipCount.Load(), "row %d once the export ended", id)
	}
}

// keepTestGraph is a closure of rows, each built on some of those before it,
// with snapshots, session resources, rows that changed since a recipient knew
// them, selected parts and the chains of their snapshots, generated from a
// seed.
type keepTestGraph struct {
	deps     [][]int
	snapshot []string
	session  []bool
	changed  []bool
	roots    []int
	selected []int
	chains   map[string]*snapshots.ExportChain
}

func generateKeepTestGraph(seed uint64) keepTestGraph {
	r := rand.New(rand.NewPCG(seed, seed*0x9e3779b9+1))
	n := 12 + r.IntN(20)
	g := keepTestGraph{deps: make([][]int, n), snapshot: make([]string, n), session: make([]bool, n), changed: make([]bool, n), chains: map[string]*snapshots.ExportChain{}}
	for i := range n {
		if r.IntN(4) != 0 || i == n-1 {
			g.snapshot[i] = fmt.Sprintf("s%d", i)
		}
		// A row that needs a session resource holds no snapshot: the owner of
		// a part names the resources below its row, itself included, and a
		// part owned by its own row is a cycle.
		g.session[i] = r.IntN(7) == 0 && g.snapshot[i] == ""
		g.changed[i] = r.IntN(4) == 0
		for range min(i, 1+r.IntN(3)) {
			if j := r.IntN(i); !slices.Contains(g.deps[i], j) {
				g.deps[i] = append(g.deps[i], j)
			}
		}
	}
	g.roots = []int{n - 1}
	if r.IntN(2) == 0 {
		g.roots = append(g.roots, n-2)
	}
	// below returns the rows below the rows at start, which parts may be
	// selected on and whose snapshots a chain may walk.
	below := func(start ...int) []bool {
		reached := make([]bool, n)
		var reach func(int)
		reach = func(i int) {
			if reached[i] {
				return
			}
			reached[i] = true
			for _, j := range g.deps[i] {
				reach(j)
			}
		}
		for _, i := range start {
			reach(i)
		}
		return reached
	}
	reached := below(g.roots...)
	var candidates []int
	for i := range n {
		if reached[i] && g.snapshot[i] != "" {
			candidates = append(candidates, i)
		}
	}
	r.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })
	g.selected = slices.Clone(candidates[:min(len(candidates), 1+r.IntN(3))])
	slices.Sort(g.selected)
	// A chain walks the snapshots of some of the rows below its own row, each
	// a prefix of the chain up to it.
	for _, top := range g.selected {
		under := below(top)
		var ids []string
		for _, i := range candidates {
			if i != top && under[i] && r.IntN(2) == 0 && !slices.Contains(g.selected, i) {
				ids = append(ids, g.snapshot[i])
			}
		}
		g.chains[g.snapshot[top]] = captureReadsChain(append(ids, g.snapshot[top])...)
	}
	return g
}

// A known row nothing stands on is left out of the export before its bundle's
// values are built, and the bundle is the one the export gave when it built
// every row's value and then left those out: the same values, links, outputs,
// owners and chains, over generated closures with known and changed rows,
// session resources and chains that walk snapshots of known rows. Merged into
// a Cloud, the bundle lands as the whole bundle does.
func TestExportLeavesOutKnownRowsAsTheBuiltBundleDoes(t *testing.T) {
	t.Parallel()
	var leftOut, outputs, owned atomic.Int64
	t.Run("seeds", func(t *testing.T) {
		for seed := uint64(1); seed <= 30; seed++ {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				g := generateKeepTestGraph(seed)
				ctx, c, srv, _ := keepTestCache(t, g.chains)
				rows := make([]AnyResult, len(g.deps))
				for i := range rows {
					var value Typed = String(fmt.Sprintf("plain%d", i))
					if g.snapshot[i] != "" {
						value = &heldPartTestValue{SnapshotID: g.snapshot[i]}
					}
					rows[i] = persistedListTestResult(t, ctx, c, srv, fmt.Sprintf("keep-%d-row%d", seed, i), value)
				}
				for i, deps := range g.deps {
					for _, j := range deps {
						transferTestDependency(c, ctx, rows[i], rows[j])
					}
				}
				pick := func(indexes []int) []AnyResult {
					var picked []AnyResult
					for _, i := range indexes {
						picked = append(picked, rows[i])
					}
					return picked
				}
				c.egraphMu.Lock()
				for i, session := range g.session {
					if session {
						rows[i].cacheSharedResult().sessionResourceHandle = "socket"
					}
				}
				c.egraphMu.Unlock()
				roots, selected := pick(g.roots), pick(g.selected)
				known, firsts := keepTestKnown(t, ctx, c, roots...)
				for i, changed := range g.changed {
					if changed {
						linkTestChange(c, rows[i])
					}
				}

				kept, exact, whole := keepTestBoth(t, ctx, c, known, roots, keepTestParts(selected...))
				require.Empty(t, kept.KeptEveryRow)
				require.Equal(t, exact.LeftOutHeld, kept.LeftOutHeld)
				require.Equal(t, exact.Bundle, kept.Bundle)
				requireLandsAs(t, firsts, kept.Bundle, whole)

				leftOut.Add(int64(kept.LeftOutHeld))
				outputs.Add(int64(len(kept.Bundle.Outputs) - len(selected)))
				for _, out := range kept.Bundle.Outputs {
					if out.Owner != nil && len(out.Owner.DependencyIDs) > 0 {
						owned.Add(1)
					}
				}
			})
		}
	})
	require.Positive(t, leftOut.Load(), "closures with known rows nothing stands on")
	require.Positive(t, outputs.Load(), "closures with parts that are prefixes of a chain")
	require.Positive(t, owned.Load(), "closures with outputs owned by a session resource")
}

// A held row whose only claim on the bundle is a snapshot that the selected
// chain walks, but at no layer, stays in the bundle with nothing standing on
// it: the export decides which rows it keeps before it builds the chain, and
// only the build shows that no layer is built at that snapshot. The Cloud
// that merges the bundle lands what it does of the bundle without the row.
// Here the root, known, has the changed top and a known row on "e", which the
// top's chain walks first, with no layer of its own.
func TestExportKeepsAHeldRowOnASnapshotNoLayerIsBuiltAt(t *testing.T) {
	t.Parallel()
	top := captureReadsChain("top")
	top.Prefixes["e"] = 0
	ctx, c, srv, _ := keepTestCache(t, map[string]*snapshots.ExportChain{"top": top})
	base := persistedListTestResult(t, ctx, c, srv, "empty-base", String("base"))
	e := persistedListTestResult(t, ctx, c, srv, "empty-e", &heldPartTestValue{SnapshotID: "e"})
	topRow := persistedListTestResult(t, ctx, c, srv, "empty-top", &heldPartTestValue{SnapshotID: "top"})
	root := persistedListTestResult(t, ctx, c, srv, "empty-root", String("root"))
	transferTestDependency(c, ctx, e, base)
	transferTestDependency(c, ctx, root, e)
	transferTestDependency(c, ctx, root, topRow)
	known, firsts := keepTestKnown(t, ctx, c, root)
	linkTestChange(c, topRow)

	kept, exact, whole := keepTestBoth(t, ctx, c, known, []AnyResult{root}, keepTestParts(topRow))
	require.Nil(t, heldRowOf(exact.Bundle, e), "the bundle of the built chain leaves the row out")
	require.NotNil(t, heldRowOf(kept.Bundle, e), "the export keeps it, as it can't tell")
	require.Nil(t, heldRowOf(kept.Bundle, base), "nothing below it is kept")
	require.Len(t, kept.Bundle.Values, len(exact.Bundle.Values)+1)
	require.Len(t, kept.Bundle.Outputs, 1, "the row's part is no prefix: the chain has no layer at its snapshot")
	require.Equal(t, exact.LeftOutHeld-1, kept.LeftOutHeld, "one row more is kept")
	requireLandsAs(t, firsts, kept.Bundle, exact.Bundle)
	requireLandsAs(t, firsts, kept.Bundle, whole)
}

// A part a parent's prefix output serves by delegation gets none of its own,
// and its known row, which nothing else stands on, goes in the bundle of the
// built chain. The export decides before the chain is built, when no prefix
// output offers the parent's part yet, so it keeps the row, and makes the
// same outputs: the Cloud lands what it does of the bundle without the row.
// Here p and a part that keeps its part, in the snapshot "p" the top's chain
// walks.
func TestExportKeepsAHeldRowWhosePartADelegationServes(t *testing.T) {
	t.Parallel()
	ctx, c, srv, _ := keepTestCache(t, map[string]*snapshots.ExportChain{"top": captureReadsChain("p", "top")})
	p := persistedListTestResult(t, ctx, c, srv, "delegation-p", &heldPartTestValue{SnapshotID: "p"})
	child := persistedListTestResult(t, ctx, c, srv, "delegation-child", &heldPartTestValue{SnapshotID: "p", Parent: uint64(p.cacheSharedResult().id)})
	topRow := persistedListTestResult(t, ctx, c, srv, "delegation-top", &heldPartTestValue{SnapshotID: "top"})
	root := persistedListTestResult(t, ctx, c, srv, "delegation-root", String("root"))
	transferTestDependency(c, ctx, child, p)
	transferTestDependency(c, ctx, topRow, p)
	transferTestDependency(c, ctx, root, topRow)
	transferTestDependency(c, ctx, root, child)
	known, firsts := keepTestKnown(t, ctx, c, root)
	linkTestChange(c, topRow)

	kept, exact, whole := keepTestBoth(t, ctx, c, known, []AnyResult{root}, keepTestParts(topRow))
	require.Len(t, exact.Bundle.Outputs, 2, "the top's, and p's, a prefix of its chain")
	require.Nil(t, heldRowOf(exact.Bundle, child), "delegation serves its part")
	require.NotNil(t, heldRowOf(kept.Bundle, child), "the export keeps it, as p's prefix isn't offered yet")
	require.Len(t, kept.Bundle.Outputs, 2)
	require.Len(t, kept.Bundle.Values, len(exact.Bundle.Values)+1)
	require.Equal(t, exact.LeftOutHeld-1, kept.LeftOutHeld, "one row more is kept")
	requireLandsAs(t, firsts, kept.Bundle, exact.Bundle)
	requireLandsAs(t, firsts, kept.Bundle, whole)
}

// A selected part on a row below the one it was selected on, reached through a
// list's items, is in the bundle at the item's row, and the rows on its way
// down, the list and its other item, are left out, though the export finds the
// output by them: it finds it before it leaves them out. The bundle is the one
// that left them out after.
func TestExportLeavesOutTheRowsOnAnOutputsWayDown(t *testing.T) {
	t.Parallel()
	ctx, c, srv, _ := keepTestCache(t, map[string]*snapshots.ExportChain{"i1": captureReadsChain("i1")})
	items := []AnyResult{
		persistedListTestResult(t, ctx, c, srv, "way-item0", &heldPartTestValue{SnapshotID: "i0"}),
		persistedListTestResult(t, ctx, c, srv, "way-item1", &heldPartTestValue{SnapshotID: "i1"}),
	}
	list := persistedListTestResult(t, ctx, c, srv, "way-list", DynamicResultArrayOutput{Elem: &heldPartTestValue{}, Values: items})
	root := persistedListTestResult(t, ctx, c, srv, "way-root", String("root"))
	transferTestDependency(c, ctx, root, list)
	known, firsts := keepTestKnown(t, ctx, c, root)
	path := PersistedPartAddress{OutputPath: PersistedRefPath{{Field: "items"}, {IsIndex: true, Index: 1}}, Part: "snapshot"}

	kept, exact, whole := keepTestBoth(t, ctx, c, known, []AnyResult{root}, []SelectedValueOutput{{Result: list, Address: path}})
	require.Len(t, kept.Bundle.Outputs, 1, "the item's part")
	require.Equal(t, 2, kept.LeftOutHeld, "the list and the other item")
	require.Nil(t, heldRowOf(kept.Bundle, list))
	require.NotNil(t, heldRowOf(kept.Bundle, items[1]))
	require.Equal(t, exact.LeftOutHeld, kept.LeftOutHeld)
	require.Equal(t, exact.Bundle, kept.Bundle)
	requireLandsAs(t, firsts, kept.Bundle, whole)
}

// A File whose content isn't its own exports its snapshot's whole chain, which
// the plan names no snapshot of: a part on one of that chain's snapshots is no
// prefix of it. The export plans the rows it keeps by the snapshots the plan
// names, and so makes no output on such a part, whose row it may have left the
// rows below out of. Here the root, a row in full with a part on the snapshot
// "p", has a held row whose own closure the export left out below it; the
// File's chain walks "p".
func TestExportMakesNoPrefixOfAFileChainTheFallbackWalks(t *testing.T) {
	t.Parallel()
	fallback := captureReadsChain("p", "bin")
	ctx, c, srv, mgr := keepTestCache(t, map[string]*snapshots.ExportChain{})
	mgr.fileChains = map[string]*snapshots.ExportChain{"bin": fallback}
	d := persistedListTestResult(t, ctx, c, srv, "fallback-d", String("d"))
	n := persistedListTestResult(t, ctx, c, srv, "fallback-n", String("n"))
	m := persistedListTestResult(t, ctx, c, srv, "fallback-m", String("m"))
	file := persistedListTestResult(t, ctx, c, srv, "fallback-file", &heldPartTestValue{SnapshotID: "bin", File: "/pkg.test"})
	root := persistedListTestResult(t, ctx, c, srv, "fallback-root", &heldPartTestValue{SnapshotID: "p"})
	transferTestDependency(c, ctx, n, d)
	transferTestDependency(c, ctx, m, n)
	transferTestDependency(c, ctx, root, file)
	transferTestDependency(c, ctx, root, m)
	c.egraphMu.Lock()
	d.cacheSharedResult().sessionResourceHandle = "socket"
	c.egraphMu.Unlock()
	known, _ := keepTestKnown(t, ctx, c, root)
	linkTestChange(c, root)
	linkTestChange(c, file)

	kept, exact, _ := keepTestBoth(t, ctx, c, known, []AnyResult{root}, keepTestParts(file))
	require.Len(t, kept.Bundle.Outputs, 1, "the File's own, and no prefix of the chain it falls back to")
	require.Equal(t, 2, kept.LeftOutHeld, "n and d, below the held row m")
	require.Equal(t, exact.Bundle, kept.Bundle)
}
