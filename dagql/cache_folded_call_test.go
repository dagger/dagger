package dagql

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// foldedTestTreeFrame is the call "tree" of ref, a receiver.
func foldedTestTreeFrame(ref string) *ResultCall {
	frame := callRecordTestFrame("tree")
	frame.Args = []*ResultCallArg{{Name: "ref", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: ref}}}
	return frame
}

// foldedTestFileFrame is the call "file" on the receiver of ref.
func foldedTestFileFrame(ref string) *ResultCall {
	frame := callRecordTestFrame("file")
	frame.Receiver = &ResultCallRef{Call: foldedTestTreeFrame(ref)}
	// As Directory.file declares.
	frame.FollowsFromInputs = true
	return frame
}

// foldedTestRun makes the call of frame on c in session, giving its result
// text as its value and, unless it is empty, contentDigest as its content.
func foldedTestRun(t *testing.T, ctx context.Context, c *Cache, srv *Server, session string, persistable bool, frame *ResultCall, text string, contentDigest digest.Digest) AnyResult {
	t.Helper()
	got, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame.clone(), IsPersistable: persistable},
		func(ctx context.Context) (AnyResult, error) {
			res, err := NewResultForCall(&transferTestValue{Text: text}, frame.clone())
			if err != nil || contentDigest == "" {
				return res, err
			}
			return res.WithContentDigestAny(ctx, contentDigest)
		})
	require.NoError(t, err)
	return got
}

func foldedTestRecipe(t *testing.T, c *Cache, res AnyResult) digest.Digest {
	t.Helper()
	recipe, err := res.cacheSharedResult().loadResultCall().deriveRecipeDigest(c)
	require.NoError(t, err)
	return recipe
}

// foldedTestRow is what a store learns from one span of
// producer's cache: the entry's recipe, the call's request, term
// and content, what the call declares when the entry is its own, and the call
// itself when it returned an entry of another recipe.
func foldedTestRow(t *testing.T, producer *Cache, recipe digest.Digest, frame *ResultCall, content digest.Digest, executed bool) Observation {
	t.Helper()
	request, err := frame.deriveRecipeDigest(producer)
	require.NoError(t, err)
	self, refs, err := frame.selfDigestAndInputRefs(producer)
	require.NoError(t, err)
	term := &RemoteTerm{Self: self}
	for _, ref := range refs {
		input, err := ref.inputDigest(producer)
		require.NoError(t, err)
		term.Inputs = append(term.Inputs, input)
	}
	desc := Observation{Recipe: recipe, Request: request, Term: term, ContentDigest: content, Executed: executed, CallRow: request == recipe}
	if executed {
		require.Equal(t, recipe, request, "an executed call returned its own entry")
		desc.FollowsFromInputs = frame.FollowsFromInputs
	} else {
		require.NotEqual(t, recipe, request, "a repeated ask returned another entry")
		pb, err := frame.callPB(producer)
		require.NoError(t, err)
		desc.Call, err = pb.Encode()
		require.NoError(t, err)
	}
	return desc
}

// foldedTestEngine is an engine cache that ran the call "file" of ref, and
// its receiver, giving the file content, and the entry the call made.
func foldedTestEngine(t *testing.T, ref string, content digest.Digest) (*Cache, AnyResult) {
	t.Helper()
	ctx, c, srv := transferTestCache(t)
	foldedTestRun(t, ctx, c, srv, "test-session", true, foldedTestTreeFrame(ref), "tree "+ref, "")
	return c, foldedTestRun(t, ctx, c, srv, "test-session", true, foldedTestFileFrame(ref), "file", content)
}

// foldedTestStored is a store that has the records of an engine that ran the
// call "file" of "a", and its receiver, and the store's numbers of both, the
// file's first.
func foldedTestStored(t *testing.T, content digest.Digest) (*testStore, []uint64) {
	t.Helper()
	ctx, producer, srv := transferTestCache(t)
	tree := foldedTestRun(t, ctx, producer, srv, "test-session", true, foldedTestTreeFrame("a"), "tree a", "")
	file := foldedTestRun(t, ctx, producer, srv, "test-session", true, foldedTestFileFrame("a"), "file", content)
	store := newTestStore(t)
	return store, store.merge(exportTestBundle(t, ctx, producer, file, tree))
}

// foldedTestFresh is a fresh engine cache that merged the store's bundle of
// the entries numbered roots.
func foldedTestFresh(t *testing.T, store *testStore, roots []uint64) (context.Context, *Cache, *Server) {
	t.Helper()
	ctx, c, srv := transferTestCache(t)
	_, err := c.MergeValues(ctx, CloudCacheID, store.bundle(roots...))
	require.NoError(t, err)
	return ctx, c, srv
}

// foldedTestRuns reports whether c runs the call of frame, rather than
// hitting it.
func foldedTestRuns(t *testing.T, ctx context.Context, c *Cache, srv *Server, frame *ResultCall, contentDigest digest.Digest) bool {
	t.Helper()
	ran := false
	_, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame.clone(), IsPersistable: true},
		func(ctx context.Context) (AnyResult, error) {
			ran = true
			res, err := NewResultForCall(&transferTestValue{Text: "ran again"}, frame.clone())
			if err != nil || contentDigest == "" {
				return res, err
			}
			return res.WithContentDigestAny(ctx, contentDigest)
		})
	require.NoError(t, err)
	return ran
}

// A call that ran and made an entry of its own, with the content of an entry
// that the store has, is kept on that entry once it runs again: a fresh engine
// that is sent the entry with the call hits it.
func TestAFreshEngineHitsAFoldedCall(t *testing.T) {
	t.Parallel()
	content := digest.FromString("file content")
	store, roots := foldedTestStored(t, content)
	engine, file := foldedTestEngine(t, "t", content)
	store.keep(roots[0], foldedTestRow(t, engine, foldedTestRecipe(t, engine, file), foldedTestFileFrame("t"), content, true))
	require.Len(t, store.entry(roots[0]).calls, 1)

	ctx, fresh, srv := foldedTestFresh(t, store, roots)
	require.False(t, foldedTestRuns(t, ctx, fresh, srv, foldedTestFileFrame("a"), ""), "the stored call hits")
	foldedTestRun(t, ctx, fresh, srv, "test-session", true, foldedTestTreeFrame("t"), "tree t", "")
	require.False(t, foldedTestRuns(t, ctx, fresh, srv, foldedTestFileFrame("t"), ""), "the folded call hits")
}

// A kept call names its inputs by their recipes, which two runs of one step
// share though their results can differ. So a folded call kept from runs over
// one file also answers on an engine whose run of the receiver gave another,
// where it ran before the store kept it. A call that returned another entry is
// answered the same way.
func TestAKeptFoldedCallAnswersOverAnotherRunOfItsReceiver(t *testing.T) {
	t.Parallel()
	content := digest.FromString("file content")
	store, roots := foldedTestStored(t, content)
	engine, file := foldedTestEngine(t, "r", content)
	store.keep(roots[0], foldedTestRow(t, engine, foldedTestRecipe(t, engine, file), foldedTestFileFrame("r"), content, true))

	ctx, fresh, srv := foldedTestFresh(t, store, roots)
	foldedTestRun(t, ctx, fresh, srv, "test-session", true, foldedTestTreeFrame("r"), "another tree r", "")
	got, err := fresh.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: foldedTestFileFrame("r"), IsPersistable: true},
		func(context.Context) (AnyResult, error) {
			return NewResultForCall(&transferTestValue{Text: "another file"}, foldedTestFileFrame("r"))
		})
	require.NoError(t, err)
	value, ok := UnwrapAs[*transferTestValue](got)
	require.True(t, ok)
	require.Equal(t, "file", value.Text, "the engine is answered with the other run's file")
}

// A fresh engine hits a folded call already after its first run, of which the
// store keeps nothing, if the store keeps a call made on its result: a bundle
// names that one's input by the folded call's recipe and by the stored entry's,
// as equal.
func TestAFreshEngineHitsAFoldedCallThatAKeptCallNames(t *testing.T) {
	t.Parallel()
	copyFrame := func(ref string) *ResultCall {
		frame := callRecordTestFrame("copy")
		frame.Receiver = &ResultCallRef{Call: foldedTestFileFrame(ref)}
		return frame
	}
	content := digest.FromString("file content")
	ctx, first, srv := transferTestCache(t)
	tree := foldedTestRun(t, ctx, first, srv, "test-session", true, foldedTestTreeFrame("a"), "tree a", "")
	file := foldedTestRun(t, ctx, first, srv, "test-session", true, foldedTestFileFrame("a"), "file", content)
	copied := foldedTestRun(t, ctx, first, srv, "test-session", true, copyFrame("a"), "copy", "")
	store := newTestStore(t)
	roots := store.merge(exportTestBundle(t, ctx, first, copied, file, tree))
	recipeCopy := foldedTestRecipe(t, first, copied)

	// The second engine runs the file of another tree, and its copy hits.
	ctx, second, srv := foldedTestFresh(t, store, roots)
	foldedTestRun(t, ctx, second, srv, "test-session", true, foldedTestTreeFrame("t"), "tree t", "")
	require.True(t, foldedTestRuns(t, ctx, second, srv, foldedTestFileFrame("t"), content), "nothing says yet that t's file is a's")
	fileT := foldedTestRun(t, ctx, second, srv, "test-session", true, foldedTestFileFrame("t"), "", "")
	copyT := foldedTestRun(t, ctx, second, srv, "test-session", true, copyFrame("t"), "another copy", "")
	require.Equal(t, recipeCopy, foldedTestRecipe(t, second, copyT), "t's copy returned a's")
	// The store learns that t's file is a's, by their content, and keeps the
	// copy's call, which hit. It doesn't keep the file's, which ran once.
	store.join(foldedTestRecipe(t, second, fileT), content)
	store.observe(foldedTestRow(t, second, recipeCopy, copyFrame("t"), "", false))
	require.Empty(t, store.entry(roots[1]).calls)
	require.Len(t, store.entry(roots[0]).calls, 1)

	ctx, fresh, srv := foldedTestFresh(t, store, roots)
	require.False(t, foldedTestRuns(t, ctx, fresh, srv, foldedTestFileFrame("t"), ""), "the folded call hits")
}

// The local cache hits a folded call after the call's own entry has gone, on
// the engine that ran it and across a restart: the class keeps the call's
// recipe, which finds the entry that is left, and the call's term.
func TestAnEngineHitsACallWhoseOwnEntryIsGone(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		name := "the engine that ran it"
		if restart {
			name = "after a restart"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := cacheTestContext(t.Context())
			path := filepath.Join(t.TempDir(), "cache.db")
			content := digest.FromString("file content")
			open := func() (context.Context, *Cache, *Server) {
				t.Helper()
				c, err := NewCache(ctx, path, nil, nil)
				require.NoError(t, err)
				srv := newDagqlServerForTest(t, &persistCodecRoot{})
				srv.InstallObject(NewClass(srv, ClassOpts[*transferTestValue]{}))
				return srvToContext(ContextWithCache(ctx, c), srv), c, srv
			}

			engineCtx, engine, srv := open()
			foldedTestRun(t, engineCtx, engine, srv, "test-session", true, foldedTestTreeFrame("a"), "tree a", "")
			foldedTestRun(t, engineCtx, engine, srv, "test-session", true, foldedTestTreeFrame("t"), "tree t", "")
			fileA := foldedTestRun(t, engineCtx, engine, srv, "test-session", true, foldedTestFileFrame("a"), "file", content)
			fileT := foldedTestRun(t, engineCtx, engine, srv, "session-t", false, foldedTestFileFrame("t"), "file", content)
			idA, idT := fileA.cacheSharedResult().id, fileT.cacheSharedResult().id
			require.NotEqual(t, idA, idT, "each call made an entry of its own")
			recipeT := foldedTestRecipe(t, engine, fileT)
			require.NoError(t, engine.ReleaseSession(ctx, "session-t"))
			require.Nil(t, entryForTest(engine, uint64(idT)), "t's entry went with its session")

			if restart {
				require.NoError(t, engine.ReleaseSession(ctx, "test-session"))
				require.NoError(t, engine.Close(context.Background()))
				engineCtx, engine, srv = open()
				require.Equal(t, CachePersistenceResetNone, engine.PersistenceResetReason())
			}
			t.Cleanup(func() { require.NoError(t, engine.CloseDiscardingPersistence()) })
			engine.egraphMu.RLock()
			posted := engine.foundByForTest(recipeT.String())
			engine.egraphMu.RUnlock()
			t.Logf("entries that t's recipe finds: %v (a's is %d)", posted, idA)

			require.False(t, foldedTestRuns(t, engineCtx, engine, srv, foldedTestTreeFrame("t"), ""), "t's receiver hits")
			require.False(t, foldedTestRuns(t, engineCtx, engine, srv, foldedTestFileFrame("t"), ""), "t's call hits, though its own entry is gone")
		})
	}
}

// Whether a fresh engine can hit a folded call by its term, the term being the
// call's own shape over its receiver's class. The bundle teaches a term only
// over the receivers of the calls it carries, so the call of t hits only when
// the fresh engine puts t's receiver in the class of a's: when the two
// receivers have equal content, whether t's receiver is a record the fresh
// engine merges or one it computes itself. The two receivers run on engines of
// their own, so neither engine can hit the other's call.
func TestAFreshEnginesFoldedCallHitsByItsTermOnlyOverAnEqualReceiver(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// equalReceivers gives t's receiver the content of a's.
		equalReceivers bool
		// sendReceiver has the store have t's receiver and send it.
		sendReceiver bool
		wantHit      bool
	}{
		{name: "different receiver, sent", equalReceivers: false, sendReceiver: true, wantHit: false},
		{name: "different receiver, computed", equalReceivers: false, sendReceiver: false, wantHit: false},
		{name: "equal receiver, sent", equalReceivers: true, sendReceiver: true, wantHit: true},
		{name: "equal receiver, computed", equalReceivers: true, sendReceiver: false, wantHit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			aCtx, engineA, srvA := transferTestCache(t)
			tCtx, engineT, srvT := transferTestCache(t)
			content := digest.FromString("file content")
			treeContentA, treeContentT := digest.FromString("tree content a"), digest.FromString("tree content t")
			if tc.equalReceivers {
				treeContentT = treeContentA
			}
			treeA := foldedTestRun(t, aCtx, engineA, srvA, "test-session", true, foldedTestTreeFrame("a"), "tree a", treeContentA)
			fileA := foldedTestRun(t, aCtx, engineA, srvA, "test-session", true, foldedTestFileFrame("a"), "file", content)
			treeT := foldedTestRun(t, tCtx, engineT, srvT, "test-session", true, foldedTestTreeFrame("t"), "tree t", treeContentT)
			fileT := foldedTestRun(t, tCtx, engineT, srvT, "test-session", true, foldedTestFileFrame("t"), "file", content)
			recipeT := foldedTestRecipe(t, engineT, fileT)

			store := newTestStore(t)
			roots := store.merge(exportTestBundle(t, aCtx, engineA, fileA, treeA))
			if tc.sendReceiver {
				roots = append(roots, store.merge(exportTestBundle(t, tCtx, engineT, treeT))...)
			}
			bundle := store.bundle(roots...)
			require.Empty(t, bundle.Calls, "no kept call")
			require.NotContains(t, store.numbers, recipeT, "no record of t's call")
			freshCtx, fresh, freshSrv := transferTestCache(t)
			_, err := fresh.MergeValues(freshCtx, CloudCacheID, bundle)
			require.NoError(t, err)

			require.Equal(t, !tc.sendReceiver, foldedTestRuns(t, freshCtx, fresh, freshSrv, foldedTestTreeFrame("t"), treeContentT), "the engine computes the receiver it wasn't sent")
			require.False(t, foldedTestRuns(t, freshCtx, fresh, freshSrv, foldedTestFileFrame("a"), ""), "a's call hits")
			require.Equal(t, tc.wantHit, !foldedTestRuns(t, freshCtx, fresh, freshSrv, foldedTestFileFrame("t"), ""), "t's call")
		})
	}
}
