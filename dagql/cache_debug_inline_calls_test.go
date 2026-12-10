package dagql

import (
	"context"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

// The ownership snapshot counts the frames entries hold for the calls their
// frames name inline: each frame once for an entry, however many paths lead
// to it, and once more for every entry that holds a copy of its own. Two
// entries given the same recipe hold two copies of its frames, of as many
// recipes as one has.
func TestDebugOwnershipCountsInlineCallFrames(t *testing.T) {
	t.Parallel()
	const depth, leafBytes = 3, 64
	ctx, c, srv := transferTestCache(t)
	call := func(ctx context.Context, session string, frame *ResultCall) AnyResult {
		t.Helper()
		res, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
			return NewResultForCall(String(frame.Field), frame)
		})
		require.NoError(t, err)
		return res
	}
	// What one copy of the object's frames takes: depth+1 frames, with
	// 2^depth paths to the last.
	var objectBytes int64
	object := savedFrameTestSharedCall(depth, leafBytes)
	for frame := object; frame != nil; {
		objectBytes += frame.heldBytes()
		if frame.Receiver == nil {
			break
		}
		frame = frame.Receiver.Call
	}
	require.Greater(t, objectBytes, int64(depth+1)*int64(unsafe.Sizeof(ResultCall{}))+leafBytes)
	require.Less(t, objectBytes, int64(depth+1)*4*int64(unsafe.Sizeof(ResultCall{}))+leafBytes)

	one := currentEntryTestSession(ctx, c, "one")
	two := currentEntryTestSession(ctx, c, "two")
	call(one, "one", savedFrameTestHolder("inline-a", savedFrameTestSharedCall(depth, leafBytes)))
	call(two, "two", savedFrameTestHolder("inline-b", savedFrameTestSharedCall(depth, leafBytes)))
	// An entry whose frame names no call inline holds none.
	plain := call(one, "one", &ResultCall{
		Kind: ResultCallKindField, Field: "inline-none", Type: NewResultCallType(String("").Type()),
		Args: []*ResultCallArg{{Name: "contents", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindBytes, BytesValue: make([]byte, 1<<10)}}},
	})

	ownership := c.DebugOwnership()
	require.Equal(t, 3, ownership.Results)
	require.Equal(t, CacheDebugInlineCalls{
		Entries:         2,
		Frames:          2 * (depth + 1),
		DistinctFrames:  2 * (depth + 1),
		DistinctRecipes: depth + 1,
		FrameBytes:      2 * objectBytes,
	}, ownership.InlineCalls)
	require.Len(t, ownership.Sessions, 2)
	for i, session := range ownership.Sessions {
		require.Equal(t, 1, session.InlineCallEntries, "session %s", session.SessionID)
		require.Equal(t, depth+1, session.InlineFrames, "session %s", session.SessionID)
		require.Equal(t, objectBytes, session.InlineFrameBytes, "session %s", session.SessionID)
		require.Equal(t, 2-i, session.Results, "session %s", session.SessionID)
	}

	// Entries that hold the same frames hold them once between them, and
	// a call that names a result has the recipe the result's frame gives
	// it. One that names a result the cache does not hold has none.
	typ := NewResultCallType(String("").Type())
	overResult := func(row uint64) *ResultCall {
		return &ResultCall{Kind: ResultCallKindField, Field: "over-result", Type: typ, Receiver: &ResultCallRef{ResultID: row}}
	}
	walk := debugInlineCallWalk{c: c}
	for _, holder := range []*ResultCall{
		savedFrameTestHolder("shared-a", object),
		savedFrameTestHolder("shared-b", object),
		savedFrameTestHolder("over-result", overResult(rowNumber(plain))),
		savedFrameTestHolder("over-nothing", overResult(1<<40)),
	} {
		held, names := walk.entry(holder)
		require.True(t, names)
		require.Positive(t, held.frames)
	}
	_, names := walk.entry(overResult(rowNumber(plain)))
	require.False(t, names, "a frame that names its inputs by result names no call inline")
	_, names = walk.entry(nil)
	require.False(t, names)
	require.Equal(t, 4, walk.counts.Entries)
	require.Equal(t, 2*(depth+1)+2, walk.counts.Frames)
	require.Equal(t, depth+1+2, walk.counts.DistinctFrames)
	require.Len(t, walk.recipes, depth+1+1)
	require.Equal(t, 1, walk.counts.FramesWithoutRecipe)
}
