package core

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/core/dagaddress"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// runFunction runs the author function only when a check result is
// requested. It selects the check's hidden run field, which is cached like
// the function itself, so an unchanged check is a cache hit. It runs in ctx as
// it is: Check.sync binds the caller's workspace and module load first.
func (c *Check) runFunction(ctx context.Context) error {
	ctx, srv, receiver, run, err := c.runSelection(ctx)
	if err != nil {
		return err
	}
	var result dagql.AnyResult
	return srv.Select(ctx, receiver, &result, run)
}

// runSelection is the selection that runs the check's function, with the
// context and server it is made in, and the receiver to make it on: the check's
// own, or that receiver bound to the module load that ctx holds (see
// planningServer).
func (c *Check) runSelection(ctx context.Context) (context.Context, *dagql.Server, dagql.ObjectResult[*ModuleObject], dagql.Selector, error) {
	var none dagql.Selector
	var noReceiver dagql.ObjectResult[*ModuleObject]
	ctx = dagql.WithResultScope(ctx, c.ResultScope())
	receiver := c.Receiver.Self()
	srv, bound, err := planningServer(ctx, c.Receiver)
	if err != nil {
		return nil, nil, noReceiver, none, err
	}
	if _, ok := receiver.TypeDef.FunctionByName(c.Function); !ok {
		return nil, nil, noReceiver, none, fmt.Errorf("check function %q is missing", c.Function)
	}
	args := make([]dagql.NamedInput, 0, len(c.Inputs))
	for _, input := range c.Inputs {
		value, ok := input.Value.(dagql.Input)
		if !ok {
			return nil, nil, noReceiver, none, fmt.Errorf("check %q argument %q is %T, not an input", c.Function, input.Name, input.Value)
		}
		args = append(args, dagql.NamedInput{Name: input.Name, Value: value})
	}
	return ctx, srv, bound, dagql.Selector{Field: checkRunFieldName(c.Function), Args: args}, nil
}

// FunctionBodyFields are the fields of mod's API that run fn's body as it is
// written, the first on fn's object and each other on the one before it: fn's
// own field, except from the view where that field only plans a Check or a
// Generator. A check's body then has a hidden field of its own, and a
// generator's is the Generator's changeset.
func (mod *Module) FunctionBodyFields(fn *Function) []string {
	switch {
	case fn.AuthoredReturnType.Self() == nil || BeforeVersion(fn.ProjectionVersion()).Contains(mod.coreView()):
		return []string{fn.Name}
	case fn.IsGenerator:
		return []string{fn.Name, "changeset"}
	default:
		return []string{checkRunFieldName(fn.Name)}
	}
}

// checkRunFieldName is the hidden field that runs a check function's body.
func checkRunFieldName(function string) string {
	return "__check_" + function
}

func (c *Check) AttachDependencyResults(ctx context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	var owned []dagql.AnyResult
	if c.Unaddressed.Self() != nil {
		result, err := attach(c.Unaddressed)
		if err != nil {
			return nil, err
		}
		c.Unaddressed = result.(dagql.ObjectResult[*Check])
		owned = append(owned, result)
	}
	if c.RemoteArtifact.Self() != nil {
		result, err := attach(c.RemoteArtifact)
		if err != nil {
			return nil, err
		}
		c.RemoteArtifact = result.(dagql.ObjectResult[*Artifact])
		owned = append(owned, result)
	}
	if c.Receiver.Self() != nil {
		result, err := attach(c.Receiver)
		if err != nil {
			return nil, err
		}
		c.Receiver = result.(dagql.ObjectResult[*ModuleObject])
		owned = append(owned, result)
	}
	if c.Generator.Self() != nil {
		result, err := attach(c.Generator)
		if err != nil {
			return nil, err
		}
		c.Generator = result.(dagql.ObjectResult[*Generator])
		owned = append(owned, result)
	}
	inputs, deps, err := attachFunctionInputs(ctx, c.Receiver, c.Function, c.Inputs, attach)
	if err != nil {
		return nil, err
	}
	c.Inputs = inputs
	owned = append(owned, deps...)
	if c.Workspace.Self() != nil {
		result, err := attach(c.Workspace)
		if err != nil {
			return nil, err
		}
		c.Workspace = result.(dagql.ObjectResult[*Workspace])
		owned = append(owned, result)
	}
	if c.Module.Self() != nil {
		result, err := attach(c.Module)
		if err != nil {
			return nil, err
		}
		c.Module = result.(dagql.ObjectResult[*Module])
		owned = append(owned, result)
	}
	if c.Report.Valid {
		result, err := attach(c.Report.Value)
		if err != nil {
			return nil, err
		}
		c.Report.Value = result.(dagql.ObjectResult[*Directory])
		owned = append(owned, result)
	}
	if c.Error.Valid {
		result, err := attach(c.Error.Value)
		if err != nil {
			return nil, err
		}
		c.Error.Value = result.(dagql.ObjectResult[*Error])
		owned = append(owned, result)
	}
	return owned, nil
}

func (c *Check) runRemote(ctx context.Context) error {
	var outcome struct {
		Sync struct {
			Pass  bool
			Error *Error
		}
	}
	if err := queryArtifactCloud(ctx, c.RemoteArtifact, c.RemoteArguments, `... on Check { sync { pass error { message values { name value } } } }`, &outcome); err != nil {
		// The remote engine reports the check's span. When the request
		// fails, it may never run, so report the failed check here.
		_, span := Tracer(ctx).Start(ctx, dagaddress.SpanLabel(c.Address), trace.WithAttributes(
			attribute.String(telemetry.CheckNameAttr, c.Address),
			attribute.Bool(telemetryattrs.CheckCollectionItemAttr, c.RemoteArtifact.Self().IsCollectionItem()),
			attribute.Bool(telemetry.CheckPassedAttr, false),
		))
		telemetry.EndWithCause(span, &err)
		return err
	}
	if outcome.Sync.Error != nil {
		return outcome.Sync.Error
	}
	if !outcome.Sync.Pass {
		return fmt.Errorf("check failed")
	}
	return nil
}
