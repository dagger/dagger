package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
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

// savedFrameTestNestedCall returns such a call that no ID can stand for, so
// that a save writes it nested: the frame of its blob carries what a frame
// knows of its field, which an ID has no place for.
func savedFrameTestNestedCall(depth, leafBytes int) *ResultCall {
	frame := savedFrameTestSharedCall(depth, leafBytes)
	leaf := frame
	for leaf.Receiver != nil {
		leaf = leaf.Receiver.Call
	}
	leaf.FollowsFromInputs = true
	return frame
}

// savedFrameTestFrames counts the frames of the calls frame names inline,
// each once.
func savedFrameTestFrames(frame *ResultCall) int {
	seen := map[*ResultCall]struct{}{}
	var visit func(*ResultCall)
	visit = func(frame *ResultCall) {
		frame.inlineCalls(func(named *ResultCall, _ *ResultCallLiteral) bool {
			if _, done := seen[named]; !done {
				seen[named] = struct{}{}
				visit(named)
			}
			return true
		})
	}
	visit(frame)
	return len(seen)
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

// A save writes a call an argument names inline as its encoded recipe ID,
// which holds each of the call's frames once: a few kilobytes for a call
// with 2^200 paths to its blob. Reading the ID back gives the frame the
// save had: the same recipe, the content-preferred digest it carried, and
// the call's frames shared as they were.
func TestSavedFormWritesArgumentCallAsItsID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const depth, leafBytes = 200, 1 << 10
	object := savedFrameTestSharedCall(depth, leafBytes)
	holder := savedFrameTestHolder("holder", object)
	recipe, err := holder.deriveRecipeDigest(nil)
	require.NoError(t, err)
	// The save's copy carries the digest for every frame it was computed
	// for.
	contentPreferred, err := holder.deriveContentPreferredDigest(nil)
	require.NoError(t, err)
	objectContentPreferred, err := object.deriveContentPreferredDigest(nil)
	require.NoError(t, err)
	before, err := json.Marshal(savedFrameTestHolder("holder", savedFrameTestSharedCall(3, leafBytes)))
	require.NoError(t, err)

	written, err := holder.savedForm(ctx)
	require.NoError(t, err)
	require.NotSame(t, holder, written)
	require.Same(t, object, holder.Args[0].Value.ResultRef.Call, "the frame itself is not changed")
	require.Nil(t, holder.Args[0].Value.CallID)
	arg := written.Args[0].Value
	require.NotNil(t, arg.CallID)
	saved, err := json.Marshal(written)
	require.NoError(t, err)
	require.Contains(t, string(saved), `"args":[{"name":"object","value":{"kind":"result_ref","resultRef":{"resultID":18446744073709551615},"callID":"`)
	require.NotContains(t, string(saved), `"call":`)
	require.Less(t, len(saved), 64<<10, "201 frames and one kilobyte, each once")
	require.Contains(t, string(before), `"call":`, "a frame's JSON alone writes the call out")

	// The save's count of what the frame writes out has none of it.
	require.Zero(t, holder.savedInlineCallBytes(maxSavedInlineCallBytes))
	require.Equal(t, int64(maxSavedInlineCallBytes+1), holder.inlineCallBytes(maxSavedInlineCallBytes))

	// An engine that does not read the ID reads a reference to a row the
	// entry does not depend on, which fails its import
	// (validateStoredOwnership).
	unread := &ResultCall{}
	require.NoError(t, json.Unmarshal(saved, unread))
	var rows []uint64
	require.NoError(t, visitResultCallReferences(unread, func(ref *PersistedRef) error {
		rows = append(rows, ref.ResultID)
		return nil
	}))
	require.Equal(t, []uint64{savedCallIDRow}, rows)

	read := &ResultCall{}
	require.NoError(t, json.Unmarshal(saved, read))
	require.NoError(t, read.loadCallIDs())
	readArg := read.Args[0].Value
	require.Nil(t, readArg.CallID)
	require.NotNil(t, readArg.ResultRef)
	readRecipe, err := read.deriveRecipeDigest(nil)
	require.NoError(t, err)
	require.Equal(t, recipe, readRecipe)
	readContentPreferred, err := read.deriveContentPreferredDigest(nil)
	require.NoError(t, err)
	require.Equal(t, contentPreferred, readContentPreferred)
	require.Equal(t, written.ContentPreferred, read.ContentPreferred, "the frame's own is written as it was")
	readObject := readArg.ResultRef.Call
	readObjectContentPreferred, err := readObject.deriveContentPreferredDigest(nil)
	require.NoError(t, err)
	require.Equal(t, objectContentPreferred, readObjectContentPreferred)
	require.Equal(t, depth+1, savedFrameTestFrames(read), "the call's frames are shared again")
	require.True(t, sameCalls{}.frame(object, readObject))
	require.Same(t, readObject.Receiver.Call, readObject.Args[0].Value.ResultRef.Call)

	// A frame read back is saved as it was.
	again, err := read.savedForm(ctx)
	require.NoError(t, err)
	savedAgain, err := json.Marshal(again)
	require.NoError(t, err)
	require.Equal(t, string(saved), string(savedAgain))

	// A frame that names no call inline is written as it is.
	plain := &ResultCall{
		Kind: ResultCallKindField, Field: "holder", Type: NewResultCallType(String("").Type()),
		Receiver: &ResultCallRef{ResultID: 1},
		Args:     []*ResultCallArg{{Name: "object", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{ResultID: 2}}}},
	}
	written, err = plain.savedForm(ctx)
	require.NoError(t, err)
	require.Same(t, plain, written)

	// An ID that holds no call is an error of the frame.
	for _, id := range []string{"", "not base64", "AAAA"} {
		read := &ResultCall{}
		require.NoError(t, json.Unmarshal([]byte(`{"kind":"field","field":"holder","args":[{"name":"object","value":{"kind":"result_ref","callID":"`+id+`"}}]}`), read))
		require.Error(t, read.loadCallIDs(), "ID %q", id)
	}
	// So is one beside a reference to a result.
	beside := &ResultCall{}
	require.NoError(t, json.Unmarshal([]byte(strings.Replace(string(saved), `"resultID":18446744073709551615`, `"resultID":7`, 1)), beside))
	require.ErrorContains(t, beside.loadCallIDs(), "beside its value")
}

// What an ID cannot stand for is written nested, as a frame's JSON writes
// it, and counted as that: a call that names a result, one known only by its
// recipe digest, one with a sensitive argument, one whose frames carry what
// a frame knows of its field, and a call named as a receiver. A call such a
// call names in an argument is still written as its ID.
func TestSavedFormWritesNestedWhatNoIDStandsFor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	typ := NewResultCallType(String("").Type())
	inArg := func(named *ResultCall) *ResultCallArg {
		return &ResultCallArg{Name: "object", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: named}}}
	}
	step := func(field string, receiver *ResultCallRef, args ...*ResultCallArg) *ResultCall {
		return &ResultCall{Kind: ResultCallKindField, Field: field, Type: typ, Receiver: receiver, Args: args}
	}
	pure := func() *ResultCall { return savedFrameTestSharedCall(2, 16) }
	synthetic := &ResultCall{Kind: ResultCallKindSynthetic, SyntheticOp: "blob", Type: typ}
	profileSkip := step("skipped", nil)
	profileSkip.ProfileSkip = true
	for name, tc := range map[string]struct {
		holder *ResultCall
		// ids is how many calls the save writes as IDs.
		ids int
	}{
		"names a result":      {holder: step("holder", nil, inArg(step("over-result", &ResultCallRef{ResultID: 7})))},
		"names a result deep": {holder: step("holder", nil, inArg(step("outer", &ResultCallRef{Call: step("over-result", nil, &ResultCallArg{Name: "x", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{ResultID: 7}}})})))},
		"recipe digest only":  {holder: step("holder", nil, inArg(step("over-stub", &ResultCallRef{Call: &ResultCall{Kind: ResultCallKindRecipe, Type: typ, Recipe: "xxh3:0123456789abcdef"}})))},
		"synthetic":           {holder: step("holder", nil, inArg(synthetic))},
		"sensitive argument":  {holder: step("holder", nil, inArg(step("with-secret", nil, &ResultCallArg{Name: "token", IsSensitive: true, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: "hunter2"}})))},
		"follows from inputs": {holder: step("holder", nil, inArg(savedFrameTestNestedCall(2, 16)))},
		"profile skip":        {holder: step("holder", nil, inArg(profileSkip))},
		// Its two steps, nested, each name the step before in an argument.
		"receiver":             {holder: step("holder", &ResultCallRef{Call: pure()}), ids: 2},
		"argument of a nested": {holder: step("holder", &ResultCallRef{Call: step("nested", nil, inArg(pure()))}), ids: 1},
		"beside a nested":      {holder: step("holder", nil, inArg(profileSkip), inArg(pure())), ids: 1},
		"in a list": {holder: step("holder", nil, &ResultCallArg{Name: "objects", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindList, ListItems: []*ResultCallLiteral{
			inArg(pure()).Value, inArg(profileSkip).Value, inArg(pure()).Value,
		}}}), ids: 2},
	} {
		t.Run(name, func(t *testing.T) {
			plain, err := json.Marshal(tc.holder)
			require.NoError(t, err)
			written, err := tc.holder.savedForm(ctx)
			require.NoError(t, err)
			saved, err := json.Marshal(written)
			require.NoError(t, err)
			require.Equal(t, tc.ids, strings.Count(string(saved), `"callID":`))
			nested := tc.holder.savedInlineCallBytes(maxSavedInlineCallBytes)
			if tc.ids == 0 {
				require.Equal(t, string(plain), string(saved))
				require.Equal(t, tc.holder.inlineCallBytes(maxSavedInlineCallBytes), nested)
			} else {
				require.Less(t, nested, tc.holder.inlineCallBytes(maxSavedInlineCallBytes))
			}
			after, err := json.Marshal(tc.holder)
			require.NoError(t, err)
			require.Equal(t, string(plain), string(after), "the frame itself is not changed")

			read := &ResultCall{}
			require.NoError(t, json.Unmarshal(saved, read))
			require.NoError(t, read.loadCallIDs())
			reread, err := json.Marshal(read)
			require.NoError(t, err)
			require.Equal(t, string(plain), string(reread), "read back, it is the frame the save had")
		})
	}
}

// The bounds still hold: a frame is left out of a save for a call that is
// written nested and has many paths to its inputs, when the save reads the
// entry, and for a call whose ID is longer than a save writes, when the save
// encodes it.
func TestSavedFrameTooLarge(t *testing.T) {
	t.Parallel()
	const limit = maxSavedInlineCallBytes
	for name, tc := range map[string]struct {
		object   *ResultCall
		tooLarge bool
	}{
		"few paths":            {object: savedFrameTestSharedCall(3, 1<<10)},
		"many paths, as an ID": {object: savedFrameTestSharedCall(200, 1<<10)},
		"few paths, nested":    {object: savedFrameTestNestedCall(3, 1<<10)},
		"many paths, nested":   {object: savedFrameTestNestedCall(12, 1<<10), tooLarge: true},
		"2^200 paths, nested":  {object: savedFrameTestNestedCall(200, 1<<10), tooLarge: true},
	} {
		t.Run(name, func(t *testing.T) {
			holder := savedFrameTestHolder("holder", tc.object)
			require.Equal(t, tc.tooLarge, holder.savedInlineCallBytes(limit) > limit)
			if !tc.tooLarge {
				_, err := holder.savedForm(context.Background())
				require.NoError(t, err)
			}
		})
	}
	require.Zero(t, (*ResultCall)(nil).savedInlineCallBytes(limit))

	holder := savedFrameTestHolder("holder", savedFrameTestSharedCall(2, maxSavedCallIDBytes))
	require.Zero(t, holder.savedInlineCallBytes(limit), "the read expects an ID")
	_, err := holder.savedForm(context.Background())
	require.ErrorContains(t, err, "whose ID takes")

	// A call whose ID does not give it back is written nested after all,
	// and the save fails for one too large to be: two frames of one recipe
	// that carry different effects are one call in an ID.
	twin := func(effect string) *ResultCall {
		frame := savedFrameTestSharedCall(12, 1<<10)
		frame.EffectIDs = []string{effect}
		return frame
	}
	typ := NewResultCallType(String("").Type())
	object := &ResultCall{
		Kind: ResultCallKindField, Field: "pair", Type: typ, Receiver: &ResultCallRef{Call: twin("a")},
		Args: []*ResultCallArg{{Name: "other", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: twin("b")}}}},
	}
	holder = savedFrameTestHolder("holder", object)
	require.Zero(t, holder.savedInlineCallBytes(limit), "the read expects an ID")
	_, err = holder.savedForm(context.Background())
	require.ErrorContains(t, err, "no ID gives back")
	small := &ResultCall{
		Kind: ResultCallKindField, Field: "pair", Type: typ, Receiver: &ResultCallRef{Call: savedFrameTestSharedCall(1, 16)},
		Args: []*ResultCallArg{{Name: "other", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: savedFrameTestSharedCall(1, 16)}}}},
	}
	small.Receiver.Call.EffectIDs = []string{"a"}
	small.Args[0].Value.ResultRef.Call.EffectIDs = []string{"b"}
	holder = savedFrameTestHolder("holder", small)
	plain, err := json.Marshal(holder)
	require.NoError(t, err)
	written, err := holder.savedForm(context.Background())
	require.NoError(t, err)
	saved, err := json.Marshal(written)
	require.NoError(t, err)
	require.Equal(t, string(plain), string(saved))
}

// The save of the retained results made while the engine runs writes a call
// an argument names inline as its ID, and leaves out a result whose frame
// writes too much nested, as a stop's save does: a start after the process
// died restores the retained results beside it, and runs its call again.
func TestRetainedSaveLeavesOutFrameWithManyPathsToItsInlineCalls(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := retainedStoreTestCache(t, path, "boot-1")

	objects := map[string]func() *ResultCall{
		"retained-frame-small": func() *ResultCall { return savedFrameTestSharedCall(3, 1<<10) },
		"retained-frame-as-id": func() *ResultCall { return savedFrameTestSharedCall(200, 1<<10) },
		"retained-frame-large": func() *ResultCall { return savedFrameTestNestedCall(12, 1<<10) },
	}
	ran := map[string]int{}
	call := func(ctx context.Context, c *Cache, srv *Server, session, field string) AnyResult {
		t.Helper()
		frame := savedFrameTestHolder(field, objects[field]())
		res, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
			ran[field]++
			return NewResultForCall(String(field), frame)
		})
		require.NoError(t, err)
		return res
	}
	s := currentEntryTestSession(ctx, c, "source")
	small := call(s, c, srv, "source", "retained-frame-small")
	asID := call(s, c, srv, "source", "retained-frame-as-id")
	large := call(s, c, srv, "source", "retained-frame-large")
	smallID, asIDID, largeID := small.cacheSharedResult().id, asID.cacheSharedResult().id, large.cacheSharedResult().id
	for _, res := range []AnyResult{small, asID, large} {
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
	require.ElementsMatch(t, []sharedResultID{smallID, asIDID}, saved)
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
	require.True(t, call(s, c, srv, "resumed", "retained-frame-as-id").HitCache())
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
// edits built. A save writes the call as its ID, which holds each frame
// once, when an ID can stand for it: after a restart the result is there,
// with the recipe it had and its call's frames shared again. It leaves out a
// result whose call it has to write nested, with the stored roots that own
// it, and writes the rest: after a restart that call runs again, and those
// of the results beside it don't.
func TestSaveLeavesOutFrameWithManyPathsToItsInlineCalls(t *testing.T) {
	t.Parallel()
	const leafBytes = 1 << 10
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)

	objects := map[string]func() *ResultCall{
		"saved-frame-small": func() *ResultCall { return savedFrameTestSharedCall(3, leafBytes) },
		"saved-frame-as-id": func() *ResultCall { return savedFrameTestSharedCall(200, leafBytes) },
		"saved-frame-large": func() *ResultCall { return savedFrameTestNestedCall(12, leafBytes) },
	}
	ran := map[string]int{}
	call := func(ctx context.Context, c *Cache, srv *Server, session, field string) AnyResult {
		t.Helper()
		frame := savedFrameTestHolder(field, objects[field]())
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
	asID := call(s1, c, srv, "session-1", "saved-frame-as-id")
	large := call(s1, c, srv, "session-1", "saved-frame-large")
	owning := owner(s1, c, srv, "session-1", large)
	smallID, asIDID, largeID, owningID := small.cacheSharedResult().id, asID.cacheSharedResult().id, large.cacheSharedResult().id, owning.cacheSharedResult().id
	smallRecipe, err := small.cacheSharedResult().loadResultCall().deriveRecipeDigest(c)
	require.NoError(t, err)
	asIDRecipe, err := asID.cacheSharedResult().loadResultCall().deriveRecipeDigest(c)
	require.NoError(t, err)
	asIDContentPreferred, err := asID.cacheSharedResult().loadResultCall().deriveContentPreferredDigest(c)
	require.NoError(t, err)
	for _, res := range []AnyResult{small, asID, large, owning} {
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
	require.Contains(t, smallFrame, `"callID":`)
	asIDFrame, found := saved(asIDID)
	require.True(t, found, "a frame whose inline call has many paths to its inputs is saved with the call's ID")
	require.Contains(t, asIDFrame, `"callID":`)
	require.NotContains(t, asIDFrame, `"call":`)
	require.Less(t, len(asIDFrame), 64<<10)
	_, found = saved(largeID)
	require.False(t, found, "a frame that writes its inline calls too many times over is left out")
	_, found = saved(owningID)
	require.False(t, found, "and so is what owns it")
	c.egraphMu.RLock()
	_, live := c.resultsByID[largeID]
	c.egraphMu.RUnlock()
	require.True(t, live, "the engine still holds what its save leaves out")

	// The debug snapshot writes frames as JSON too, and no IDs.
	entry := debugSnapshotEntry(t, c, uint64(smallID))
	require.NotNil(t, entry.ResultCall)
	require.False(t, entry.ResultCallTooLarge)
	for _, id := range []sharedResultID{asIDID, largeID} {
		entry = debugSnapshotEntry(t, c, uint64(id))
		require.Nil(t, entry.ResultCall)
		require.True(t, entry.ResultCallTooLarge)
		require.NotEmpty(t, entry.ResultCallRecipeDigest)
	}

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
	c.egraphMu.RLock()
	restored = c.resultsByID[asIDID]
	c.egraphMu.RUnlock()
	require.NotNil(t, restored)
	restoredFrame := restored.loadResultCall()
	restoredRecipe, err = restoredFrame.deriveRecipeDigest(c)
	require.NoError(t, err)
	require.Equal(t, asIDRecipe, restoredRecipe, "so has the frame saved with its call's ID")
	restoredContentPreferred, err := restoredFrame.deriveContentPreferredDigest(c)
	require.NoError(t, err)
	require.Equal(t, asIDContentPreferred, restoredContentPreferred)
	require.Nil(t, restoredFrame.Args[0].Value.CallID)
	require.Equal(t, 201, savedFrameTestFrames(restoredFrame), "and its call's frames are shared, as they were")

	clear(ran)
	s2 := currentEntryTestSession(ctx, c, "session-2")
	hit := call(s2, c, srv, "session-2", "saved-frame-small")
	require.True(t, hit.HitCache())
	require.Equal(t, String("saved-frame-small"), hit.Unwrap())
	hit = call(s2, c, srv, "session-2", "saved-frame-as-id")
	require.True(t, hit.HitCache())
	require.Equal(t, String("saved-frame-as-id"), hit.Unwrap())
	again := call(s2, c, srv, "session-2", "saved-frame-large")
	require.Equal(t, String("saved-frame-large"), again.Unwrap())
	owner(s2, c, srv, "session-2", nil)
	require.Equal(t, map[string]int{"saved-frame-large": 1, "saved-frame-owner": 1}, ran,
		"the calls of what the save left out run again, and no other")
}
