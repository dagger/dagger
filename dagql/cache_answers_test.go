package dagql

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// Two checks run a step that writes different bytes each time, and an engine
// gets the sets of both, in either order. A session of each check is answered
// with its own check's run, so that it finds what the check computed over it.
// This is the recorded pair of TestSplit.testCallAndShell and
// TestSplit.testCachePersistence, which took each other's runs.
func TestASessionIsAnsweredAsItsSetWas(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		// pr is the layer of the pull request's run. The main line's is
		// "main".
		pr      string
		prFirst bool
	}{
		{name: "main lands first", pr: "pr"},
		{name: "the pull request lands first", pr: "pr", prFirst: true},
		{name: "equal runs, main first", pr: "main"},
		{name: "equal runs, the pull request first", pr: "main", prFirst: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			files, store := newAnswersTestStore(t)
			main := newAnswersTest(t, "main", files)
			mainStep, mainCopy, mainFile := copyOfStepWriting(main, "main")
			main.upload(store, mainStep, mainCopy)
			pr := newAnswersTest(t, "pr", files)
			prStep, prCopy, prFile := copyOfStepWriting(pr, test.pr)
			pr.upload(store, prStep, prCopy)

			engine := newAnswersTest(t, "engine", files)
			mains, prs := engine.c.NewAnswerIndex(), engine.c.NewAnswerIndex()
			restores := []func(){
				func() { restoreSet(engine, store, mains, 1, nil, store.numberOf(main.c, mainCopy)) },
				func() { restoreSet(engine, store, prs, 2, nil, store.numberOf(pr.c, prCopy)) },
			}
			first := mainFile
			if test.prFirst {
				restores[0], restores[1], first = restores[1], restores[0], prFile
			}
			restores[0]()
			restores[1]()

			equal := test.pr == "main"
			for _, session := range []struct {
				id      string
				indexes []*AnswerIndex
				want    string
			}{
				{id: "no set", want: first},
				{id: "main", indexes: []*AnswerIndex{mains}, want: mainFile},
				{id: "pr", indexes: []*AnswerIndex{prs, mains}, want: prFile},
				{id: "pr again", indexes: []*AnswerIndex{prs, mains}, want: prFile},
			} {
				if session.indexes != nil {
					engine.c.PreferAnswers(session.id, session.indexes...)
				}
				if equal {
					// The run that the engine would give anyway is as good as
					// the set's, which it need not download.
					session.want = first
				}
				ctx := engine.session(session.id)
				step := engine.selectIn(ctx, engine.selectIn(ctx, nil, "source"), "step")
				require.Equal(t, session.want, engine.file(ctx, step), session.id)
				require.Equal(t, "copy of "+session.want, engine.file(ctx, engine.selectIn(ctx, step, "copy")), session.id)
			}
			require.Zero(t, engine.steps.runs.Load())
		})
	}
}

// A session is answered each call as it was before, whatever arrives while it
// runs, and answers a call that it has not made as the sets it has by then say.
// Where a set has no answer by the call's name, it is found over equal inputs,
// and of several the one that the set's files had first is taken, before the
// next set's answer by name.
func TestASessionTakesAnEqualCallOfItsSetFirst(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		// files are the looks that the pull request's set has, in its order.
		files   []string
		prFirst bool
	}{
		{name: "two first", files: []string{"two", "one"}},
		{name: "one first", files: []string{"one", "two"}},
		{name: "two first, the pull request's set lands first", files: []string{"two", "one"}, prFirst: true},
		{name: "one first, the pull request's set lands first", files: []string{"one", "two"}, prFirst: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			files, store := newAnswersTestStore(t)
			// Three engines ran a step that wrote the same, and each looked at
			// its own run.
			looks, steps := map[string]uint64{}, map[string]uint64{}
			stepFiles, looked := map[string]string{}, map[string]string{}
			for _, name := range []string{"main", "one", "two"} {
				made := newAnswersTest(t, name, files)
				step, file := runStepWriting(made, "written")
				look := made.selectIn(made.session("s"), step, "look")
				made.upload(store, step, look)
				steps[name], looks[name] = store.numberOf(made.c, step), store.numberOf(made.c, look)
				stepFiles[name], looked[name] = file, nameOf(t, look)
			}

			engine := newAnswersTest(t, "engine", files)
			engine.merge(store, steps["main"])
			stepOf := func(session string) (context.Context, AnyResult) {
				ctx := engine.session(session)
				return ctx, engine.selectIn(ctx, engine.selectIn(ctx, nil, "source"), "step")
			}

			// The session asks for the step before any set is there.
			engine.c.PreferAnswers("early")
			ctx, step := stepOf("early")
			require.Equal(t, stepFiles["main"], engine.file(ctx, step))

			mains, prs := engine.c.NewAnswerIndex(), engine.c.NewAnswerIndex()
			restores := []func(){
				func() { restoreSet(engine, store, mains, 1, nil, looks["main"]) },
				func() { restoreSet(engine, store, prs, 1, nil, looks[test.files[0]], looks[test.files[1]]) },
			}
			if test.prFirst {
				restores[0], restores[1] = restores[1], restores[0]
			}
			restores[0]()
			restores[1]()
			engine.c.PreferAnswers("early", prs, mains)
			engine.c.PreferAnswers("late", prs, mains)

			for _, session := range []string{"early", "late"} {
				ctx, step := stepOf(session)
				// The set's run of the step is equal to the engine's, which
				// stands.
				require.Equal(t, stepFiles["main"], engine.file(ctx, step), session)
				require.Equal(t, looked[test.files[0]], nameOf(t, engine.selectIn(ctx, step, "look")), session)
			}
			engine.c.PreferAnswers("main", mains)
			ctx, step = stepOf("main")
			require.Equal(t, looked["main"], nameOf(t, engine.selectIn(ctx, step, "look")))
			require.Zero(t, engine.steps.runs.Load())
		})
	}
}

// A function can return what another call made. A set whose file has one run of
// a step first, and whose function returned another run of it, answers each of
// the two calls with its own, in either order that the sets land in.
func TestAnEntryAnswersTwoCallsOfASet(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		mainFirst bool
	}{
		{name: "the set lands first"},
		{name: "the other set lands first", mainFirst: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			files, store := newAnswersTestStore(t)
			older := newAnswersTest(t, "older", files)
			olderStep, olderFile := runStepWriting(older, "older")
			older.upload(store, olderStep)
			store.observe(testStoreRowOf(t, older.c, olderStep, functionFrame(older)))
			newer := newAnswersTest(t, "newer", files)
			newerStep, newerFile := runStepWriting(newer, "newer")
			newer.upload(store, newerStep)

			engine := newAnswersTest(t, "engine", files)
			mains, prs := engine.c.NewAnswerIndex(), engine.c.NewAnswerIndex()
			restores := []func(){
				func() {
					restoreSet(engine, store, prs, 1, nil, store.numberOf(newer.c, newerStep), store.numberOf(older.c, olderStep))
				},
				func() { restoreSet(engine, store, mains, 1, nil, store.numberOf(older.c, olderStep)) },
			}
			if test.mainFirst {
				restores[0], restores[1] = restores[1], restores[0]
			}
			restores[0]()
			restores[1]()

			for _, session := range []string{"first", "second"} {
				engine.c.PreferAnswers(session, prs, mains)
				ctx := engine.session(session)
				source := engine.selectIn(ctx, nil, "source")
				require.Equal(t, newerFile, engine.file(ctx, engine.selectIn(ctx, source, "step")), session)
				require.Equal(t, olderFile, engine.file(ctx, engine.selectIn(ctx, source, "function")), session)
			}
			require.Zero(t, engine.steps.runs.Load())
		})
	}
}

// A file that arrives while a session runs, over a value that the engine holds,
// changes no answer that the session has had.
func TestASessionKeepsItsAnswerOverALateHeldRow(t *testing.T) {
	t.Parallel()
	files, store := newAnswersTestStore(t)
	older := newAnswersTest(t, "older", files)
	olderStep, olderFile := runStepWriting(older, "older")
	older.upload(store, olderStep)
	store.observe(testStoreRowOf(t, older.c, olderStep, functionFrame(older)))
	newer := newAnswersTest(t, "newer", files)
	newerStep, newerFile := runStepWriting(newer, "newer")
	newer.upload(store, newerStep)

	engine := newAnswersTest(t, "engine", files)
	engine.merge(store, store.numberOf(older.c, olderStep))
	engine.merge(store, store.numberOf(newer.c, newerStep))
	answered := func(session, field string) string {
		ctx := engine.session(session)
		return engine.file(ctx, engine.selectIn(ctx, engine.selectIn(ctx, nil, "source"), field))
	}
	set := engine.c.NewAnswerIndex()
	engine.c.PreferAnswers("early", set)
	require.Equal(t, olderFile, answered("early", "function"))

	// The set's file holds the newer run, which the engine has, and says that
	// the function returned it.
	store.observe(testStoreRowOf(t, newer.c, newerStep, functionFrame(newer)))
	held := store.numberOf(newer.c, newerStep)
	restoreSet(engine, store, set, 1, []uint64{held}, held)

	require.Equal(t, olderFile, answered("early", "function"), "the session's answer")
	require.Equal(t, newerFile, answered("early", "step"), "a call the session had not made")
	engine.c.PreferAnswers("late", set)
	require.Equal(t, newerFile, answered("late", "function"))
	require.Equal(t, newerFile, answered("late", "step"))
	// So does a recipe that names the call.
	id, err := engine.c.resultIDForCall(engine.session("recipe"), "recipe", functionFrame(engine))
	require.NoError(t, err)
	require.Equal(t, olderFile, engine.file(engine.ctx, Result[Typed]{shared: entryForTest(engine.c, uint64(id))}))
	engine.c.PreferAnswers("recipe", set)
	id, err = engine.c.resultIDForCall(engine.session("recipe"), "recipe", functionFrame(engine))
	require.NoError(t, err)
	require.Equal(t, newerFile, engine.file(engine.ctx, Result[Typed]{shared: entryForTest(engine.c, uint64(id))}))
	require.Zero(t, engine.steps.runs.Load())
}

// A session that ran a step itself keeps its own run, when the set's run of it
// arrives after with its files and a result over them: what the session then
// computes over the step is computed over its own run. A later session is given
// the set's run and the result over it.
func TestASessionKeepsTheRunItMade(t *testing.T) {
	t.Parallel()
	files, store := newAnswersTestStore(t)
	other := newAnswersTest(t, "other", files)
	otherStep, otherFile := runStepWriting(other, "other")
	otherLook := other.selectIn(other.session("s"), otherStep, "look")
	other.upload(store, otherStep, otherLook)

	engine := newAnswersTest(t, "engine", files)
	stepOf := func(session string) (context.Context, AnyResult) {
		ctx := engine.session(session)
		return ctx, engine.selectIn(ctx, engine.selectIn(ctx, nil, "source"), "step")
	}
	engine.c.PreferAnswers("ran")
	ctx, step := stepOf("ran")
	own := engine.file(ctx, step)
	require.EqualValues(t, 1, engine.steps.runs.Load())

	set := engine.c.NewAnswerIndex()
	restoreSet(engine, store, set, 1, nil, store.numberOf(other.c, otherLook))
	engine.c.PreferAnswers("ran", set)
	ctx, step = stepOf("ran")
	require.Equal(t, own, engine.file(ctx, step))
	looked := nameOf(t, engine.selectIn(ctx, step, "look"))
	require.NotEqual(t, nameOf(t, otherLook), looked)
	require.Contains(t, looked, own)
	require.EqualValues(t, 2, engine.steps.runs.Load(), "the look ran over the session's own run")

	engine.c.PreferAnswers("next", set)
	ctx, step = stepOf("next")
	require.Equal(t, otherFile, engine.file(ctx, step))
	require.Equal(t, nameOf(t, otherLook), nameOf(t, engine.selectIn(ctx, step, "look")))
	require.EqualValues(t, 2, engine.steps.runs.Load())
}

// Where a session can't be served the entry that its set answered with, as it
// has expired, it is served one equal to it.
func TestASessionIsServedAnEqualOfItsSetsAnswer(t *testing.T) {
	t.Parallel()
	files, store := newAnswersTestStore(t)
	other := newAnswersTest(t, "other", files)
	otherStep, _ := runStepWriting(other, "other")
	other.upload(store, otherStep)
	ran := func(name string) (uint64, string) {
		made := newAnswersTest(t, name, files)
		step, file := runStepWriting(made, "written")
		made.upload(store, step)
		return store.numberOf(made.c, step), file
	}
	first, _ := ran("first")
	second, secondFile := ran("second")

	engine := newAnswersTest(t, "engine", files)
	engine.merge(store, store.numberOf(other.c, otherStep))
	set := engine.c.NewAnswerIndex()
	restoreSet(engine, store, set, 1, nil, first)
	engine.merge(store, second)
	require.NotEmpty(t, set.byKey)
	for _, answer := range set.byKey {
		engine.c.resultsByID[answer.entry].expiresAtUnix = engine.c.clockNow().Unix() - 1
	}

	engine.c.PreferAnswers("s", set)
	ctx := engine.session("s")
	require.Equal(t, secondFile, engine.file(ctx, engine.selectIn(ctx, engine.selectIn(ctx, nil, "source"), "step")))
	require.Zero(t, engine.steps.runs.Load())
}

// A value that takes an expired entry's place is not what a set's files
// answered with, nor what a session was answered with: the function that
// returned the old value runs again, and the set's index drops the answers.
func TestASetsAnswerGoesWithItsValue(t *testing.T) {
	t.Parallel()
	files, store := newAnswersTestStore(t)
	older := newAnswersTest(t, "older", files)
	olderStep, _ := runStepWriting(older, "older")
	older.upload(store, olderStep)
	store.observe(testStoreRowOf(t, older.c, olderStep, functionFrame(older)))
	main := newAnswersTest(t, "main", files)
	mainStep, mainCopy, mainFile := copyOfStepWriting(main, "main")
	main.upload(store, mainStep, mainCopy)

	engine := newAnswersTest(t, "engine", files)
	set := engine.c.NewAnswerIndex()
	restoreSet(engine, store, set, 1, nil, store.numberOf(older.c, olderStep))
	// A recipe that names a call records the session's answer with no hold on
	// the entry.
	engine.c.PreferAnswers("recipe", set)
	id, err := engine.c.resultIDForCall(engine.session("recipe"), "recipe", functionFrame(engine))
	require.NoError(t, err)
	stepFrame := functionFrame(engine)
	stepFrame.Field = "step"
	stepID, err := engine.c.resultIDForCall(engine.session("recipe"), "recipe", stepFrame)
	require.NoError(t, err)
	require.Equal(t, id, stepID, "the function returned the step's entry")
	recorded := len(set.byKey) + len(set.byTerm)
	require.NotZero(t, recorded)
	engine.c.SweepAnswers(engine.ctx, set)
	require.Equal(t, recorded, len(set.byKey)+len(set.byTerm), "what is there stays")

	// The value expires, and a run of the step takes its place in the entry.
	restored := entryForTest(engine.c, uint64(id))
	engine.c.egraphMu.Lock()
	restored.expiresAtUnix = engine.c.clockNow().Unix() - 1
	engine.c.egraphMu.Unlock()
	ctx := engine.session("ran")
	step := engine.selectIn(ctx, engine.selectIn(ctx, nil, "source"), "step")
	engine.file(ctx, step)
	require.Equal(t, id, step.cacheSharedResult().id, "the run took the entry")

	_, err = engine.c.resultIDForCall(engine.session("recipe"), "recipe", functionFrame(engine))
	require.ErrorContains(t, err, "no attached result")
	engine.c.PreferAnswers("claimed", set)
	ctx = engine.session("claimed")
	function := engine.selectIn(ctx, engine.selectIn(ctx, nil, "source"), "function")
	require.Equal(t, "engine ran the function", nameOf(t, function))

	// The run that took the entry is a run of the step, but not the one that
	// the set, or the session that was given the entry, was answered with: the
	// next set's answer comes before it.
	mains := engine.c.NewAnswerIndex()
	restoreSet(engine, store, mains, 2, nil, store.numberOf(main.c, mainCopy))
	for _, session := range []string{"after", "recipe"} {
		engine.c.PreferAnswers(session, set, mains)
		ctx = engine.session(session)
		step = engine.selectIn(ctx, engine.selectIn(ctx, nil, "source"), "step")
		require.Equal(t, mainFile, engine.file(ctx, step), session)
		require.Equal(t, "copy of "+mainFile, engine.file(ctx, engine.selectIn(ctx, step, "copy")), session)
	}

	engine.c.SweepAnswers(engine.ctx, set)
	require.Empty(t, set.byKey)
	require.Empty(t, set.byTerm)
}

// A commit that has to install a record it prepared light prepares the part
// again, in full. What the part's held rows answered is recorded then too.
func TestAPartPreparedAgainRecordsItsHeldRowsAnswers(t *testing.T) {
	t.Parallel()
	files, store := newAnswersTestStore(t)
	older := newAnswersTest(t, "older", files)
	olderStep, _ := runStepWriting(older, "older")
	older.upload(store, olderStep)
	newer := newAnswersTest(t, "newer", files)
	newerStep, newerFile := runStepWriting(newer, "newer")
	newerLook := newer.selectIn(newer.session("s"), newerStep, "look")
	newer.upload(store, newerStep, newerLook)

	engine := newAnswersTest(t, "engine", files)
	held, looked := store.numberOf(newer.c, newerStep), store.numberOf(newer.c, newerLook)
	engine.merge(store, store.numberOf(older.c, olderStep))
	engine.merge(store, held)
	// The engine has the record of the part's look, which the first
	// preparation keeps and so prepares light. It expires before the commit.
	root := store.bundle(looked).Roots[0].Ordinal
	var look *sharedResult
	for _, value := range engine.merge(store, looked).Values {
		if value.Ordinal == root {
			look = entryForTest(engine.c, value.Number)
		}
	}
	require.NotNil(t, look)
	prepared := 0
	engine.c.testTransferPlanPrepared = func(i int) error {
		if i == 1 {
			prepared++
		}
		return nil
	}

	set := engine.c.NewAnswerIndex()
	bundle := store.bundleFor([]uint64{held}, held, looked)
	checked, err := engine.c.CheckRestoreValues(bundle)
	require.NoError(t, err)
	checked.RecordAnswers(set, time.Unix(1, 0))
	mctx := withCacheWork(engine.ctx, workRestore)
	p, err := engine.c.prepareCheckedMerge(mctx, cloudCacheID, checked.input, checked.prep)
	require.NoError(t, err)
	p.restore, p.hold = true, true
	mergeTestExpire(engine.c, look)
	reply, err := engine.c.CommitValueMerge(mctx, p)
	require.NoError(t, err)
	require.True(t, reply.Committed, "%v", reply.StaleWhy)
	require.NoError(t, reply.Release(engine.ctx))
	require.Equal(t, 2, prepared, "prepared light, then in full")

	engine.c.PreferAnswers("claimed", set)
	ctx := engine.session("claimed")
	require.Equal(t, newerFile, engine.file(ctx, engine.selectIn(ctx, engine.selectIn(ctx, nil, "source"), "step")))
}

// A call over a mixed run returns a result that the cache holds, and the graph
// is told nothing of it, so the session's earlier answer doesn't answer the
// call again.
func TestASessionIsNotAnsweredWithWhatACallOverAMixedRunReturned(t *testing.T) {
	t.Parallel()
	s := newDeclineReuseTest(t)
	ctx := s.session("s")
	s.c.PreferAnswers("s")
	var heldRuns, asks atomic.Int64
	for range 2 {
		frame := s.frame("ask")
		s.get(ctx, "s", &CallRequest{ResultCall: frame, IsPersistable: true}, func(ctx context.Context) (AnyResult, error) {
			asks.Add(1)
			NoteOverMixedRun(ctx)
			res, _ := s.plain(ctx, "s", "held", 0, &heldRuns)
			return res, nil
		})
	}
	require.EqualValues(t, 2, asks.Load())
}

// A set's files are built anew as its check runs again. What a later build
// answers takes the place of what an earlier one did, whichever lands first.
func TestALaterBuildOfASetAnswersInPlaceOfAnEarlierOne(t *testing.T) {
	t.Parallel()
	files, store := newAnswersTestStore(t)
	older := newAnswersTest(t, "older", files)
	olderStep, olderFile := runStepWriting(older, "older")
	older.upload(store, olderStep)
	newer := newAnswersTest(t, "newer", files)
	newerStep, newerFile := runStepWriting(newer, "newer")
	newer.upload(store, newerStep)

	engine := newAnswersTest(t, "engine", files)
	set := engine.c.NewAnswerIndex()
	answers := 0
	answered := func() string {
		answers++
		session := "session " + string(rune('a'+answers))
		engine.c.PreferAnswers(session, set)
		ctx := engine.session(session)
		return engine.file(ctx, engine.selectIn(ctx, engine.selectIn(ctx, nil, "source"), "step"))
	}
	restoreSet(engine, store, set, 2, nil, store.numberOf(older.c, olderStep))
	require.Equal(t, olderFile, answered())
	restoreSet(engine, store, set, 1, nil, store.numberOf(newer.c, newerStep))
	require.Equal(t, olderFile, answered(), "an earlier build")
	restoreSet(engine, store, set, 3, nil, store.numberOf(newer.c, newerStep))
	require.Equal(t, newerFile, answered(), "a later build")
}

func newAnswersTestStore(t *testing.T) (*runsTestFiles, *testStore) {
	return &runsTestFiles{names: map[digest.Digest]string{}, lost: map[string]bool{}}, newTestStore(t)
}

// newAnswersTest is a runsTest that also has function, a call like a module
// function's, which returns what another call made.
func newAnswersTest(t *testing.T, name string, files *runsTestFiles) *runsTest {
	t.Helper()
	e := newRunsTest(t, name, files)
	srv, steps := e.srv, e.steps
	Fields[*adoptTestValue]{
		NodeFunc("function", func(ctx context.Context, _ ObjectResult[*adoptTestValue], _ struct{}) (ObjectResult[*adoptTestValue], error) {
			return NewObjectResultForCurrentCall(ctx, srv, &adoptTestValue{partTestValue: partTestValue{Name: name + " ran the function"}, steps: steps})
		}).IsPersistable(),
	}.Install(srv)
	return e
}

// functionFrame is the call of function on the source.
func functionFrame(e *runsTest) *ResultCall {
	source := e.selectIn(e.session("s"), nil, "source")
	return &ResultCall{
		Kind:     ResultCallKindField,
		Type:     NewResultCallType(source.Type()),
		Field:    "function",
		Receiver: &ResultCallRef{ResultID: rowNumber(source)},
	}
}

// copyOfStepWriting is runStepWriting with the copy of the step's file.
func copyOfStepWriting(e *runsTest, layer string) (step, copied AnyResult, file string) {
	step, file = runStepWriting(e, layer)
	ctx := e.session("s")
	copied = e.selectIn(ctx, step, "copy")
	e.file(ctx, copied)
	return step, copied, file
}

// restoreSet merges what store has for roots, with the entries held as held
// rows, as the file of a set that was built at built, and records what it
// answers in index.
func restoreSet(e *runsTest, store *testStore, index *AnswerIndex, built int64, held []uint64, roots ...uint64) {
	e.t.Helper()
	bundle := store.bundleFor(held, roots...)
	checked, err := e.c.CheckRestoreValues(bundle)
	require.NoError(e.t, err)
	checked.RecordAnswers(index, time.Unix(built, 0))
	reply, err := e.c.RestoreCheckedValues(e.ctx, checked, nil, "")
	require.NoError(e.t, err)
	require.True(e.t, reply.Committed, "%v", reply.StaleWhy)
	store.checkReply(e.c, bundle, reply)
	require.NoError(e.t, reply.Release(e.ctx))
}

func nameOf(t *testing.T, res AnyResult) string {
	t.Helper()
	value, ok := UnwrapAs[*adoptTestValue](res)
	require.True(t, ok)
	return value.Name
}
