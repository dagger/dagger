package dagql

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// expiryTest makes calls to a cache whose clock the test sets.
type expiryTest struct {
	t    *testing.T
	path string
	now  atomic.Int64
	ctx  context.Context
	c    *Cache
	srv  *Server
}

// expiryTestStart is when the clock of an expiryTest starts.
const expiryTestStart = 1_800_000_000

func newExpiryTest(t *testing.T) *expiryTest {
	e := &expiryTest{t: t, path: filepath.Join(t.TempDir(), "cache.db")}
	e.now.Store(expiryTestStart)
	e.open()
	return e
}

func (e *expiryTest) open() {
	e.t.Helper()
	e.ctx, e.c, e.srv = persistedListTestCache(e.t, e.path, WithClock(func() time.Time { return time.Unix(e.now.Load(), 0) }))
}

// at sets the clock to a number of seconds after its start.
func (e *expiryTest) at(seconds int64) { e.now.Store(expiryTestStart + seconds) }

func (e *expiryTest) in(session string) context.Context {
	return currentEntryTestSession(e.ctx, e.c, session)
}

// expiryResolver is what a call of an expiryTest does. One that returns nothing
// has its field's name for its result.
type expiryResolver func(ctx context.Context) (AnyResult, error)

// call makes field's call, with a TTL if it isn't 0.
func (e *expiryTest) call(ctx context.Context, field string, ttl int64, fn expiryResolver, edit ...func(*CallRequest)) (AnyResult, error) {
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
	req := &CallRequest{ResultCall: frame, TTL: ttl, IsPersistable: true}
	for _, ed := range edit {
		ed(req)
	}
	return e.c.GetOrInitCall(ctx, callSessionID(ctx), e.srv, req, func(ctx context.Context) (AnyResult, error) {
		if fn != nil {
			if res, err := fn(ctx); res != nil || err != nil {
				return res, err
			}
		}
		return NewResultForCall(String(field), frame)
	})
}

// callSessionID is the session that ctx's client is in.
func callSessionID(ctx context.Context) string {
	client, _ := engine.ClientMetadataFromContext(ctx)
	return client.SessionID
}

func (e *expiryTest) must(res AnyResult, err error) AnyResult {
	e.t.Helper()
	require.NoError(e.t, err)
	return res
}

// expiresAt is how many seconds after the start of the clock the result's entry
// expires, or 0 for never.
func (e *expiryTest) expiresAt(res AnyResult) int64 {
	e.c.egraphMu.RLock()
	defer e.c.egraphMu.RUnlock()
	if at := res.cacheSharedResult().expiresAtUnix; at != 0 {
		return at - expiryTestStart
	}
	return 0
}

// retainedUntil is until when the cache keeps the result's entry for later
// sessions, as expiresAt counts, and whether it does.
func (e *expiryTest) retainedUntil(res AnyResult) (int64, bool) {
	e.c.egraphMu.RLock()
	defer e.c.egraphMu.RUnlock()
	edge, ok := e.c.persistedEdgesByResult[res.cacheSharedResult().id]
	if edge.expiresAtUnix != 0 {
		return edge.expiresAtUnix - expiryTestStart, ok
	}
	return 0, ok
}

// The result of a call that has no TTL is good no longer than the results that it
// was made from, however it came by them, and an answer from the cache doesn't make
// one good for longer. A TTL is its author's word instead.
func TestAResultExpiresWithWhatItWasMadeFrom(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		ttl      int64
		resolver func(e *expiryTest) expiryResolver
		want     int64
	}{
		"a call with a TTL that runs": {0, func(e *expiryTest) expiryResolver {
			return func(ctx context.Context) (AnyResult, error) {
				_, err := e.call(ctx, "new", 500, nil)
				return nil, err
			}
		}, 600},
		"a call with a TTL that the cache answers": {0, func(e *expiryTest) expiryResolver {
			return func(ctx context.Context) (AnyResult, error) {
				_, err := e.call(ctx, "timed", 1000, nil)
				return nil, err
			}
		}, 1000},
		"the first of several to expire": {0, func(e *expiryTest) expiryResolver {
			return func(ctx context.Context) (AnyResult, error) {
				_, longer := e.call(ctx, "longer", 7200, nil)
				_, timed := e.call(ctx, "timed", 1000, nil)
				_, untimed := e.call(ctx, "untimed", 0, nil)
				return nil, errors.Join(longer, timed, untimed)
			}
		}, 1000},
		"a call over a call with a TTL": {0, func(e *expiryTest) expiryResolver {
			return func(ctx context.Context) (AnyResult, error) {
				_, err := e.call(ctx, "over", 0, func(ctx context.Context) (AnyResult, error) {
					_, err := e.call(ctx, "timed", 1000, nil)
					return nil, err
				})
				return nil, err
			}
		}, 1000},
		"a call that isn't cached, over one with a TTL": {0, func(e *expiryTest) expiryResolver {
			return func(ctx context.Context) (AnyResult, error) {
				_, err := e.call(ctx, "uncached", 0, func(ctx context.Context) (AnyResult, error) {
					_, err := e.call(ctx, "timed", 1000, nil)
					return nil, err
				}, func(req *CallRequest) { req.DoNotCache = true })
				return nil, err
			}
		}, 1000},
		"a failure over a call with a TTL": {0, func(e *expiryTest) expiryResolver {
			return func(ctx context.Context) (AnyResult, error) {
				_, err := e.call(ctx, "fails", 7200, func(ctx context.Context) (AnyResult, error) {
					_, err := e.call(ctx, "timed", 1000, nil)
					return nil, errors.Join(err, errors.New("no good"))
				})
				if err == nil {
					return nil, errors.New("the call didn't fail")
				}
				return nil, nil
			}
		}, 1000},
		"a call with a TTL, for a call that has one": {5000, func(e *expiryTest) expiryResolver {
			return func(ctx context.Context) (AnyResult, error) {
				_, err := e.call(ctx, "timed", 1000, nil)
				return nil, err
			}
		}, 5100},
		"what the resolver says, for a call that has a TTL": {5000, func(e *expiryTest) expiryResolver {
			return func(ctx context.Context) (AnyResult, error) {
				ExpireBy(ctx, expiryTestStart+3000)
				ExpireBy(ctx, 0)
				ExpireBy(ctx, expiryTestStart+4000)
				return nil, nil
			}
		}, 3000},
		"a call that says nothing of the result": {0, func(e *expiryTest) expiryResolver {
			return func(ctx context.Context) (AnyResult, error) {
				_, err := e.call(WithoutWorldReads(ctx), "timed", 1000, nil)
				return nil, err
			}
		}, 0},
		"a call whose inputs decide what it returns": {0, func(e *expiryTest) expiryResolver {
			return func(ctx context.Context) (AnyResult, error) {
				_, err := e.call(ctx, "neutral", 0, func(ctx context.Context) (AnyResult, error) {
					_, err := e.call(ctx, "timed", 1000, nil)
					return nil, err
				}, func(req *CallRequest) { req.ReadMetadata.World = WorldNeutral })
				return nil, err
			}
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newExpiryTest(t)
			e.must(e.call(e.in("first"), "timed", 1000, nil))
			e.at(100)
			res := e.must(e.call(e.in("second"), "outer", tc.ttl, tc.resolver(e)))
			require.Equal(t, tc.want, e.expiresAt(res))
			if tc.want == 0 {
				return
			}
			e.at(tc.want - 1)
			require.True(t, e.must(e.call(e.in("third"), "outer", tc.ttl, nil)).HitCache())
			e.at(tc.want)
			require.False(t, e.must(e.call(e.in("fourth"), "outer", tc.ttl, nil)).HitCache())
		})
	}
}

// Calls that return an entry the cache already held are answered with it for as long
// as each of them stands, and leave it as good as it was for every other call.
func TestACallThatReturnsAnEntryExpiresWithoutIt(t *testing.T) {
	t.Parallel()
	e := newExpiryTest(t)
	shared := func(ctx context.Context) (AnyResult, error) { return e.call(ctx, "shared", 0, nil) }
	entry := e.must(shared(e.in("a"))).cacheSharedResult()
	// overTimed returns the entry as well, and is good for as long as another call.
	overTimed := func(ctx context.Context) (AnyResult, error) {
		if _, err := e.call(ctx, "timed", 1000, nil); err != nil {
			return nil, err
		}
		return shared(ctx)
	}
	never := func(context.Context) (AnyResult, error) { return nil, errors.New("the call ran") }

	first := e.in("a")
	require.Same(t, entry, e.must(e.call(first, "hourly", 3600, shared)).cacheSharedResult())
	require.Same(t, entry, e.must(e.call(first, "overTimed", 0, overTimed)).cacheSharedResult())
	require.Same(t, entry, e.must(e.call(first, "always", 0, shared)).cacheSharedResult())
	require.Zero(t, e.expiresAt(Result[Typed]{shared: entry}))

	e.at(999)
	for field, ttl := range map[string]int64{"hourly": 3600, "overTimed": 0, "always": 0} {
		require.Same(t, entry, e.must(e.call(e.in("b"), field, ttl, never)).cacheSharedResult(), field)
	}
	// What is made from the answer is good for as long as the call that gave it.
	made := e.must(e.call(e.in("b"), "madeOfHourly", 0, func(ctx context.Context) (AnyResult, error) {
		_, err := e.call(ctx, "hourly", 3600, never)
		return nil, err
	}))
	require.Equal(t, int64(3600), e.expiresAt(made))

	e.at(1000)
	_, err := e.call(e.in("c"), "overTimed", 0, never)
	require.ErrorContains(t, err, "the call ran")
	for field, ttl := range map[string]int64{"hourly": 3600, "always": 0} {
		require.Same(t, entry, e.must(e.call(e.in("c"), field, ttl, never)).cacheSharedResult(), field)
	}

	e.at(3600)
	_, err = e.call(e.in("d"), "hourly", 3600, never)
	require.ErrorContains(t, err, "the call ran")
	require.Same(t, entry, e.must(e.call(e.in("d"), "always", 0, never)).cacheSharedResult())
	// It runs again and returns the entry again, for as long as before.
	require.Same(t, entry, e.must(e.call(e.in("d"), "hourly", 3600, shared)).cacheSharedResult())
	e.at(7199)
	require.Same(t, entry, e.must(e.call(e.in("e"), "hourly", 3600, never)).cacheSharedResult())
	e.at(7200)
	_, err = e.call(e.in("e"), "hourly", 3600, never)
	require.ErrorContains(t, err, "the call ran")
}

// Of two entries that a call returned one after the other, it is answered with the
// last.
func TestACallIsAnsweredWithTheLastEntryItReturned(t *testing.T) {
	t.Parallel()
	e := newExpiryTest(t)
	returns := func(field string) expiryResolver {
		return func(ctx context.Context) (AnyResult, error) { return e.call(ctx, field, 0, nil) }
	}
	e.must(e.call(e.in("a"), "hourly", 3600, returns("first")))
	e.at(3600)
	e.must(e.call(e.in("b"), "hourly", 3600, returns("second")))
	res := e.must(e.call(e.in("c"), "hourly", 3600, returns("third")))
	require.Equal(t, String("second"), res.Unwrap())
}

// The cache keeps an entry for later sessions as long as any call that returned it
// can be answered with it, and a restart keeps until when each call can.
func TestAnEntryIsKeptAsLongAsACallNeedsIt(t *testing.T) {
	t.Parallel()
	e := newExpiryTest(t)
	unkept := func(req *CallRequest) { req.IsPersistable = false }
	shared := func(ctx context.Context) (AnyResult, error) { return e.call(ctx, "shared", 0, nil, unkept) }
	never := func(context.Context) (AnyResult, error) { return nil, errors.New("the call ran") }

	var entry AnyResult
	for _, step := range []struct {
		field string
		ttl   int64
		want  int64
	}{{"hourly", 3600, 3600}, {"daily", 86400, 86400}, {"minutely", 60, 86400}} {
		entry = e.must(e.call(e.in("a"), step.field, step.ttl, shared))
		until, kept := e.retainedUntil(entry)
		require.True(t, kept)
		require.Equal(t, step.want, until, step.field)
	}

	require.NoError(t, e.c.ReleaseSession(e.ctx, "a"))
	require.NoError(t, e.c.Close(e.ctx))
	e.at(3599)
	e.open()
	hit := e.must(e.call(e.in("b"), "hourly", 3600, never))
	require.Equal(t, String("shared"), hit.Unwrap())
	require.Zero(t, e.expiresAt(hit))
	e.at(3600)
	_, err := e.call(e.in("b"), "hourly", 3600, never)
	require.ErrorContains(t, err, "the call ran")
	require.Equal(t, String("shared"), e.must(e.call(e.in("b"), "daily", 86400, never)).Unwrap())

	entry = e.must(e.call(e.in("b"), "always", 0, shared))
	until, kept := e.retainedUntil(entry)
	require.True(t, kept)
	require.Zero(t, until)
}

// A result that is good in the session of its run alone is good there for no longer
// than what it was made from, too.
func TestAResultOfAScopeExpiresInIt(t *testing.T) {
	t.Parallel()
	for name, last := range map[string]string{"of its own": "", "of another call": "shared"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newExpiryTest(t)
			runs := 0
			call := func(session string) {
				e.must(e.call(e.in(session), "scoped", 0, func(ctx context.Context) (AnyResult, error) {
					runs++
					MarkExternalRead(ctx)
					_, err := e.call(ctx, "timed", 1000, nil)
					if err != nil || last == "" {
						return nil, err
					}
					return e.call(ctx, last, 0, nil)
				}))
			}
			call("a")
			e.at(999)
			call("a")
			require.Equal(t, 1, runs)
			made := e.must(e.call(e.in("a"), "over", 0, func(ctx context.Context) (AnyResult, error) {
				_, err := e.call(ctx, "scoped", 0, nil)
				return nil, err
			}))
			require.Equal(t, int64(1000), e.expiresAt(made))
			call("b")
			require.Equal(t, 2, runs)
			e.at(1000)
			call("a")
			require.Equal(t, 3, runs)
		})
	}
}

// Calls over inputs that turn out to be equal each keep the entry that they returned,
// and until when, as calls that no TTL limits do (TestCacheRunReturningAnEntryIsIndexed).
// So they do after a restart.
func TestCallsOverInputsFoundEqualKeepTheirOwnEntries(t *testing.T) {
	t.Parallel()
	e := newExpiryTest(t)
	made := func(field string) AnyResult { return e.must(e.call(e.in("a"), field, 0, nil)) }
	// passed is a call over the input that returns the entry where it runs.
	passed := func(over AnyResult, ttl int64, entry AnyResult) (AnyResult, error) {
		return e.call(e.in("a"), "passed", ttl, func(context.Context) (AnyResult, error) {
			if entry == nil {
				return nil, errors.New("the call ran")
			}
			return entry, nil
		}, func(req *CallRequest) {
			req.ResultCall.Receiver = &ResultCallRef{ResultID: uint64(over.cacheSharedResult().id)}
		})
	}
	x, y, a, b := made("x"), made("y"), made("a"), made("b")
	e.must(passed(x, 1000, a))
	e.must(passed(y, 2000, b))
	for _, input := range []AnyResult{x, y} {
		require.NoError(t, e.c.TeachContentDigest(e.ctx, input, digest.FromString("equal inputs")))
	}
	check := func() {
		t.Helper()
		e.at(999)
		require.Equal(t, String("a"), e.must(passed(x, 1000, nil)).Unwrap())
		require.Equal(t, String("b"), e.must(passed(y, 2000, nil)).Unwrap())
		e.at(1000)
		_, err := passed(x, 1000, nil)
		require.ErrorContains(t, err, "the call ran", "the answer of the other call is not its own")
		require.Equal(t, String("b"), e.must(passed(y, 2000, nil)).Unwrap())
	}
	check()
	e.at(0)
	require.NoError(t, e.c.ReleaseSession(e.ctx, "a"))
	require.NoError(t, e.c.Close(e.ctx))
	e.open()
	check()
}

// A call with a TTL that is answered with an entry which stands for longer, because it
// says itself what its result is, is answered with it for as long as its TTL says, and
// leaves the entry as good as it was. Then it runs, whether the entry is good for less
// than another such time or for good.
func TestACallWithATTLIsBoundToAnEntryThatOutlivesIt(t *testing.T) {
	t.Parallel()
	for name, entryTTL := range map[string]int64{"for good": 0, "for a while": 5400} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newExpiryTest(t)
			content := digest.FromString("the content")
			shared := func(ctx context.Context) (AnyResult, error) {
				return e.call(ctx, "shared", entryTTL, func(ctx context.Context) (AnyResult, error) {
					res, err := NewResultForCurrentCall(ctx, String("shared"))
					if err != nil {
						return nil, err
					}
					return res.WithContentDigest(ctx, content)
				})
			}
			sameContent := func(req *CallRequest) {
				req.ResultCall.ExtraDigests = []call.ExtraDigest{{Digest: content, Label: call.ExtraDigestLabelContent}}
			}
			alias := func(ctx context.Context, fn expiryResolver) (AnyResult, error) {
				return e.call(ctx, "alias", 3600, fn, sameContent)
			}
			never := func(context.Context) (AnyResult, error) { return nil, errors.New("the call ran") }

			entry := e.must(shared(e.in("a"))).cacheSharedResult()
			for _, at := range []int64{0, 1, 3599} {
				e.at(at)
				require.Same(t, entry, e.must(alias(e.in("a"), never)).cacheSharedResult())
			}
			made := e.must(e.call(e.in("a"), "over", 0, func(ctx context.Context) (AnyResult, error) {
				_, err := alias(ctx, never)
				return nil, err
			}))
			require.Equal(t, int64(3600), e.expiresAt(made))
			require.Equal(t, entryTTL, e.expiresAt(Result[Typed]{shared: entry}))

			e.at(3600)
			_, err := alias(e.in("b"), never)
			require.ErrorContains(t, err, "the call ran")
			require.Same(t, entry, e.must(alias(e.in("b"), shared)).cacheSharedResult())
			e.at(5399)
			require.Same(t, entry, e.must(alias(e.in("c"), never)).cacheSharedResult())
			require.Equal(t, entryTTL, e.expiresAt(Result[Typed]{shared: entry}))
		})
	}
}

// Nothing is kept of a hit on an entry that still attaches, but the caller learns all the
// same that the call's key doesn't stand for the entry.
func TestAnEntryThatStillAttachesIsNotNamedByACallThatItOutlives(t *testing.T) {
	t.Parallel()
	e := newExpiryTest(t)
	content := digest.FromString("the content")
	entry := e.must(e.call(e.in("a"), "shared", 0, func(ctx context.Context) (AnyResult, error) {
		res, err := NewResultForCurrentCall(ctx, String("shared"))
		if err != nil {
			return nil, err
		}
		return res.WithContentDigest(ctx, content)
	})).cacheSharedResult()

	entry.openAttachment(nil)
	before := entry.loadPayloadState().lastUsedAtUnixNano
	type answer struct {
		res AnyResult
		err error
	}
	answered, report := make(chan answer, 1), NewCallReport()
	go func() {
		res, err := e.call(ContextWithCallReport(e.in("b"), report), "alias", 3600, func(context.Context) (AnyResult, error) {
			return nil, errors.New("the call ran")
		}, func(req *CallRequest) {
			req.ResultCall.ExtraDigests = []call.ExtraDigest{{Digest: content, Label: call.ExtraDigestLabelContent}}
		})
		answered <- answer{res, err}
	}()
	require.Eventually(t, func() bool { return entry.loadPayloadState().lastUsedAtUnixNano != before }, 10*time.Second, time.Millisecond, "the call found the entry")
	require.True(t, entry.endAttachment(nil))
	got := <-answered
	require.Same(t, entry, e.must(got.res, got.err).cacheSharedResult())
	require.True(t, report.ReuseDeclined())
}

// A call that is answered with another call's entry for a time says so to the remote cache:
// its span has the record that binds it, whether it was given the entry by its own run, by
// a lookup, or by the binding. An engine that gets the entry with the record answers the
// call for as long, and its entry is as good as it was.
func TestABindingIsReportedAndAnswersTheCallOnAnotherEngine(t *testing.T) {
	t.Parallel()
	a, b := newExpiryTest(t), newExpiryTest(t)
	content := digest.FromString("the content")
	entry := a.must(a.call(a.in("a"), "shared", 0, func(ctx context.Context) (AnyResult, error) {
		res, err := NewResultForCurrentCall(ctx, String("shared"))
		if err != nil {
			return nil, err
		}
		return res.WithContentDigest(ctx, content)
	}))
	never := func(context.Context) (AnyResult, error) { return nil, errors.New("the call ran") }

	reported := func(session, field string, fn expiryResolver, edit ...func(*CallRequest)) TransferredRead {
		t.Helper()
		ev, report := NewCacheDecision(), NewCallReport()
		res := a.must(a.call(ContextWithCallReport(a.in(session), report), field, 3600, fn, append(edit, func(req *CallRequest) { req.CacheEvidence = ev })...))
		require.Same(t, entry.cacheSharedResult(), res.cacheSharedResult())
		require.True(t, report.ReuseDeclined(), "nothing is kept of the call by its key")
		require.True(t, ev.ReuseRecorded)
		read, err := protocol.DecodeCallReads(ev.CallReads)
		require.NoError(t, err)
		require.Equal(t, bindingPlan().Digest, read.Plan)
		require.Equal(t, int64(expiryTestStart+3600), read.ExpiresAtUnix)
		return read
	}
	returned := reported("a", "returned", func(context.Context) (AnyResult, error) { return entry, nil })
	require.Equal(t, returned, reported("b", "returned", never), "found by its binding")
	found := reported("a", "found", never, func(req *CallRequest) {
		req.ResultCall.ExtraDigests = []call.ExtraDigest{{Digest: content, Label: call.ExtraDigestLabelContent}}
	})
	require.NotEqual(t, returned.Base, found.Base)

	bundle := exportTestBundle(t, a.in("a"), a.c, entry)
	require.Len(t, bundle.Rows, 1)
	require.Empty(t, bundle.Rows[0].Reads, "the entry doesn't carry them")
	bundle.Rows[0].ReturnedReads = []TransferredRead{returned, found}
	reply, err := b.c.MergeValues(b.in("a"), cloudCacheID, bundle)
	require.NoError(t, err)
	require.Len(t, reply.Imported(), 1)

	b.at(3599)
	for _, field := range []string{"returned", "found"} {
		res := b.must(b.call(b.in("b"), field, 3600, never))
		require.Equal(t, reply.Imported()[0].ResultID, uint64(res.cacheSharedResult().id))
		require.Zero(t, b.expiresAt(res))
	}
	b.at(3600)
	_, err = b.call(b.in("c"), "returned", 3600, never)
	require.ErrorContains(t, err, "the call ran")
}
