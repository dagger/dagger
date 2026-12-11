package core

import (
	"context"
	"fmt"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/slog"
)

// functionObservation is what one function call collects of the observed
// directories its inputs hold. A nil one collects nothing.
type functionObservation struct {
	cache     *dagql.Cache
	collector *dagql.ObservedCollector
	sources   []digest.Digest
}

// observeFunctionCall starts collecting what the work of fnCall is handed, if
// call's inputs hold observed directories: in the returned context, and in the
// requests its module makes.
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
	if len(sources) == 0 {
		return ctx, nil, nil
	}
	collector := dagql.NewObservedCollector(ctx)
	fnCall.observed = collector
	return dagql.WithObservedCollector(ctx, collector), &functionObservation{
		cache:     cache,
		collector: collector,
		sources:   sources,
	}, nil
}

// record keeps with the call's result what its work read of its observed
// inputs, which a caller of it reads too. If that can't be told, it says each
// may have been read anywhere.
func (o *functionObservation) record(ctx context.Context) {
	if o == nil {
		return
	}
	reads, err := o.cache.CollectObservedReads(ctx, o.collector, o.sources)
	if err != nil {
		slog.WarnContext(ctx, "function's reads of its observed inputs are not known", "error", err)
		reads = nil
		for _, source := range o.sources {
			reads = append(reads, dagql.ObservedReads{Source: source})
		}
	}
	dagql.AddObservedReads(ctx, reads)
}
