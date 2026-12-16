package dagql

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
)

const observedTestKey = digest.Digest("observed-test-key")

func observedTestRecord(read string) *ObservedRecord {
	return &ObservedRecord{Key: observedTestKey, Reads: []ObservedReads{{
		Mount: "/src", Source: "source", Complete: true,
		Looked: []string{read}, Digest: digest.FromString(read),
	}}}
}

// observedTestRun runs the persistable call named field, whose resolver gives
// its result the record.
func observedTestRun(t *testing.T, ctx context.Context, c *Cache, srv *Server, session, field string, record *ObservedRecord) AnyResult {
	t.Helper()
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
	res, err := c.GetOrInitCall(ctx, session, srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
		SetObservedRecord(ctx, record)
		return NewResultForCall(String(field), frame)
	})
	require.NoError(t, err)
	return res
}

func observedTestIDs(ctx context.Context, c *Cache) []uint64 {
	var ids []uint64
	for _, candidate := range c.ObservedCandidates(ctx, observedTestKey) {
		ids = append(ids, candidate.ResultID)
	}
	return ids
}

// A record outlives the engine that made it, and goes when its result does.
func TestCacheObservedRecordSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)
	record := observedTestRecord("go.mod")

	s1 := currentEntryTestSession(ctx, c, "session-1")
	res := observedTestRun(t, s1, c, srv, "session-1", "observed", record)
	id := res.cacheSharedResult().id
	require.Equal(t, []uint64{uint64(id)}, observedTestIDs(s1, c))
	require.NoError(t, c.ReleaseSession(s1, "session-1"))
	require.NoError(t, c.WaitSessionRelease(s1, "session-1"))
	require.NoError(t, c.Close(ctx))

	ctx, c, srv = persistedListTestCache(t, path)
	candidates := c.ObservedCandidates(ctx, observedTestKey)
	require.Len(t, candidates, 1)
	require.Equal(t, uint64(id), candidates[0].ResultID)
	require.Equal(t, record, candidates[0].Record)
	s2 := currentEntryTestSession(ctx, c, "session-2")
	loaded, ok, err := c.LoadObserved(s2, "session-2", srv, candidates[0])
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, String("observed"), loaded.Unwrap())
	require.Equal(t, record, c.ObservedRecordOf(s2, loaded))
	require.NoError(t, c.ReleaseSession(s2, "session-2"))
	require.NoError(t, c.WaitSessionRelease(s2, "session-2"))

	_, removed, err := c.removePersistedEdge(ctx, id)
	require.NoError(t, err)
	require.True(t, removed)
	require.Empty(t, observedTestIDs(ctx, c))
}

// A lookup finds one result for each distinct record, in at most
// maxObservedRecords of them, and the ones least recently used drop out of it,
// however many results share one. Every result keeps its record: what its run
// read stays true.
func TestCacheObservedRecordsPerKeyAreBounded(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	ctx = currentEntryTestSession(ctx, c, "session")
	var results []AnyResult
	var ids []uint64
	run := func(field, read string) {
		res := observedTestRun(t, ctx, c, srv, "session", field, observedTestRecord(read))
		results = append(results, res)
		ids = append(ids, uint64(res.cacheSharedResult().id))
	}
	for i := range maxObservedRecords {
		run(fmt.Sprintf("run%d", i), fmt.Sprintf("file%d", i))
	}
	// The same record again: the lookup finds it once, at its newer result.
	run("again", "file0")
	found := observedTestIDs(ctx, c)
	require.Len(t, found, maxObservedRecords)
	require.Equal(t, ids[maxObservedRecords], found[0])
	require.NotContains(t, found, ids[0])

	// file1 was used since file2 was, so one more record takes file2's place.
	for _, candidate := range c.ObservedCandidates(ctx, observedTestKey) {
		if candidate.ResultID == ids[1] {
			_, ok, err := c.LoadObserved(ctx, "session", srv, candidate)
			require.NoError(t, err)
			require.True(t, ok)
		}
	}
	run("more", "another")
	found = observedTestIDs(ctx, c)
	require.Len(t, found, maxObservedRecords)
	require.Contains(t, found, ids[1])
	require.NotContains(t, found, ids[2])
	require.Equal(t, observedTestRecord("file2"), c.ObservedRecordOf(ctx, results[2]))

	for i := range 3 * maxObservedRecords {
		run(fmt.Sprintf("same%d", i), "another")
	}
	require.Len(t, c.observedByKey[observedTestKey], maxObservedRecords)
	require.Equal(t, ids[len(ids)-1], observedTestIDs(ctx, c)[0])
}

// Records that don't hold all that was read of a directory are told apart by
// the directory, which they alone hold for.
func TestCacheObservedIncompleteRecordsKeptByDirectory(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	ctx = currentEntryTestSession(ctx, c, "session")
	record := func(source digest.Digest, complete bool) *ObservedRecord {
		return &ObservedRecord{Key: observedTestKey, Reads: []ObservedReads{{Mount: "0", Source: source, Complete: complete}}}
	}
	observedTestRun(t, ctx, c, srv, "session", "read nothing", record("one", true))
	observedTestRun(t, ctx, c, srv, "session", "not known of one", record("one", false))
	observedTestRun(t, ctx, c, srv, "session", "not known of another", record("two", false))
	require.Len(t, observedTestIDs(ctx, c), 3)
}

// A candidate loads only while its result holds the value its record is of.
func TestCacheObservedCandidateReplacedBeforeItsLoad(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	s1 := currentEntryTestSession(ctx, c, "session-1")
	res := observedTestRun(t, s1, c, srv, "session-1", "observed", observedTestRecord("go.mod"))
	require.NoError(t, c.ReleaseSession(s1, "session-1"))
	require.NoError(t, c.WaitSessionRelease(s1, "session-1"))
	listed := c.ObservedCandidates(ctx, observedTestKey)
	require.Len(t, listed, 1)

	// The idle result expires, and the call's next run replaces its value.
	currentEntryTestExpire(c, res)
	s2 := currentEntryTestSession(ctx, c, "session-2")
	again := observedTestRun(t, s2, c, srv, "session-2", "observed", observedTestRecord("go.sum"))
	require.Equal(t, res.cacheSharedResult().id, again.cacheSharedResult().id)

	_, ok, err := c.LoadObserved(s2, "session-2", srv, listed[0])
	require.NoError(t, err)
	require.False(t, ok)
	listed = c.ObservedCandidates(ctx, observedTestKey)
	require.Len(t, listed, 1)
	_, ok, err = c.LoadObserved(s2, "session-2", srv, listed[0])
	require.NoError(t, err)
	require.True(t, ok)
}

// The key of a call leaves out only what replaced names: another directory
// there keeps the key, and anything else different on the chain changes it.
func TestCacheObservedKey(t *testing.T) {
	c := &Cache{}
	typ := NewResultCallType(String("").Type())
	field := func(name string, receiver *ResultCall, args ...*ResultCallArg) *ResultCall {
		frame := &ResultCall{Kind: ResultCallKindField, Field: name, Type: typ, Args: args}
		if receiver != nil {
			frame.Receiver = &ResultCallRef{Call: receiver}
		}
		return frame
	}
	arg := func(name, value string) *ResultCallArg {
		return &ResultCallArg{Name: name, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: field(value, nil)}}}
	}
	follow := func(frame *ResultCall) bool { return frame.Field != "exec" }
	replaced := func(frame *ResultCall) string {
		if frame.Field == "observe" {
			return "source"
		}
		return ""
	}
	key := func(base, source, other string) digest.Digest {
		observed := field("observe", field(base, nil), arg("source", source), arg("owner", "someone"))
		got, err := c.ObservedKey(field("exec", field("env", observed, arg("value", other))), follow, replaced)
		require.NoError(t, err)
		require.NotEmpty(t, got)
		return got
	}
	want := key("base", "one", "x")
	require.Equal(t, want, key("base", "two", "x"))
	require.NotEqual(t, want, key("another", "one", "x"))
	require.NotEqual(t, want, key("base", "one", "y"))

	// An observe below an exec is not on the chain.
	below := field("exec", field("observe", nil, arg("source", "one")))
	got, err := c.ObservedKey(field("exec", below), follow, replaced)
	require.NoError(t, err)
	require.Empty(t, got)
}

// An implicit input declared by LeaveOutOfRecords is in a call's identity, but
// not in the names records know a run by: not in the call's own, nor in an
// input counted by its recipe. Anything else that differs still is.
func TestCacheRecordNamesLeaveOutInputs(t *testing.T) {
	const input = "testRecordLeftOut"
	LeaveOutOfRecords(input)
	c := &Cache{}
	typ := NewResultCallType(String("").Type())
	str := func(name, value string) *ResultCallArg {
		return &ResultCallArg{Name: name, Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: value}}
	}
	// field is a call that has the input when kind is set.
	field := func(name, kind string, receiver *ResultCall, args ...*ResultCallArg) *ResultCall {
		frame := &ResultCall{Kind: ResultCallKindField, Field: name, Type: typ, Args: args}
		if kind != "" {
			frame.ImplicitInputs = []*ResultCallArg{str(input, kind)}
		}
		if receiver != nil {
			frame.Receiver = &ResultCallRef{Call: receiver}
		}
		return frame
	}
	// run is a call on a receiver of its own, given another call as an argument:
	// each counts by its recipe, which has the input where kind is set.
	run := func(kind, path string) *ResultCall {
		given := &ResultCallArg{Name: "given", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: field("given", kind, nil)}}}
		return field("run", kind, field("recv", kind, nil, str("path", path)), given)
	}
	keep := func(*ResultCallRef) (digest.Digest, bool, error) { return "", false, nil }
	named := func(frame *ResultCall) digest.Digest {
		got, err := c.CallDigestReplacing(frame, keep)
		require.NoError(t, err)
		return got
	}
	identity := func(frame *ResultCall) digest.Digest {
		got, err := (&contentPreferredDigestTraversal{cache: c, noMemos: true}).digest(frame)
		require.NoError(t, err)
		return got
	}

	t.Run("the name of a call", func(t *testing.T) {
		want := named(run("host", "a"))
		require.Equal(t, want, named(run("git", "a")))
		require.Equal(t, want, named(run("", "a")), "a call that has none is named as one that has")
		require.NotEqual(t, want, named(run("host", "b")))
		require.NotEqual(t, identity(run("host", "a")), identity(run("git", "a")), "the identity of a call keeps the input")
	})

	t.Run("a name counts a call without the input as it was before", func(t *testing.T) {
		frame := run("", "a")
		require.Equal(t, identity(frame), named(frame))
	})

	t.Run("the observed key of a call", func(t *testing.T) {
		follow := func(frame *ResultCall) bool { return frame.Field != "exec" }
		replaced := func(frame *ResultCall) string {
			if frame.Field == "observe" {
				return "source"
			}
			return ""
		}
		key := func(kind, path string) digest.Digest {
			observe := field("observe", kind, field("base", kind, nil), str("owner", path), &ResultCallArg{
				Name: "source", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{Call: field("source", kind, nil)}},
			})
			got, err := c.ObservedKey(field("exec", kind, field("env", kind, observe, str("path", path))), follow, replaced)
			require.NoError(t, err)
			require.NotEmpty(t, got)
			return got
		}
		want := key("host", "a")
		require.Equal(t, want, key("git", "a"))
		require.Equal(t, want, key("", "a"))
		require.NotEqual(t, want, key("host", "b"))
	})
}

const observedTestType = "ObservedTestDirectory"

// What a call's work read of the observed directories among its inputs is what
// the records of the results it was handed say. Its own result depends on none
// of them, so it keeps that for a caller whose work is handed only it.
func TestCacheObservedReadsCollected(t *testing.T) {
	ObservedType(observedTestType)
	ObservedRun("String", "observedTestExec", nil)
	ObservedRun("String", "observedTestUnrecorded", nil)
	ObservedRun("String", "observedTestPending", func(AnyResult) bool { return true })
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, c, srv := persistedListTestCache(t, path)

	// session is the work of one engine's session over c.
	var session context.Context
	get := func(ctx context.Context, frame *ResultCall, resolve func(context.Context) error) (AnyResult, error) {
		return c.GetOrInitCall(ctx, "session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			if resolve != nil {
				if err := resolve(ctx); err != nil {
					return nil, err
				}
			}
			return NewResultForCall(String(frame.Field), frame)
		})
	}
	frameOn := func(field string, receiver AnyResult) *ResultCall {
		frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: NewResultCallType(String("").Type())}
		if receiver != nil {
			frame.Receiver = &ResultCallRef{ResultID: uint64(receiver.cacheSharedResult().id)}
		}
		return frame
	}
	sourceFrame := frameOn("source", nil)
	sourceFrame.Type = &ResultCallType{NamedType: observedTestType, NonNull: true}

	var source, exec AnyResult
	var sources []digest.Digest
	start := func() {
		session = currentEntryTestSession(ctx, c, "session")
		var err error
		source, err = get(session, sourceFrame.clone(), nil)
		require.NoError(t, err)
		sources, err = c.ObservedInputs(session, frameOn("function", source))
		require.NoError(t, err)
		require.Len(t, sources, 1)
	}
	start()
	read := []ObservedReads{{Source: sources[0], Complete: true, Looked: []string{"a"}}}
	exec, err := get(session, frameOn("observedTestExec", source), func(ctx context.Context) error {
		SetObservedRecord(ctx, &ObservedRecord{Reads: read})
		return nil
	})
	require.NoError(t, err)

	// function runs the call named field over the source as a module function
	// does, doing work, and returns what was read.
	function := func(field string, work func(context.Context) error) []ObservedReads {
		res, err := get(session, frameOn(field, source), func(ctx context.Context) error {
			collector := NewObservedCollector(ctx, nil)
			if err := work(WithObservedCollector(ctx, collector)); err != nil {
				return err
			}
			reads, unknown, err := c.CollectObservedReads(ctx, collector, sources)
			if err != nil {
				return err
			}
			AddObservedReads(ctx, reads)
			if unknown {
				MarkReadsUnknown(ctx)
			}
			return nil
		})
		require.NoError(t, err)
		record := c.ObservedRecordOf(session, res)
		require.NotNil(t, record)
		return record.Also
	}

	require.Equal(t, read, function("inner", func(ctx context.Context) error {
		_, err := get(ctx, frameOn("observedTestExec", source), nil)
		return err
	}))
	callInner := func(ctx context.Context) error {
		_, err := get(ctx, frameOn("inner", source), func(context.Context) error {
			return errors.New("the inner function ran again")
		})
		return err
	}
	require.Equal(t, read, function("outer", callInner))

	require.Equal(t, []ObservedReads{{Source: sources[0], Complete: true}}, function("reads nothing", func(context.Context) error {
		return nil
	}))
	// A run that left no record, as of a value from the remote cache, may have
	// read anything.
	require.Equal(t, []ObservedReads{{Source: sources[0]}}, function("takes an unrecorded run", func(ctx context.Context) error {
		other := frameOn("observedTestUnrecorded", source)
		other.Args = []*ResultCallArg{{Name: "other", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindBool, BoolValue: true}}}
		_, err := get(ctx, other, nil)
		return err
	}))
	// A part of a value, a field of it or an item of a list, is made by no run
	// of its own.
	for name, part := range map[string]func(*ResultCall){
		"takes a field": func(frame *ResultCall) { frame.Trivial = true },
		"takes an item": func(frame *ResultCall) { frame.Nth = 1 },
	} {
		require.Equal(t, []ObservedReads{{Source: sources[0], Complete: true}}, function(name, func(ctx context.Context) error {
			frame := frameOn("observedTestUnrecorded", source)
			part(frame)
			_, err := get(ctx, frame, nil)
			return err
		}))
	}
	// In one collection, a run with no record counts only against what it took.
	otherFrame := frameOn("other source", nil)
	otherFrame.Type = sourceFrame.Type
	other, err := get(session, otherFrame, nil)
	require.NoError(t, err)
	otherSources, err := c.ObservedInputs(session, frameOn("function", other))
	require.NoError(t, err)
	both := NewObservedCollector(session, nil)
	mixed := WithObservedCollector(session, both)
	for _, frame := range []*ResultCall{
		frameOn("observedTestExec", source),
		frameOn("observedTestUnrecorded", other),
		frameOn("observedTestPending", other),
	} {
		_, err := get(mixed, frame, nil)
		require.NoError(t, err)
	}
	reads, _, err := c.CollectObservedReads(session, both, []digest.Digest{sources[0], otherSources[0]})
	require.NoError(t, err)
	require.Equal(t, []ObservedReads{read[0], {Source: otherSources[0]}}, reads)
	// A run still to come has read nothing.
	require.Equal(t, []ObservedReads{{Source: sources[0], Complete: true}}, function("takes a run still to come", func(ctx context.Context) error {
		_, err := get(ctx, frameOn("observedTestPending", source), nil)
		return err
	}))
	// A function can return a result that depends on no observed directory, such
	// as one it chose by what it read. What it read stays with that result.
	plain, err := get(session, frameOn("plain", nil), nil)
	require.NoError(t, err)
	chooses := func(ctx context.Context) error {
		_, err := c.GetOrInitCall(ctx, "session", srv, &CallRequest{ResultCall: frameOn("chooses", source), IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			collector := NewObservedCollector(ctx, nil)
			if _, err := get(WithObservedCollector(ctx, collector), frameOn("observedTestExec", source), nil); err != nil {
				return nil, err
			}
			reads, _, err := c.CollectObservedReads(ctx, collector, sources)
			if err != nil {
				return nil, err
			}
			AddObservedReads(ctx, reads)
			return plain, nil
		})
		return err
	}
	require.NoError(t, chooses(session))
	require.Equal(t, read, function("takes what chooses returned", func(ctx context.Context) error {
		_, err := get(ctx, frameOn("sync", plain), nil)
		return err
	}))
	// A call can be answered with a result another call made, with no record of
	// what it read itself, as from the remote cache.
	require.Equal(t, []ObservedReads{{Source: sources[0]}}, function("answered without its reads", func(ctx context.Context) error {
		_, err := c.GetOrInitCall(ctx, "session", srv, &CallRequest{ResultCall: frameOn("observedTestUnrecorded", source), IsPersistable: true}, func(context.Context) (AnyResult, error) {
			return plain, nil
		})
		return err
	}))
	// A call that fails may have run an exec whose reads no record holds, and
	// the work may carry on after it.
	require.Equal(t, []ObservedReads{{Source: sources[0]}}, function("rescues", func(ctx context.Context) error {
		_, err := get(ctx, frameOn("sync", exec), func(context.Context) error {
			return errors.New("exit code 1")
		})
		require.Error(t, err)
		return nil
	}))

	// A function given only a name of what to read has what the records it was
	// answered with say, though it was handed no observed directory.
	answered, err := get(session, frameOn("reads by a name", nil), func(ctx context.Context) error {
		AddObservedReads(ctx, read)
		return nil
	})
	require.NoError(t, err)
	require.NotNil(t, answered)
	collector := NewObservedCollector(session, nil)
	_, err = get(WithObservedCollector(session, collector), frameOn("reads by a name", nil), nil)
	require.NoError(t, err)
	handed, unknown, err := c.HandedObservedReads(session, collector, nil)
	require.NoError(t, err)
	require.False(t, unknown)
	require.Equal(t, []ObservedReads{{Source: sources[0], Complete: true, ByID: true, Looked: []string{"a"}}}, handed)

	// A result whose reads are unknown, as one a service told what it holds,
	// makes them so for all that takes it, though it names no directory.
	_, err = get(session, frameOn("asks a service", nil), func(ctx context.Context) error {
		MarkReadsUnknown(ctx)
		return nil
	})
	require.NoError(t, err)
	asked := func(ctx context.Context) error {
		_, err := get(ctx, frameOn("asks a service", nil), nil)
		return err
	}
	require.Equal(t, []ObservedReads{{Source: sources[0]}}, function("takes what asked", asked))
	collector = NewObservedCollector(session, nil)
	require.NoError(t, asked(WithObservedCollector(session, collector)))
	handed, unknown, err = c.HandedObservedReads(session, collector, nil)
	require.NoError(t, err)
	require.True(t, unknown)
	require.Empty(t, handed)

	// Both outlive the engine.
	require.NoError(t, c.ReleaseSession(session, "session"))
	require.NoError(t, c.WaitSessionRelease(session, "session"))
	require.NoError(t, c.Close(ctx))
	ctx, c, srv = persistedListTestCache(t, path)
	start()
	require.Equal(t, read, function("after a restart", callInner))
	require.Equal(t, []ObservedReads{{Source: sources[0]}}, function("takes what asked, after a restart", asked))
	require.Equal(t, []ObservedReads{{Source: sources[0]}}, function("takes what took it", func(ctx context.Context) error {
		_, err := get(ctx, frameOn("takes what asked", source), nil)
		return err
	}))
}

// A result that many calls are answered with, such as an empty directory,
// names only so many of them.
func TestCacheObservedCallsBounded(t *testing.T) {
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	session := currentEntryTestSession(ctx, c, "session")
	frame := &ResultCall{Kind: ResultCallKindField, Field: "shared", Type: NewResultCallType(String("").Type())}
	res, err := c.GetOrInitCall(session, "session", srv, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
		return NewResultForCall(String("shared"), frame)
	})
	require.NoError(t, err)

	// What was read by ID stays: no call is counted for it once forgotten.
	byID := ObservedReads{Source: "by ID", Complete: true, ByID: true}
	c.egraphMu.Lock()
	c.setObservedLocked(res.cacheSharedResult(), nil, []ObservedReads{byID}, nil, true)
	c.egraphMu.Unlock()
	var named []digest.Digest
	var read []ObservedReads
	for i := range maxObservedCalls + 1 {
		call := digest.FromString(strconv.Itoa(i))
		named, read = []digest.Digest{call}, []ObservedReads{{Source: call, Complete: true}}
		c.egraphMu.Lock()
		c.setObservedLocked(res.cacheSharedResult(), nil, read, named, false)
		c.egraphMu.Unlock()
	}
	record := c.ObservedRecordOf(session, res)
	require.Equal(t, named, record.Of)
	require.ElementsMatch(t, append(read, byID), record.Also)
	require.True(t, record.ReadsUnknown)
}

// A value the cache drops takes the reads of its run with it, so the record no
// longer covers that call, though the entry stays for what else returned it. A
// check that takes an earlier run's pass has its reads there and nowhere else.
// What was read by ID, and that reads are unknown, stay with the entry.
func TestCacheObservedDroppedRunNotCovered(t *testing.T) {
	ObservedType(observedTestType)
	ctx, c, srv := persistedListTestCache(t, filepath.Join(t.TempDir(), "cache.db"))
	session := currentEntryTestSession(ctx, c, "session")
	get := func(frame *ResultCall, record *ObservedRecord) AnyResult {
		res, err := c.GetOrInitCall(session, "session", srv, &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			if record != nil {
				SetObservedRecord(ctx, record)
			}
			return NewResultForCall(String(frame.Field), frame)
		})
		require.NoError(t, err)
		return res
	}
	field := func(name string) *ResultCall {
		return &ResultCall{Kind: ResultCallKindField, Field: name, Type: NewResultCallType(String("").Type())}
	}
	ref := func(res AnyResult) *ResultCallRef {
		return &ResultCallRef{ResultID: uint64(res.cacheSharedResult().id)}
	}
	sourceFrame := field("source")
	sourceFrame.Type = &ResultCallType{NamedType: observedTestType, NonNull: true}
	pass := field("pass")
	pass.Receiver = ref(get(sourceFrame, nil))
	pass.Module = &ResultCallModule{Name: "checks", ResultRef: ref(get(field("module"), nil))}
	byID := []ObservedReads{{Source: "by ID", Complete: true, ByID: true}}
	res := get(pass.clone(), &ObservedRecord{Reads: []ObservedReads{{Source: "source", Complete: true}}, Also: byID, ReadsUnknown: true})
	run, _, err := c.observedRun(session, pass)
	require.NoError(t, err)
	require.True(t, c.ObservedRecordOf(session, res).covers(run))

	c.egraphMu.Lock()
	c.dropObservedRunLocked(res.cacheSharedResult())
	c.egraphMu.Unlock()
	record := c.ObservedRecordOf(session, res)
	require.False(t, record.covers(run))
	require.Equal(t, byID, record.Also)
	require.True(t, record.ReadsUnknown)
}

// A collector its owner released holds nothing, and what reaches it still
// reaches the one above.
func TestCacheObservedCollectorRelease(t *testing.T) {
	outer := &ObservedCollector{}
	inner := &ObservedCollector{parent: outer}
	inner.hand(&sharedResult{id: 1})
	inner.readAll([]sharedResultID{2})
	inner.Release()
	inner.hand(&sharedResult{id: 3})
	require.Equal(t, observedWork{}, inner.collected())
	work := outer.collected()
	require.ElementsMatch(t, []sharedResultID{1, 3}, work.handed)
	require.Equal(t, []sharedResultID{2}, work.failed)
}

// The walk of a work keeps only the results it holds that it was asked about.
func TestAmong(t *testing.T) {
	require.Empty(t, among(nil, []sharedResultID{1}))
	require.Empty(t, among([]sharedResultID{1}, nil))
	require.Equal(t, []sharedResultID{5, 2, 5}, among([]sharedResultID{5, 9, 2, 5, 7}, []sharedResultID{2, 3, 5}),
		"those of subset in ids stay in subset's order, as many times as subset has them")
	require.Empty(t, among([]sharedResultID{4, 6}, []sharedResultID{1, 2, 3}))
}

// BenchmarkAmong keeps the held results of a work that it was asked about, as
// its walk does under the egraph lock: half of the results held are among those
// asked about. The time grows with the two lengths together. Looking each held
// result up in the list asked about, as the walk once did, takes the product:
// seconds at 200,000.
func BenchmarkAmong(b *testing.B) {
	for _, n := range []int{2_000, 200_000} {
		b.Run("results="+strconv.Itoa(n), func(b *testing.B) {
			ids := make([]sharedResultID, n)
			held := make([]sharedResultID, n)
			for i := range ids {
				ids[i] = sharedResultID(i)
				held[i] = sharedResultID(i + n/2)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if found := among(held, ids); len(found) != n/2 {
					b.Fatalf("found %d, want %d", len(found), n/2)
				}
			}
		})
	}
}

const observedTestFileType = "ObservedTestFile"

// observedTestFile holds the result it was taken from through an edge that is
// not part of its value, as a File that Directory.file returns holds its
// directory.
type observedTestFile struct{ from AnyResult }

func (*observedTestFile) Type() *ast.Type {
	return &ast.Type{NamedType: observedTestFileType, NonNull: true}
}

func (f *observedTestFile) AttachDependencyResultsKinds(_ context.Context, _ AnyResult, attach func(AnyResult) (AnyResult, error)) ([]DependencyResult, error) {
	from, err := attach(f.from)
	if err != nil {
		return nil, err
	}
	f.from = from
	return []DependencyResult{{Result: from}}, nil
}

// The cache answers a call with the result of an equal one made from other
// results. The work it answers read what its own calls took, and nothing of what
// made the other's.
func TestCacheObservedBorrowedResult(t *testing.T) {
	ObservedType(observedTestType)
	ObservedRun("String", "observedTestExec", nil)
	reads := func(source digest.Digest, looked ...string) ObservedReads {
		return ObservedReads{Source: source, Complete: true, Looked: looked}
	}
	for name, other := range map[string]func(source digest.Digest) ObservedReads{
		"another's failed run": func(source digest.Digest) ObservedReads { return ObservedReads{Source: source} },
		"another's passed run": func(source digest.Digest) ObservedReads { return reads(source, "a") },
	} {
		t.Run(name, func(t *testing.T) {
			w := newObservedTestWork(t)
			source, sources := w.source("source")

			// Another's work makes an empty file, and takes its contents.
			execA := w.exec(w.session, source, "a", other(sources))
			contentsA := w.contents(w.session, w.emptyFile(w.session, execA))

			collector := NewObservedCollector(w.session, nil)
			work := WithObservedCollector(w.session, collector)
			execB := w.exec(work, source, "b", reads(sources, "b"))
			contentsB := w.contents(work, w.emptyFile(work, execB))
			require.Equal(t, contentsA.cacheSharedResult().id, contentsB.cacheSharedResult().id,
				"the work was not answered with the other's contents")

			got, unknown, err := w.cache.CollectObservedReads(w.session, collector, []digest.Digest{sources})
			require.NoError(t, err)
			require.False(t, unknown)
			require.Equal(t, []ObservedReads{reads(sources, "b")}, got)
		})
	}

	// What the work was given came with its history, which a borrow of a part of
	// that history does not take away.
	t.Run("given", func(t *testing.T) {
		w := newObservedTestWork(t)
		source, sources := w.source("source")
		execA := w.exec(w.session, source, "a", reads(sources, "a"))
		contentsA := w.contents(w.session, w.emptyFile(w.session, execA))
		uses := observedTestFrame("uses", "String", contentsA)
		given := w.get(w.session, uses, func(context.Context) (AnyResult, error) {
			return NewResultForCall(String("uses"), uses)
		})

		collector := NewObservedCollector(w.session, observedTestFrame("check", "String", given))
		work := WithObservedCollector(w.session, collector)
		w.get(work, observedTestFrame("uses", "String", contentsA), func(context.Context) (AnyResult, error) {
			return nil, errors.New("made what the work was given again")
		})
		execB := w.exec(work, source, "b", reads(sources, "b"))
		contentsB := w.contents(work, w.emptyFile(work, execB))
		require.Equal(t, contentsA.cacheSharedResult().id, contentsB.cacheSharedResult().id)

		got, _, err := w.cache.CollectObservedReads(w.session, collector, []digest.Digest{sources})
		require.NoError(t, err)
		require.Equal(t, []ObservedReads{reads(sources, "a", "b")}, got)
	})

	// What the work gets by the handle of a result, with no call of its own that
	// made it, as a client in an exec does, came with its own history as well.
	t.Run("loaded by its handle", func(t *testing.T) {
		w := newObservedTestWork(t)
		source, sources := w.source("source")
		execA := w.exec(w.session, source, "a", reads(sources, "a"))
		contentsA := w.contents(w.session, w.emptyFile(w.session, execA))
		uses := observedTestFrame("uses", "String", contentsA)
		wrapper := w.get(w.session, uses, func(context.Context) (AnyResult, error) {
			return NewResultForCall(String("uses"), uses)
		})

		collector := NewObservedCollector(w.session, nil)
		work := WithObservedCollector(w.session, collector)
		loaded, err := w.cache.LoadResultByResultID(work, "session", w.srv, uint64(wrapper.cacheSharedResult().id))
		require.NoError(t, err)
		require.Equal(t, wrapper.cacheSharedResult().id, loaded.cacheSharedResult().id)
		execB := w.exec(work, source, "b", reads(sources, "b"))
		contentsB := w.contents(work, w.emptyFile(work, execB))
		require.Equal(t, contentsA.cacheSharedResult().id, contentsB.cacheSharedResult().id)

		got, _, err := w.cache.CollectObservedReads(w.session, collector, []digest.Digest{sources})
		require.NoError(t, err)
		require.Equal(t, []ObservedReads{reads(sources, "a", "b")}, got)
	})

	// A result that the work got by its handle and that one of its calls also
	// answered with came both ways: knowing that a call returned it does not
	// say that every way the work got it was that call. Which came first does
	// not matter.
	for _, handleFirst := range []bool{true, false} {
		name := "loaded by its handle after a call returns it"
		if handleFirst {
			name = "loaded by its handle before a call returns it"
		}
		t.Run(name, func(t *testing.T) {
			w := newObservedTestWork(t)
			source, sources := w.source("source")
			execA := w.exec(w.session, source, "a", reads(sources, "a"))
			contentsA := w.contents(w.session, w.emptyFile(w.session, execA))
			uses := observedTestFrame("uses", "String", contentsA)
			wrapper := w.get(w.session, uses, func(context.Context) (AnyResult, error) {
				return NewResultForCall(String("uses"), uses)
			})
			wrapperID := wrapper.cacheSharedResult().id

			collector := NewObservedCollector(w.session, nil)
			work := WithObservedCollector(w.session, collector)
			load := func() {
				loaded, err := w.cache.LoadResultByResultID(work, "session", w.srv, uint64(wrapperID))
				require.NoError(t, err)
				require.Equal(t, wrapperID, loaded.cacheSharedResult().id)
			}
			call := func() {
				execB := w.exec(work, source, "b", reads(sources, "b"))
				contentsB := w.contents(work, w.emptyFile(work, execB))
				require.Equal(t, contentsA.cacheSharedResult().id, contentsB.cacheSharedResult().id)
				usesB := observedTestFrame("uses", "String", contentsB)
				returned := w.get(work, usesB, func(context.Context) (AnyResult, error) {
					return nil, fmt.Errorf("the call is cached")
				})
				require.Equal(t, wrapperID, returned.cacheSharedResult().id)
			}
			if handleFirst {
				load()
				call()
			} else {
				call()
				load()
			}

			got, _, err := w.cache.CollectObservedReads(w.session, collector, []digest.Digest{sources})
			require.NoError(t, err)
			require.Equal(t, []ObservedReads{reads(sources, "a", "b")}, got)
		})
	}

	// A client in an exec that is answered with a result another made from an
	// observed directory, and took nothing of one itself, has read none: the exec
	// that it is in keeps its identity, with no directory it names.
	t.Run("borrowed from an observed directory", func(t *testing.T) {
		w := newObservedTestWork(t)
		source, sources := w.source("source")
		execA := w.exec(w.session, source, "a", reads(sources, "a"))
		contentsA := w.contents(w.session, w.emptyFile(w.session, execA))

		collector := NewObservedCollector(w.session, nil)
		work := WithObservedCollector(w.session, collector)
		plain := observedTestFrame("plain", "String", nil)
		ordinary := w.get(work, plain, func(context.Context) (AnyResult, error) {
			return NewResultForCall(String("plain"), plain)
		})
		contents := w.contents(work, w.emptyFile(work, ordinary))
		require.Equal(t, contentsA.cacheSharedResult().id, contents.cacheSharedResult().id)

		got, unknown, err := w.cache.HandedObservedReads(w.session, collector, nil)
		require.NoError(t, err)
		require.False(t, unknown)
		require.Empty(t, got)
	})

	// An exec or a function answered with another's run never ran for this work,
	// and its record does not name this call: all of what the call took may have
	// been read.
	t.Run("another's run answers", func(t *testing.T) {
		w := newObservedTestWork(t)
		source, sources := w.source("source")
		otherSource, otherSources := w.source("other")
		execA := w.exec(w.session, source, "a", reads(sources, "a"))

		collector := NewObservedCollector(w.session, nil)
		answered := w.get(WithObservedCollector(w.session, collector), w.execFrame(otherSource, "a"), func(context.Context) (AnyResult, error) {
			return execA, nil
		})
		require.Equal(t, execA.cacheSharedResult().id, answered.cacheSharedResult().id)

		got, _, err := w.cache.CollectObservedReads(w.session, collector, []digest.Digest{sources, otherSources})
		require.NoError(t, err)
		require.Equal(t, []ObservedReads{reads(sources, "a"), {Source: otherSources}}, got)
	})
}

// observedTestWork makes the calls of one session.
type observedTestWork struct {
	t       *testing.T
	cache   *Cache
	srv     *Server
	session context.Context
}

func newObservedTestWork(t *testing.T) observedTestWork {
	ctx := cacheTestContext(t.Context())
	c, err := NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	srv := newDagqlServerForTest(t, &persistCodecRoot{})
	return observedTestWork{t: t, cache: c, srv: srv, session: currentEntryTestSession(ctx, c, "session")}
}

func (w observedTestWork) get(ctx context.Context, frame *ResultCall, resolve func(context.Context) (AnyResult, error)) AnyResult {
	w.t.Helper()
	res, err := w.cache.GetOrInitCall(ctx, "session", noopTypeResolver{}, &CallRequest{ResultCall: frame}, resolve)
	require.NoError(w.t, err)
	return res
}

func observedTestFrame(field, typeName string, receiver AnyResult) *ResultCall {
	frame := &ResultCall{Kind: ResultCallKindField, Field: field, Type: &ResultCallType{NamedType: typeName, NonNull: true}}
	if receiver != nil {
		frame.Receiver = &ResultCallRef{ResultID: uint64(receiver.cacheSharedResult().id)}
	}
	return frame
}

// source returns an observed directory and its content digest.
func (w observedTestWork) source(name string) (AnyResult, digest.Digest) {
	w.t.Helper()
	frame := observedTestFrame(name, observedTestType, nil)
	res := w.get(w.session, frame, func(context.Context) (AnyResult, error) {
		return NewResultForCall(String(name), frame)
	})
	sources, err := w.cache.ObservedInputs(w.session, observedTestFrame("function", "String", res))
	require.NoError(w.t, err)
	require.Len(w.t, sources, 1)
	return res, sources[0]
}

func (w observedTestWork) execFrame(source AnyResult, pkg string) *ResultCall {
	frame := observedTestFrame("observedTestExec", "String", source)
	frame.Args = []*ResultCallArg{{Name: "pkg", Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: pkg}}}
	return frame
}

// exec runs the package's tests over source, which read read of it.
func (w observedTestWork) exec(ctx context.Context, source AnyResult, pkg string, read ObservedReads) AnyResult {
	w.t.Helper()
	frame := w.execFrame(source, pkg)
	return w.get(ctx, frame, func(ctx context.Context) (AnyResult, error) {
		SetObservedRecord(ctx, &ObservedRecord{Reads: []ObservedReads{read}})
		return NewResultForCall(String(pkg), frame)
	})
}

// emptyFile takes a file of from whose content any other empty one has too.
func (w observedTestWork) emptyFile(ctx context.Context, from AnyResult) AnyResult {
	w.t.Helper()
	frame := observedTestFrame("file", observedTestFileType, from)
	return w.get(ctx, frame, func(ctx context.Context) (AnyResult, error) {
		res, err := NewResultForCall(&observedTestFile{from: from}, frame)
		if err != nil {
			return nil, err
		}
		return res.WithContentDigest(ctx, digest.FromString("empty file"))
	})
}

func (w observedTestWork) contents(ctx context.Context, file AnyResult) AnyResult {
	w.t.Helper()
	frame := observedTestFrame("contents", "String", file)
	return w.get(ctx, frame, func(context.Context) (AnyResult, error) {
		return NewResultForCall(String(""), frame)
	})
}
