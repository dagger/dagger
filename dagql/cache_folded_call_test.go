package dagql

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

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

// foldedTestHolding is the holding the service derives from one span of
// producer's cache (callHolding): the entry's recipe, the call's request, term
// and content, what the call declares when the entry is its own, and the call
// itself when it returned an entry of another recipe.
func foldedTestHolding(t *testing.T, producer *Cache, recipe digest.Digest, frame *ResultCall, content digest.Digest, executed bool) RemoteHolding {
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
	desc := RemoteHolding{Recipe: recipe, Request: request, Term: term, ContentDigest: content, Executed: executed, CallRow: request == recipe}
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

// foldedTestAttach reports the holding of foldedTestHolding to the Cloud.
func foldedTestAttach(t *testing.T, cloudCtx context.Context, cloud, producer *Cache, holder CacheID, id sharedResultID, recipe digest.Digest, frame *ResultCall, content digest.Digest, executed bool) {
	t.Helper()
	_, err := cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: holder, Number: uint64(id)}, foldedTestHolding(t, producer, recipe, frame, content, executed))
	require.NoError(t, err)
}

// foldedTestEngine is an engine cache that ran the call "file" of ref, and
// its receiver, giving the file content, and the entry the call made.
func foldedTestEngine(t *testing.T, ref string, content digest.Digest) (*Cache, AnyResult) {
	t.Helper()
	ctx, c, srv := transferTestCache(t)
	foldedTestRun(t, ctx, c, srv, "test-session", true, foldedTestTreeFrame(ref), "tree "+ref, "")
	return c, foldedTestRun(t, ctx, c, srv, "test-session", true, foldedTestFileFrame(ref), "file", content)
}

// foldedTestStored merges into the Cloud the records of an engine that ran the
// call "file" of "a", and its receiver, and attaches the call's row. It returns
// the Cloud's numbers of both, the file's first.
func foldedTestStored(t *testing.T, cloudCtx context.Context, cloud *Cache, content digest.Digest) []uint64 {
	t.Helper()
	ctx, producer, srv := transferTestCache(t)
	tree := foldedTestRun(t, ctx, producer, srv, "test-session", true, foldedTestTreeFrame("a"), "tree a", "")
	file := foldedTestRun(t, ctx, producer, srv, "test-session", true, foldedTestFileFrame("a"), "file", content)
	merged := storedPersistenceTestMerge(t, cloudCtx, cloud, exportTestBundle(t, ctx, producer, file, tree))
	numberOf := map[digest.Digest]uint64{}
	for _, number := range merged {
		numberOf[storedTestRecipe(t, cloud, storedBundleTestEntry(cloud, number))] = number
	}
	recipe := foldedTestRecipe(t, producer, file)
	foldedTestAttach(t, cloudCtx, cloud, producer, "cache-a", file.cacheSharedResult().id, recipe, foldedTestFileFrame("a"), content, true)
	return []uint64{numberOf[recipe], numberOf[foldedTestRecipe(t, producer, tree)]}
}

// foldedTestFresh is a fresh engine cache that merged the Cloud's bundle of
// the entries numbered roots.
func foldedTestFresh(t *testing.T, cloudCtx context.Context, cloud *Cache, roots []uint64) (context.Context, *Cache, *Server) {
	t.Helper()
	built, err := cloud.StoredBundle(cloudCtx, roots, time.Now().Unix(), nil)
	require.NoError(t, err)
	ctx, c, srv := transferTestCache(t)
	_, err = c.MergeValues(ctx, CloudCacheID, built.Bundle)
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
// the Cloud stores, is kept on that entry when it runs again, so that the next
// fresh engine hits it. At its first run the Cloud keeps nothing: it only puts
// the call's recipe in the class of its content, where it stays after the
// call's own entry is collected, and after the Cloud restarts.
func TestTheCloudKeepsAFoldedCallThatRunsAgain(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		name := "the Cloud that saw the first run"
		if restart {
			name = "after the Cloud restarts"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "cloud.db")
			cloudCtx, cloud := storedPersistenceTestCloud(t, path)
			t.Cleanup(func() { require.NoError(t, cloud.CloseDiscardingPersistence()) })
			content := digest.FromString("file content")
			roots := foldedTestStored(t, cloudCtx, cloud, content)

			// The first run: no record of its entry reaches the Cloud.
			first, file := foldedTestEngine(t, "t", content)
			recipe := foldedTestRecipe(t, first, file)
			foldedTestAttach(t, cloudCtx, cloud, first, "cache-b", file.cacheSharedResult().id, recipe, foldedTestFileFrame("t"), content, true)
			require.Zero(t, keptCallCount(cloud, roots[0]), "a call's first run is not kept")
			candidates := cloud.ReleaseRemoteCache(cloudCtx, "cache-b").Candidates
			_, _, err := cloud.CollectRemoteHoldings(cloudCtx, candidates, nil)
			require.NoError(t, err)
			if restart {
				require.NoError(t, cloud.Close(cloudCtx))
				cloudCtx, cloud = storedPersistenceTestCloud(t, path)
			}

			// A fresh engine runs the call again.
			ctx, fresh, srv := foldedTestFresh(t, cloudCtx, cloud, roots)
			require.False(t, foldedTestRuns(t, ctx, fresh, srv, foldedTestFileFrame("a"), ""), "the stored call hits")
			foldedTestRun(t, ctx, fresh, srv, "test-session", true, foldedTestTreeFrame("t"), "tree t", "")
			again := foldedTestRun(t, ctx, fresh, srv, "test-session", true, foldedTestFileFrame("t"), "file", content)
			foldedTestAttach(t, cloudCtx, cloud, fresh, "cache-c", again.cacheSharedResult().id, recipe, foldedTestFileFrame("t"), content, true)
			require.Equal(t, 1, keptCallCount(cloud, roots[0]), "the Cloud keeps the call that ran again on the stored entry")

			// The next fresh engine hits it.
			ctx, fresh, srv = foldedTestFresh(t, cloudCtx, cloud, roots)
			foldedTestRun(t, ctx, fresh, srv, "test-session", true, foldedTestTreeFrame("t"), "tree t", "")
			require.False(t, foldedTestRuns(t, ctx, fresh, srv, foldedTestFileFrame("t"), ""), "the folded call hits")
		})
	}
}

// Two rows of one holding, as of a call and one that joined it, are one run.
// A row of another engine is another run, unless its call is one that is never
// kept.
func TestTheCloudKeepsNoFoldedCallThatRanOnceOrMustNotBeKept(t *testing.T) {
	t.Parallel()
	cloudCtx, cloud := storedPartTestCache(t, WithBlobStore())
	content := digest.FromString("file content")
	roots := foldedTestStored(t, cloudCtx, cloud, content)
	first, file := foldedTestEngine(t, "t", content)
	desc := foldedTestHolding(t, first, foldedTestRecipe(t, first, file), foldedTestFileFrame("t"), content, true)
	number := uint64(file.cacheSharedResult().id)

	for range 2 {
		_, err := cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-b", Number: number}, desc)
		require.NoError(t, err)
	}
	require.Zero(t, keptCallCount(cloud, roots[0]), "two rows of one holding are one run")

	for name, change := range map[CacheID]func(*RemoteHolding){
		"a hit on the call's own entry":              func(d *RemoteHolding) { d.Executed = false },
		"a call that doesn't follow from its inputs": func(d *RemoteHolding) { d.FollowsFromInputs = false },
		"a call with no content digest":              func(d *RemoteHolding) { d.ContentDigest = "" },
		"a call with an expiry":                      func(d *RemoteHolding) { d.ExpiresAtUnix = time.Now().Add(time.Hour).Unix() },
	} {
		never := desc
		change(&never)
		_, err := cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: name, Number: number}, never)
		require.NoError(t, err)
		require.Zero(t, keptCallCount(cloud, roots[0]), "%s is not kept", name)
	}

	reply, err := cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-c", Number: number}, desc)
	require.NoError(t, err)
	require.Equal(t, 1, keptCallCount(cloud, roots[0]), "another engine's run of the call is kept")
	require.Equal(t, roots[0], reply.KeptOn, "and the attach names the entry that keeps it")

	// The engine that ran it then hits its own entry: the row keeps nothing,
	// and names the entry that keeps the call, so that the service goes on
	// counting that entry as the call's.
	hit := desc
	hit.Executed = false
	for _, holder := range []CacheID{"cache-c", "cache-d"} {
		reply, err = cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: holder, Number: number}, hit)
		require.NoError(t, err)
		require.Equal(t, roots[0], reply.KeptOn, "a hit on the call's own entry, on %s", holder)
	}
	require.Equal(t, 1, keptCallCount(cloud, roots[0]))

	// So does a hit on another run of the same step, whose recipe differs from
	// the kept call's and whose term is the same.
	other := hit
	other.Recipe = digest.FromString("another run of the step")
	other.Request = other.Recipe
	_, err = cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-e", Number: number + 1}, other)
	require.NoError(t, err)
	reply, err = cloud.AttachRemoteHolding(cloudCtx, HolderKey{Cache: "cache-f", Number: number + 1}, other)
	require.NoError(t, err)
	require.Equal(t, roots[0], reply.KeptOn, "a hit on another run of the step")
	require.Equal(t, 1, keptCallCount(cloud, roots[0]))
}

// A kept call names its inputs by their recipes, which two runs of one step
// share though their results can differ. So a folded call kept from runs over
// one file also answers on an engine whose run of the receiver gave another,
// where it ran before the Cloud kept it. A call that returned another entry is
// answered the same way.
func TestAKeptFoldedCallAnswersOverAnotherRunOfItsReceiver(t *testing.T) {
	t.Parallel()
	cloudCtx, cloud := storedPartTestCache(t, WithBlobStore())
	content := digest.FromString("file content")
	roots := foldedTestStored(t, cloudCtx, cloud, content)
	for _, holder := range []CacheID{"cache-b", "cache-c"} {
		engine, file := foldedTestEngine(t, "r", content)
		foldedTestAttach(t, cloudCtx, cloud, engine, holder, file.cacheSharedResult().id, foldedTestRecipe(t, engine, file), foldedTestFileFrame("r"), content, true)
	}
	require.Equal(t, 1, keptCallCount(cloud, roots[0]), "the call ran twice over one file")

	ctx, fresh, srv := foldedTestFresh(t, cloudCtx, cloud, roots)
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

// The local cache hits a folded call after the call's own entry has gone, on
// the engine that ran it and across a restart: the class keeps the call's
// term, and a restart posts the class's entry under each of the class's
// digests, the call's recipe among them.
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
			require.Nil(t, storedBundleTestEntry(engine, uint64(idT)), "t's entry went with its session")

			if restart {
				require.NoError(t, engine.ReleaseSession(ctx, "test-session"))
				require.NoError(t, engine.Close(context.Background()))
				engineCtx, engine, srv = open()
				require.Equal(t, CachePersistenceResetNone, engine.PersistenceResetReason())
			}
			t.Cleanup(func() { require.NoError(t, engine.CloseDiscardingPersistence()) })
			engine.egraphMu.RLock()
			posted := slices.Collect(engine.egraphResultsByDigest.Items(recipeT.String()))
			engine.egraphMu.RUnlock()
			t.Logf("entries posted under t's recipe: %v (a's is %d)", posted, idA)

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
		// sendReceiver has the Cloud store t's receiver and send it.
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
			cloudCtx, cloud := storedPartTestCache(t, WithBlobStore())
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
			recipeA, recipeT := foldedTestRecipe(t, engineA, fileA), foldedTestRecipe(t, engineT, fileT)

			numberOf := map[digest.Digest]uint64{}
			merge := func(holder CacheID, bundle ValueBundle) {
				t.Helper()
				reply, err := cloud.MergeValues(cloudCtx, holder, bundle)
				require.NoError(t, err)
				for _, root := range reply.Imported() {
					numberOf[storedTestRecipe(t, cloud, storedBundleTestEntry(cloud, root.ResultID))] = root.ResultID
				}
			}
			merge("cache-a", exportTestBundle(t, aCtx, engineA, fileA, treeA))
			if tc.sendReceiver {
				merge("cache-t", exportTestBundle(t, tCtx, engineT, treeT))
			}
			foldedTestAttach(t, cloudCtx, cloud, engineA, "cache-a", fileA.cacheSharedResult().id, recipeA, foldedTestFileFrame("a"), content, true)
			foldedTestAttach(t, cloudCtx, cloud, engineT, "cache-t", fileT.cacheSharedResult().id, recipeT, foldedTestFileFrame("t"), content, true)

			var roots []uint64
			for _, number := range numberOf {
				roots = append(roots, number)
			}
			built, err := cloud.StoredBundle(cloudCtx, roots, time.Now().Unix(), nil)
			require.NoError(t, err)
			require.Empty(t, built.Bundle.Calls, "no kept call")
			for _, value := range built.Bundle.Values {
				if value.Record.Call == nil {
					continue
				}
				recipe, err := value.Record.Call.deriveRecipeDigest(cloud)
				require.NoError(t, err)
				require.NotEqual(t, recipeT, recipe, "no record of t's call")
			}
			freshCtx, fresh, freshSrv := transferTestCache(t)
			_, err = fresh.MergeValues(freshCtx, CloudCacheID, built.Bundle)
			require.NoError(t, err)

			require.Equal(t, !tc.sendReceiver, foldedTestRuns(t, freshCtx, fresh, freshSrv, foldedTestTreeFrame("t"), treeContentT), "the engine computes the receiver it wasn't sent")
			require.False(t, foldedTestRuns(t, freshCtx, fresh, freshSrv, foldedTestFileFrame("a"), ""), "a's call hits")
			require.Equal(t, tc.wantHit, !foldedTestRuns(t, freshCtx, fresh, freshSrv, foldedTestFileFrame("t"), ""), "t's call")
		})
	}
}
