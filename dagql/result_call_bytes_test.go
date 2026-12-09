package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"
	"unsafe"
	"weak"

	digest "github.com/opencontainers/go-digest"
	"gotest.tools/v3/assert"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
)

// frameWithSharedDAG is a frame whose receiver and one argument embed the same
// sub-frame, which holds a long string.
func frameWithSharedDAG() (frame, shared *ResultCall) {
	shared = &ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType(NewInt(0).Type()),
		Field: "shared",
		Args: []*ResultCallArg{{
			Name:  "payload",
			Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: strings.Repeat("s", 4096)},
		}},
	}
	frame = &ResultCall{
		Kind:     ResultCallKindField,
		Type:     NewResultCallType(NewInt(0).Type()),
		Field:    "top",
		Receiver: &ResultCallRef{Call: shared},
		Args: []*ResultCallArg{{
			Name:  "again",
			Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: shared}},
		}},
	}
	return frame, shared
}

func TestMeasureResultCallCountsAnEmbeddedFrameOnce(t *testing.T) {
	t.Parallel()

	frame, shared := frameWithSharedDAG()
	alone := measureResultCall(shared)
	assert.Assert(t, alone > 4096)
	total := measureResultCall(frame)
	// Two refs reach the shared frame, and it is counted once: the top frame's
	// own bytes, the two refs, and the shared frame.
	own := total - alone
	assert.Assert(t, own > 0 && own < 2*alone, "top frame's own bytes %d, shared frame %d", own, alone)
	assert.Assert(t, total < 2*alone, "the shared frame was counted twice: %d against %d", total, alone)
}

// A fork copies only the frame's spine: its receiver, module and arguments are
// the source's. Each of a list's N elements is charged for its spine, not for
// the DAG the list's frame holds, which the list's own result holds.
func TestForkedFramesCountTheirSpinesNotTheDAGTheyShare(t *testing.T) {
	t.Parallel()

	source, _ := frameWithSharedDAG()
	source.EffectIDs = []string{"effect-a", "effect-b"}
	whole := measureResultCall(source)

	const elements = 100
	var charged int64
	for range elements {
		fork := source.fork()
		got := fork.chargedBytes()
		assert.Equal(t, fork.spineBytes(), got)
		assert.Assert(t, got < whole/4, "a fork's %d bytes against the %d bytes of the frame it shares", got, whole)
		charged += got
	}
	assert.Assert(t, charged < elements*whole/4, "%d forks counted %d bytes; their source takes %d", elements, charged, whole)
	// What a walk of one fork would have counted is the shared DAG again.
	assert.Assert(t, measureResultCall(source.fork()) >= whole-resultCallBytes)

	// A fork of a frame a clone made points at the record of the clone's nodes,
	// as does a fork of that fork, and each counts its own spine.
	cloned := source.clone()
	first, second := cloned.fork(), cloned.fork().fork()
	assert.Assert(t, first.nodes == cloned.nodes && second.nodes == cloned.nodes)
	assert.Equal(t, first.spineBytes(), first.chargedBytes())
	assert.Equal(t, second.spineBytes(), second.chargedBytes())
	assert.Equal(t, whole+frameNodesBytes, cloned.totalBytes(), "the clone's spine and its record are what a walk measures, and the record's own struct")
}

// frameBytesCache is an engine cache and a way to register a result with a
// frame of a given size in it.
type frameBytesCache struct {
	t     *testing.T
	c     *Cache
	ctx   context.Context
	count int
}

func newFrameBytesCache(t *testing.T) *frameBytesCache {
	t.Helper()
	c, err := NewCache(t.Context(), "", nil, nil)
	assert.NilError(t, err)
	return &frameBytesCache{t: t, c: c, ctx: t.Context()}
}

// publish registers a new result in its own session and returns it with the
// context of that session. The call has an argument of argBytes bytes.
func (f *frameBytesCache) publish(argBytes int) (AnyResult, context.Context, string) {
	f.t.Helper()
	f.count++
	session := fmt.Sprintf("frame-bytes-%d", f.count)
	ctx := engine.ContextWithClientMetadata(f.ctx, &engine.ClientMetadata{ClientID: session, SessionID: session})
	call := cacheTestIntCall(fmt.Sprintf("frame-bytes-call-%d", f.count))
	call.Args = []*ResultCallArg{{
		Name:  "payload",
		Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: strings.Repeat("x", argBytes)},
	}}
	res, err := f.c.GetOrInitCall(ctx, session, noopTypeResolver{}, &CallRequest{ResultCall: call}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(call, f.count), nil
	})
	assert.NilError(f.t, err)
	return res, ctx, session
}

func (f *frameBytesCache) store(res AnyResult, frame *ResultCall) {
	f.t.Helper()
	f.c.egraphMu.Lock()
	defer f.c.egraphMu.Unlock()
	f.c.storeResultCallLocked(res.cacheSharedResult(), frame)
}

// check fails unless the cache's total is the bytes of the distinct frames its
// registered results hold, each spine once, and of the distinct records of nodes
// that those frames point at, each once; each frame's count of holders is the
// registered results that hold it, and each record's is the held frames that
// point at it. A frame counted for a holder that is gone, or one that a second
// holder counts again, shows as a total or a count that is not what the results
// hold. It returns the total.
func (f *frameBytesCache) check() int64 {
	f.t.Helper()
	f.c.egraphMu.RLock()
	defer f.c.egraphMu.RUnlock()
	holding := map[*ResultCall]int32{}
	for _, res := range f.c.resultsByID {
		if frame := res.loadResultCall(); frame != nil {
			holding[frame]++
		}
	}
	var sum int64
	pointing := map[*frameNodes]int32{}
	for frame, n := range holding {
		assert.Equal(f.t, n, frame.holders.Load(), "the holders of a frame are the registered results that hold it")
		sum += frame.ownBytes.Load()
		if nodes := frame.nodes; nodes != nil {
			pointing[nodes]++
		}
	}
	for nodes, n := range pointing {
		assert.Equal(f.t, n, nodes.holders.Load(), "the holders of a record are the held frames that point at it")
		sum += nodes.bytes
	}
	assert.Equal(f.t, sum, f.c.resultFrameBytes.Load(), "the cache's total of frame bytes")
	return sum
}

// nodesOf is the record of the nodes the frame shares with its forks.
func nodesOf(t *testing.T, frame *ResultCall) *frameNodes {
	t.Helper()
	nodes := frame.nodes
	assert.Assert(t, nodes != nil, "the frame has a record of its nodes")
	return nodes
}

func TestRegisteredResultIsChargedForItsFrame(t *testing.T) {
	t.Parallel()

	f := newFrameBytesCache(t)
	small, _, _ := f.publish(8)
	large, _, _ := f.publish(8192)

	smallBytes := small.cacheSharedResult().paidFrameBytes()
	largeBytes := large.cacheSharedResult().paidFrameBytes()
	assert.Equal(t, measureResultCall(small.cacheSharedResult().loadResultCall())+frameNodesBytes, smallBytes)
	assert.Assert(t, largeBytes >= smallBytes+8192-8, "charged %d for the large frame and %d for the small", largeBytes, smallBytes)
	assert.Equal(t, smallBytes+largeBytes, f.check())
	assert.Equal(t, smallBytes+largeBytes, f.c.MetadataEstimate().FrameBytes)
}

// A frame two results hold is one frame in memory and is counted once, however
// large it is, until the last holder lets go: the first leaving takes nothing
// out of the total, and the sole holder left is credited the frame.
func TestAFrameTwoResultsHoldIsCountedOnceUntilBothLetGo(t *testing.T) {
	t.Parallel()

	f := newFrameBytesCache(t)
	first, firstCtx, firstSession := f.publish(1 << 20)
	second, secondCtx, secondSession := f.publish(8)
	frame := first.cacheSharedResult().loadResultCall()
	firstBytes := first.cacheSharedResult().paidFrameBytes()
	assert.Assert(t, firstBytes > 1<<20)

	f.store(second, frame)
	assert.Assert(t, second.cacheSharedResult().loadResultCall() == frame, "the second holds the frame itself, not a copy")
	assert.Equal(t, int32(2), frame.holders.Load())
	assert.Equal(t, firstBytes, f.check(), "the frame is counted once, and the second's own small frame is gone")
	assert.Equal(t, int64(0), first.cacheSharedResult().paidFrameBytes(), "a shared frame is credited to neither holder")
	assert.Equal(t, int64(0), second.cacheSharedResult().paidFrameBytes())

	assert.NilError(t, f.c.ReleaseSession(firstCtx, firstSession))
	f.c.egraphMu.RLock()
	_, firstPresent := f.c.resultsByID[first.cacheSharedResult().id]
	f.c.egraphMu.RUnlock()
	assert.Assert(t, !firstPresent, "releasing the session removes its result")
	assert.Equal(t, int32(1), frame.holders.Load())
	assert.Equal(t, firstBytes, f.check(), "the frame is still held, so still counted in full")
	assert.Equal(t, firstBytes, second.cacheSharedResult().paidFrameBytes(), "the sole holder is credited it")

	assert.NilError(t, f.c.ReleaseSession(secondCtx, secondSession))
	assert.Equal(t, int32(0), frame.holders.Load())
	assert.Equal(t, int64(0), f.check())
}

// A result that stores the frame it already holds gains no holder, and a
// frame stored in a result that is not registered is held only once the
// result is.
func TestStoringTheFrameAResultHoldsAddsNoHolder(t *testing.T) {
	t.Parallel()

	f := newFrameBytesCache(t)
	res, _, _ := f.publish(512)
	frame := res.cacheSharedResult().loadResultCall()
	before := f.check()
	assert.Equal(t, int32(1), frame.holders.Load())

	f.store(res, frame)
	f.store(res, frame)
	assert.Equal(t, int32(1), frame.holders.Load(), "storing the same frame again adds no holder")
	assert.Equal(t, before, f.check())

	unregistered := &sharedResult{}
	f.store(&Result[Int]{shared: unregistered}, frame)
	assert.Equal(t, int32(1), frame.holders.Load(), "a result that is not in the cache holds nothing yet")
	assert.Equal(t, before, f.check())
}

// The last entry's removal, with no term left, clears the whole graph and
// skips dropResultCall (removeResultFromEgraphLocked): the frame's charge goes
// with the result's deletion.
func TestRemovingTheLastResultReleasesItsFrameCharge(t *testing.T) {
	t.Parallel()

	f := newFrameBytesCache(t)
	frame, _ := frameWithSharedDAG()
	res := &sharedResult{}
	res.storeResultCall(frame)

	f.c.egraphMu.Lock()
	f.c.initEgraphLocked()
	res.id = f.c.takeResultIDs(1)
	f.c.putResultLocked(res)
	f.c.egraphMu.Unlock()
	assert.Assert(t, f.check() > 0)
	assert.Equal(t, int32(1), frame.holders.Load())

	f.c.egraphMu.Lock()
	assert.Equal(t, 1, len(f.c.resultsByID))
	assert.Equal(t, 0, len(f.c.egraphTerms))
	f.c.removeResultFromEgraphLocked(f.ctx, res)
	f.c.egraphMu.Unlock()
	assert.Equal(t, int32(0), frame.holders.Load())
	assert.Equal(t, int64(0), res.paidFrameBytes())
	assert.Equal(t, int64(0), f.check())
	assert.Equal(t, int64(0), f.c.MetadataEstimate().FrameBytes)
}

// Random publishes, replacements by clone, fork and adoption, and removals by
// the release of sessions leave the cache's total equal to the frames its
// results hold, each once, and each frame's holders equal to the results that
// hold it.
func TestFrameBytesStayInStepThroughRandomOperations(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(1, 2))
	f := newFrameBytesCache(t)
	type live struct {
		res     AnyResult
		ctx     context.Context
		session string
	}
	var results []live
	for step := range 400 {
		switch op := rng.IntN(5); {
		case op == 0 || len(results) == 0:
			res, ctx, session := f.publish(rng.IntN(2048))
			results = append(results, live{res, ctx, session})
		case op == 1:
			// Replace one result's frame with a clone of another's.
			a, b := results[rng.IntN(len(results))], results[rng.IntN(len(results))]
			if frame := b.res.cacheSharedResult().loadResultCall(); frame != nil {
				f.store(a.res, frame.clone())
			}
		case op == 2:
			// Replace one result's frame with a fork of another's.
			a, b := results[rng.IntN(len(results))], results[rng.IntN(len(results))]
			if frame := b.res.cacheSharedResult().loadResultCall(); frame != nil {
				f.store(a.res, frame.fork())
			}
		case op == 3:
			// Adopt another result's frame itself.
			a, b := results[rng.IntN(len(results))], results[rng.IntN(len(results))]
			if frame := b.res.cacheSharedResult().loadResultCall(); frame != nil {
				f.store(a.res, frame)
			}
		default:
			i := rng.IntN(len(results))
			assert.NilError(t, f.c.ReleaseSession(results[i].ctx, results[i].session))
			results = append(results[:i], results[i+1:]...)
		}
		f.check()
		if t.Failed() {
			t.Fatalf("diverged at step %d", step)
		}
	}
	for _, r := range results {
		assert.NilError(t, f.c.ReleaseSession(r.ctx, r.session))
	}
	assert.Equal(t, int64(0), f.check())
}

// frameForClone is a frame that has every kind of node a clone makes: a type
// chain, effects, extra digests, a receiver and a module that embed frames,
// arguments of each literal kind, nested lists and objects, and a sub-frame two
// refs share.
func frameForClone() *ResultCall {
	shared := &ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType(NewInt(0).Type()),
		Field: "shared",
		Args:  []*ResultCallArg{{Name: "s", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: strings.Repeat("s", 300)}}},
	}
	return &ResultCall{
		Kind:         ResultCallKindField,
		Type:         &ResultCallType{NamedType: "", NonNull: true, Elem: &ResultCallType{NamedType: "Thing", NonNull: true}},
		Field:        "top",
		View:         "view",
		EffectIDs:    []string{"effect-one", "effect-two-has-a-longer-name"},
		ExtraDigests: []call.ExtraDigest{{Digest: digest.Digest("sha256:" + strings.Repeat("a", 64)), Label: "label"}},
		Receiver:     &ResultCallRef{Call: shared},
		Module: &ResultCallModule{
			ResultRef: &ResultCallRef{Call: shared},
			Name:      "mod", Ref: "github.com/x/y", Pin: "abc",
		},
		Args: []*ResultCallArg{
			{Name: "str", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: strings.Repeat("x", 1000)}},
			{Name: "bytes", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindBytes, BytesValue: make([]byte, 500)}},
			{Name: "ref", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{ResultID: 7}}},
			{Name: "embedded", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: shared}}},
			{Name: "list", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindList, ListItems: []*ResultCallLiteral{
				{Kind: ResultCallLiteralKindInt, IntValue: 3},
				{Kind: ResultCallLiteralKindDigestedString, DigestedStringValue: strings.Repeat("d", 50), DigestedStringDigest: digest.Digest("sha256:" + strings.Repeat("b", 64))},
			}}},
			{Name: "object", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindObject, ObjectFields: []*ResultCallArg{
				{Name: "field", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindEnum, EnumValue: "ENUM"}},
			}}},
		},
		ImplicitInputs: []*ResultCallArg{{Name: "implicit", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindBool, BoolValue: true}}},
	}
}

// A clone counts the nodes it allocates as it allocates them, and the count is
// what a walk of the clone measures, so nothing walks the clone again to
// charge it.
func TestCloneCountsItsBytesAsItAllocatesThem(t *testing.T) {
	t.Parallel()

	for name, frame := range map[string]*ResultCall{
		"every kind of node": frameForClone(),
		"a bare frame":       cacheTestIntCall("bare"),
	} {
		cp := frame.clone()
		assert.Assert(t, cp.ownBytes.Load() > 0, "%s: the clone's count is recorded", name)
		assert.Equal(t, cp.spineBytes(), cp.ownBytes.Load(), "%s: the clone counts its spine for itself", name)
		assert.Equal(t, measureResultCall(cp)+frameNodesBytes, cp.totalBytes(), "%s: the clone's count with its nodes' and their record's", name)
		assert.Equal(t, cp.ownBytes.Load(), cp.chargedBytes(), "%s: charging reads the count", name)
	}

	// The shared sub-frame is cloned once, so it is counted once.
	cp := frameForClone().clone()
	assert.Assert(t, cp.Receiver.Call != nil && cp.Receiver.Call == cp.Module.ResultRef.Call, "the clone keeps the sharing")
	assert.Equal(t, (*ResultCall)(nil), (*ResultCall)(nil).clone())
}

// slicedFrom reports whether s is a slice of text: its first byte is one of
// text's.
func slicedFrom(s, text string) bool {
	if s == "" {
		return false
	}
	p, base := uintptr(unsafe.Pointer(unsafe.StringData(s))), uintptr(unsafe.Pointer(unsafe.StringData(text)))
	return p >= base && p < base+uintptr(len(text))
}

// A frame built from a request holds slices of the request's text (the GraphQL
// lexer returns a name, and a string with no escape, as a slice of its input),
// and a slice keeps its whole text alive. The detached clone, which is made
// once where the frame becomes the cache's or a result's, keeps copies, so the
// text of a request is not held by the result made from it. Later clones of
// that clone share its strings instead of copying them again.
func TestCloneDetachedKeepsNoSliceOfTheTextItWasBuiltFrom(t *testing.T) {
	t.Parallel()

	// The request: a query of a few kilobytes, built at run time so that no
	// string is a constant the compiler shares.
	var query strings.Builder
	at := map[string][2]int{}
	for _, word := range []string{"withExec", "args", "contents", "view", "Container", "ENUM", "modname", "modref", "modpin", "opaque", "digested"} {
		query.WriteString(strings.Repeat(" ", 200))
		at[word] = [2]int{query.Len(), query.Len() + len(word)}
		query.WriteString(word)
	}
	text := query.String()
	part := func(word string) string { return text[at[word][0]:at[word][1]] }

	frame := &ResultCall{
		Kind:  ResultCallKindField,
		Type:  &ResultCallType{NamedType: part("Container"), NonNull: true},
		Field: part("withExec"),
		View:  call.View(part("view")),
		Module: &ResultCallModule{
			ResultRef: &ResultCallRef{ResultID: 3},
			Name:      part("modname"), Ref: part("modref"), Pin: part("modpin"),
		},
		Args: []*ResultCallArg{
			{Name: part("args"), Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: part("contents")}},
			{Name: part("opaque"), Value: &ResultCallLiteral{Kind: ResultCallLiteralKindEnum, EnumValue: part("ENUM")}},
			{Name: part("digested"), Value: &ResultCallLiteral{Kind: ResultCallLiteralKindDigestedString, DigestedStringValue: part("digested")}},
		},
	}
	strs := func(f *ResultCall) map[string]string {
		return map[string]string{
			"field": f.Field, "view": string(f.View), "type": f.Type.NamedType, "module name": f.Module.Name,
			"module ref": f.Module.Ref, "module pin": f.Module.Pin, "argument name": f.Args[0].Name,
			"string value": f.Args[0].Value.StringValue, "enum value": f.Args[1].Value.EnumValue,
			"digested value": f.Args[2].Value.DigestedStringValue,
		}
	}
	for name, s := range strs(frame) {
		assert.Assert(t, slicedFrom(s, text), "the fixture's %s is a slice of the text", name)
	}

	detached := frame.cloneDetached()
	for name, s := range strs(detached) {
		assert.Assert(t, !slicedFrom(s, text), "the detached clone's %s still points into the request's text", name)
	}
	assert.DeepEqual(t, strs(frame), strs(detached))
	assert.Equal(t, measureResultCall(frame), measureResultCall(detached), "the copies are counted as the strings were")
	assert.Equal(t, detached.spineBytes(), detached.ownBytes.Load(), "the detached clone counts what it holds")

	// A clone of the detached frame shares its strings: the second copy of a
	// frame the cache holds does not copy them again, and the two frames are
	// still separate nodes.
	again := detached.clone()
	for name, s := range strs(detached) {
		assert.Equal(t, unsafe.StringData(s), unsafe.StringData(strs(again)[name]), "the clone shares the detached frame's %s", name)
	}
	assert.Assert(t, again != detached && again.Args[0] != detached.Args[0] && again.Args[0].Value != detached.Args[0].Value && again.Module != detached.Module)
	again.Args[0].Value.StringValue = "changed"
	assert.Equal(t, part("contents"), detached.Args[0].Value.StringValue, "changing the clone leaves the frame it came from")

	// The clone of a request's frame that is not detached shares the request's
	// strings, which is what the cache's other clones rely on being cheap.
	plain := frame.clone()
	assert.Equal(t, unsafe.StringData(frame.Field), unsafe.StringData(plain.Field))
	assert.Equal(t, unsafe.StringData(frame.Args[0].Value.StringValue), unsafe.StringData(plain.Args[0].Value.StringValue))
}

// The frame a result keeps is detached from the request's text where the frame
// first becomes the result's, whichever way that happens: a result made for the
// call, a value the cache publishes with no frame of its own, and one that
// brings the frame that NewResultForCall made.
func TestResultsHoldNoSliceOfTheRequestText(t *testing.T) {
	t.Parallel()

	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, c.CloseDiscardingPersistence()) })

	var query strings.Builder
	at := map[string][2]int{}
	words := func(names ...string) {
		for _, word := range names {
			query.WriteString(strings.Repeat(" ", 300))
			at[word] = [2]int{query.Len(), query.Len() + len(word)}
			query.WriteString(word)
		}
	}
	words("fieldA", "fieldB", "fieldC", "argument", "value")
	text := query.String()
	part := func(word string) string { return text[at[word][0]:at[word][1]] }
	request := func(field string) *ResultCall {
		return &ResultCall{
			Kind:  ResultCallKindField,
			Type:  NewResultCallType(Int(0).Type()),
			Field: part(field),
			Args:  []*ResultCallArg{{Name: part("argument"), Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: part("value")}}},
		}
	}
	assertDetached := func(res AnyResult, what string) {
		t.Helper()
		frame := res.cacheSharedResult().loadResultCall()
		assert.Assert(t, frame != nil, "%s: the result has a frame", what)
		assert.Assert(t, !slicedFrom(frame.Field, text), "%s: the field name is a slice of the request's text", what)
		assert.Assert(t, !slicedFrom(frame.Args[0].Name, text), "%s: the argument name is a slice of the request's text", what)
		assert.Assert(t, !slicedFrom(frame.Args[0].Value.StringValue, text), "%s: the string argument is a slice of the request's text", what)
	}

	// A result made for the request's call, which is what a field's resolver does.
	made := cacheTestIntResult(request("fieldA"), 1)
	assertDetached(made, "NewResultForCall")

	// A value with a frame of its own: the cache keeps a copy of that frame.
	req := request("fieldB")
	res, err := c.GetOrInitCall(ctx, "s", noopTypeResolver{}, &CallRequest{ResultCall: req, IsPersistable: true}, ValueFunc(cacheTestIntResult(req, 2)))
	assert.NilError(t, err)
	assertDetached(res, "a published value with its frame")

	// A value with no frame: the cache keeps a copy of the request's.
	req = request("fieldC")
	res, err = c.GetOrInitCall(ctx, "s", noopTypeResolver{}, &CallRequest{ResultCall: req, IsPersistable: true}, ValueFunc(cacheTestPlainResult(NewInt(3))))
	assert.NilError(t, err)
	assertDetached(res, "a published value with no frame")
	assert.Assert(t, slicedFrom(req.Field, text), "the request's own frame is left alone")
}

// An element of a list is made from its list's frame, which the list's result
// holds, so its frame shares the strings of the list's, wherever the list's
// recipe has a large string argument, instead of copying them for each element.
func TestListElementsShareTheStringsOfTheirListsFrame(t *testing.T) {
	t.Parallel()

	large := strings.Repeat("l", 1<<16)
	list := NewIntArray(10, 20, 30)
	parent := (&ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType(list.Type()),
		Field: "numbers",
		Args:  []*ResultCallArg{{Name: "source", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: large}}},
	}).cloneDetached()

	for _, enumerable := range []Enumerable{
		list,
		DynamicArrayOutput{Elem: NewInt(0), Values: []Typed{NewInt(10), NewInt(20), NewInt(30)}},
		DynamicArrayInput{Elem: NewInt(0), Values: []Input{NewInt(10), NewInt(20), NewInt(30)}},
	} {
		for i := 1; i <= 3; i++ {
			res, err := enumerable.NthValue(i, parent)
			assert.NilError(t, err)
			frame := res.cacheSharedResult().loadResultCall()
			assert.Assert(t, frame != nil && frame != parent)
			assert.Equal(t, int64(i), frame.Nth)
			assert.Assert(t, frame.Type != nil && frame.Type.Elem == nil && frame.Type.NamedType == "Int", "%T element %d has the type of the list's element: %+v", enumerable, i, frame.Type)
			assert.Equal(t, unsafe.StringData(parent.Args[0].Value.StringValue), unsafe.StringData(frame.Args[0].Value.StringValue), "%T element %d shares the list's string argument", enumerable, i)
			assert.Equal(t, parent.Field, frame.Field)
			assert.Assert(t, frame.Args[0] != parent.Args[0], "the element's frame is its own")
			assert.Equal(t, measureResultCall(frame)+frameNodesBytes, frame.totalBytes(), "%T element %d counts the nodes it has, without the list's type", enumerable, i)
			assert.Assert(t, parent.Nth == 0 && parent.Type.Elem != nil, "the list's frame is left alone")
		}
	}
}

// Sealing counts a frame again after something changed it, which is what a decode
// and the resolution of pending refs do before the frame is published.
func TestSealBytesCountsAChangedFrameAgain(t *testing.T) {
	t.Parallel()

	frame := frameForClone().clone()
	before := frame.totalBytes()
	// The sub-frame is reached by the receiver, the module and an argument, and
	// leaves the frame when each of them has been resolved to a result.
	frame.Receiver.Call, frame.Receiver.ResultID = nil, 9
	frame.Module.ResultRef.Call, frame.Module.ResultRef.ResultID = nil, 9
	for _, arg := range frame.Args {
		if arg.Name == "embedded" {
			arg.Value.ResultRef.Call, arg.Value.ResultRef.ResultID = nil, 9
		}
	}
	assert.Equal(t, before, frame.totalBytes(), "the count stays until the frame is sealed")
	frame.sealBytes()
	assert.Assert(t, frame.totalBytes() < before)
	assert.Equal(t, measureResultCall(frame)+frameNodesBytes, frame.totalBytes())
	(*ResultCall)(nil).sealBytes()
}

// A frame a cache decodes from its saved rows is sealed as the row is decoded,
// outside the lock that registers it, in an engine's cache, and a blob-backed
// cache, which counts no frames, doesn't pay for the walk.
func TestImportedRowFramesAreSealedAsTheyAreDecoded(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(frameForClone())
	assert.NilError(t, err)

	var engineRow importedResultRow
	engineRow.CallFrameJSON = string(raw)
	engineRow.decode(nil, maphash.MakeSeed())
	assert.NilError(t, engineRow.frameErr)
	assert.Assert(t, engineRow.frame.ownBytes.Load() > 0)
	assert.Equal(t, measureResultCall(engineRow.frame)+frameNodesBytes, engineRow.frame.totalBytes())

	var blobBacked importedResultRow
	blobBacked.CallFrameJSON = string(raw)
	blobBacked.decode(&storedLayers{}, maphash.MakeSeed())
	assert.NilError(t, blobBacked.frameErr)
	assert.Equal(t, int64(0), blobBacked.frame.ownBytes.Load())
	assert.Assert(t, blobBacked.frame.nodes == nil)
}

// Resolving a pending ref to the result it names drops the call the ref embedded,
// and the frame's count follows it.
func TestNormalizingPendingRefsCountsTheFrameAgain(t *testing.T) {
	t.Parallel()

	f := newFrameBytesCache(t)
	dependency, ctx, session := f.publish(2048)
	embedded := dependency.cacheSharedResult().loadResultCall().clone()
	frame := cacheTestIntCall("depends-on-an-embedded-call")
	frame.Receiver = &ResultCallRef{Call: embedded}
	pending := frame.clone()
	before := pending.totalBytes()
	assert.Assert(t, before > 2048)

	assert.NilError(t, f.c.normalizePendingResultCallRefs(ctx, session, pending))
	assert.Assert(t, pending.Receiver.Call == nil && pending.Receiver.ResultID != 0)
	assert.Assert(t, pending.totalBytes() < before-2048, "the dropped call is no longer counted")
	assert.Equal(t, measureResultCall(pending)+frameNodesBytes, pending.totalBytes())
}

// Teaching a result a content digest forks its frame and replaces the frame with
// the fork. The fork shares the arguments, so the result still holds them, and
// the charge keeps them: only the spine and the digests change.
func TestTeachingAContentDigestKeepsTheChargeForTheArguments(t *testing.T) {
	t.Parallel()

	f := newFrameBytesCache(t)
	res, ctx, _ := f.publish(1 << 20)
	shared := res.cacheSharedResult()
	before := f.check()
	assert.Assert(t, before > 1<<20)

	taught, err := f.c.teachContentDigest(ctx, shared, digest.FromString("content"), []string{"extra-label"}, false)
	assert.NilError(t, err)
	assert.Assert(t, taught)
	frame := shared.loadResultCall()
	assert.Assert(t, frame.ContentDigest() == digest.FromString("content"))

	after := f.check()
	assert.Assert(t, after > 1<<20, "the 1 MiB argument is still counted: %d after", after)
	assert.Assert(t, after > before-1024 && after < before+1024, "only the spine and the digests change: %d after, %d before", after, before)
	assert.Equal(t, after, f.c.MetadataEstimate().FrameBytes)
	assert.Equal(t, after, shared.paidFrameBytes())

	// A second teach, with a new digest, replaces the first's fork the same way.
	taught, err = f.c.teachContentDigest(ctx, shared, digest.FromString("content-two"), nil, false)
	assert.NilError(t, err)
	assert.Assert(t, taught)
	again := f.check()
	assert.Assert(t, again > 1<<20 && again > after-1024 && again < after+1024, "%d, after %d", again, after)
}

// An element of a list holds a fork of the list's frame: it is charged for its
// spine, and a content digest taught to it changes that charge by the digests
// only, since the arguments it shares are charged to the list's result.
func TestTeachingAContentDigestToAListElementKeepsItsSpineCharge(t *testing.T) {
	t.Parallel()

	f := newFrameBytesCache(t)
	list, _, _ := f.publish(1 << 20)
	element, ctx, _ := f.publish(8)
	fork := list.cacheSharedResult().loadResultCall().fork()
	fork.Field = "element-of-the-list"
	f.store(element, fork)
	spine := element.cacheSharedResult().paidFrameBytes()
	assert.Assert(t, spine > 0 && spine < 4096, "the element is charged for its spine: %d", spine)
	listBytes := list.cacheSharedResult().paidFrameBytes()
	total := f.check()

	_, err := f.c.teachContentDigest(ctx, element.cacheSharedResult(), digest.FromString("element-content"), nil, false)
	assert.NilError(t, err)
	grown := element.cacheSharedResult().paidFrameBytes()
	assert.Assert(t, grown >= spine && grown-spine < 1024, "the element's charge: %d, was %d", grown, spine)
	assert.Equal(t, listBytes, list.cacheSharedResult().paidFrameBytes())
	assert.Assert(t, f.check()-total < 1024)
}

// Teaching a result a content digest while another result holds the frame it
// has replaces its frame with a fork, and the other keeps the original. The
// arguments the two share are counted once, by the original the other still
// holds: the fork adds its spine and its digests, and not the arguments again.
func TestTeachingAContentDigestWhileAnotherResultHoldsTheFrameCountsTheArgumentsOnce(t *testing.T) {
	t.Parallel()

	f := newFrameBytesCache(t)
	first, ctx, _ := f.publish(1 << 20)
	second, _, _ := f.publish(8)
	original := first.cacheSharedResult().loadResultCall()
	f.store(second, original)
	assert.Equal(t, int32(2), original.holders.Load())
	before := f.check()
	assert.Assert(t, before > 1<<20)

	taught, err := f.c.teachContentDigest(ctx, first.cacheSharedResult(), digest.FromString("content"), []string{"extra-label"}, false)
	assert.NilError(t, err)
	assert.Assert(t, taught)
	fork := first.cacheSharedResult().loadResultCall()
	assert.Assert(t, fork != original)
	assert.Equal(t, int32(1), fork.holders.Load())
	assert.Equal(t, int32(1), original.holders.Load(), "the second keeps the original")
	after := f.check()
	assert.Assert(t, after > before && after-before < 2048, "the fork adds its spine and digests to the %d counted, not its arguments: %d after", before, after)
	assert.Equal(t, after, f.c.MetadataEstimate().FrameBytes)
}

// Two rows share a frame with a 1 MiB argument and the first learns a digest, so
// that it holds a fork of the frame and the second holds the frame. The argument
// is one allocation that both reach, and it stays counted until the last of them
// lets go, in either order of release.
func TestTheArgumentsOfASharedFrameStayCountedUntilTheLastFrameThatReachesThemGoes(t *testing.T) {
	t.Parallel()

	for _, releaseFirstRowFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("first row released first %v", releaseFirstRowFirst), func(t *testing.T) {
			t.Parallel()

			f := newFrameBytesCache(t)
			first, firstCtx, firstSession := f.publish(1 << 20)
			second, secondCtx, secondSession := f.publish(8)
			original := first.cacheSharedResult().loadResultCall()
			f.store(second, original)
			record := nodesOf(t, original)

			_, err := f.c.teachContentDigest(firstCtx, first.cacheSharedResult(), digest.FromString("content"), nil, false)
			assert.NilError(t, err)
			fork := first.cacheSharedResult().loadResultCall()
			assert.Assert(t, fork != original && fork.nodes == record, "the fork points at the original's record")
			assert.Equal(t, int32(2), record.holders.Load(), "the original and its fork are held")
			assert.Assert(t, f.check() > 1<<20)

			if releaseFirstRowFirst {
				assert.NilError(t, f.c.ReleaseSession(firstCtx, firstSession))
				assert.Equal(t, int32(0), fork.holders.Load())
			} else {
				assert.NilError(t, f.c.ReleaseSession(secondCtx, secondSession))
				assert.Equal(t, int32(0), original.holders.Load())
			}
			assert.Equal(t, int32(1), record.holders.Load())
			assert.Assert(t, f.check() > 1<<20, "the row that is left still reaches the argument, and it is counted")

			if releaseFirstRowFirst {
				assert.NilError(t, f.c.ReleaseSession(secondCtx, secondSession))
			} else {
				assert.NilError(t, f.c.ReleaseSession(firstCtx, firstSession))
			}
			assert.Equal(t, int32(0), record.holders.Load())
			assert.Equal(t, int64(0), f.check())
		})
	}
}

// Teaching a digest to the second row as well gives each row a fork of the frame
// they shared. The frame is held by none of them, and the argument is counted
// once, by the record both forks point at.
func TestTeachingBothRowsOfASharedFrameCountsItsArgumentsOnce(t *testing.T) {
	t.Parallel()

	f := newFrameBytesCache(t)
	first, firstCtx, firstSession := f.publish(1 << 20)
	second, secondCtx, secondSession := f.publish(8)
	original := first.cacheSharedResult().loadResultCall()
	f.store(second, original)
	record := nodesOf(t, original)

	_, err := f.c.teachContentDigest(firstCtx, first.cacheSharedResult(), digest.FromString("content-one"), nil, false)
	assert.NilError(t, err)
	_, err = f.c.teachContentDigest(secondCtx, second.cacheSharedResult(), digest.FromString("content-two"), nil, false)
	assert.NilError(t, err)
	forkOne, forkTwo := first.cacheSharedResult().loadResultCall(), second.cacheSharedResult().loadResultCall()
	assert.Assert(t, forkOne != forkTwo && forkOne.nodes == record && forkTwo.nodes == record)
	assert.Equal(t, int32(0), original.holders.Load(), "no row holds the frame they shared")
	assert.Equal(t, int32(2), record.holders.Load())
	total := f.check()
	assert.Equal(t, forkOne.ownBytes.Load()+forkTwo.ownBytes.Load()+record.bytes, total)
	assert.Assert(t, total > 1<<20 && total < 1<<20+16<<10, "the argument is counted once: %d", total)

	assert.NilError(t, f.c.ReleaseSession(firstCtx, firstSession))
	assert.Assert(t, f.check() > 1<<20, "the second row's fork still reaches it")
	assert.NilError(t, f.c.ReleaseSession(secondCtx, secondSession))
	assert.Equal(t, int64(0), f.check())
}

// A list's frame holds the arguments its elements share. The list's result going
// while some of its elements stay leaves the arguments counted, because the
// elements' forks still reach them, until the last element goes.
func TestAListsArgumentsStayCountedWhileItsElementsHoldForksOfItsFrame(t *testing.T) {
	t.Parallel()

	f := newFrameBytesCache(t)
	list, listCtx, listSession := f.publish(1 << 20)
	listFrame := list.cacheSharedResult().loadResultCall()
	type element struct {
		ctx     context.Context
		session string
	}
	var elements []element
	for i := range 3 {
		res, ctx, session := f.publish(8)
		fork := listFrame.fork()
		fork.Field = fmt.Sprintf("element-%d", i)
		f.store(res, fork)
		elements = append(elements, element{ctx, session})
	}
	record := nodesOf(t, listFrame)
	assert.Equal(t, int32(4), record.holders.Load(), "the list's frame and the three forks")
	assert.Assert(t, f.check() > 1<<20)

	assert.NilError(t, f.c.ReleaseSession(listCtx, listSession))
	assert.Equal(t, int32(0), listFrame.holders.Load())
	assert.Equal(t, int32(3), record.holders.Load())
	assert.Assert(t, f.check() > 1<<20, "the elements still reach the list's arguments")

	for i, e := range elements {
		assert.NilError(t, f.c.ReleaseSession(e.ctx, e.session))
		if i < len(elements)-1 {
			assert.Assert(t, f.check() > 1<<20, "after %d elements", i+1)
		}
	}
	assert.Equal(t, int32(0), record.holders.Load())
	assert.Equal(t, int64(0), f.check())
}

// Teaching a row one digest after another replaces its frame with a fork each
// time. Every fork points at the one record of the nodes, so the record holds no
// frame, and each replaced spine is released as it is replaced: the count is the
// current spine and the record, and the old frames can be collected.
func TestRepeatedTeachesReleaseEachReplacedSpine(t *testing.T) {
	t.Parallel()

	f := newFrameBytesCache(t)
	res, ctx, _ := f.publish(1 << 20)
	shared := res.cacheSharedResult()
	record := nodesOf(t, shared.loadResultCall())
	const teaches = 40
	replaced := make([]weak.Pointer[ResultCall], 0, teaches)
	for i := range teaches {
		replaced = append(replaced, weak.Make(shared.loadResultCall()))
		taught, err := f.c.teachContentDigest(ctx, shared, digest.FromString(fmt.Sprintf("content-%d", i)), nil, false)
		assert.NilError(t, err)
		assert.Assert(t, taught)
		frame := shared.loadResultCall()
		assert.Assert(t, frame.nodes == record, "every fork points at the one record")
		assert.Equal(t, int32(1), record.holders.Load())
		assert.Equal(t, frame.ownBytes.Load()+record.bytes, f.check(), "the current spine and the record are what is counted")
	}
	assert.Assert(t, shared.loadResultCall().ownBytes.Load() < 16<<10, "the spine is %d bytes after %d teaches", shared.loadResultCall().ownBytes.Load(), teaches)

	runtime.GC()
	runtime.GC()
	kept := 0
	for _, old := range replaced {
		if old.Value() != nil {
			kept++
		}
	}
	assert.Equal(t, 0, kept, "the replaced frames are still reachable")
	runtime.KeepAlive(shared)
}
