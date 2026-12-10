package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/stretchr/testify/require"
)

// savedFrameTestSharedCall returns a call whose inputs share their own
// inputs, as the recipe of a workspace built by many edits does: each of its
// depth steps names the step before it twice, as its receiver and as an
// argument, and the first names a blob of leafBytes bytes. It has depth+1
// frames, and 2^depth paths to the blob.
func savedFrameTestSharedCall(depth, leafBytes int) *ResultCall {
	typ := NewResultCallType(String("").Type())
	blob := make([]byte, leafBytes)
	for i := range blob {
		blob[i] = byte(i)
	}
	frame := &ResultCall{Kind: ResultCallKindField, Field: "saved-frame-blob", Type: typ, Args: []*ResultCallArg{
		{Name: "contents", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindBytes, BytesValue: blob}},
	}}
	for i := range depth {
		frame = &ResultCall{
			Kind: ResultCallKindField, Field: fmt.Sprintf("saved-frame-step-%d", i), Type: typ,
			Receiver: &ResultCallRef{Call: frame},
			Args: []*ResultCallArg{
				{Name: "other", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: frame}}},
			},
		}
	}
	return frame
}

// savedFrameTestHolder returns the frame of a call that takes object by lazy
// reference, given as a recipe: the frame names it by its call.
func savedFrameTestHolder(field string, object *ResultCall) *ResultCall {
	return &ResultCall{
		Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type()),
		Args: []*ResultCallArg{{
			Name:    "object",
			lazyRef: true,
			Value:   &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: object}},
		}},
	}
}

// The JSON of a frame writes a call the frame names inline once for every
// path to it. The estimate of that says so without writing it: it is near
// the JSON's length for a call that can be written, and past any limit, in
// the time it takes to visit each frame once, for one that cannot.
func TestInlineCallBytesCountsEveryPath(t *testing.T) {
	t.Parallel()
	const limit = 1 << 30
	for _, depth := range []int{0, 1, 6, 12} {
		object := savedFrameTestSharedCall(depth, 1<<10)
		written, err := json.Marshal(object)
		require.NoError(t, err)
		estimate := savedFrameTestHolder("holder", object).inlineCallBytes(limit)
		require.Greater(t, estimate, int64(len(written))/2, "depth %d: %d bytes written", depth, len(written))
		require.Less(t, estimate, int64(len(written))*2, "depth %d: %d bytes written", depth, len(written))
	}

	// 2^200 paths to the blob, through 201 frames.
	holder := savedFrameTestHolder("holder", savedFrameTestSharedCall(200, 1<<10))
	require.Equal(t, int64(limit+1), holder.inlineCallBytes(limit))
	require.Equal(t, int64(maxSavedInlineCallBytes+1), holder.inlineCallBytes(maxSavedInlineCallBytes))

	// What a frame names by result is not its to write, nor are its own
	// arguments what it names inline.
	byResult := &ResultCall{
		Kind: ResultCallKindField, Field: "holder", Type: NewResultCallType(String("").Type()),
		Receiver: &ResultCallRef{ResultID: 1},
		Args: []*ResultCallArg{
			{Name: "object", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{ResultID: 2}}},
			{Name: "contents", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindBytes, BytesValue: make([]byte, 4<<20)}},
		},
	}
	require.Zero(t, byResult.inlineCallBytes(limit))
	require.Zero(t, (*ResultCall)(nil).inlineCallBytes(limit))
}

// The save of the retained results made while the engine runs leaves such a
// result out as a stop's save does: a start after the process died restores
// the retained results beside it, and runs its call again.
func TestRetainedSaveLeavesOutFrameWithManyPathsToItsInlineCalls(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := retainedStoreTestCache(t, path, "boot-1")

	depths := map[string]int{"retained-frame-small": 3, "retained-frame-large": 12}
	ran := map[string]int{}
	call := func(ctx context.Context, c *Cache, srv *Server, session, field string) AnyResult {
		t.Helper()
		frame := savedFrameTestHolder(field, savedFrameTestSharedCall(depths[field], 1<<10))
		res, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
			ran[field]++
			return NewResultForCall(String(field), frame)
		})
		require.NoError(t, err)
		return res
	}
	s := currentEntryTestSession(ctx, c, "source")
	small := call(s, c, srv, "source", "retained-frame-small")
	large := call(s, c, srv, "source", "retained-frame-large")
	smallID, largeID := small.cacheSharedResult().id, large.cacheSharedResult().id
	for _, res := range []AnyResult{small, large} {
		_, err := c.RetainResult(s, res)
		require.NoError(t, err)
	}
	require.NoError(t, c.saveRetained(ctx))
	rows, err := c.retained.pdb.ListMirrorResults(ctx)
	require.NoError(t, err)
	var saved []sharedResultID
	for _, row := range rows {
		saved = append(saved, sharedResultID(row.ID))
	}
	require.Equal(t, []sharedResultID{smallID}, saved)
	require.Equal(t, []sharedResultID{largeID}, c.retained.leftOut)
	// A second save reads the same and writes nothing new.
	require.NoError(t, c.saveRetained(ctx))
	killTestCache(t, c)

	ctx, c, srv = retainedStoreTestCache(t, path, "boot-1")
	require.Equal(t, CachePersistenceResetNone, c.PersistenceResetReason())
	require.True(t, c.RecoveredRetained())
	clear(ran)
	s = currentEntryTestSession(ctx, c, "resumed")
	require.True(t, call(s, c, srv, "resumed", "retained-frame-small").HitCache())
	call(s, c, srv, "resumed", "retained-frame-large")
	require.Equal(t, map[string]int{"retained-frame-large": 1}, ran)
}

// An export sends frames as JSON as a save writes them: a root that reaches
// a row whose frame is too large to write is left out of it, and the root
// beside it goes.
func TestExportLeavesOutFrameWithManyPathsToItsInlineCalls(t *testing.T) {
	t.Parallel()
	ctx, c, srv := transferTestCache(t)
	call := func(field string, depth int) AnyResult {
		t.Helper()
		frame := savedFrameTestHolder(field, savedFrameTestSharedCall(depth, 1<<10))
		res, err := c.GetOrInitCall(ctx, "test-session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return NewResultForCall(String(field), frame)
		})
		require.NoError(t, err)
		return res
	}
	small := call("export-frame-small", 3)
	large := call("export-frame-large", 12)

	var values *ExportedValues
	err := c.WithExportedValues(ctx, ValueSelection{Roots: []AnyResult{large, small}}, config.RefConfig{}, func(_ context.Context, exported *ExportedValues) error {
		values = exported
		return nil
	})
	require.NoError(t, err)
	require.Len(t, values.LeftOut, 1)
	require.Equal(t, 0, values.LeftOut[0].Index)
	require.Equal(t, rowNumber(large), values.LeftOut[0].Row)
	require.Empty(t, values.LeftOut[0].Kind, "the root is refused, not busy")
	require.ErrorContains(t, values.LeftOut[0].Err, "names calls inline")
	require.Equal(t, map[uint64]bool{rowNumber(small): true}, senderNumbers(values.Bundle))
	_, err = validateValueBundle(values.Bundle)
	require.NoError(t, err)
}

// A result's frame names an argument given as a recipe by its call, when the
// field takes it by lazy reference: loading a recipe carries such an
// argument through as it is, and doesn't evaluate it. The call's frames are
// shared wherever its recipe shares them, and their JSON writes each once
// for every path to it: 7 MB for the 13 frames and one kilobyte of the large
// call here, and no amount of memory for the recipe of a workspace that many
// edits built. A save leaves such a result out, with the stored roots that
// own it, and writes the rest: after a restart its call runs again, and
// those of the results beside it don't.
func TestSaveLeavesOutFrameWithManyPathsToItsInlineCalls(t *testing.T) {
	t.Parallel()
	const leafBytes = 1 << 10
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)

	depths := map[string]int{"saved-frame-small": 3, "saved-frame-large": 12}
	ran := map[string]int{}
	call := func(ctx context.Context, c *Cache, srv *Server, session, field string) AnyResult {
		t.Helper()
		frame := savedFrameTestHolder(field, savedFrameTestSharedCall(depths[field], leafBytes))
		res, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
			ran[field]++
			return NewResultForCall(String(field), frame)
		})
		require.NoError(t, err)
		return res
	}
	// owner is a result that depends on the large one.
	owner := func(ctx context.Context, c *Cache, srv *Server, session string, large AnyResult) AnyResult {
		t.Helper()
		frame := &ResultCall{Kind: ResultCallKindField, Field: "saved-frame-owner", Type: NewResultCallType(String("").Type())}
		res, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
			ran[frame.Field]++
			return NewResultForCall(String(frame.Field), frame)
		})
		require.NoError(t, err)
		if large != nil {
			require.NoError(t, c.AddExplicitDependency(ctx, res, large, "test"))
		}
		return res
	}

	s1 := currentEntryTestSession(ctx, c, "session-1")
	small := call(s1, c, srv, "session-1", "saved-frame-small")
	large := call(s1, c, srv, "session-1", "saved-frame-large")
	owning := owner(s1, c, srv, "session-1", large)
	smallID, largeID, owningID := small.cacheSharedResult().id, large.cacheSharedResult().id, owning.cacheSharedResult().id
	smallRecipe, err := small.cacheSharedResult().loadResultCall().deriveRecipeDigest(c)
	require.NoError(t, err)
	for _, res := range []AnyResult{small, large, owning} {
		_, err := c.RetainResult(s1, res)
		require.NoError(t, err)
	}
	require.NoError(t, c.ReleaseSession(s1, "session-1"))
	require.NoError(t, c.WaitSessionRelease(s1, "session-1"))

	require.NoError(t, c.persistCurrentState(ctx))
	saved := func(id sharedResultID) (frame string, found bool) {
		t.Helper()
		var n int
		require.NoError(t, c.sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM results WHERE id = ?`, id).Scan(&n))
		if n == 0 {
			return "", false
		}
		require.NoError(t, c.sqlDB.QueryRowContext(ctx, `SELECT call_frame_json FROM result_records WHERE result_id = ?`, id).Scan(&frame))
		return frame, true
	}
	smallFrame, found := saved(smallID)
	require.True(t, found, "a frame whose inline calls are few to write is saved")
	require.Less(t, len(smallFrame), maxSavedInlineCallBytes)
	_, found = saved(largeID)
	require.False(t, found, "a frame that writes its inline calls too many times over is left out")
	_, found = saved(owningID)
	require.False(t, found, "and so is what owns it")
	c.egraphMu.RLock()
	_, live := c.resultsByID[largeID]
	c.egraphMu.RUnlock()
	require.True(t, live, "the engine still holds what its save leaves out")

	// The debug snapshot writes frames as JSON too.
	entry := debugSnapshotEntry(t, c, uint64(smallID))
	require.NotNil(t, entry.ResultCall)
	require.False(t, entry.ResultCallTooLarge)
	entry = debugSnapshotEntry(t, c, uint64(largeID))
	require.Nil(t, entry.ResultCall)
	require.True(t, entry.ResultCallTooLarge)
	require.NotEmpty(t, entry.ResultCallRecipeDigest)

	require.NoError(t, c.Close(ctx))
	ctx, c, srv = persistedListTestCache(t, path)
	require.Equal(t, CachePersistenceResetNone, c.PersistenceResetReason())
	c.egraphMu.RLock()
	restored := c.resultsByID[smallID]
	c.egraphMu.RUnlock()
	require.NotNil(t, restored)
	restoredRecipe, err := restored.loadResultCall().deriveRecipeDigest(c)
	require.NoError(t, err)
	require.Equal(t, smallRecipe, restoredRecipe, "the saved frame has the recipe the result had")

	clear(ran)
	s2 := currentEntryTestSession(ctx, c, "session-2")
	hit := call(s2, c, srv, "session-2", "saved-frame-small")
	require.True(t, hit.HitCache())
	require.Equal(t, String("saved-frame-small"), hit.Unwrap())
	again := call(s2, c, srv, "session-2", "saved-frame-large")
	require.Equal(t, String("saved-frame-large"), again.Unwrap())
	owner(s2, c, srv, "session-2", nil)
	require.Equal(t, map[string]int{"saved-frame-large": 1, "saved-frame-owner": 1}, ran,
		"the calls of what the save left out run again, and no other")
}
