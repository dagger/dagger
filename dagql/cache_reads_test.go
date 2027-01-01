package dagql

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/dagger/dagger/dagql/egraph"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// readIndexTest is a cache whose e-graph the test writes to directly, for the
// tests of the read index, which hold the cache's lock for the whole test.
// Classes are named by the digest of a name, and the test takes each one when
// it needs it: a class nothing uses is freed by the next check, as the next
// collection would free it.
type readIndexTest struct {
	t   *testing.T
	ctx context.Context
	c   *Cache
	// pins keep the classes there that the test names, until its next check.
	pins []egraph.PinID
	// evicted is how many plans the bound evicted for the record the last
	// index indexed.
	evicted int
}

func newReadIndexTest(t *testing.T) *readIndexTest {
	t.Helper()
	ctx, c := bareTestCache(t)
	c.egraphMu.Lock()
	t.Cleanup(c.egraphMu.Unlock)
	c.initEgraphLocked()
	return &readIndexTest{t: t, ctx: ctx, c: c}
}

func (h *readIndexTest) class(name string) eqClassID {
	dig := digest.FromString(name).String()
	h.pins = append(h.pins, h.c.pinDigestsLocked(h.ctx, []string{dig}))
	return h.c.classOfDigestLocked(dig)
}

func (h *readIndexTest) classes(names ...string) []eqClassID {
	var ids []eqClassID
	for _, name := range names {
		ids = append(ids, h.class(name))
	}
	return ids
}

// entry is a result the cache holds, whose value is in the class of the name.
func (h *readIndexTest) entry(output string) *sharedResult {
	res := &sharedResult{id: h.c.takeResultIDs(1)}
	h.c.putResultLocked(res)
	h.c.enterForTest(res.id, h.class(output))
	return res
}

// plan reads each of the fields of its receiver, one step each, and depends
// on every answer.
func (h *readIndexTest) plan(fields ...string) *ReadPlan {
	h.t.Helper()
	var steps []ReadStep
	for _, field := range fields {
		steps = append(steps, ReadStep{
			Kind:     ReadStepCall,
			Receiver: ReadStepRef{Kind: ReadRefSlot},
			Field:    field,
			Args: []ReadStepArg{{Name: "path", Value: ReadStepRef{
				Kind: ReadRefLiteral,
				Lit:  &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: field + ".txt"},
			}}},
			Frontier: true,
		})
	}
	plan, err := NewReadPlan(steps, nil)
	require.NoError(h.t, err)
	return plan
}

func (h *readIndexTest) index(base string, plan *ReadPlan, nonRev, answers []string, target *sharedResult, now int64) *ReadTerm {
	h.t.Helper()
	term, evicted, err := h.c.indexReadRecordLocked(ReadRecord{
		BaseSelfDigest:   digest.FromString(base),
		Plan:             plan,
		NonRevInputEqIDs: h.classes(nonRev...),
		AnswerEqIDs:      h.classes(answers...),
	}, target, now)
	require.NoError(h.t, err)
	h.evicted = evicted
	return term
}

// plans are the plans the base keeps for the inputs, the one used last first.
func (h *readIndexTest) plans(base string, nonRev ...string) []*readPlanSlot {
	return h.c.readPlansLocked(digest.FromString(base), h.classes(nonRev...))
}

// find returns the numbers of the results the terms with these answers
// return.
func (h *readIndexTest) find(base string, plan *ReadPlan, nonRev []string, answers ...string) []sharedResultID {
	var targets []sharedResultID
	for _, term := range h.c.readTermsLocked(digest.FromString(base), plan.Digest, h.classes(nonRev...), h.classes(answers...)) {
		targets = append(targets, term.targetID)
	}
	return targets
}

// check has the classes go that only the test uses, and checks the index and
// the e-graph.
func (h *readIndexTest) check() {
	h.t.Helper()
	h.c.unpinLocked(h.pins...)
	h.pins = nil
	require.NoError(h.t, h.c.verifyGraphLocked())
}

func (h *readIndexTest) hasClass(name string) bool {
	return h.c.classOfDigestLocked(digest.FromString(name).String()) != 0
}

// A plan's digest is of what it reads, and of nothing it returned or any
// number that is only the cache's own: two plans that read the same are one,
// and one that differs in any step, argument or place a value is taken from
// is another. A step may take only what comes before it, and a plan has a
// bound.
func TestReadPlanDigestIsOfItsSteps(t *testing.T) {
	t.Parallel()
	literal := func(s string) ReadStepRef {
		return ReadStepRef{Kind: ReadRefLiteral, Lit: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: s}}
	}
	step := func(edit func(*ReadStep)) ReadStep {
		s := ReadStep{
			Kind:     ReadStepCall,
			Receiver: ReadStepRef{Kind: ReadRefSlot, Index: 1},
			Field:    "file",
			View:     "v1",
			Nth:      2,
			Args:     []ReadStepArg{{Name: "path", Value: literal("a.txt")}},
			Frontier: true,
		}
		if edit != nil {
			edit(&s)
		}
		return s
	}
	refDigest := func(ref *ResultCallRef) (digest.Digest, error) {
		return digest.FromString(fmt.Sprint("recipe-", ref.ResultID/10)), nil
	}
	digestOf := func(steps ...ReadStep) digest.Digest {
		t.Helper()
		plan, err := NewReadPlan(steps, refDigest)
		require.NoError(t, err)
		return plan.Digest
	}

	base := digestOf(step(nil))
	require.Equal(t, base, digestOf(step(nil)), "the same steps are the same plan")
	require.Equal(t, digestOf(), digestOf(), "a function that reads nothing has a plan of its own")
	require.NotEqual(t, base, digestOf())

	for _, tc := range []struct {
		name string
		edit func(*ReadStep)
	}{
		{"field", func(s *ReadStep) { s.Field = "directory" }},
		{"view", func(s *ReadStep) { s.View = "v2" }},
		{"nth", func(s *ReadStep) { s.Nth = 3 }},
		{"frontier", func(s *ReadStep) { s.Frontier = false }},
		{"receiver's input", func(s *ReadStep) { s.Receiver.Index = 2 }},
		{"receiver's kind", func(s *ReadStep) { s.Receiver = literal("x") }},
		{"receiver is the root", func(s *ReadStep) { s.Receiver = ReadStepRef{Kind: ReadRefRoot} }},
		{"argument's name", func(s *ReadStep) { s.Args[0].Name = "dir" }},
		{"argument's value", func(s *ReadStep) { s.Args[0].Value = literal("b.txt") }},
		{"argument's kind", func(s *ReadStep) { s.Args[0].Value = ReadStepRef{Kind: ReadRefSlot} }},
		{"another argument", func(s *ReadStep) { s.Args = append(s.Args, ReadStepArg{Name: "more", Value: literal("a.txt")}) }},
		{"a removed argument", func(s *ReadStep) { s.Args = nil }},
	} {
		require.NotEqual(t, base, digestOf(step(tc.edit)), tc.name)
	}
	require.NotEqual(t, digestOf(step(nil), step(func(s *ReadStep) { s.Field = "x" })), digestOf(step(func(s *ReadStep) { s.Field = "x" }), step(nil)), "the order is part of the plan")

	// A literal that refers to a result is of the digest of what it refers to,
	// not of the number the cache gave it.
	refTo := func(id uint64) ReadStep {
		return step(func(s *ReadStep) {
			s.Args[0].Value = ReadStepRef{Kind: ReadRefLiteral, Lit: &ResultCallLiteral{Kind: ResultCallLiteralKindResultRef, ResultRef: &ResultCallRef{ResultID: id}}}
		})
	}
	require.Equal(t, digestOf(refTo(11)), digestOf(refTo(12)), "two numbers for one recipe")
	require.NotEqual(t, digestOf(refTo(11)), digestOf(refTo(21)), "two recipes")

	plan, err := NewReadPlan([]ReadStep{step(nil), step(func(s *ReadStep) { s.Frontier = false }), step(nil)}, refDigest)
	require.NoError(t, err)
	require.Equal(t, 2, plan.frontier)
	require.Positive(t, plan.bytes)

	// A plan does not change once made: the caller's arguments are not its own.
	args := []ReadStepArg{{Name: "path", Value: literal("a.txt")}}
	fixed, err := NewReadPlan([]ReadStep{step(func(s *ReadStep) { s.Args = args })}, refDigest)
	require.NoError(t, err)
	args[0].Name = "changed"
	require.Equal(t, "path", fixed.Steps[0].Args[0].Name)
	require.Equal(t, base, fixed.Digest)

	// A step takes the results of the steps before it, and of those that are made at once
	// none takes another's.
	of := func(index uint16, withPrevious bool) ReadStep {
		return step(func(s *ReadStep) {
			s.Receiver, s.WithPrevious = ReadStepRef{Kind: ReadRefStep, Index: index}, withPrevious
		})
	}
	_, err = NewReadPlan([]ReadStep{of(0, false)}, refDigest)
	require.ErrorContains(t, err, "not before it")
	_, err = NewReadPlan([]ReadStep{step(nil), of(0, false), of(0, true), of(0, true)}, refDigest)
	require.NoError(t, err)
	for _, index := range []uint16{1, 2, 3} {
		_, err = NewReadPlan([]ReadStep{step(nil), of(0, false), of(0, true), of(index, true)}, refDigest)
		require.ErrorContains(t, err, "not before it", index)
	}
	require.NotEqual(t, digestOf(step(nil), of(0, false), of(0, false)), digestOf(step(nil), of(0, false), of(0, true)), "which steps are made at once is part of the plan")
	_, err = NewReadPlan([]ReadStep{step(func(s *ReadStep) { s.WithPrevious = true })}, refDigest)
	require.ErrorContains(t, err, "no step before it")
	_, err = NewReadPlan([]ReadStep{step(func(s *ReadStep) { s.Args[0].Value = ReadStepRef{Kind: ReadRefLiteral} })}, refDigest)
	require.ErrorContains(t, err, "no value")
	_, err = NewReadPlan([]ReadStep{step(func(s *ReadStep) { s.Kind = 0 })}, refDigest)
	require.ErrorContains(t, err, "unknown kind")
	_, err = NewReadPlan([]ReadStep{step(func(s *ReadStep) { s.Receiver.Kind = 0 })}, refDigest)
	require.ErrorContains(t, err, "unknown reference kind")

	steps := slices.Repeat([]ReadStep{step(nil)}, maxStepsPerPlan)
	_, err = NewReadPlan(steps, refDigest)
	require.NoError(t, err)
	_, err = NewReadPlan(append(steps, step(nil)), refDigest)
	require.ErrorIs(t, err, ErrReadPlanTooLarge)
}

// A step that reads the workspace lock takes and names nothing: the lock is
// its answer. A plan has one at most, and the plan's digest tells a plan that
// has it from one that does not, wherever it stands in the plan.
func TestAPlanThatReadsTheWorkspaceLockHasOneStepForIt(t *testing.T) {
	t.Parallel()
	read := ReadStep{
		Kind:     ReadStepCall,
		Receiver: ReadStepRef{Kind: ReadRefSlot},
		Field:    "file",
		Frontier: true,
	}
	lock := func(edit func(*ReadStep)) ReadStep {
		s := ReadStep{Kind: ReadStepWorkspaceLock, Frontier: true}
		if edit != nil {
			edit(&s)
		}
		return s
	}
	plan := func(steps ...ReadStep) *ReadPlan {
		t.Helper()
		p, err := NewReadPlan(steps, nil)
		require.NoError(t, err)
		return p
	}

	withLock := plan(read, lock(nil))
	require.True(t, withLock.lock)
	require.Equal(t, 2, withLock.frontier, "its answer is one the plan compares")
	require.False(t, plan(read).lock)
	require.Equal(t, plan(read, lock(nil)).Digest, withLock.Digest)
	require.NotEqual(t, plan(read).Digest, withLock.Digest)
	require.NotEqual(t, plan(lock(nil)).Digest, plan().Digest)
	require.NotEqual(t, plan(read, lock(nil)).Digest, plan(lock(nil), read).Digest, "the order is part of the plan")
	require.Greater(t, withLock.bytes, plan(read).bytes, "the step is in the plan's size")

	lookup := func(name string) ReadStep { return lock(func(s *ReadStep) { s.Field = name }) }
	lookups := plan(read, lookup("image a"), lookup("image b"))
	require.False(t, lookups.lock, "it reads the lock for these two only")
	require.Equal(t, 3, lookups.frontier)
	require.NotEqual(t, plan(lock(nil)).Digest, plan(lookup("image a")).Digest)
	require.NotEqual(t, plan(lookup("image b")).Digest, plan(lookup("image a")).Digest)
	require.Greater(t, plan(lookup("image a")).bytes, plan(lookup("a")).bytes, "the name is in the plan's size")

	for _, tc := range []struct {
		name  string
		steps []ReadStep
		err   string
	}{
		{"twice", []ReadStep{lock(nil), lock(nil)}, "twice"},
		{"for one lookup twice", []ReadStep{lookup("a"), lookup("a")}, "twice"},
		{"not a frontier step", []ReadStep{lock(func(s *ReadStep) { s.Frontier = false })}, "frontier step"},
		{"with an argument", []ReadStep{lock(func(s *ReadStep) { s.Args = []ReadStepArg{{Name: "a", Value: ReadStepRef{Kind: ReadRefRoot}}} })}, "frontier step"},
		{"with a receiver", []ReadStep{lock(func(s *ReadStep) { s.Receiver = ReadStepRef{Kind: ReadRefRoot} })}, "frontier step"},
	} {
		_, err := NewReadPlan(tc.steps, nil)
		require.ErrorContains(t, err, tc.err, tc.name)
	}
}

// A function that reads one file at a hundred commits has one plan and a
// hundred terms: the base keeps the plan once, and each call is found by what
// its reads returned.
func TestOnePlanServesEveryCallOfAFunction(t *testing.T) {
	t.Parallel()
	h := newReadIndexTest(t)
	plan := h.plan("commit")
	targets := make([]*sharedResult, 100)
	for i := range targets {
		targets[i] = h.entry(fmt.Sprint("result-", i))
		h.index("fn", plan, []string{"the-argument"}, []string{fmt.Sprint("commit-", i)}, targets[i], int64(i+1))
	}
	require.Len(t, h.c.reads.plansByBucket, 1, "the 100 calls share one plan")
	require.Len(t, h.plans("fn", "the-argument"), 1)
	require.Empty(t, h.plans("fn", "another-argument"), "and it is not the plan of other inputs")
	require.Len(t, h.c.reads.terms, 100)
	for i, target := range targets {
		require.Equal(t, []sharedResultID{target.id}, h.find("fn", plan, []string{"the-argument"}, fmt.Sprint("commit-", i)))
	}
	require.Empty(t, h.find("fn", plan, []string{"the-argument"}, "commit-100"), "a commit that was not read has no call")
	require.Empty(t, h.find("fn", plan, []string{"another-argument"}, "commit-1"), "nor do the same answers under other inputs")
	require.Empty(t, h.find("another-fn", plan, []string{"the-argument"}, "commit-1"), "nor under another base")
	require.Empty(t, h.find("fn", h.plan("other"), []string{"the-argument"}, "commit-1"), "nor under another plan")

	// A call that returned the same answers, at another time, is another term
	// for the same key, and both are found.
	again := h.entry("result-again")
	h.index("fn", plan, []string{"the-argument"}, []string{"commit-7"}, again, 200)
	require.Equal(t, []sharedResultID{targets[7].id, again.id}, h.find("fn", plan, []string{"the-argument"}, "commit-7"))
	h.check()
}

// A base keeps the eight plans used last for one set of inputs: a ninth drops
// the one used longest ago with its terms, and a plan used again is not the one
// dropped.
func TestABaseKeepsTheEightPlansUsedLast(t *testing.T) {
	t.Parallel()
	h := newReadIndexTest(t)
	base := digest.FromString("fn")
	plans := make([]*ReadPlan, 12)
	for i := range plans {
		plans[i] = h.plan(fmt.Sprint("field-", i))
	}
	add := func(i int, now int64) {
		target := h.entry(fmt.Sprint("result-", i, "-", now))
		h.index("fn", plans[i], nil, []string{fmt.Sprint("answer-", i)}, target, now)
	}
	for i := range 8 {
		add(i, int64(i+1))
	}
	require.Len(t, h.c.readPlansLocked(base, nil), 8)

	// Plan 0 is used again, so the ninth plan drops plan 1.
	add(0, 20)
	require.Zero(t, h.evicted, "a plan used again displaces none")
	add(8, 21)
	require.Equal(t, 1, h.evicted, "the ninth displaced plan 1")
	var held []digest.Digest
	for _, slot := range h.c.readPlansLocked(base, nil) {
		held = append(held, slot.plan.Digest)
	}
	require.Equal(t, []digest.Digest{plans[8].Digest, plans[0].Digest, plans[7].Digest, plans[6].Digest, plans[5].Digest, plans[4].Digest, plans[3].Digest, plans[2].Digest}, held,
		"the plans, the one used last first")
	require.Empty(t, h.find("fn", plans[1], nil, "answer-1"), "the dropped plan's term went with it")
	require.Equal(t, 9, len(h.c.reads.terms), "eight plans, and the second term of plan 0")
	for i := 9; i < 12; i++ {
		add(i, int64(30+i))
	}
	require.Len(t, h.c.readPlansLocked(base, nil), 8)
	require.Len(t, h.c.reads.plansByBucket[readPlansKey(base, nil)], 8)

	h.check()
	require.False(t, h.hasClass("answer-1"), "the class only the dropped plan's term used is freed")
	require.True(t, h.hasClass("answer-11"))

	// Another base keeps plans of its own, whatever the first holds.
	other := h.entry("other-result")
	h.index("other", plans[1], nil, []string{"answer-1"}, other, 1)
	require.Len(t, h.c.readPlansLocked(digest.FromString("other"), nil), 1)
	require.Len(t, h.c.readPlansLocked(base, nil), 8)

	// A plan the bound would drop at once, because it was used before the
	// rest, is not indexed.
	old := h.entry("old-result")
	term, evicted, err := h.c.indexReadRecordLocked(ReadRecord{BaseSelfDigest: base, Plan: plans[1], AnswerEqIDs: h.classes("answer-1")}, old, 0)
	require.NoError(t, err)
	require.Nil(t, term)
	require.Equal(t, 1, evicted, "it is the plan the bound evicted")
	require.Empty(t, h.find("fn", plans[1], nil, "answer-1"))
	h.check()
}

// The bound is on the plans a call's lookup tries, which are those of its own
// inputs: a function called on a hundred workspaces keeps the plan each of them
// read by, and none of them displaces another's. A ninth set of inputs, each
// with a plan of its own, evicts nothing.
func TestAFunctionKeepsItsPlansForEachSetOfInputs(t *testing.T) {
	t.Parallel()
	h := newReadIndexTest(t)
	targets := make([]*sharedResult, 9)
	for i := range targets {
		targets[i] = h.entry(fmt.Sprint("result-", i))
		h.index("fn", h.plan(fmt.Sprint("field-", i)), []string{fmt.Sprint("input-", i)}, []string{fmt.Sprint("answer-", i)}, targets[i], int64(i+1))
		require.Zero(t, h.evicted, "set of inputs %d", i)
	}
	require.Len(t, h.c.reads.plansByBucket, 9)
	for i, target := range targets {
		slots := h.plans("fn", fmt.Sprint("input-", i))
		require.Len(t, slots, 1, "the inputs of call %d are tried against their own plan", i)
		require.Equal(t, []sharedResultID{target.id}, h.find("fn", slots[0].plan, []string{fmt.Sprint("input-", i)}, fmt.Sprint("answer-", i)))
	}
	require.Empty(t, h.plans("fn", "input-9"), "inputs that were never read have no plans")
	require.Empty(t, h.plans("another-fn", "input-0"))
	require.Empty(t, h.plans("fn", "input-0", "input-1"), "nor have the same classes in other places")
	h.check()
}

// A plan that many sets of inputs read by is one plan: the index holds it once,
// whatever number of slots read by it, and counts its bytes once.
func TestAPlanManySetsOfInputsReadByIsHeldOnce(t *testing.T) {
	t.Parallel()
	h := newReadIndexTest(t)
	targets := make([]*sharedResult, 9)
	for i := range targets {
		targets[i] = h.entry(fmt.Sprint("result-", i))
		// each record is made with a plan of its own, which has the digest the
		// others have
		h.index("fn", h.plan("commit"), []string{fmt.Sprint("input-", i)}, []string{fmt.Sprint("answer-", i)}, targets[i], int64(i+1))
	}
	plan := h.plan("commit")
	held := h.c.reads.plans[plan.Digest]
	require.NotNil(t, held)
	require.Equal(t, 9, held.refs)
	require.Len(t, h.c.reads.plans, 1)
	for i := range targets {
		require.Same(t, held.plan, h.plans("fn", fmt.Sprint("input-", i))[0].plan, "every slot reads by the plan the index holds")
	}
	terms := int64(0)
	for _, term := range h.c.reads.terms {
		terms += readTermBytes(term)
	}
	slot := h.plans("fn", "input-0")[0]
	require.Equal(t, plan.bytes+9*readSlotBytes(slot)+terms, h.c.reads.bytes, "the plan is counted once, and each slot and term with it")
	h.check()

	for i, target := range targets {
		h.c.removeReadTermsOfResultLocked(target.id)
		if i < len(targets)-1 {
			require.Equal(t, len(targets)-1-i, h.c.reads.plans[plan.Digest].refs)
			require.Positive(t, h.c.reads.bytes)
		}
		h.check()
	}
	require.Empty(t, h.c.reads.plans)
	require.Empty(t, h.c.reads.plansByBucket)
	require.Zero(t, h.c.reads.bytes)
}

// Two sets of inputs that a union of classes makes one are one set: the plans a
// base kept for each are kept for the one set. A plan that both had is one slot
// with the terms of both and the use of the later, and the rest are held under
// the bound as plans indexed for the set, so the plans used longest ago leave
// with their terms. It is so whichever class the union keeps.
func TestSetsOfInputsThatAUnionJoinsKeepTheirPlansTogether(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"in-1 into in-2", "in-2 into in-1"} {
		merge := func(h *readIndexTest) {
			from, into := h.class("in-1"), h.class("in-2")
			if order == "in-2 into in-1" {
				from, into = into, from
			}
			h.c.joinForTest(into, from)
		}

		t.Run("the same plan, "+order, func(t *testing.T) {
			t.Parallel()
			h := newReadIndexTest(t)
			plan := h.plan("commit")
			one, two := h.entry("result-1"), h.entry("result-2")
			h.index("fn", plan, []string{"x", "in-1"}, []string{"a1"}, one, 10)
			h.index("fn", plan, []string{"x", "in-2"}, []string{"a2"}, two, 20)
			require.Len(t, h.c.reads.plansByBucket, 2)
			require.Equal(t, 2, h.c.reads.plans[plan.Digest].refs)
			before := h.c.reads.bytes

			merge(h)
			require.Len(t, h.c.reads.plansByBucket, 1, "one set of inputs")
			require.Equal(t, 1, h.c.reads.plans[plan.Digest].refs)
			require.Less(t, h.c.reads.bytes, before, "a slot's bytes are gone with the slot")
			slots := h.plans("fn", "x", "in-1")
			require.Len(t, slots, 1)
			require.Equal(t, slots, h.plans("fn", "x", "in-2"), "found by either class")
			require.EqualValues(t, 20, slots[0].lastUsedAtUnixNano.Load(), "the use of the later of the two")
			require.Equal(t, 2, h.c.reads.termsBySlot.Size(slots[0]), "with the terms of both")
			require.Equal(t, []sharedResultID{one.id}, h.find("fn", plan, []string{"x", "in-2"}, "a1"))
			require.Equal(t, []sharedResultID{two.id}, h.find("fn", plan, []string{"x", "in-1"}, "a2"))
			h.check()

			h.c.removeReadTermsOfResultLocked(one.id)
			h.c.removeReadTermsOfResultLocked(two.id)
			require.Empty(t, h.c.reads.plans)
			require.Zero(t, h.c.reads.bytes)
			h.check()
		})

		t.Run("other plans, "+order, func(t *testing.T) {
			t.Parallel()
			h := newReadIndexTest(t)
			plans := map[string][]*ReadPlan{}
			targets := map[string][]*sharedResult{}
			for _, input := range []string{"in-1", "in-2"} {
				for i := range 5 {
					field := fmt.Sprint(input, "-field-", i)
					plans[input] = append(plans[input], h.plan(field))
					targets[input] = append(targets[input], h.entry(fmt.Sprint(input, "-result-", i)))
					// the first set's plans are used at 1 to 5, the second's at 6 to 10
					now := int64(i + 1)
					if input == "in-2" {
						now += 5
					}
					h.index("fn", plans[input][i], []string{input}, []string{fmt.Sprint(input, "-answer-", i)}, targets[input][i], now)
					require.Zero(t, h.evicted)
				}
			}
			require.Len(t, h.c.reads.plansByBucket, 2)

			merge(h)
			require.Len(t, h.c.reads.plansByBucket, 1)
			slots := h.plans("fn", "in-1")
			require.Len(t, slots, maxReadPlansPerInputs, "the eight used last of the ten")
			var digests []digest.Digest
			for _, slot := range slots {
				digests = append(digests, slot.plan.Digest)
			}
			var want []digest.Digest
			for i := 4; i >= 0; i-- {
				want = append(want, plans["in-2"][i].Digest)
			}
			for i := 4; i >= 2; i-- {
				want = append(want, plans["in-1"][i].Digest)
			}
			require.Equal(t, want, digests, "the plans, the one used last first")
			require.Len(t, h.c.reads.terms, 8, "the evicted plans went with their terms")
			for i := range 2 {
				require.Empty(t, h.find("fn", plans["in-1"][i], []string{"in-2"}, fmt.Sprint("in-1-answer-", i)))
				require.Zero(t, h.c.reads.termsByResult.Size(targets["in-1"][i].id))
			}
			h.check()
			require.False(t, h.hasClass("in-1-answer-0"), "the class only an evicted plan's term used is freed")
			require.True(t, h.hasClass("in-1-answer-2"))
		})
	}
}

// A plan stays while any result is the target of a term that reads by it, and
// goes with the last. No result stands for the plan: the first result to
// carry it is not the one the plan depends on.
func TestAPlanLeavesWithItsLastTerm(t *testing.T) {
	t.Parallel()
	h := newReadIndexTest(t)
	base := digest.FromString("fn")
	plan := h.plan("commit")
	first, second := h.entry("first"), h.entry("second")
	h.index("fn", plan, nil, []string{"answer-1"}, first, 1)
	h.index("fn", plan, nil, []string{"answer-2"}, second, 2)
	require.Positive(t, h.c.reads.bytes)

	h.c.removeReadTermsOfResultLocked(first.id)
	require.Len(t, h.c.readPlansLocked(base, nil), 1, "the plan the first result carried is still held")
	require.Empty(t, h.find("fn", plan, nil, "answer-1"))
	require.Equal(t, []sharedResultID{second.id}, h.find("fn", plan, nil, "answer-2"), "and the second result's call is still found by it")
	h.check()

	h.c.removeReadTermsOfResultLocked(second.id)
	require.Empty(t, h.c.readPlansLocked(base, nil))
	require.Empty(t, h.c.reads.plansByBucket)
	require.Empty(t, h.c.reads.terms)
	require.Zero(t, h.c.reads.bytes)
	h.check()
	require.False(t, h.hasClass("answer-1"))
	require.False(t, h.hasClass("answer-2"))

	// Taking away a result that has no term is nothing.
	h.c.removeReadTermsOfResultLocked(first.id)
	h.check()
}

// A union of classes re-keys the terms that name them and unions nothing:
// two calls whose answers were different classes, now one, are found by
// either, and are two calls still, whose results are not one class.
func TestReadTermsFollowTheirClassesThroughUnions(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"a1 into a2", "a2 into a1"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			h := newReadIndexTest(t)
			plan := h.plan("file", "directory")
			one, two := h.entry("result-1"), h.entry("result-2")
			h.index("fn", plan, []string{"arg-1"}, []string{"a1", "b"}, one, 1)
			h.index("fn", plan, []string{"arg-1"}, []string{"a2", "b"}, two, 2)
			require.Equal(t, []sharedResultID{one.id}, h.find("fn", plan, []string{"arg-1"}, "a1", "b"))
			require.Equal(t, []sharedResultID{two.id}, h.find("fn", plan, []string{"arg-1"}, "a2", "b"))
			require.Equal(t, []sharedResultID{one.id}, h.find("fn", plan, []string{"arg-1"}, "a1"), "a prefix of the answers")
			terms := h.c.graph.Stats().Terms

			from, into := h.class("a1"), h.class("a2")
			if order == "a2 into a1" {
				from, into = into, from
			}
			h.c.joinForTest(into, from)

			both := []sharedResultID{one.id, two.id}
			require.Equal(t, both, h.find("fn", plan, []string{"arg-1"}, "a1", "b"), "found by either class of the union")
			require.Equal(t, both, h.find("fn", plan, []string{"arg-1"}, "a2", "b"))
			require.Equal(t, both, h.find("fn", plan, []string{"arg-1"}, "a2"))
			require.Equal(t, terms, h.c.graph.Stats().Terms, "the index made no term of the e-graph")
			require.NotEqual(t, h.class("result-1"), h.class("result-2"),
				"the results of two calls that read alike are not one class")
			h.check()

			// The class an input names is joined into another one, in either
			// position of the plan's answers and among the non-revision inputs.
			three := h.entry("result-3")
			h.index("fn", plan, []string{"arg-2"}, []string{"c", "d"}, three, 3)
			h.c.joinForTest(h.class("d"), h.class("c"))
			h.c.joinForTest(h.class("arg-3"), h.class("arg-2"))
			require.Equal(t, []sharedResultID{three.id}, h.find("fn", plan, []string{"arg-3"}, "d", "c"), "an input that names one class twice")
			require.Equal(t, []sharedResultID{three.id}, h.find("fn", plan, []string{"arg-2"}, "c", "c"))
			require.Empty(t, h.find("fn", plan, []string{"arg-1"}, "d", "c"), "under the inputs it was made with, and no others")
			h.check()

			// What was re-keyed leaves as it was kept.
			h.c.removeReadTermsOfResultLocked(three.id)
			h.c.removeReadTermsOfResultLocked(one.id)
			require.Equal(t, []sharedResultID{two.id}, h.find("fn", plan, []string{"arg-1"}, "a1", "b"))
			h.c.removeReadTermsOfResultLocked(two.id)
			require.Empty(t, h.c.reads.terms)
			require.Zero(t, h.c.reads.bytes)
			h.check()
		})
	}
}

// A term leaves when the result it returned does, in the collection that
// removes the result, with the classes it used, and the plan when it was the
// last to read by it.
func TestReadTermsLeaveWithTheirResult(t *testing.T) {
	t.Parallel()
	h := newReadIndexTest(t)
	base := digest.FromString("fn")
	plan := h.plan("commit")
	gone, kept, other := h.entry("gone"), h.entry("kept"), h.entry("other")
	h.index("fn", plan, nil, []string{"answer-gone"}, gone, 1)
	h.index("fn", plan, nil, []string{"answer-kept"}, kept, 2)
	h.index("fn", h.plan("other"), nil, []string{"answer-other"}, other, 3)
	h.check()

	_, err := h.c.collectUnownedResultsLocked(h.ctx, []*sharedResult{gone})
	require.NoError(t, err)
	require.Nil(t, h.c.resultsByID[gone.id])
	require.False(t, h.hasClass("answer-gone"), "the collection freed the class only the term used")
	require.True(t, h.hasClass("answer-kept"))
	require.Empty(t, h.find("fn", plan, nil, "answer-gone"))
	require.Equal(t, []sharedResultID{kept.id}, h.find("fn", plan, nil, "answer-kept"))
	require.Len(t, h.c.readPlansLocked(base, nil), 2, "both plans are still read by a term")
	h.check()

	_, err = h.c.collectUnownedResultsLocked(h.ctx, []*sharedResult{other})
	require.NoError(t, err)
	require.Len(t, h.c.readPlansLocked(base, nil), 1, "the plan the result was the last to read by is gone")
	h.check()

	// The last result: the cache is emptied, and the index with it.
	_, err = h.c.collectUnownedResultsLocked(h.ctx, []*sharedResult{kept})
	require.NoError(t, err)
	require.Empty(t, h.c.resultsByID)
	require.Equal(t, readIndex{}, h.c.reads)
}

// The index is in the estimate of what the cache holds, so that pruning sees
// the memory it takes, and each result's share of the graph includes it.
func TestReadIndexIsInTheMetadataEstimate(t *testing.T) {
	t.Parallel()
	h := newReadIndexTest(t)
	plan := h.plan("commit")
	target := h.entry("result")
	empty := h.c.cacheMetadataEstimateLocked(0)
	require.Zero(t, empty.ReadIndexBytes)

	h.index("fn", plan, []string{"arg"}, []string{"answer"}, target, 1)
	full := h.c.cacheMetadataEstimateLocked(0)
	require.Equal(t, h.c.reads.bytes, full.ReadIndexBytes)
	require.Positive(t, full.ReadIndexBytes)
	require.GreaterOrEqual(t, full.EstimatedBytes-empty.EstimatedBytes, full.ReadIndexBytes)

	h.c.removeReadTermsOfResultLocked(target.id)
	require.Zero(t, h.c.cacheMetadataEstimateLocked(0).ReadIndexBytes)

	require.Greater(t,
		metadataDirectResultBytes(CacheMetadataEstimate{ResultCount: 10, ReadIndexBytes: 10_000}),
		metadataDirectResultBytes(CacheMetadataEstimate{ResultCount: 10}),
		"a result's share of the graph has the index in it")
}

// A record is indexed only when it is whole: it has a base, a plan, an answer
// for each of the plan's frontier steps, classes, and a target the cache holds.
func TestReadRecordsAreChecked(t *testing.T) {
	t.Parallel()
	h := newReadIndexTest(t)
	plan := h.plan("commit")
	target := h.entry("result")
	base := digest.FromString("fn")
	answer := h.classes("answer")
	whole := ReadRecord{BaseSelfDigest: base, Plan: plan, AnswerEqIDs: answer}

	index := func(rec ReadRecord, target *sharedResult) error {
		term, _, err := h.c.indexReadRecordLocked(rec, target, 1)
		require.Nil(t, term)
		return err
	}
	rec := whole
	rec.BaseSelfDigest = ""
	require.ErrorContains(t, index(rec, target), "no base")
	rec = whole
	rec.Plan = nil
	require.ErrorContains(t, index(rec, target), "no plan")
	rec = whole
	rec.AnswerEqIDs = nil
	require.ErrorContains(t, index(rec, target), "0 answers for a plan of 1")
	rec = whole
	rec.AnswerEqIDs = h.classes("answer", "another")
	require.ErrorContains(t, index(rec, target), "2 answers")
	rec = whole
	rec.AnswerEqIDs = []eqClassID{0}
	require.ErrorContains(t, index(rec, target), "not a class")
	rec = whole
	rec.NonRevInputEqIDs = []eqClassID{eqClassID(1 << 20)}
	require.ErrorContains(t, index(rec, target), "not a class")
	require.ErrorContains(t, index(whole, nil), "not in the cache")
	require.ErrorContains(t, index(whole, &sharedResult{id: h.c.takeResultIDs(1)}), "not in the cache")
	require.Empty(t, h.c.reads.terms)
	require.Empty(t, h.c.reads.plansByBucket, "nothing is held for a record that was not indexed")
	require.Zero(t, h.c.reads.bytes)

	// The same record again is the term it made, and no more.
	first, _, err := h.c.indexReadRecordLocked(whole, target, 1)
	require.NoError(t, err)
	again, _, err := h.c.indexReadRecordLocked(whole, target, 2)
	require.NoError(t, err)
	require.Same(t, first, again)
	require.Len(t, h.c.reads.terms, 1)
	require.EqualValues(t, 2, h.c.readPlansLocked(base, nil)[0].lastUsedAtUnixNano.Load(), "though it is a use of the plan")
	h.check()
}

// The lookups only read: readers holding the cache's lock for reading list a
// base's plans, look terms up, and note the use of the plan that answers,
// together. The base holds eight plans, so that listing them sorts them, as
// the uses noted around it change.
func TestReadIndexLookupsMayRunTogether(t *testing.T) {
	t.Parallel()
	ctx, c := bareTestCache(t)
	h := &readIndexTest{t: t, ctx: ctx, c: c}
	c.egraphMu.Lock()
	c.initEgraphLocked()
	plans := make([]*ReadPlan, maxReadPlansPerInputs)
	for p := range plans {
		plans[p] = h.plan(fmt.Sprint("field-", p))
		for i := range 20 {
			h.index("fn", plans[p], []string{"arg"}, []string{fmt.Sprint("answer-", i)}, h.entry(fmt.Sprint("result-", p, "-", i)), int64(p*100+i))
		}
	}
	// Two answers joined, so that a lookup follows a union.
	c.joinForTest(h.class("answer-1"), h.class("answer-2"))
	nonRev, answers := h.classes("arg"), h.classes("answer-2")
	require.Len(t, c.readPlansLocked(digest.FromString("fn"), nonRev), maxReadPlansPerInputs)
	c.egraphMu.Unlock()

	base := digest.FromString("fn")
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			plan := plans[g]
			for i := range 200 {
				c.egraphMu.RLock()
				listed := c.readPlansLocked(base, nonRev)
				found := c.readTermsLocked(base, plan.Digest, nonRev, answers)
				for _, slot := range listed {
					if slot.plan == plan && len(found) > 0 {
						slot.touch(int64(i))
					}
				}
				c.egraphMu.RUnlock()
				if len(listed) != maxReadPlansPerInputs {
					t.Errorf("listed %d plans, want %d", len(listed), maxReadPlansPerInputs)
					return
				}
				if len(found) != 2 {
					t.Errorf("found %d terms for the joined answer, want 2", len(found))
					return
				}
			}
		}()
	}
	wg.Wait()
}

// Two calls that read the same and returned one entry are one record, which stands as
// long as either does, only if a later call is given the entry in the same way.
func TestARecordIsRenewedByOneThatReturnsTheSame(t *testing.T) {
	t.Parallel()
	h := newReadIndexTest(t)
	target, plan := h.entry("result"), h.plan("commit")
	index := func(expiresAt int64, ret ReadReturn) {
		_, _, err := h.c.indexReadRecordLocked(ReadRecord{
			BaseSelfDigest: digest.FromString("fn"), Plan: plan, AnswerEqIDs: h.classes("answer"), Return: ret, ExpiresAtUnix: expiresAt,
		}, target, 1)
		require.NoError(t, err)
	}
	rebind := func(binding string) ReadReturn { return ReadReturn{Rebind: true, Binding: []byte(binding)} }
	index(100, ReadReturn{Reusable: true})
	index(200, rebind("a"))
	index(300, rebind("b"))
	index(150, ReadReturn{Reusable: true})
	index(250, rebind("a"))
	index(50, rebind("b"))
	got := map[string]int64{}
	for _, term := range h.c.reads.terms {
		as := "itself"
		if term.rebuild != nil {
			as = string(term.rebuild.Binding)
		}
		require.NotContains(t, got, as)
		got[as] = term.expiresAtUnix
	}
	require.Equal(t, map[string]int64{"itself": 150, "a": 250, "b": 300}, got)
	h.check()
}
