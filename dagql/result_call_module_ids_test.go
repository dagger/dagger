package dagql

import (
	"context"
	"math/rand"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// registeredResult is a result holding frame, marked registered, for a cache a
// test fills by hand. Those tests set resultsByID directly and never call
// putResultLocked, which is where production sets the flag, so a test that
// replaces such a result's frame and expects the memos to expire marks the
// result itself. The tests that can register through the real path do
// (registerFrameResult).
func registeredResult(frame *ResultCall) *sharedResult {
	return &sharedResult{resultCall: frame, registered: true}
}

// newRegistrationTestCache is an empty cache for the tests that register
// results as production does.
func newRegistrationTestCache(t *testing.T) *Cache {
	t.Helper()
	c, err := NewCache(cacheTestContext(t.Context()), "", nil, nil)
	require.NoError(t, err)
	return c
}

// registerFrameResult registers a new result that holds frame, in the order
// production does: its frame is stored, then its ID is taken and
// putResultLocked called, under egraphMu.
func registerFrameResult(c *Cache, frame *ResultCall) *sharedResult {
	res := &sharedResult{}
	res.storeResultCall(frame)
	c.egraphMu.Lock()
	defer c.egraphMu.Unlock()
	c.initEgraphLocked()
	res.id = c.takeResultIDs(1)
	c.putResultLocked(res)
	return res
}

// frameReferencing is a frame, not a Module's, whose one argument references
// the result id.
func frameReferencing(id sharedResultID) *ResultCall {
	return &ResultCall{Args: []*ResultCallArg{{Value: moduleRefLiteral(uint64(id), nil)}}}
}

// moduleRefLiteral is a literal referencing result id, with its frame inline
// when inline is set.
func moduleRefLiteral(id uint64, inline *ResultCall) *ResultCallLiteral {
	return &ResultCallLiteral{
		Kind:      ResultCallLiteralKindResultRef,
		ResultRef: &ResultCallRef{ResultID: id, Call: inline},
	}
}

// moduleFrame is a Module-typed frame whose arguments reference ids.
func moduleFrame(ids ...uint64) *ResultCall {
	frame := &ResultCall{Type: &ResultCallType{NamedType: "Module"}}
	for _, id := range ids {
		frame.Args = append(frame.Args, &ResultCallArg{Value: moduleRefLiteral(id, nil)})
	}
	return frame
}

// walkedModuleResultIDs is what ModuleResultIDs replaces: the Module results
// WalkResultCall visits, each once, in visiting order.
func walkedModuleResultIDs(c *Cache, root *ResultCall) ([]uint64, error) {
	var ids []uint64
	seen := map[uint64]struct{}{}
	err := c.WalkResultCall(root, func(ref *ResultCallRef, frame *ResultCall) error {
		if ref.ResultID == 0 || frame.Type == nil || frame.Type.NamedType != "Module" {
			return nil
		}
		if _, ok := seen[ref.ResultID]; !ok {
			seen[ref.ResultID] = struct{}{}
			ids = append(ids, ref.ResultID)
		}
		return nil
	})
	return ids, err
}

func requireModuleResultIDsMatchWalk(t *testing.T, c *Cache, root *ResultCall) {
	t.Helper()
	want, wantErr := walkedModuleResultIDs(c, root)
	got, err := c.ModuleResultIDs(t.Context(), root)
	if wantErr != nil {
		require.Error(t, err)
		return
	}
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestModuleResultIDsMatchesWalk(t *testing.T) {
	c := &Cache{resultsByID: map[sharedResultID]*sharedResult{}}
	for id := sharedResultID(1); id <= 5; id++ {
		c.resultsByID[id] = &sharedResult{resultCall: moduleFrame()}
	}
	inline := &ResultCall{
		Receiver: &ResultCallRef{ResultID: 3},
		Args:     []*ResultCallArg{{Value: moduleRefLiteral(2, nil)}},
	}
	root := &ResultCall{
		Module:   &ResultCallModule{ResultRef: &ResultCallRef{ResultID: 1}},
		Receiver: &ResultCallRef{Call: inline},
		Args: []*ResultCallArg{
			nil,
			{Name: "list", Value: &ResultCallLiteral{
				Kind: ResultCallLiteralKindList,
				ListItems: []*ResultCallLiteral{
					moduleRefLiteral(3, nil),
					moduleRefLiteral(4, c.resultsByID[4].resultCall),
					moduleRefLiteral(0, inline),
				},
			}},
		},
		ImplicitInputs: []*ResultCallArg{
			{Name: "object", Value: &ResultCallLiteral{
				Kind: ResultCallLiteralKindObject,
				ObjectFields: []*ResultCallArg{
					nil,
					{Value: moduleRefLiteral(5, nil)},
					{Value: moduleRefLiteral(0, nil)},
				},
			}},
		},
	}

	// The second call answers from the memo.
	for range 2 {
		requireModuleResultIDsMatchWalk(t, c, root)
	}
	ids, err := c.ModuleResultIDs(t.Context(), root)
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 3, 2, 4, 5}, ids)
}

func TestModuleResultIDsMatchesWalkOnSharedGraphs(t *testing.T) {
	rng := rand.New(rand.NewSource(71))
	for range 200 {
		c := &Cache{resultsByID: map[sharedResultID]*sharedResult{}}
		var frames []*ResultCall
		for i := range 40 {
			frame := &ResultCall{}
			if rng.Intn(3) == 0 {
				frame.Type = &ResultCallType{NamedType: "Module"}
			}
			for j := 0; i > 0 && j < rng.Intn(7); j++ {
				k := rng.Intn(i)
				ref := &ResultCallRef{ResultID: uint64(k + 1)}
				if rng.Intn(3) == 0 {
					ref.Call = frames[k]
					if rng.Intn(2) == 0 {
						ref.ResultID = 0
					}
				}
				frame.Args = append(frame.Args, &ResultCallArg{Value: &ResultCallLiteral{
					Kind:      ResultCallLiteralKindResultRef,
					ResultRef: ref,
				}})
			}
			frames = append(frames, frame)
			c.resultsByID[sharedResultID(i+1)] = &sharedResult{resultCall: frame}
		}
		// Memoize subgraphs first, in an order unrelated to the walk's.
		for _, i := range rng.Perm(len(frames)) {
			requireModuleResultIDsMatchWalk(t, c, frames[i])
		}
		for _, frame := range frames {
			requireModuleResultIDsMatchWalk(t, c, frame)
		}
	}
}

func TestModuleResultIDsAfterFrameReplacement(t *testing.T) {
	c := &Cache{resultsByID: map[sharedResultID]*sharedResult{
		1: registeredResult(moduleFrame(2)),
		2: registeredResult(moduleFrame()),
		3: registeredResult(moduleFrame()),
	}}
	root := &ResultCall{Receiver: &ResultCallRef{ResultID: 1}}
	requireModuleResultIDsMatchWalk(t, c, root)

	// A referenced result's frame is replaced by one referencing another module.
	oldGen := registeredFrameReplacements.Load()
	c.resultsByID[1].storeResultCall(moduleFrame(3))
	requireModuleResultIDsMatchWalk(t, c, root)

	// A memo computed before the replacement but stored after it isn't served.
	root.moduleResultIDs.Store(&moduleResultIDsMemo{gen: oldGen, ids: []uint64{1, 2}})
	ids, err := c.ModuleResultIDs(t.Context(), root)
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 3}, ids)

	// A referenced result without a frame is an error, as in the walk.
	c.resultsByID[1].storeResultCall(nil)
	_, err = c.ModuleResultIDs(t.Context(), root)
	require.Error(t, err)

	c.resultsByID[1].storeResultCall(moduleFrame(2))
	requireModuleResultIDsMatchWalk(t, c, root)
}

// Removing a result from the cache starts no new frame generation, so the
// memos of frames that don't reference it survive it. A session's release
// removes many results, so otherwise no memo would survive from one build to
// the next.
func TestModuleResultIDsSurviveResultRemoval(t *testing.T) {
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	unrelated, err := c.GetOrInitCall(ctx, cacheTestSessionID(t, ctx), noopTypeResolver{}, &CallRequest{ResultCall: cacheTestIntCall("unrelated")}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(cacheTestIntCall("unrelated"), 1), nil
	})
	require.NoError(t, err)
	unrelatedShared := unrelated.cacheSharedResult()
	unrelatedID := unrelatedShared.id
	require.NotZero(t, unrelatedID)

	c.egraphMu.Lock()
	c.resultsByID[1001] = &sharedResult{id: 1001, resultCall: moduleFrame(1002)}
	c.resultsByID[1002] = &sharedResult{id: 1002, resultCall: moduleFrame()}
	c.egraphMu.Unlock()
	root := &ResultCall{Receiver: &ResultCallRef{ResultID: 1001}}
	requireModuleResultIDsMatchWalk(t, c, root)

	cacheTestReleaseSession(t, c, ctx)
	c.egraphMu.RLock()
	_, stillThere := c.resultsByID[unrelatedID]
	c.egraphMu.RUnlock()
	require.False(t, stillThere, "the session's release removes its result")
	require.Nil(t, unrelatedShared.loadResultCall(), "removal clears the result's frame")

	r := newModuleIDsRebuild(t.Context(), registeredFrameReplacements.Load())
	ids, _, err := c.moduleResultIDs(root, r)
	require.NoError(t, err)
	require.Equal(t, []uint64{1001, 1002}, ids)
	require.Zero(t, r.computed, "the memos computed before the removal are served")
}

func TestModuleResultIDsStoresNoMemoInCycle(t *testing.T) {
	a, b := moduleFrame(2), moduleFrame(1, 3)
	c := &Cache{resultsByID: map[sharedResultID]*sharedResult{
		1: {resultCall: a},
		2: {resultCall: b},
		3: {resultCall: moduleFrame()},
	}}
	for range 2 {
		requireModuleResultIDsMatchWalk(t, c, a)
		requireModuleResultIDsMatchWalk(t, c, b)
	}
	require.Nil(t, a.moduleResultIDs.Load())
	require.Nil(t, b.moduleResultIDs.Load())
}

func TestModuleResultIDsDuringFrameReplacement(t *testing.T) {
	c := &Cache{resultsByID: map[sharedResultID]*sharedResult{
		1: registeredResult(moduleFrame(2)),
		2: registeredResult(moduleFrame()),
		3: registeredResult(moduleFrame()),
	}}
	root := &ResultCall{Receiver: &ResultCallRef{ResultID: 1}}

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				ids, err := c.ModuleResultIDs(t.Context(), root)
				if err != nil || len(ids) != 2 || ids[0] != 1 || (ids[1] != 2 && ids[1] != 3) {
					t.Errorf("got %v, %v; want [1 2] or [1 3]", ids, err)
					return
				}
			}
		}()
	}
	for j := range 100 {
		c.resultsByID[1].storeResultCall(moduleFrame(uint64(2 + j%2)))
	}
	wg.Wait()
	requireModuleResultIDsMatchWalk(t, c, root)
}

// moduleLadder is a ladder of Module frames, each referencing the one below
// twice, so every frame below the top is shared by two paths; the bottom
// references itself, a cycle under all of them.
func moduleLadder(depth int) (*Cache, *ResultCall) {
	c := &Cache{resultsByID: map[sharedResultID]*sharedResult{}}
	var top *ResultCall
	for i := depth; i >= 0; i-- {
		below := uint64(i + 2)
		if i == depth {
			below = uint64(i + 1)
		}
		frame := moduleFrame(below, below)
		c.resultsByID[sharedResultID(i+1)] = &sharedResult{resultCall: frame}
		top = frame
	}
	return c, top
}

func TestModuleResultIDsComputesEachFrameOnceUnderACycle(t *testing.T) {
	const depth = 30
	c, top := moduleLadder(depth)

	// Frames under a cycle can't be memoized, but one rebuild still computes
	// each of them once; computing them once per path would be 2^30 here.
	r := newModuleIDsRebuild(t.Context(), registeredFrameReplacements.Load())
	_, _, err := c.moduleResultIDs(top, r)
	require.NoError(t, err)
	require.Equal(t, depth+1, r.computed)

	requireModuleResultIDsMatchWalk(t, c, top)
}

// TestModuleResultIDsComputesEachFrameOnceAcrossGenerations runs rebuilds of
// two roots sharing a graph while frames elsewhere keep being replaced. Each
// rebuild's memo slots can then be overwritten by a rebuild of another
// generation, but no rebuild may compute a frame twice.
func TestModuleResultIDsComputesEachFrameOnceAcrossGenerations(t *testing.T) {
	const depth = 32
	c := &Cache{resultsByID: map[sharedResultID]*sharedResult{}}
	var roots [2]*ResultCall
	var below [2]uint64
	for level := 0; level <= depth; level++ {
		var next [2]uint64
		for side := range 2 {
			frame := &ResultCall{Type: &ResultCallType{NamedType: "Module"}}
			if level > 0 {
				// Each frame references both frames of the level below, in an
				// order that differs by side.
				frame.Args = []*ResultCallArg{
					{Value: moduleRefLiteral(below[side], nil)},
					{Value: moduleRefLiteral(below[1-side], nil)},
				}
			}
			id := uint64(level*2 + side + 1)
			c.resultsByID[sharedResultID(id)] = &sharedResult{resultCall: frame}
			next[side] = id
			roots[side] = frame
		}
		below = next
	}
	frames := 2*depth + 2

	unrelated := registeredResult(&ResultCall{})
	stop := make(chan struct{})
	replaced := make(chan struct{})
	go func() {
		defer close(replaced)
		for {
			select {
			case <-stop:
				return
			default:
				unrelated.storeResultCall(&ResultCall{})
			}
		}
	}()

	var wg sync.WaitGroup
	for side := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				r := newModuleIDsRebuild(t.Context(), registeredFrameReplacements.Load())
				if _, _, err := c.moduleResultIDs(roots[side], r); err != nil {
					t.Error(err)
					return
				}
				if r.computed > frames {
					t.Errorf("one rebuild computed %d frames; only %d are reachable", r.computed, frames)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-replaced
	for side := range 2 {
		requireModuleResultIDsMatchWalk(t, c, roots[side])
	}
}

func TestModuleResultIDsStopsWhenCanceled(t *testing.T) {
	c, top := moduleLadder(1000)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := c.ModuleResultIDs(ctx, top)
	require.ErrorIs(t, err, context.Canceled)
}

// TestModuleResultIDsRebuildKeepsItsFramesWhenMemosAreOverwritten forces the
// interleaving the stress test above only makes likely: a rebuild computes a
// subgraph, a rebuild of another generation overwrites the subgraph's memo
// slots, and the first rebuild reaches the subgraph again. It must not compute
// any of it twice.
func TestModuleResultIDsRebuildKeepsItsFramesWhenMemosAreOverwritten(t *testing.T) {
	const depth = 64
	c := &Cache{resultsByID: map[sharedResultID]*sharedResult{}}
	var sub *ResultCall
	for i := depth; i >= 0; i-- {
		var frame *ResultCall
		if i == depth {
			frame = moduleFrame()
		} else {
			frame = moduleFrame(uint64(i+2), uint64(i+2))
		}
		c.resultsByID[sharedResultID(i+1)] = &sharedResult{resultCall: frame}
		sub = frame
	}

	gen := registeredFrameReplacements.Load()
	a := newModuleIDsRebuild(t.Context(), gen)
	_, _, err := c.moduleResultIDs(sub, a)
	require.NoError(t, err)
	require.Equal(t, depth+1, a.computed)

	// Another generation's rebuild overwrites every memo slot in the subgraph.
	b := newModuleIDsRebuild(t.Context(), gen+1)
	_, _, err = c.moduleResultIDs(sub, b)
	require.NoError(t, err)

	// Reaching the subgraph again from a new parent computes only the parent.
	parent := &ResultCall{Receiver: &ResultCallRef{ResultID: 1}}
	_, _, err = c.moduleResultIDs(parent, a)
	require.NoError(t, err)
	require.Equal(t, depth+2, a.computed)
}

// A registered result's frame is replaced by one that references another
// Module result. What the walk memoized about it must expire, so that
// ModuleResultIDs of a graph through it returns the new Module. This is the
// guard on the memo's guarantee: a rule that skipped a generation it should
// start fails here.
func TestModuleResultIDsAfterRegisteredResultReferencesAnotherModule(t *testing.T) {
	c := newRegistrationTestCache(t)
	m1 := registerFrameResult(c, moduleFrame())
	m2 := registerFrameResult(c, moduleFrame())
	held := registerFrameResult(c, frameReferencing(m1.id))
	root := &ResultCall{Receiver: &ResultCallRef{ResultID: uint64(held.id)}}

	ids, err := c.ModuleResultIDs(t.Context(), root)
	require.NoError(t, err)
	require.Equal(t, []uint64{uint64(m1.id)}, ids)
	require.NotNil(t, root.moduleResultIDs.Load(), "the first call memoized the root")
	requireModuleResultIDsMatchWalk(t, c, root)

	registeredBefore, allBefore := registeredFrameReplacements.Load(), resultCallFrameGeneration.Load()
	held.storeResultCall(frameReferencing(m2.id))
	require.Equal(t, registeredBefore+1, registeredFrameReplacements.Load())
	require.Equal(t, allBefore+1, resultCallFrameGeneration.Load())

	ids, err = c.ModuleResultIDs(t.Context(), root)
	require.NoError(t, err)
	require.Equal(t, []uint64{uint64(m2.id)}, ids)
	requireModuleResultIDsMatchWalk(t, c, root)
}

// Replacing the frame of a result that is not registered starts no generation
// for the module-ID memos, and a call over a graph that doesn't reach it
// computes only its root. It does start one for the content-preferred digest's
// memos (resultCallFrameGeneration), which keep today's behavior. This is the
// test that fails on a counter that moves for every replacement.
func TestModuleResultIDsUnregisteredReplacementStartsNoGeneration(t *testing.T) {
	c := newRegistrationTestCache(t)
	m := registerFrameResult(c, moduleFrame())
	held := registerFrameResult(c, frameReferencing(m.id))
	rootOf := func() *ResultCall { return &ResultCall{Receiver: &ResultCallRef{ResultID: uint64(held.id)}} }

	ids, err := c.ModuleResultIDs(t.Context(), rootOf())
	require.NoError(t, err)
	require.Equal(t, []uint64{uint64(m.id)}, ids)

	// The attach path does this to a result that has no ID yet: it stores a
	// normalized copy of the frame the result already holds.
	loose := &sharedResult{}
	loose.storeResultCall(moduleFrame())
	registeredBefore, allBefore := registeredFrameReplacements.Load(), resultCallFrameGeneration.Load()
	loose.storeResultCall(moduleFrame())
	require.Equal(t, registeredBefore, registeredFrameReplacements.Load())
	require.Equal(t, allBefore+1, resultCallFrameGeneration.Load())

	r := newModuleIDsRebuild(t.Context(), registeredFrameReplacements.Load())
	ids, _, err = c.moduleResultIDs(rootOf(), r)
	require.NoError(t, err)
	require.Equal(t, []uint64{uint64(m.id)}, ids)
	require.Equal(t, 1, r.computed, "only the new root is computed; the memos of the graph below it survived")
}

// A result removed from the cache stays registered, so replacing its frame
// still starts a generation. It is the safe side: nothing can read its frame
// by ID any more, and the generation moves anyway. Removal usually clears the
// frame first (dropResultCall), so the next store replaces nothing and starts
// no generation, as before; removeResultFromEgraphLocked's last-entry path
// deletes the result with its frame in place, which this test does.
func TestModuleResultIDsRemovedResultReplacementStillStartsGeneration(t *testing.T) {
	c := newRegistrationTestCache(t)
	res := registerFrameResult(c, moduleFrame())
	c.egraphMu.Lock()
	c.deleteResultLocked(res)
	c.egraphMu.Unlock()
	require.Nil(t, c.resultCallByResultID(res.id))

	before := registeredFrameReplacements.Load()
	res.storeResultCall(moduleFrame())
	require.Equal(t, before+1, registeredFrameReplacements.Load())
}

// A registrar, a walker and a storer race on one result, many times over:
//
//   - the registrar gives an unregistered result its ID and registers it, as
//     production does (the ID is written under egraphMu, not under the result's
//     frame lock);
//   - the walker calls ModuleResultIDs on a root that references the result by
//     ID, so it memoizes the root from whichever frame it reads;
//   - the storer replaces the result's frame by one that references another
//     Module.
//
// Once all three are done, ModuleResultIDs must return the new Module,
// whichever order they ran in: if the walker read the old frame, the
// replacement must have started a generation. The limit of this test: -race
// catches an unsynchronized read, and the ordering argument rules out a
// decision taken before the lock. Under -race (which CI runs this package
// with) it fails if storeResultCall reads the registered state outside
// resultCallMu, or putResultLocked writes it outside the lock: a plain read of
// the ID races with the registrar's write, because putResultLocked's callers
// write the ID under egraphMu alone. It does not by itself catch a decision
// taken before storeResultCall takes resultCallMu, which gives a stale answer
// only on some interleavings. What rules that out is the ordering argument at
// registeredFrameReplacements.
func TestModuleResultIDsRegistrationRacesFrameReplacement(t *testing.T) {
	c := newRegistrationTestCache(t)
	m1 := registerFrameResult(c, moduleFrame())
	m2 := registerFrameResult(c, moduleFrame())
	want := [2][]uint64{{uint64(m1.id)}, {uint64(m2.id)}}

	for round := range 400 {
		c.egraphMu.Lock()
		c.initEgraphLocked()
		id := c.takeResultIDs(1)
		c.egraphMu.Unlock()
		res := &sharedResult{}
		res.storeResultCall(frameReferencing(m1.id))
		root := &ResultCall{Receiver: &ResultCallRef{ResultID: uint64(id)}}

		start := make(chan struct{})
		registered, replaced := make(chan struct{}), make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { // the registrar
			defer wg.Done()
			defer close(registered)
			<-start
			c.egraphMu.Lock()
			res.id = id
			c.putResultLocked(res)
			c.egraphMu.Unlock()
		}()
		go func() { // the walker
			defer wg.Done()
			<-start
			for done := false; !done; {
				select {
				case <-registered:
					select {
					case <-replaced:
						done = true
					default:
					}
				default:
				}
				// Before the registration the call fails: no frame is found by the ID.
				if ids, err := c.ModuleResultIDs(t.Context(), root); err == nil {
					if !slices.Equal(ids, want[0]) && !slices.Equal(ids, want[1]) {
						t.Errorf("round %d: got %v, want %v or %v", round, ids, want[0], want[1])
						return
					}
				}
			}
		}()
		go func() { // the storer
			defer wg.Done()
			defer close(replaced)
			<-start
			res.storeResultCall(frameReferencing(m2.id))
		}()
		close(start)
		wg.Wait()

		ids, err := c.ModuleResultIDs(t.Context(), root)
		require.NoError(t, err)
		require.Equal(t, want[1], ids, "round %d: the replacement is not seen", round)
	}
}
