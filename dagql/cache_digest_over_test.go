package dagql

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// digestOverTest is an engine with a command, which each engine runs itself, and
// steps over what the command made.
type digestOverTest struct {
	t   *testing.T
	ctx context.Context
	c   *Cache
	srv *Server
}

func newDigestOverTest(t *testing.T) digestOverTest {
	t.Helper()
	ctx, c, srv := transferTestCache(t)
	return digestOverTest{t: t, ctx: ctx, c: c, srv: srv}
}

// step is e's call of a field on over, which is nil for a field of the query.
// content makes the content digest of what the call returns, if it is set.
func (e digestOverTest) step(field string, over AnyResult, follows bool, content func(InputDigests) (digest.Digest, error)) AnyResult {
	e.t.Helper()
	frame := callRecordTestFrame(field)
	frame.FollowsFromInputs = follows
	if over != nil {
		frame.Receiver = &ResultCallRef{ResultID: uint64(over.cacheSharedResult().id)}
	}
	res, err := e.c.GetOrInitCall(e.ctx, "test-session", e.srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
		made, err := NewResultForCall(&transferTestValue{Text: field}, frame)
		if err != nil || content == nil {
			return made, err
		}
		return made.WithDigestOver(ctx, content)
	})
	require.NoError(e.t, err)
	return res
}

func (e digestOverTest) command() AnyResult { return e.step("command", nil, false, nil) }

// copy is a step whose content digest is made of over's, as that of a copy of a
// directory is.
func (e digestOverTest) copy(over AnyResult) AnyResult {
	e.t.Helper()
	return e.step("copy", over, true, func(digests InputDigests) (digest.Digest, error) {
		of, err := digests.Of(e.ctx, over)
		return digest.FromString("copy of " + of.String()), err
	})
}

// service is a step over what its container is made of.
func (e digestOverTest) service(over AnyResult) AnyResult { return e.step("service", over, true, nil) }

func (e digestOverTest) name(res AnyResult) digest.Digest {
	e.t.Helper()
	return contentPreferredTestDigest(e.t, e.c, res.cacheSharedResult())
}

func (e digestOverTest) telemetryName(res AnyResult) digest.Digest {
	e.t.Helper()
	dig, err := res.cacheSharedResult().loadResultCall().ContentPreferredDigestForTelemetry(e.ctx)
	require.NoError(e.t, err)
	return dig
}

func (e digestOverTest) heldDigest(res AnyResult) digest.Digest {
	e.t.Helper()
	dig, err := HeldDigest(e.ctx, res)
	require.NoError(e.t, err)
	return dig
}

func (e digestOverTest) contentDigest(res AnyResult) digest.Digest {
	return res.cacheSharedResult().loadResultCall().ContentDigest()
}

func (e digestOverTest) loadID(id sharedResultID) AnyResult {
	e.t.Helper()
	res, err := e.c.LoadResultByResultID(e.ctx, "test-session", e.srv, uint64(id))
	require.NoError(e.t, err)
	return res
}

// Two engines run one command, and each copies what it made. The runs can have
// made different files, so nothing over one copy may answer for the other. A
// service over either copy still has one name, also where it came from the other
// engine.
func TestAContentDigestOverARunHasANameBesideIt(t *testing.T) {
	t.Parallel()

	for name, over := range map[string]func(digestOverTest) AnyResult{
		"a copy":              func(e digestOverTest) AnyResult { return e.copy(e.command()) },
		"a copy of a copy":    func(e digestOverTest) AnyResult { return e.copy(e.copy(e.command())) },
		"a step above a copy": func(e digestOverTest) AnyResult { return e.step("child", e.copy(e.command()), true, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b := newDigestOverTest(t), newDigestOverTest(t)
			aOver, bOver := over(a), over(b)
			aService, bService := a.service(aOver), b.service(bOver)
			require.NotEqual(t, a.heldDigest(aOver), b.heldDigest(bOver))
			require.Equal(t, a.name(aService), b.name(bService))
			require.Equal(t, a.telemetryName(aService), b.telemetryName(bService))

			landed := landingTestMerge(t, b.ctx, b.c, uploadTestBundle(t, a.ctx, a.c, aService))
			for _, pair := range [][2]AnyResult{{aOver, bOver}, {aService, bService}} {
				theirs, own := landed[pair[0].cacheSharedResult().id], pair[1].cacheSharedResult().id
				require.NotZero(t, theirs)
				require.NotEqual(t, own, theirs)
				require.False(t, landingTestInClass(b.c, own, theirs))
				require.Equal(t, a.name(pair[0]), b.name(b.loadID(theirs)))
			}
		})
	}
}

// A copy of what no command made has a content digest that is the same on every
// engine. It needs no name beside it.
func TestAContentDigestOverNoRunHasNoName(t *testing.T) {
	t.Parallel()

	a, b := newDigestOverTest(t), newDigestOverTest(t)
	aCopy, bCopy := a.copy(a.step("source", nil, true, nil)), b.copy(b.step("source", nil, true, nil))
	require.Equal(t, a.contentDigest(aCopy), b.contentDigest(bCopy))
	require.Equal(t, a.contentDigest(aCopy), a.name(aCopy))
	require.Nil(t, aCopy.cacheSharedResult().loadResultCall().ContentPreferred)
}

// A name belongs to the content digest that it was made with.
func TestANameStaysWithItsContentDigest(t *testing.T) {
	t.Parallel()

	e := newDigestOverTest(t)
	made := e.copy(e.command())
	content, name := e.contentDigest(made), e.name(made)
	require.NotEqual(t, content, name)

	detached, err := newResultWithFrame(made.cacheSharedResult().loadResultCall().clone(), made.Unwrap()).WithSessionResourceHandle(e.ctx, "handle")
	require.NoError(t, err)
	require.Equal(t, name, e.name(detached), "a session handle leaves the result its content")
	again, err := detached.WithContentDigest(e.ctx, content, "label")
	require.NoError(t, err)
	require.Equal(t, name, e.name(again))
	other, err := detached.WithContentDigest(e.ctx, digest.FromString("other"))
	require.NoError(t, err)
	require.Equal(t, digest.FromString("other"), e.name(other))

	require.NoError(t, e.c.TeachContentDigest(e.ctx, made, content, "label"))
	require.Equal(t, name, e.name(made))
	item, err := made.cacheSharedResult().loadResultCall().forkItem(1).deriveContentPreferredDigest(e.c)
	require.NoError(t, err)
	require.NotEqual(t, name, item, "an item of a list isn't the list")
	require.NoError(t, e.c.TeachContentDigest(e.ctx, made, digest.FromString("other")))
	require.Equal(t, digest.FromString("other"), e.name(made))
}

// A record over a command that hasn't run loses its content digest where another
// engine merges it: the engine's own run can be another. The service above keeps
// its name.
func TestANameOutlivesADroppedContentDigest(t *testing.T) {
	t.Parallel()

	a, d := landingTestEngine(t, "a"), landingTestEngine(t, "d")
	copyOf := func(w *adoptTest, over AnyResult) AnyResult {
		return digestOverTest{t: t, ctx: w.ctx, c: w.c, srv: w.srv}.copy(over)
	}
	for _, w := range []*adoptTest{a, d} {
		w.srv.InstallObject(NewClass(w.srv, ClassOpts[*transferTestValue]{}))
	}
	made := copyOf(d, unboundTestStep(d))
	landed := landingTestMerge(t, a.ctx, a.c, uploadTestBundle(t, d.ctx, d.c, made))
	a.c.egraphMu.RLock()
	received := a.c.resultsByID[landed[d.id(made)]]
	a.c.egraphMu.RUnlock()
	require.NotNil(t, received)
	require.Empty(t, received.loadResultCall().ContentDigest())
	require.Equal(t, contentPreferredTestDigest(t, d.c, made.cacheSharedResult()), contentPreferredTestDigest(t, a.c, received))
	require.Equal(t, contentPreferredTestDigest(t, d.c, made.cacheSharedResult()), contentPreferredTestDigest(t, a.c, copyOf(a, unboundTestStep(a)).cacheSharedResult()))
}

// A restart leaves a result its name.
func TestANameIsSavedWithItsResult(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "cache.db")
	open := func() digestOverTest {
		ctx, c, srv := contentPreferredTestCacheAt(t, path)
		return digestOverTest{t: t, ctx: ctx, c: c, srv: srv}
	}
	e := open()
	made := e.copy(e.command())
	content, name, id := e.contentDigest(made), e.name(made), made.cacheSharedResult().id
	service := e.name(e.service(made))
	require.NoError(t, e.c.ReleaseSession(e.ctx, "test-session"))
	require.NoError(t, e.c.Close(e.ctx))

	e = open()
	defer func() { require.NoError(t, e.c.CloseDiscardingPersistence()) }()
	restored := e.loadID(id)
	require.Equal(t, content, e.contentDigest(restored))
	require.Equal(t, name, e.name(restored))
	require.Equal(t, service, e.name(e.service(restored)))
	require.NoError(t, e.c.ReleaseSession(e.ctx, "test-session"))
}

// Whether a content digest is made of what an object holds alone is known for as
// long as the object has that digest, also of an object that the cache holds
// already, and on another engine.
func TestContentAloneStaysWithItsContentDigest(t *testing.T) {
	t.Parallel()

	e, other := newDigestOverTest(t), newDigestOverTest(t)
	of := func(content string) func(InputDigests) (digest.Digest, error) {
		return func(InputDigests) (digest.Digest, error) { return digest.FromString(content), nil }
	}
	frameOf := func(res AnyResult) *ResultCall { return res.cacheSharedResult().loadResultCall() }

	made := e.step("make", nil, true, of("content and call"))
	require.False(t, frameOf(made).IdentifiedByContentAlone())
	recipe, err := frameOf(made).deriveRecipeDigest(e.c)
	require.NoError(t, err)
	_, err = made.WithContentAloneAny(e.ctx, of("content"))
	require.NoError(t, err)
	require.True(t, frameOf(made).IdentifiedByContentAlone())
	require.NoError(t, e.c.TeachContentDigest(e.ctx, made, digest.FromString("content"), "label"))
	require.True(t, frameOf(made).IdentifiedByContentAlone())
	after, err := frameOf(made).deriveRecipeDigest(e.c)
	require.NoError(t, err)
	require.Equal(t, recipe, after)

	landed := landingTestMerge(t, other.ctx, other.c, uploadTestBundle(t, e.ctx, e.c, made))
	require.True(t, frameOf(other.loadID(landed[made.cacheSharedResult().id])).IdentifiedByContentAlone())

	detached := newResultWithFrame(frameOf(made).clone(), made.Unwrap())
	require.True(t, frameOf(detached).IdentifiedByContentAlone())
	require.False(t, frameOf(detached).forkItem(1).IdentifiedByContentAlone(), "an item of a list isn't the list")
	replaced, err := detached.WithContentDigest(e.ctx, digest.FromString("another"))
	require.NoError(t, err)
	require.False(t, frameOf(replaced).IdentifiedByContentAlone())
	alone, err := replaced.WithContentAloneAny(e.ctx, of("content"))
	require.NoError(t, err)
	require.True(t, frameOf(alone).IdentifiedByContentAlone())
	require.NoError(t, e.c.TeachContentDigest(e.ctx, made, digest.FromString("another")))
	require.False(t, frameOf(made).IdentifiedByContentAlone())
}
