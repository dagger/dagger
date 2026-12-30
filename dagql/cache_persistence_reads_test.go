package dagql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/egraph"
	persistdb "github.com/dagger/dagger/dagql/persistdb"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// readPersistTest is a cache with a persistence database, whose read index
// the test writes to directly, and which it saves and opens again. The
// package's tests check each of its saves against a full save of the store
// (TestMain), and that every change a save finds was noted.
type readPersistTest struct {
	t    *testing.T
	ctx  context.Context
	path string
	c    *Cache
	// made is whether the session has results to release.
	made bool
	// pins keep the classes there that classesLocked named.
	pins []egraph.PinID
}

func newReadPersistTest(t *testing.T) *readPersistTest {
	t.Helper()
	h := &readPersistTest{t: t, ctx: cacheTestContext(t.Context()), path: filepath.Join(t.TempDir(), "cache.db")}
	h.open()
	t.Cleanup(func() {
		if h.c != nil {
			_ = h.c.Close(context.Background())
		}
	})
	return h
}

func (h *readPersistTest) open() {
	h.t.Helper()
	c, err := NewCache(h.ctx, h.path, nil, nil)
	require.NoError(h.t, err)
	require.Equal(h.t, CachePersistenceResetNone, c.PersistenceResetReason())
	h.c = c
}

// close ends the cache, as a shutdown does, and leaves its database as the
// next open finds it.
func (h *readPersistTest) close() {
	h.t.Helper()
	require.NoError(h.t, h.c.Close(context.Background()))
	h.c = nil
}

// reopen saves the cache, ends it and opens the database again.
func (h *readPersistTest) reopen() {
	h.t.Helper()
	h.save()
	h.close()
	h.open()
}

// edit ends the cache and changes the rows of its database, as a fault of the
// file would, leaving the cache closed.
func (h *readPersistTest) edit(change func(exec func(query string, args ...any), db *sql.DB)) {
	h.t.Helper()
	h.close()
	db, q, err := prepareCacheDBs(context.Background(), h.path)
	require.NoError(h.t, err)
	change(func(query string, args ...any) {
		h.t.Helper()
		_, err := db.Exec(query, args...)
		require.NoError(h.t, err, query)
	}, db)
	require.NoError(h.t, closeCacheDBs(db, q))
}

// save lets go of the results the test made, which the cache then keeps by
// their persisted edges, and saves.
func (h *readPersistTest) save() {
	h.t.Helper()
	if h.made {
		cacheTestReleaseSession(h.t, h.c, h.ctx)
		h.made = false
	}
	require.NoError(h.t, h.c.persistCurrentState(h.ctx))
}

// target is a result the cache keeps, as the result of a persistable call.
func (h *readPersistTest) target(field string, value int) *sharedResult {
	h.t.Helper()
	key := cacheTestIntCall(field)
	res, err := h.c.GetOrInitCall(h.ctx, cacheTestSessionID(h.t, h.ctx), noopTypeResolver{}, &CallRequest{ResultCall: key, IsPersistable: true}, func(context.Context) (AnyResult, error) {
		return cacheTestIntResult(key, value), nil
	})
	require.NoError(h.t, err)
	h.made = true
	return res.cacheSharedResult()
}

func (h *readPersistTest) plan(steps ...ReadStep) *ReadPlan {
	h.t.Helper()
	plan, err := NewReadPlan(steps, h.c.readRefDigest)
	require.NoError(h.t, err)
	return plan
}

// index indexes a record of the plan, whose classes are those of the names.
func (h *readPersistTest) index(base string, plan *ReadPlan, nonRev, answers []string, target *sharedResult, now int64, edit ...func(*ReadRecord)) *ReadTerm {
	h.t.Helper()
	h.c.egraphMu.Lock()
	defer h.c.egraphMu.Unlock()
	defer h.unpinLocked()
	rec := ReadRecord{BaseSelfDigest: digest.FromString(base), Plan: plan, NonRevInputEqIDs: h.classesLocked(nonRev), AnswerEqIDs: h.classesLocked(answers)}
	for _, e := range edit {
		e(&rec)
	}
	term, _, err := h.c.indexReadRecordLocked(rec, target, now)
	require.NoError(h.t, err)
	require.NotNil(h.t, term)
	return term
}

// classesLocked are the classes of the names, which stay until unpinLocked.
func (h *readPersistTest) classesLocked(names []string) []eqClassID {
	ids := make([]eqClassID, len(names))
	for i, name := range names {
		dig := digest.FromString(name).String()
		h.pins = append(h.pins, h.c.pinDigestsLocked(h.ctx, []string{dig}))
		ids[i] = h.c.classOfDigestLocked(dig)
	}
	return ids
}

func (h *readPersistTest) unpinLocked() {
	h.c.unpinLocked(h.pins...)
	h.pins = nil
}

// find returns the terms of the base and plan that have these inputs and
// answers, as a call being checked finds them: by the digests of the classes.
func (h *readPersistTest) find(base string, plan *ReadPlan, nonRev, answers []string) []*ReadTerm {
	h.t.Helper()
	h.c.egraphMu.RLock()
	defer h.c.egraphMu.RUnlock()
	digests := func(names []string) []string {
		out := make([]string, len(names))
		for i, name := range names {
			out[i] = digest.FromString(name).String()
		}
		return out
	}
	return h.c.readTermsForDigestsLocked(digest.FromString(base), plan.Digest, digests(nonRev), digests(answers))
}

// rows are the rows of the tables of the read index in the database.
func (h *readPersistTest) rows() map[string][]string {
	h.t.Helper()
	out := make(map[string][]string)
	for _, table := range []string{"read_plans", "read_plan_slots", "read_terms", "read_term_inputs"} {
		rows, err := persistTableRows(h.ctx, h.c.sqlDB, table)
		require.NoError(h.t, err)
		out[table] = rows
	}
	return out
}

func readLiteralString(s string) *ResultCallLiteral {
	return &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: s}
}

// readFileStep is a step that reads a file of the receiver, a step before it
// or the call's workspace, and depends on what it returned.
func readFileStep(receiver ReadStepRef, path string, extra ...ReadStepArg) ReadStep {
	return ReadStep{
		Kind:     ReadStepCall,
		Receiver: receiver,
		Field:    "file",
		Args:     append([]ReadStepArg{{Name: "path", Value: ReadStepRef{Kind: ReadRefLiteral, Lit: readLiteralString(path)}}}, extra...),
		Frontier: true,
	}
}

// readRecipeArg is an argument that is the recipe of a result, as a plan
// keeps a value a function made.
func readRecipeArg(field string) ReadStepArg {
	return ReadStepArg{Name: "from", Value: ReadStepRef{Kind: ReadRefLiteral, Lit: &ResultCallLiteral{
		Kind:      ResultCallLiteralKindResultRef,
		ResultRef: &ResultCallRef{Call: cacheTestIntCall(field)},
	}}}
}

var (
	readLockStep   = ReadStep{Kind: ReadStepWorkspaceLock, Frontier: true}
	readLookupStep = ReadStep{Kind: ReadStepWorkspaceLock, Field: `["oci-sha",["docker.io/library/alpine:3"]]`, Frontier: true}
)

// Read records are back after a restart, as the calls they answer find them:
// by the classes of their answers, under the number they were saved under,
// with the plan they read by, the base's last use of it, how a call at
// another commit is given the target, and until when they answer. The next save
// writes nothing, as the database holds what the restore made.
func TestReadRecordsAreBackAfterARestart(t *testing.T) {
	t.Parallel()
	h := newReadPersistTest(t)
	files := h.plan(
		readFileStep(ReadStepRef{Kind: ReadRefSlot}, "notes/a.md", readRecipeArg("recipe")),
		readFileStep(ReadStepRef{Kind: ReadRefStep, Index: 0}, "notes/b.md"),
	)
	lookupWithLock := readLookupStep
	lookupWithLock.WithPrevious = true
	lock := h.plan(readLockStep, lookupWithLock)
	rebuild := ReadReturn{
		Reusable: true,
		Rebind:   true,
		Refs:     []ReadStepRef{{Kind: ReadRefStep, Index: 1}, {Kind: ReadRefLiteral, Lit: readLiteralString("kept")}},
		Binding:  []byte("where each goes"),
	}
	// a record that left before the save, so that the numbers the records are
	// saved under are not 1 to 3
	left := h.target("left", 0)
	h.index("fn-files", files, []string{"input-1"}, []string{"answer-a", "answer-left"}, left, 50)
	h.c.egraphMu.Lock()
	h.c.removeReadTermsOfResultLocked(left.id)
	h.c.egraphMu.Unlock()
	own, foreign, locked := h.target("own", 1), h.target("foreign", 2), h.target("locked", 3)
	// the answers of a lock and of a scalar are classes of a digest, which no
	// entry or term of the e-graph names
	ownTerm := h.index("fn-files", files, []string{"input-1"}, []string{"answer-a", "answer-b"}, own, 100, func(rec *ReadRecord) {
		rec.OwnCall, rec.Return = true, rebuild
	})
	foreignTerm := h.index("fn-files", files, []string{"input-1"}, []string{"answer-a", "answer-c"}, foreign, 300)
	until := time.Now().Add(time.Hour).Unix()
	lockTerm := h.index("fn-lock", lock, nil, []string{"lock-1", "pin-1"}, locked, 200, func(rec *ReadRecord) { rec.ExpiresAtUnix = until })
	// the base used the plan last at 300, whichever term it was
	require.EqualValues(t, 300, ownTerm.slot.lastUsedAtUnixNano.Load())
	require.Same(t, ownTerm.slot, foreignTerm.slot)

	h.reopen()
	restored := h.c.persistKept

	for _, want := range []struct {
		term             *ReadTerm
		base             string
		plan             *ReadPlan
		nonRev, answers  []string
		lastUsed         int64
		ownCall, rebuilt bool
		expires          int64
	}{
		{ownTerm, "fn-files", files, []string{"input-1"}, []string{"answer-a", "answer-b"}, 300, true, true, 0},
		{foreignTerm, "fn-files", files, []string{"input-1"}, []string{"answer-a", "answer-c"}, 300, false, false, 0},
		{lockTerm, "fn-lock", lock, nil, []string{"lock-1", "pin-1"}, 200, false, false, until},
	} {
		found := h.find(want.base, want.plan, want.nonRev, want.answers)
		require.Len(t, found, 1, "the call that read %v is answered by its record", want.answers)
		got := found[0]
		require.Equal(t, want.term.id, got.id, "a record is back under its number")
		require.Equal(t, want.term.targetID, got.targetID)
		require.Equal(t, want.plan.Digest, got.slot.plan.Digest)
		wantSteps, err := encodeReadPlan(want.plan)
		require.NoError(t, err)
		gotSteps, err := encodeReadPlan(got.slot.plan)
		require.NoError(t, err)
		require.Equal(t, string(wantSteps), string(gotSteps), "the plan has the steps it was saved with")
		require.Equal(t, want.lastUsed, got.slot.lastUsedAtUnixNano.Load())
		require.Equal(t, want.ownCall, got.ownCall)
		require.Equal(t, want.expires, got.expiresAtUnix)
		if want.rebuilt {
			require.Equal(t, &rebuild, got.rebuild)
		} else {
			require.Nil(t, got.rebuild)
		}
	}
	h.c.egraphMu.RLock()
	require.Empty(t, h.c.readIndexErrorsLocked())
	require.Len(t, h.c.reads.terms, 3)
	h.c.egraphMu.RUnlock()

	// Right after a restore the database holds what the restore made: a save
	// finds each record, plan and use of one as it found the row, so it
	// writes none of them again.
	require.NoError(t, h.c.persistCurrentState(h.ctx))
	require.Equal(t, restored.readTerms, h.c.persistKept.readTerms)
	require.Equal(t, restored.readPlans, h.c.persistKept.readPlans)
	require.Equal(t, restored.readSlots, h.c.persistKept.readSlots)

	// A record made after the restart takes a number no saved record has.
	fresh := h.index("fn-files", files, []string{"input-1"}, []string{"answer-a", "answer-d"}, h.target("again", 4), 400)
	for _, saved := range []*ReadTerm{ownTerm, foreignTerm, lockTerm} {
		require.Greater(t, fresh.id, saved.id)
	}
}

// A base keeps the plans of each set of non-revision inputs, and a restart
// restores them under the inputs they were saved for: nine sets of inputs of
// one base, each with a plan of its own, are all back, though a base keeps
// eight plans for one set, and a call finds each by the inputs it has.
func TestAFunctionsPlansForEachSetOfInputsAreBackAfterARestart(t *testing.T) {
	t.Parallel()
	h := newReadPersistTest(t)
	base := digest.FromString("fn")
	plans := make([]*ReadPlan, 9)
	terms := make([]*ReadTerm, 9)
	for i := range plans {
		plans[i] = h.plan(readFileStep(ReadStepRef{Kind: ReadRefSlot}, fmt.Sprintf("notes/%d.md", i)))
		terms[i] = h.index("fn", plans[i], []string{fmt.Sprint("input-", i)}, []string{fmt.Sprint("answer-", i)}, h.target(fmt.Sprint("target-", i), i), int64(100+i))
	}

	h.reopen()
	for i, plan := range plans {
		found := h.find("fn", plan, []string{fmt.Sprint("input-", i)}, []string{fmt.Sprint("answer-", i)})
		require.Len(t, found, 1, "the call of inputs %d is answered by its record", i)
		require.Equal(t, terms[i].id, found[0].id, "a record is back under its number")
		require.EqualValues(t, 100+i, found[0].slot.lastUsedAtUnixNano.Load())
	}
	h.c.egraphMu.Lock()
	defer h.c.egraphMu.Unlock()
	require.Empty(t, h.c.readIndexErrorsLocked())
	require.Len(t, h.c.reads.terms, 9, "none was left out")
	require.Len(t, h.c.reads.plansByBucket, 9)
	for i, plan := range plans {
		slots := h.c.readPlansLocked(base, h.classesLocked([]string{fmt.Sprint("input-", i)}))
		require.Len(t, slots, 1, "the plans a call of inputs %d tries", i)
		require.Equal(t, plan.Digest, slots[0].plan.Digest)
	}
}

// A row the restore can't make a record of is left out: it never fails the
// open, the records that are whole are back, and the next save deletes the
// rows that are not: a row that names a target or a class the cache doesn't
// have, a plan that isn't JSON, and a plan whose steps are not the ones its
// digest is of.
func TestReadRowsThatAreNotWholeAreLeftOutOfARestart(t *testing.T) {
	t.Parallel()
	h := newReadPersistTest(t)
	plans := map[string]*ReadPlan{}
	for _, name := range []string{"good", "target", "class", "json", "digest"} {
		plans[name] = h.plan(readFileStep(ReadStepRef{Kind: ReadRefSlot}, name+".md"))
		h.index("fn-"+name, plans[name], nil, []string{"answer-" + name}, h.target(name, 1), 10)
	}
	h.save()
	good := h.find("fn-good", plans["good"], nil, []string{"answer-good"})
	require.Len(t, good, 1)
	termOf := func(name string) int64 {
		return int64(h.find("fn-"+name, plans[name], nil, []string{"answer-" + name})[0].id)
	}
	targetTerm, classTerm := termOf("target"), termOf("class")
	h.edit(func(exec func(string, ...any), db *sql.DB) {
		exec(`UPDATE read_terms SET target_result_id = 987654 WHERE id = ?`, targetTerm)
		var class int64
		require.NoError(t, db.QueryRow(`SELECT input_eq_class_id FROM read_term_inputs WHERE read_term_id = ?`, classTerm).Scan(&class))
		exec(`DELETE FROM eq_class_digests WHERE eq_class_id = ?`, class)
		exec(`DELETE FROM eq_classes WHERE id = ?`, class)
		exec(`UPDATE read_plans SET plan_json = CAST('not json' AS BLOB) WHERE digest = ?`, plans["json"].Digest.String())
		exec(`UPDATE read_plans SET plan_json = (SELECT plan_json FROM read_plans WHERE digest = ?) WHERE digest = ?`, plans["good"].Digest.String(), plans["digest"].Digest.String())
	})

	h.open()
	require.Len(t, h.find("fn-good", plans["good"], nil, []string{"answer-good"}), 1, "the whole record is back")
	for _, name := range []string{"target", "class", "json", "digest"} {
		require.Empty(t, h.find("fn-"+name, plans[name], nil, []string{"answer-" + name}), "the record of %s is left out", name)
	}
	h.c.egraphMu.Lock()
	require.Len(t, h.c.reads.terms, 1)
	require.Empty(t, h.c.readIndexErrorsLocked())
	// the classes that only the records left out named are gone, and the class
	// the record that is back names isn't
	for _, name := range []string{"target", "json", "digest"} {
		require.Zero(t, h.c.classOfDigestLocked(digest.FromString("answer-"+name).String()), "the class of the answer of %s", name)
	}
	require.NotZero(t, h.c.classOfDigestLocked(digest.FromString("answer-good").String()))
	h.c.egraphMu.Unlock()

	// the save that follows deletes what the restore left out
	h.save()
	rows := h.rows()
	require.Len(t, rows["read_terms"], 1)
	require.Len(t, rows["read_term_inputs"], 1)
	require.Len(t, rows["read_plan_slots"], 1)
	require.Len(t, rows["read_plans"], 1)
}

// A plan whose row the restore couldn't read is written again when a record
// reads by it before the next save, and the record is back after the restart
// that follows: the row the save leaves is the plan's, not the one that
// couldn't be read. The package's check of each save against a full save finds
// a row that is left as it was.
func TestAPlanThatCouldNotBeReadIsWrittenAgainByARecordThatReadsByIt(t *testing.T) {
	t.Parallel()
	h := newReadPersistTest(t)
	plans := map[string]*ReadPlan{}
	names := []string{"good", "json", "digest"}
	for _, name := range names {
		plans[name] = h.plan(readFileStep(ReadStepRef{Kind: ReadRefSlot}, name+".md"))
		h.index("fn-"+name, plans[name], nil, []string{"answer-" + name}, h.target(name, 1), 10)
	}
	h.save()
	h.edit(func(exec func(string, ...any), _ *sql.DB) {
		exec(`UPDATE read_plans SET plan_json = CAST('not json' AS BLOB) WHERE digest = ?`, plans["json"].Digest.String())
		exec(`UPDATE read_plans SET plan_json = (SELECT plan_json FROM read_plans WHERE digest = ?) WHERE digest = ?`, plans["good"].Digest.String(), plans["digest"].Digest.String())
	})

	h.open()
	for _, name := range []string{"json", "digest"} {
		require.Empty(t, h.find("fn-"+name, plans[name], nil, []string{"answer-" + name}), "the record of %s is left out", name)
	}
	// calls read by the plans again, before any save
	for _, name := range []string{"json", "digest"} {
		h.index("fn-"+name, plans[name], nil, []string{"answer-" + name}, h.target(name, 1), 20)
	}
	h.reopen()
	for _, name := range names {
		require.Len(t, h.find("fn-"+name, plans[name], nil, []string{"answer-" + name}), 1, "the record of %s is back", name)
	}
	require.Len(t, h.rows()["read_plans"], 3)
}

// A plan is made again from its saved steps, and has the digest it was saved
// under, and refers to no result by a number of the cache that saved it: such a
// number stands for another result in any other cache. A plan that does can't
// be saved, and a row that has one is refused, as a plan whose steps are not
// the ones its digest is of.
func TestASavedPlanThatNamesAResultOrHasAnotherDigestIsRefused(t *testing.T) {
	t.Parallel()
	_, c := bareTestCache(t)
	number := func(ref *ResultCallRef) (digest.Digest, error) { return digest.FromString("recipe"), nil }
	row := func(steps ...ReadStep) persistdb.MirrorReadPlan {
		plan, err := NewReadPlan(steps, number)
		require.NoError(t, err)
		raw, err := encodeReadPlan(plan)
		require.NoError(t, err)
		return persistdb.MirrorReadPlan{Digest: plan.Digest.String(), PlanJSON: raw}
	}
	refLit := func(ref *ResultCallRef) *ResultCallLiteral {
		return &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: ref}
	}
	resultRef := func(ref *ResultCallRef) ReadStepArg {
		return ReadStepArg{Name: "from", Value: ReadStepRef{Kind: ReadRefLiteral, Lit: refLit(ref)}}
	}
	nested := cacheTestIntCall("nested")
	nested.Args = []*ResultCallArg{{Name: "of", Value: refLit(&ResultCallRef{ResultID: 9})}}

	for name, steps := range map[string][]ReadStep{
		"a result by its number":                        {readFileStep(ReadStepRef{Kind: ReadRefSlot}, "a.md", resultRef(&ResultCallRef{ResultID: 7}))},
		"a result by its number inside a recipe":        {readFileStep(ReadStepRef{Kind: ReadRefSlot}, "a.md", resultRef(&ResultCallRef{Call: nested}))},
		"a result by its number inside a list literal":  {readFileStep(ReadStepRef{Kind: ReadRefSlot}, "a.md", ReadStepArg{Name: "of", Value: ReadStepRef{Kind: ReadRefLiteral, Lit: &ResultCallLiteral{Kind: ResultCallLiteralKindList, ListItems: []*ResultCallLiteral{refLit(&ResultCallRef{ResultID: 3})}}}})},
		"a result by its number as the receiver's step": {{Kind: ReadStepCall, Receiver: ReadStepRef{Kind: ReadRefLiteral, Lit: refLit(&ResultCallRef{ResultID: 5})}, Field: "x", Frontier: true}},
	} {
		plan, err := NewReadPlan(steps, number)
		require.NoError(t, err, name)
		_, err = encodeReadPlan(plan)
		require.Error(t, err, "%s is not saved", name)
	}

	// Rows written by hand, in the form a save writes, that name a result or
	// are not what a save writes of a recipe.
	type handArg struct {
		Name  string          `json:"name"`
		Value readStepRefJSON `json:"value"`
	}
	type handStep struct {
		Kind     ReadStepKind    `json:"kind"`
		Receiver readStepRefJSON `json:"receiver"`
		Field    string          `json:"field"`
		Args     []handArg       `json:"args,omitempty"`
		Frontier bool            `json:"frontier"`
	}
	hand := func(receiver readStepRefJSON, args ...readStepRefJSON) persistdb.MirrorReadPlan {
		step := handStep{Kind: ReadStepCall, Receiver: receiver, Field: "file", Frontier: true}
		for _, arg := range args {
			step.Args = append(step.Args, handArg{Name: "from", Value: arg})
		}
		raw, err := json.Marshal([]handStep{step})
		require.NoError(t, err)
		return persistdb.MirrorReadPlan{Digest: digest.FromString("a plan").String(), PlanJSON: raw}
	}
	slot := readStepRefJSON{Kind: ReadRefSlot}
	literal := func(lit *ResultCallLiteral, recipes ...*call.ID) readStepRefJSON {
		return readStepRefJSON{Kind: ReadRefLiteral, Lit: lit, Recipes: recipes}
	}
	handle := call.NewEngineResultID(7, call.NewType(Int(0).Type()))
	recipe := call.New().Append(Int(0).Type(), "recipe")
	for name, bad := range map[string]persistdb.MirrorReadPlan{
		"a result by its number":                       hand(slot, literal(refLit(&ResultCallRef{ResultID: 7}))),
		"a result by its number inside a list literal": hand(slot, literal(&ResultCallLiteral{Kind: ResultCallLiteralKindList, ListItems: []*ResultCallLiteral{refLit(&ResultCallRef{ResultID: 3})}})),
		"a result by its number as the receiver":       hand(literal(refLit(&ResultCallRef{ResultID: 5}))),
		"a handle for a recipe":                        hand(slot, literal(refLit(nil), handle)),
	} {
		_, err := c.decodeReadPlan(bad)
		require.ErrorIs(t, err, errReadNamesResult, name)
	}
	// a reference that is not what a save writes of one
	for name, bad := range map[string]readStepRefJSON{
		"a recipe saved as frames": literal(refLit(&ResultCallRef{Call: cacheTestIntCall("frames")}), recipe),
		"a literal with no recipe": literal(refLit(nil)),
		"a recipe with no literal": literal(&ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: "x"}, recipe),
		"an empty recipe":          literal(refLit(nil), nil),
	} {
		raw, err := json.Marshal(bad)
		require.NoError(t, err)
		var ref ReadStepRef
		err = json.Unmarshal(raw, &ref)
		require.Error(t, err, name)
		require.False(t, errors.Is(err, errReadNamesResult), name)
	}
	// and the recipe a row holds is checked against the digest it is saved under
	_, err := c.decodeReadPlan(hand(slot, literal(refLit(nil), recipe)))
	require.ErrorContains(t, err, "its steps have digest")

	// steps that are no plan's, or are another plan's, or aren't steps
	good := row(readFileStep(ReadStepRef{Kind: ReadRefSlot}, "a.md"))
	other := row(readFileStep(ReadStepRef{Kind: ReadRefSlot}, "b.md"))
	plan, err := c.decodeReadPlan(good)
	require.NoError(t, err)
	require.Equal(t, good.Digest, plan.Digest.String())
	_, err = c.decodeReadPlan(persistdb.MirrorReadPlan{Digest: good.Digest, PlanJSON: other.PlanJSON})
	require.ErrorContains(t, err, "its steps have digest")
	_, err = c.decodeReadPlan(persistdb.MirrorReadPlan{Digest: good.Digest, PlanJSON: []byte(`{"not":"steps"}`)})
	require.Error(t, err)
	require.False(t, errors.Is(err, errReadNamesResult))

	// and a return names only places of its own plan
	onePlan, err := NewReadPlan([]ReadStep{readFileStep(ReadStepRef{Kind: ReadRefSlot}, "a.md")}, number)
	require.NoError(t, err)
	for name, ret := range map[string]ReadReturn{
		"a step the plan doesn't have":     {Rebind: true, Refs: []ReadStepRef{{Kind: ReadRefStep, Index: 1}}},
		"a place of no kind":               {Rebind: true, Refs: []ReadStepRef{{Kind: 99}}},
		"a return that is not a rebuilder": {Refs: []ReadStepRef{{Kind: ReadRefStep, Index: 0}}},
	} {
		raw, err := encodeReadReturn(&ret)
		require.NoError(t, err)
		_, err = decodeReadReturn(raw, onePlan)
		require.Error(t, err, name)
	}
	// one that names a result by its number is not saved, and a row that has
	// one is refused
	_, err = encodeReadReturn(&ReadReturn{Rebind: true, Refs: []ReadStepRef{{Kind: ReadRefLiteral, Lit: refLit(&ResultCallRef{ResultID: 4})}}})
	require.Error(t, err)
	raw, err := json.Marshal(struct {
		Rebind bool              `json:"rebind"`
		Refs   []readStepRefJSON `json:"refs"`
	}{true, []readStepRefJSON{literal(refLit(&ResultCallRef{ResultID: 4}))}})
	require.NoError(t, err)
	_, err = decodeReadReturn(raw, onePlan)
	require.ErrorIs(t, err, errReadNamesResult)

	raw, err = encodeReadReturn(&ReadReturn{Rebind: true, Refs: []ReadStepRef{{Kind: ReadRefStep, Index: 0}, {Kind: ReadRefSlot, Index: 2}}, Binding: []byte("b")})
	require.NoError(t, err)
	ret, err := decodeReadReturn(raw, onePlan)
	require.NoError(t, err)
	require.Equal(t, []byte("b"), ret.Binding)
}

// readRecipeChainPlan is a plan whose one literal is the recipe of id, made as
// a plan takes a recipe (standaloneReadRef).
func readRecipeChainPlan(t *testing.T, c *Cache, id *call.ID) *ReadPlan {
	t.Helper()
	ref, err := resultCallRefFromIDInput(t.Context(), id, recipeCallMemo{})
	require.NoError(t, err)
	plan, err := NewReadPlan([]ReadStep{readFileStep(ReadStepRef{Kind: ReadRefSlot}, "a.md",
		ReadStepArg{Name: "from", Value: ReadStepRef{Kind: ReadRefLiteral, Lit: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: ref}}})}, c.readRefDigest)
	require.NoError(t, err)
	return plan
}

// readPlanFrames is how many distinct frames the recipe of a plan's one literal
// has.
func readPlanFrames(plan *ReadPlan) int {
	seen := map[*ResultCall]struct{}{}
	readFrameBytes(plan.Steps[0].Args[1].Value.Lit.ResultRef.Call, seen)
	return len(seen)
}

// A recipe a plan holds is saved with each of its calls once, whatever number
// of ways the call is reached, and a restart makes the frames of it that share
// one another again. Each of the 16 calls after the first takes the call
// before as its receiver and as an argument, so the first is reached in 65536
// ways: written as the frames' JSON, the recipe is 131071 frames of which 17
// are distinct, and a plan made of them again holds each of them, as large as
// the recipe is not.
func TestARecipeOfAPlanIsSavedOnceForEachOfItsCalls(t *testing.T) {
	t.Parallel()
	_, c := bareTestCache(t)
	typ := Int(0).Type()
	id := call.New().Append(typ, "base")
	const levels = 16
	for i := range levels {
		id = id.Append(typ, fmt.Sprintf("level%d", i), call.WithArgs(call.NewArgument("again", call.NewLiteralID(id), false)))
	}
	plan := readRecipeChainPlan(t, c, id)
	require.Equal(t, levels+1, readPlanFrames(plan))

	raw, err := encodeReadPlan(plan)
	require.NoError(t, err)
	t.Logf("the plan is saved as %d bytes", len(raw))
	require.Less(t, len(raw), 16<<10, "the recipe is saved as its calls, not as a tree of the ways they are reached")

	restored, err := c.decodeReadPlan(persistdb.MirrorReadPlan{Digest: plan.Digest.String(), PlanJSON: raw})
	require.NoError(t, err)
	require.Equal(t, plan.Digest, restored.Digest)
	require.Equal(t, levels+1, readPlanFrames(restored), "the frames share one another as they did")
	require.Equal(t, plan.bytes, restored.bytes)
}

// A recipe may have the calls a plan takes at most (maxReadRecipeCalls), and a
// saved one that has more is refused, as one that names a result is.
func TestARecipeOfMoreCallsThanAPlanMayTakeIsRefused(t *testing.T) {
	t.Parallel()
	_, c := bareTestCache(t)
	typ := Int(0).Type()
	chain := func(calls int) *ReadPlan {
		id := call.New().Append(typ, "base")
		for i := 1; i < calls; i++ {
			id = id.Append(typ, fmt.Sprintf("call%d", i))
		}
		return readRecipeChainPlan(t, c, id)
	}
	for calls, ok := range map[int]bool{maxReadRecipeCalls: true, maxReadRecipeCalls + 1: false} {
		plan := chain(calls)
		raw, err := encodeReadPlan(plan)
		require.NoError(t, err)
		_, err = c.decodeReadPlan(persistdb.MirrorReadPlan{Digest: plan.Digest.String(), PlanJSON: raw})
		if ok {
			require.NoError(t, err, "a recipe of %d calls", calls)
		} else {
			require.ErrorContains(t, err, "more than", "a recipe of %d calls", calls)
		}
	}
}

// The limit on the calls of a recipe (maxReadRecipeCalls) is each recipe's own,
// as it is when the recipe is taken (standaloneReadRef): a literal that names
// two values with a recipe of the most calls each is saved and restored, and
// one whose second recipe has more is refused.
func TestTheRecipesOfOneLiteralAreEachWithinTheLimit(t *testing.T) {
	t.Parallel()
	_, c := bareTestCache(t)
	typ := Int(0).Type()
	chain := func(name string, calls int) *call.ID {
		id := call.New().Append(typ, name)
		for i := 1; i < calls; i++ {
			id = id.Append(typ, fmt.Sprintf("%s%d", name, i))
		}
		return id
	}
	for _, tc := range []struct {
		name   string
		second int
		ok     bool
	}{
		{"two recipes of the most calls", maxReadRecipeCalls, true},
		{"a second recipe of more", maxReadRecipeCalls + 1, false},
	} {
		items := make([]*ResultCallLiteral, 0, 2)
		for _, id := range []*call.ID{chain("first", maxReadRecipeCalls), chain("second", tc.second)} {
			ref, err := resultCallRefFromIDInput(t.Context(), id, recipeCallMemo{})
			require.NoError(t, err)
			items = append(items, &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: ref})
		}
		plan, err := NewReadPlan([]ReadStep{readFileStep(ReadStepRef{Kind: ReadRefSlot}, "a.md",
			ReadStepArg{Name: "from", Value: ReadStepRef{Kind: ReadRefLiteral, Lit: &ResultCallLiteral{Kind: ResultCallLiteralKindList, ListItems: items}}})}, c.readRefDigest)
		require.NoError(t, err)
		raw, err := encodeReadPlan(plan)
		require.NoError(t, err)
		_, err = c.decodeReadPlan(persistdb.MirrorReadPlan{Digest: plan.Digest.String(), PlanJSON: raw})
		if tc.ok {
			require.NoError(t, err, tc.name)
		} else {
			require.ErrorContains(t, err, "more than", tc.name)
		}
	}
}

// What a save writes of the read index follows the index: a term whose class
// a union joined is written with the class it names now, a base's use of a
// plan with its last use, and a term that left, with the plan and the use
// that nothing else holds, is deleted. Each save is checked against a full
// save and for the changes it found that nobody noted (TestMain).
func TestASaveOfTheReadIndexFollowsTheIndex(t *testing.T) {
	t.Parallel()
	h := newReadPersistTest(t)
	plan := h.plan(readFileStep(ReadStepRef{Kind: ReadRefSlot}, "a.md"))
	one, two := h.target("one", 1), h.target("two", 2)
	first := h.index("fn", plan, nil, []string{"a1"}, one, 10)
	h.index("fn", plan, nil, []string{"a2"}, two, 20)
	h.save()
	rows := h.rows()
	require.Len(t, rows["read_terms"], 2)
	require.Len(t, rows["read_term_inputs"], 2)
	require.Len(t, rows["read_plan_slots"], 1)
	require.Len(t, rows["read_plans"], 1)

	// a union of the classes of their answers
	h.c.egraphMu.Lock()
	h.c.joinForTest(h.classesLocked([]string{"a1"})[0], h.classesLocked([]string{"a2"})[0])
	h.unpinLocked()
	h.c.egraphMu.Unlock()
	h.save()
	var classes int
	require.NoError(t, h.c.sqlDB.QueryRow(`SELECT COUNT(DISTINCT input_eq_class_id) FROM read_term_inputs`).Scan(&classes))
	require.Equal(t, 1, classes, "both terms name the one class")
	require.Len(t, h.find("fn", plan, nil, []string{"a1"}), 2)

	// a use of the plan, which writers don't note, as an entry's last use
	h.c.egraphMu.RLock()
	first.slot.touch(999)
	h.c.egraphMu.RUnlock()
	h.save()
	var lastUsed int64
	require.NoError(t, h.c.sqlDB.QueryRow(`SELECT last_used_at_unix_nano FROM read_plan_slots`).Scan(&lastUsed))
	require.EqualValues(t, 999, lastUsed)

	// a term goes with its target; the plan goes with the last
	h.c.egraphMu.Lock()
	h.c.removeReadTermsOfResultLocked(one.id)
	h.c.egraphMu.Unlock()
	h.save()
	rows = h.rows()
	require.Len(t, rows["read_terms"], 1)
	require.Len(t, rows["read_plans"], 1)
	h.c.egraphMu.Lock()
	h.c.removeReadTermsOfResultLocked(two.id)
	h.c.egraphMu.Unlock()
	h.save()
	for table, rows := range h.rows() {
		require.Empty(t, rows, table)
	}
}
