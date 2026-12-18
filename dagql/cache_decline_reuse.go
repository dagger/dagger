package dagql

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// declinedReuseFrame is the frame a result that declined reuse (DeclineReuse)
// is stored under: frame with the per-call implicit input a call gets before it
// runs (PerCallInput), so that its recipe is its own, and without the extra
// digests, which would join its class to the classes of other results with the
// same content. frame is the result's own frame, or the request's when the
// result has none, as for a call answered with nothing. The frame is a copy,
// so the digests of the frame it comes from stay as they were.
func declinedReuseFrame(ctx context.Context, frame *ResultCall) (*ResultCall, error) {
	input, err := PerCallInput.Resolver(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", PerCallInput.Name, err)
	}
	arg, err := resultCallArgFromInput(ctx, PerCallInput.Name, input, false)
	if err != nil {
		return nil, err
	}
	stamped := frame.cloneDetached()
	stamped.ImplicitInputs = slices.DeleteFunc(stamped.ImplicitInputs, func(existing *ResultCallArg) bool {
		return existing == nil || existing.Name == PerCallInput.Name
	})
	stamped.ImplicitInputs = append(stamped.ImplicitInputs, arg)
	slices.SortFunc(stamped.ImplicitInputs, func(a, b *ResultCallArg) int {
		return strings.Compare(a.Name, b.Name)
	})
	stamped.ExtraDigests = nil
	// The value was computed for the frame the copy comes from.
	stamped.ContentPreferred = nil
	stamped.sealBytes()
	return stamped, nil
}
