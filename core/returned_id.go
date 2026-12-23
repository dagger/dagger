package core

import (
	"context"
	"errors"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
)

// errNotResultHandle is the error for an ID that is not a handle to an
// existing result.
var errNotResultHandle = errors.New("expected attached result ID")

// requireResultHandle returns errNotResultHandle unless id is a handle to an
// existing result: the form of ID that names a result the engine already has,
// and that loading does not evaluate.
func requireResultHandle(id *call.ID) error {
	// IsHandle comes first: EngineResultID panics on a recipe-form ID.
	if id == nil || !id.IsHandle() || id.EngineResultID() == 0 {
		return errNotResultHandle
	}
	return nil
}

// LoadReturnedID loads the result that an ID a module function handed back
// refers to. A returned ID loads only as a handle to an existing result.
// A recipe-form ID is refused before any field in it runs, because loading a
// recipe evaluates its fields in the context of the call that loads it, and
// not in the context of the module function that wrote it.
func LoadReturnedID(ctx context.Context, dag *dagql.Server, id *call.ID) (dagql.AnyObjectResult, error) {
	if err := requireResultHandle(id); err != nil {
		return nil, err
	}
	return dag.Load(ctx, id)
}
