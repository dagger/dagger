package dagql

import (
	"context"

	"github.com/opencontainers/go-digest"
)

// RunContext is what the engine hands from the work of a cached call to the
// requests of a nested client that the work starts: the client of a module
// function's runtime, or of a process in an exec. Those are new requests, which
// carry nothing of the context the client was started from, so the calls they
// make are counted as the work's own only by this. It is taken under the work
// (CurrentRunContext) and installed in the context of each request
// (ContextWithRunContext). Its zero value carries nothing.
type RunContext struct {
	// caller is the recipe digest of the cached call the requests are made
	// under (CallerRecipe).
	caller digest.Digest
	// readScope is what the part reads made under the requests count as, when
	// scoped is set. caller can't stand for it: a session-bound call names
	// itself there, and an uncached call the call above it, while their reads
	// count only when no other cached call is above them (partReadScope).
	readScope partReadScope
	scoped    bool
	// waitNode is the running work the requests wait for, in the cache's wait
	// graph: the run of a call, or the attempt of a lazy evaluation.
	waitNode waitNode
	// collector collects what the requests read, when they are a module
	// function's and the cache records it: the calls they make are the
	// function's direct calls.
	collector *ReadCollector
	// world is the run that the requests' reads of the world are noted on, when
	// they are a module function's.
	world worldNotes
	// liveLookups is the scope that the requests make their lookups live in, if they do
	// (WithLiveLookups).
	liveLookups string
}

// CurrentRunContext returns the run context of the work that ctx runs.
func CurrentRunContext(ctx context.Context) RunContext {
	reads := readStateFrom(ctx)
	return RunContext{
		caller:      CallerRecipe(ctx),
		readScope:   readScope(ctx),
		scoped:      true,
		waitNode:    waitNodeOf(ctx),
		collector:   reads.collector,
		world:       reads.world,
		liveLookups: liveLookupsScope(ctx),
	}
}

// ContextWithRunContext returns ctx, the context of a nested client's request,
// carrying rc. What rc doesn't have, ctx keeps: a request can be handed the run
// context of an exec and then that of the function call its process answers.
func ContextWithRunContext(ctx context.Context, rc RunContext) context.Context {
	if rc.caller != "" {
		ctx = ContextWithCallerRecipe(ctx, rc.caller)
	}
	if rc.scoped {
		ctx = withReadScope(ctx, rc.readScope)
	}
	if rc.collector != nil || rc.world.run != nil {
		ctx = withReadState(ctx, readState{collector: rc.collector, world: rc.world})
	}
	if rc.waitNode != nil {
		ctx = withWaitNode(ctx, rc.waitNode)
	}
	if rc.liveLookups != "" {
		ctx = WithLiveLookups(ctx, rc.liveLookups)
	}
	return ctx
}

// WithoutWork returns rc as something that outlives the work can keep it, such
// as the lazy state of an exec: naming the call the requests are made under, and
// holding neither the work nor what collects its reads.
func (rc RunContext) WithoutWork() RunContext {
	rc.waitNode = nil
	rc.collector = nil
	rc.world = worldNotes{}
	return rc
}

// WithWorkOf returns rc for requests that the work running under ctx waits
// for, which can be other work than that of the call they are made under: a
// lazy evaluation runs an exec after the call that made it has returned.
func (rc RunContext) WithWorkOf(ctx context.Context) RunContext {
	rc.waitNode = waitNodeOf(ctx)
	return rc
}

// IsOfRun reports whether the work under ctx is that of the run whose requests rc is
// for, and not of a call that the run made.
func (rc RunContext) IsOfRun(ctx context.Context) bool {
	return rc.world.run != nil && rc.world.run == readStateFrom(ctx).world.run
}

// WithReadsOf returns rc for requests whose reads are those of fn, the run
// context of a function call, as the requests of the process that runs the
// function's own code are. Their lookups are live if those of fn are.
func (rc RunContext) WithReadsOf(fn RunContext) RunContext {
	rc.collector = fn.collector
	rc.world = fn.world
	rc.liveLookups = fn.liveLookups
	return rc
}
