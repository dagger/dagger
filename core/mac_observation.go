package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/dagger/dagger/dagql"
)

// functionCallMacObservations crosses the nested client boundary with FunctionCall.
type functionCallMacObservations struct {
	mu       sync.Mutex
	inputs   []dagql.ObservedInput
	seen     map[dagql.ObservedInput]struct{}
	macBases map[macBaseObservationKey]func() string
}

type macObservationRecorderKey struct{}

func (o *functionCallMacObservations) hasObservations() bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.inputs) != 0
}

func (o *functionCallMacObservations) snapshot() []dagql.ObservedInput {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.inputs)
}

func macObservationRecorder(ctx context.Context) (*functionCallMacObservations, error) {
	if recorder, ok := ctx.Value(macObservationRecorderKey{}).(*functionCallMacObservations); ok {
		return recorder, nil
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, nil //nolint:nilerr // Internal selections can run without a client query.
	}
	fnCall, err := query.Server.EnclosingFunctionCall(ctx)
	if errors.Is(err, ErrNoCurrentFunctionCall) || errors.Is(err, ErrNoCurrentModule) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find function for Mac observation: %w", err)
	}
	if fnCall == nil {
		return nil, nil
	}
	return fnCall.macObservations, nil
}

func (o *functionCallMacObservations) record(inputs ...dagql.ObservedInput) {
	o.mu.Lock()
	defer o.mu.Unlock()
	// A module can read many outputs from the same action chain. Keep
	// each observation once, including conflicting identities for a selector.
	if o.seen == nil {
		o.seen = make(map[dagql.ObservedInput]struct{})
	}
	for _, input := range inputs {
		if _, ok := o.seen[input]; !ok {
			o.inputs = append(o.inputs, input)
			o.seen[input] = struct{}{}
		}
	}
}

func noteMacObservations(ctx context.Context, inputs []dagql.ObservedInput) error {
	if len(inputs) == 0 {
		return nil
	}
	recorder, err := macObservationRecorder(ctx)
	if err != nil || recorder == nil {
		return err
	}
	recorder.record(inputs...)
	return nil
}
