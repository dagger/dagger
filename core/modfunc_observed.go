package core

import (
	"context"
	"fmt"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
)

// functionObservation is what one function call collects of the observed
// directories its inputs hold, or its module loads by their IDs.
type functionObservation struct {
	cache     *dagql.Cache
	collector *dagql.ObservedCollector
	sources   []digest.Digest
	services  dagql.ServicesMark
}

// observeFunctionCall starts collecting what the work of fnCall is handed: in
// the returned context, and in the requests its module makes.
func observeFunctionCall(ctx context.Context, call *dagql.ResultCall, fnCall *FunctionCall) (context.Context, *functionObservation, error) {
	if call == nil {
		return ctx, nil, nil
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return ctx, nil, err
	}
	sources, err := cache.ObservedInputs(ctx, call)
	if err != nil {
		return ctx, nil, fmt.Errorf("observed inputs: %w", err)
	}
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return ctx, nil, err
	}
	collector := dagql.NewObservedCollector(ctx, call)
	fnCall.observed = collector
	return dagql.WithObservedCollector(ctx, collector), &functionObservation{
		cache:     cache,
		collector: collector,
		sources:   sources,
		services:  cache.MarkServices(metadata.SessionID),
	}, nil
}

// release drops what the call collected. The function call that holds the
// collector may live as long as a cached result.
func (o *functionObservation) release() {
	if o != nil {
		o.collector.Release()
	}
}

// record keeps with the call's result what its work read of its observed
// inputs, which a caller of it reads too. If that can't be told, it says each
// may have been read anywhere. If a service may have told the work what it read
// itself, it says that reads are unknown. If its work read what a module's
// context holds, it says that.
func (o *functionObservation) record(ctx context.Context) {
	if o == nil {
		return
	}
	reads, unknown, err := o.cache.HandedObservedReads(ctx, o.collector, o.sources)
	if err != nil {
		slog.WarnContext(ctx, "function's reads of its observed inputs are not known", "error", err)
		reads, unknown = nil, true
		for _, source := range o.sources {
			reads = append(reads, dagql.ObservedReads{Source: source})
		}
	}
	dagql.AddObservedReads(ctx, reads)
	if unknown || o.services.Overlapped() {
		dagql.MarkReadsUnknown(ctx)
	}
	// The collector says so if a call under the function read what a module's
	// context holds, or if it was handed a result whose record says it did. A
	// caller handed this function's result, as a cached answer too, reads it
	// as well.
	if o.collector.ReadsContext() {
		dagql.MarkResultReadsContext(ctx)
	}
}
