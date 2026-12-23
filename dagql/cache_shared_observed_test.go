package dagql

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"gotest.tools/v3/assert"
)

// A call is handed what its own claim takes. A call that joins the run of
// another session has its claim made by that run, when it publishes, so the
// run makes it for the joiner's work, and not for the work that started the
// run: the joiner's work is handed the result, and a joiner whose work collects
// nothing leaves no collector to be handed one.
//
// The call is not a run that records what it reads, so its result is among
// what the joiner's work was handed only by the claim, and an observed
// directory it returns is read through that.
func TestCacheCrossSessionJoinerCollectsWhatItWaitedFor(t *testing.T) {
	t.Parallel()
	ObservedType(observedTestType)

	for _, tc := range []struct {
		name     string
		collects bool
	}{
		{name: "a joiner whose work collects", collects: true},
		{name: "a joiner whose work does not collect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newCacheTestShare(t, "xobserved")
			f.frame = &ResultCall{
				Kind:  ResultCallKindField,
				Field: "xobserved",
				Type:  &ResultCallType{NamedType: observedTestType, NonNull: true},
			}
			producer := NewObservedCollector(t.Context(), nil)
			aCtx := WithObservedCollector(f.ctx("a"), producer)
			bCtx := f.ctx("b")
			var joiner *ObservedCollector
			if tc.collects {
				joiner = NewObservedCollector(t.Context(), nil)
				bCtx = WithObservedCollector(bCtx, joiner)
			}

			// What each work was handed when the run had decided for the joiner,
			// and before it woke any caller: the producer's own claim comes after.
			var atDecision struct{ producer, joiner observedWork }
			f.cache.testAfterForeignDecisions = func(*ongoingCall) {
				atDecision.producer = producer.collected()
				if joiner != nil {
					atDecision.joiner = joiner.collected()
				}
			}

			gate := newCacheTestGate(t)
			aReq, bReq := f.request("a"), f.request("b")
			aDone := f.call(aCtx, "a", aReq, f.gated(gate, aReq, 7, nil))
			gate.awaitStarted(t)
			bDone := f.call(bCtx, "b", bReq, f.mustNotRun)
			f.awaitForeign("a", 1)
			gate.release()

			a, b := f.receive(aDone, "the producer's call"), f.receive(bDone, "the joiner's call")
			assert.NilError(t, a.err)
			assert.NilError(t, b.err)
			assert.Equal(t, int32(1), f.callbacks.Load(), "the call ran once")
			shared := a.res.cacheSharedResult()
			assert.Equal(t, shared, b.res.cacheSharedResult(), "the joiner is given the run's result")

			assert.Check(t, !slices.Contains(atDecision.producer.handed, shared.id),
				"the claim the run made for the joiner was handed to the work that started the run")
			if tc.collects {
				assert.Check(t, slices.Contains(atDecision.joiner.handed, shared.id),
					"the joiner's work was not handed the result that its claim took")

				// What the joiner's work was handed is what it read, as it is for the
				// work that ran the call.
				reads, unknown, err := f.cache.HandedObservedReads(f.ctx("b"), joiner, nil)
				require.NoError(t, err)
				assert.Assert(t, !unknown)
				assert.Equal(t, 1, len(reads), "the observed directory that the joiner was handed is among its reads")
				assert.Assert(t, reads[0].ByID)
			}
			f.releaseSessions("a", "b")
		})
	}
}
