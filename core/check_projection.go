package core

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// runFunction runs the author function only when a check result is
// requested. It selects the check's hidden run field, which is cached like
// the function itself, so an unchanged check is a cache hit.
func (c *Check) runFunction(ctx context.Context) error {
	if c.Workspace.Self() != nil {
		ctx = WorkspaceToContext(ctx, c.Workspace)
	}
	var result dagql.AnyResult
	return selectRetainedFunction(ctx, c.Receiver, c.Function, checkRunFieldName(c.Function), c.Inputs, &result)
}

// selectRetainedFunction selects field on receiver with the inputs retained
// for the receiver's function.
func selectRetainedFunction(
	ctx context.Context,
	receiver dagql.ObjectResult[*ModuleObject],
	function, field string,
	inputs []CallInput,
	dest any,
) error {
	obj := receiver.Self()
	srv, err := dagqlServerForModule(ctx, obj.Module)
	if err != nil {
		return err
	}
	if _, ok := obj.TypeDef.FunctionByName(function); !ok {
		return fmt.Errorf("function %q is missing", function)
	}
	args := make([]dagql.NamedInput, 0, len(inputs))
	for _, input := range inputs {
		value, ok := input.Value.(dagql.Input)
		if !ok {
			return fmt.Errorf("function %q argument %q is %T, not an input", function, input.Name, input.Value)
		}
		args = append(args, dagql.NamedInput{Name: input.Name, Value: value})
	}
	return srv.Select(ctx, receiver, dest, dagql.Selector{
		Field: field,
		Args:  args,
	})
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
	inputs, deps, err := attachCallInputs(ctx, c.Receiver, c.Function, c.Inputs, attach)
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
		_, span := Tracer(ctx).Start(ctx, c.Address, trace.WithAttributes(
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
