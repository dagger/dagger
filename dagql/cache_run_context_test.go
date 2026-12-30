package dagql

import (
	"testing"

	"gotest.tools/v3/assert"
)

// The run context that a request carries is that of the work it was taken
// under, and what it lacks leaves the request's own as it is.
func TestRunContextIsCarriedToARequest(t *testing.T) {
	t.Parallel()

	run, collector := &ongoingCall{}, &ReadCollector{}
	work := ContextWithCallerRecipe(t.Context(), "xxh3:caller")
	work = withReadScope(work, partReadScope{counts: true})
	work = ContextWithReadCollector(work, collector)
	work = withWaitNode(work, run)
	whole := CurrentRunContext(work)

	request := ContextWithRunContext(t.Context(), whole)
	assert.Equal(t, "xxh3:caller", CallerRecipe(request).String())
	assert.Equal(t, partReadScope{counts: true}, readScope(request), "the reads count, though a cached call is their caller")
	assert.Assert(t, CurrentReadCollector(request) == collector)
	assert.Assert(t, waitNodeOf(request) == waitNode(run))
	assert.Assert(t, CurrentRunContext(request) == whole)

	// Nothing carried changes nothing, as for the client of an ordinary exec,
	// which answers no function call.
	assert.Assert(t, CurrentRunContext(ContextWithRunContext(work, RunContext{})) == whole)

	// What a session's top has is no work, and says that its reads count.
	top := CurrentRunContext(t.Context())
	assert.Assert(t, top.waitNode == nil && top.collector == nil && top.caller == "")
	assert.Assert(t, top.scoped && top.readScope.counts)
}

// The parts of a run context that name the work are taken from it and given to
// it, for an exec, which is made under one call and run by other work.
func TestRunContextOfWorkThatOutlivesTheCall(t *testing.T) {
	t.Parallel()

	call := ContextWithCallerRecipe(t.Context(), "xxh3:withExec")
	call = ContextWithReadCollector(withWaitNode(call, &ongoingCall{}), &ReadCollector{})
	kept := CurrentRunContext(call).WithoutWork()
	assert.Assert(t, kept.waitNode == nil, "what outlives the run doesn't hold it")
	assert.Assert(t, kept.collector == nil, "nor what it collects")

	runs := &ongoingCall{}
	evaluation := ContextWithCallerRecipe(withWaitNode(t.Context(), runs), "xxh3:evaluation")
	running := kept.WithWorkOf(evaluation)
	assert.Assert(t, running.waitNode == waitNode(runs), "the requests are waited for by the work that runs now")
	assert.Equal(t, "xxh3:withExec", running.caller.String(), "and are made under the call that made the exec")
	assert.Assert(t, running.collector == nil, "their reads are not those of a function")

	function := CurrentRunContext(ContextWithReadCollector(t.Context(), &ReadCollector{}))
	reading := running.WithReadsOf(function)
	assert.Assert(t, reading.collector == function.collector, "unless they are made by its own code")
	reading.collector = nil
	assert.Assert(t, reading == running, "which changes nothing else")
}
