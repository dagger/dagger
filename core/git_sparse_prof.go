package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/wcprof"
)

// The wcprof ops of loading a Git workspace's lists and sparse tree
// (git.sparse.*) record where a load spends its time, step by step, in the
// engine's wall-clock profile. They only record: each is a nil handle unless
// the work is being profiled, and none changes what a step does or how it
// fails.

// ProfStep runs fn as the io op class, a child of ctx's current op. fn gets the
// op to name its instance (SetProfIdentf) or its bytes once it knows them, and
// the op ends with fn's error.
func ProfStep(ctx context.Context, class, ident string, fn func(context.Context, *wcprof.Op) error) error {
	_, err := ProfStepValue(ctx, class, ident, func(ctx context.Context, op *wcprof.Op) (struct{}, error) {
		return struct{}{}, fn(ctx, op)
	})
	return err
}

// ProfStepValue is ProfStep for a step that gives a value.
func ProfStepValue[T any](ctx context.Context, class, ident string, fn func(context.Context, *wcprof.Op) (T, error)) (T, error) {
	ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindIO, class, wcprof.OpOpts{Ident: ident, WorkType: wcprof.WorkTypeEngine})
	value, err := fn(ctx, op)
	op.End(ProfStepOutcome(err))
	return value, err
}

// ProfStepOutcome is the outcome of a step that ended with err.
func ProfStepOutcome(err error) wcprof.Outcome {
	switch {
	case err == nil:
		return wcprof.OutcomeOK
	case errors.Is(err, context.Canceled):
		return wcprof.OutcomeCanceled
	default:
		return wcprof.OutcomeError
	}
}

// SetProfIdentf names the instance of a step once it is known, only when the step is
// recorded.
func SetProfIdentf(op *wcprof.Op, format string, args ...any) {
	if op != nil {
		op.SetIdent(fmt.Sprintf(format, args...))
	}
}

// profSparseBuildIdent identifies a shared sparse build in the profile by a
// short digest of its key, which holds a commit and the repository's session
// resources, and which a profile shouldn't spell out.
func profSparseBuildIdent(ctx context.Context, key string) string {
	if !wcprof.Enabled(ctx) {
		return ""
	}
	return digest.FromString(key).Encoded()[:12]
}
