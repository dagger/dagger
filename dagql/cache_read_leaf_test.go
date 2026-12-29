package dagql

import (
	"slices"
	"testing"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// A step that reads files by a manifest digest and that no later step takes is
// answered by that digest when the cache holds no result of it, as it is for an
// engine that was sent what a function read and not what its reads returned:
// the class of the digest is what the record compares. The call is answered
// without running the read or the function, and a trace says so.
func TestALeafStepThatNamesItsFilesIsAnsweredByThemWhenNoResultHoldsThem(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})
	w.set(3, map[string]int{"a": 6})
	w.set(4, map[string]int{"a": 5, "noise": 2})
	w.set(5, map[string]int{"noise": 3})
	base := digest.FromString("fnLeaf")

	atA, _ := w.value(1, "fnLeaf", "t")
	require.Equal(t, 1005, atA)
	require.EqualValues(t, 1, w.manifests.Load())
	plan := w.onlyPlan(&readHook{base: base})
	require.Len(t, plan.Steps, 1)
	require.True(t, plan.isLeaf(0), "no later step takes the read")

	w.lose(1)
	w.evidence = NewCacheDecision()
	atB, resB := w.value(2, "fnLeaf", "t")
	require.Equal(t, atA, atB, "the function's record answers it")
	require.True(t, resB.HitCache())
	require.EqualValues(t, 1, w.fns.Load())
	require.EqualValues(t, 1, w.manifests.Load(), "the read did not run, and nothing held its result")
	require.Zero(t, w.replayed.Load())
	require.Equal(t, CacheOutcomeHit, w.evidence.Outcome)
	require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
	require.Equal(t, 1, w.evidence.ReadPlansChecked)
	require.Equal(t, 1, w.evidence.ReadStepsChecked)
	require.Equal(t, 1, w.evidence.ReadStepsByManifest, "the digest alone answered the step")
	_, terms := w.plans(base)
	require.Equal(t, []int{2}, terms, "the call that was answered is a term of the plan that answered it")

	// the call at a third commit is answered as well, by what the second indexed
	w.evidence = NewCacheDecision()
	atD, resD := w.value(4, "fnLeaf", "t")
	require.Equal(t, atA, atD)
	require.True(t, resD.HitCache())
	require.EqualValues(t, 1, w.fns.Load())
	require.Equal(t, 1, w.evidence.ReadStepsByManifest)

	// a file the cache holds no class of is no answer: the plan is dropped, and
	// the step that is no answer is not counted as one
	w.evidence = NewCacheDecision()
	atC, resC := w.value(3, "fnLeaf", "t")
	require.Equal(t, 2006, atC)
	require.False(t, resC.HitCache())
	require.EqualValues(t, 2, w.fns.Load())
	require.Equal(t, CacheOutcomeExecuted, w.evidence.Outcome)
	require.Equal(t, 1, w.evidence.ReadStepsChecked)
	require.Zero(t, w.evidence.ReadStepsByManifest)

	// a commit that has no such file gives the call no digest to be answered by
	w.evidence = NewCacheDecision()
	atE, resE := w.value(5, "fnLeaf", "t")
	require.Equal(t, 3-4, atE-3000, "the function ran and read no file")
	require.False(t, resE.HitCache())
	require.Zero(t, w.evidence.ReadStepsByManifest)
}

// A leaf answered by its digest has no result, so what the call reports of its
// record has the class as the cache holds it: the digests of a class no entry
// holds, the manifest digest among them.
func TestACallAnsweredByALeafReportsTheDigestOfItsClass(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})
	w.set(3, map[string]int{"a": 5, "noise": 2})
	manifest := digest.FromString("file a 5").String()

	w.evidence = NewCacheDecision()
	made, err := w.call(1, "fnLeafForeign", "t")
	require.NoError(t, err)
	require.Equal(t, CacheOutcomeExecuted, w.evidence.Outcome)
	plan := w.onlyPlan(&readHook{base: digest.FromString("fnLeafForeign")})
	require.Len(t, plan.Steps, 2)
	require.True(t, plan.isLeaf(0), "the read of the file is a leaf")

	w.lose(1)
	w.evidence = NewCacheDecision()
	served, err := w.call(2, "fnLeafForeign", "t")
	require.NoError(t, err)
	require.True(t, served.HitCache())
	require.Equal(t, CacheHitRouteReadRecord, w.evidence.HitRoute)
	require.Equal(t, resultID(made), resultID(served), "the entry the function returned at commit 1")
	require.Equal(t, 1, w.evidence.ReadStepsByManifest)
	require.NotEmpty(t, w.evidence.CallReads, "the call returned the entry of another call")
	reported, err := protocol.DecodeCallReads(w.evidence.CallReads)
	require.NoError(t, err)
	require.Len(t, reported.Answers, 2)
	require.True(t, slices.ContainsFunc(reported.Answers, func(class []string) bool { return slices.Contains(class, manifest) }),
		"the class of the leaf, which no entry holds, has its manifest digest")

	// the engine that is sent the record answers a call at the next commit by it
	w.evidence = NewCacheDecision()
	next, err := w.call(3, "fnLeafForeign", "t")
	require.NoError(t, err)
	require.True(t, next.HitCache())
	require.Equal(t, resultID(made), resultID(next))
	require.Equal(t, 1, w.evidence.ReadStepsByManifest)
}

// A step that a later step takes is no leaf, so no digest answers it: the later
// step needs its result.
func TestAStepALaterStepTakesIsNotAnsweredByItsFiles(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})
	base := digest.FromString("fnLeafTaken")

	first, _ := w.value(1, "fnLeafTaken", "t")
	require.Equal(t, 1*1000000+1000+10, first)
	plan := w.onlyPlan(&readHook{base: base})
	require.Len(t, plan.Steps, 3)
	require.Equal(t, ReadRefStep, plan.Steps[1].Receiver.Kind)
	require.Equal(t, []bool{false, false, true}, plan.leaf, "the value is made from the read")

	w.lose(1)
	w.evidence = NewCacheDecision()
	second, res := w.value(2, "fnLeafTaken", "t")
	require.False(t, res.HitCache(), "the step that derives the value has no result to take")
	require.Equal(t, 2*1000000+1000+10, second, "the function ran, and its call of the other function was answered: the value it takes is the same")
	require.EqualValues(t, 2, w.fns.Load())
	require.Equal(t, 1, w.evidence.ReadStepsChecked, "the plan was dropped at the read, before the step that takes it was made")
	require.Zero(t, w.evidence.ReadStepsByManifest)
}

// A leaf is accepted only as any step is: a step that read the commit from
// outside its inputs is no answer, even when a digest names its files.
func TestALeafStepThatReadsTheCommitFromOutsideItsInputsIsNotAnsweredByItsFiles(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})

	w.value(1, "fnLeaf", "t")
	w.lose(1)
	w.leafStamp.Store(true)
	w.evidence = NewCacheDecision()
	second, res := w.value(2, "fnLeaf", "t")
	require.False(t, res.HitCache())
	require.Equal(t, 2005, second, "the function ran")
	require.Zero(t, w.evidence.ReadStepsByManifest)
}

// A plan knows which steps are leaves: a call whose answer it compares and that
// no later step takes, as a receiver or in an argument.
func TestAPlanKnowsItsLeaves(t *testing.T) {
	t.Parallel()
	slot := ReadStepRef{Kind: ReadRefSlot}
	at := func(i uint16) ReadStepRef { return ReadStepRef{Kind: ReadRefStep, Index: i} }
	lit := ReadStepRef{Kind: ReadRefLiteral, Lit: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: "x"}}
	// step 0 is taken by none, 1 is taken in an argument of 4, 2 derives a handle
	// and has no answer, 3 reads through it, 5 reads the lock, and 6 derives a
	// handle that none takes
	steps := []ReadStep{
		{Kind: ReadStepCall, Receiver: slot, Field: "read", Frontier: true},
		{Kind: ReadStepCall, Receiver: slot, Field: "dir", Frontier: true},
		{Kind: ReadStepCall, Receiver: slot, Field: "sub"},
		{Kind: ReadStepCall, Receiver: at(2), Field: "read", Frontier: true},
		{Kind: ReadStepCall, Receiver: slot, Field: "other", Frontier: true, Args: []ReadStepArg{{Name: "dir", Value: at(1)}, {Name: "n", Value: lit}}},
		{Kind: ReadStepWorkspaceLock, Frontier: true},
		{Kind: ReadStepCall, Receiver: slot, Field: "derive"},
	}
	plan, err := NewReadPlan(steps, func(*ResultCallRef) (digest.Digest, error) { return "", nil })
	require.NoError(t, err)
	require.Equal(t, []bool{true, false, false, true, true, false, false}, plan.leaf)
	require.False(t, plan.isLeaf(-1))
	require.False(t, plan.isLeaf(len(steps)))
}

// A miss says a manifest digest only when the call carried one: the miss of a
// call whose field gave none, or an empty one, is the plain miss, which
// answers nothing.
func TestAMissSaysTheManifestDigestOnlyWhenTheCallHasOne(t *testing.T) {
	t.Parallel()
	manifest := digest.FromString("files")
	other := call.ExtraDigest{Label: call.ExtraDigestLabelContent, Digest: digest.FromString("content")}

	requestOf := func(extras ...call.ExtraDigest) *CallRequest {
		return &CallRequest{ResultCall: &ResultCall{ExtraDigests: extras}}
	}
	err := readVerifyMissFor(requestOf(other, call.ExtraDigest{Label: call.ExtraDigestLabelManifest, Digest: manifest}))
	require.ErrorIs(t, err, ErrReadVerifyMiss)
	var miss *readVerifyMiss
	require.ErrorAs(t, err, &miss)
	require.Equal(t, manifest, miss.manifest)

	for _, req := range []*CallRequest{
		requestOf(),
		requestOf(other),
		requestOf(call.ExtraDigest{Label: call.ExtraDigestLabelManifest}),
	} {
		err := readVerifyMissFor(req)
		require.Equal(t, ErrReadVerifyMiss, err)
	}
}

// An object with no content digest is named by its recipe digest as the answer
// of a read, which is a digest of the class its entry is in. So the record's
// answer is the class of the read's entry, with the manifest digest of the
// call that made it, and a step with no result is answered by the manifest
// digest. The object is an entry with no content digest whose receiver has one.
func TestAReadOfAnObjectWithNoContentDigestAnswersByTheClassOfItsEntry(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.leafNoContent.Store(true)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})
	base := digest.FromString("fnLeaf")
	nonRev := []string{digest.FromString("t").String()}
	manifest := digest.FromString("file a 5").String()

	atA, resA := w.value(1, "fnLeaf", "t")
	plan := w.onlyPlan(&readHook{base: base})
	leaf, err := w.commit(1).Select(w.ctx, w.srv, Selector{Field: "manifestedObj", Args: []NamedInput{{Name: "path", Value: NewString("a")}}})
	require.NoError(t, err)
	recipe, err := recipeDigestForCachedResult(w.c, resultID(leaf), map[sharedResultID]struct{}{})
	require.NoError(t, err)
	answered := w.findWith(base, plan, nonRev, recipe.String())
	require.Equal(t, []sharedResultID{resA.cacheSharedResult().id}, answered, "the class of the read's entry is the record's answer")
	require.Equal(t, answered, w.findWith(base, plan, nonRev, manifest), "and the manifest digest is of it")

	w.lose(1)
	w.evidence = NewCacheDecision()
	atB, resB := w.value(2, "fnLeaf", "t")
	require.Equal(t, atA, atB)
	require.True(t, resB.HitCache())
	require.EqualValues(t, 1, w.fns.Load())
	require.Equal(t, 1, w.evidence.ReadStepsByManifest)
}

// An object that is given a content digest after it was read is the same
// answer: its entry stays in its class, which the digest joins. A function that
// reads it again is not a function that read two things, and a call at another
// commit is answered.
func TestAReadOfAnObjectThatLaterGainsAContentDigestIsOneAnswer(t *testing.T) {
	t.Parallel()
	w := newServeWorld(t)
	w.leafNoContent.Store(true)
	w.set(1, map[string]int{"a": 5})
	w.set(2, map[string]int{"a": 5, "noise": 1})

	first, _ := w.value(1, "fnLeafTaught", "t")
	require.Equal(t, 1005, first)
	plan := w.onlyPlan(&readHook{base: digest.FromString("fnLeafTaught")})
	require.Len(t, plan.Steps, 1, "the function read once: the second read is the first again")

	w.lose(1)
	w.evidence = NewCacheDecision()
	second, res := w.value(2, "fnLeafTaught", "t")
	require.Equal(t, first, second)
	require.True(t, res.HitCache())
	require.EqualValues(t, 1, w.fns.Load())
	require.Equal(t, 1, w.evidence.ReadStepsByManifest)
}
