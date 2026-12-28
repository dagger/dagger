package dagql

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"gotest.tools/v3/assert"
)

// A call is keyed by the value digests of the results it refers to. Once a
// result names a value apart from its recipe, the same call over it is another
// key: it runs again, and is then found by that key.
func TestACallIsKeyedByTheValuesItRefersTo(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	ctx := e.session("s")
	parent := e.attach(ctx, "s")
	var runs atomic.Int32
	e.field("child", String(""), 0, func(ctx context.Context) (AnyResult, error) {
		return NewResultForCurrentCall(ctx, String(fmt.Sprint(runs.Add(1))))
	})
	child := func() string {
		t.Helper()
		var out String
		assert.NilError(t, e.srv.Select(ctx, parent, &out, Selector{Field: "child"}))
		return string(out)
	}
	assert.Equal(t, child(), "1")
	assert.Equal(t, child(), "1")

	value := digest.FromString("a value of the parent's own")
	parent.cacheSharedResult().value.Store(&value)
	assert.Equal(t, child(), "2")
	assert.Equal(t, child(), "2")
}

// A recipe shares the frames of a result it reaches in more than one way. Its
// key is derived from each of them once: a walk of every path through these 64
// levels, each of which takes the one below twice, would not end.
func TestAKeyIsDerivedOncePerInlineCall(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	ctx := e.session("s")
	parent := e.attach(ctx, "s")

	over := func(base *ResultCallRef) *ResultCall {
		frame := cacheTestIntCall("base")
		frame.Receiver = base
		for range 64 {
			below := &ResultCallRef{Call: frame}
			arg := func(name string) *ResultCallArg {
				return &ResultCallArg{Name: name, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: below}}
			}
			frame = cacheTestIntCall("combine")
			frame.Args = []*ResultCallArg{arg("a"), arg("b")}
		}
		return frame
	}
	frame := over(&ResultCallRef{ResultID: uint64(parent.cacheSharedResult().id)})
	recipe, err := frame.deriveRecipeDigest(e.c)
	assert.NilError(t, err)
	key, err := e.c.callKey(frame)
	assert.NilError(t, err)
	assert.Equal(t, key, recipe)

	value := digest.FromString("a value of the parent's own")
	parent.cacheSharedResult().value.Store(&value)
	key, err = e.c.callKey(frame)
	assert.NilError(t, err)
	assert.Assert(t, key != recipe, "the key follows the value at the bottom")
	again, err := e.c.callKey(frame)
	assert.NilError(t, err)
	assert.Equal(t, again, key)
}

// A structural input is named as the call asked for it, whatever value answers
// it: the value's digest is what the cache looks the call up by.
func TestAStructuralInputIsNamedByItsRecipe(t *testing.T) {
	t.Parallel()
	e := newListItemTestEnv(t)
	ctx := e.session("s")
	parent := e.attach(ctx, "s")
	res := parent.cacheSharedResult()
	ref := ResultCallStructuralInputRef{Result: &ResultCallRef{ResultID: uint64(res.id)}}
	recipe, err := res.loadResultCall().deriveRecipeDigest(e.c)
	assert.NilError(t, err)

	value := digest.FromString("a value of the parent's own")
	res.value.Store(&value)
	named, err := ref.InputDigest(ContextWithCache(ctx, e.c))
	assert.NilError(t, err)
	assert.Equal(t, named, recipe)
	taken, err := ref.inputValue(e.c)
	assert.NilError(t, err)
	assert.Equal(t, taken, value)
}

// A function called over a result whose value is named apart from its recipe
// makes an entry under the call's key, and the record of what it read is that
// entry's, as for any call that made its own.
func TestACallOverAValueNamedApartKeepsItsReadRecord(t *testing.T) {
	t.Parallel()
	h := newCollectorTest(t)
	ws := h.published("ws", 1)
	value := digest.FromString("a value of the workspace's own")
	ws.cacheSharedResult().value.Store(&value)
	hook := newReadHook("fn", ws)
	made := h.function(hook, "fn", func(ctx context.Context) AnyResult {
		h.call(ctx, h.request("contents", ws, strArg("path", "ok")), 7)
		return nil
	}, refLiteralArg("source", h.refLiteral(ws).ResultRef))

	h.c.egraphMu.RLock()
	defer h.c.egraphMu.RUnlock()
	assert.Equal(t, len(h.c.captureOwnReadsLocked(resultID(made), time.Now().Unix())), 1)
}
