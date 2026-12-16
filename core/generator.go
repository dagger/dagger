package core

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/vektah/gqlparser/v2/ast"
)

// Generator retains a generation function without running it.
//
// The Generator a module function plans holds no workspace and no module load
// of its own, so every client that plans the same function shares it. A
// caller's own label of it (see Generator.__withWorkspace) holds the Workspace
// and the module load that caller planned it in, and the plan under it as
// Unlabelled.
type Generator struct {
	Receiver   dagql.AnyObjectResult
	Function   string
	Inputs     []CallInput
	Workspace  dagql.ObjectResult[*Workspace]
	Module     dagql.ObjectResult[*Module]
	Unlabelled dagql.ObjectResult[*Generator]
	Result     dagql.ObjectResult[*Changeset]
}

func (*Generator) Type() *ast.Type { return &ast.Type{NamedType: "Generator", NonNull: true} }
func (*Generator) TypeDescription() string {
	return "A generation function and its staleness check. Reading changeset runs the function."
}

func (g *Generator) ResultScope() dagql.ResultScope {
	if receiver, ok := g.Receiver.(dagql.ObjectResult[*ModuleObject]); ok {
		return receiver.Self().ResultScope()
	}
	return nil
}

func (g *Generator) Changeset(ctx context.Context) (dagql.ObjectResult[*Changeset], error) {
	if g.Result.Self() != nil {
		return g.Result, nil
	}
	var out dagql.ObjectResult[*Changeset]
	ctx = dagql.WithResultScope(ctx, g.ResultScope())
	ctx, err := WithPlanningWorkspace(ctx, g.Workspace)
	if err != nil {
		return out, err
	}
	// A label also holds the module load its caller planned the generator
	// through, which the run goes through in place of the plan's own (see
	// WithPlanningModule). A plan reached by a direct call, or a generator's
	// staleness check, runs in the load that its caller's context holds.
	ctx = WithPlanningModule(ctx, g.Module)
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return out, err
	}
	receiver := g.Receiver
	if module, ok := g.Receiver.(dagql.ObjectResult[*ModuleObject]); ok {
		var bound dagql.ObjectResult[*ModuleObject]
		srv, bound, err = planningServer(ctx, module)
		if err != nil {
			return out, err
		}
		receiver = bound
	}
	args := make([]dagql.NamedInput, 0, len(g.Inputs))
	for _, input := range g.Inputs {
		value, ok := input.Value.(dagql.Input)
		if !ok {
			return out, fmt.Errorf("generator %s argument %s has invalid type %T", g.Function, input.Name, input.Value)
		}
		args = append(args, dagql.NamedInput{Name: input.Name, Value: value})
	}
	// The authored field returns Changeset in the view before Generator projection.
	err = srv.Select(dagql.WithNonInternalTelemetry(ctx), receiver, &out, dagql.Selector{
		Field: g.Function, View: call.View("v1.0.0-beta.31"), Args: args,
	})
	return out, err
}
func (g *Generator) AttachDependencyResults(ctx context.Context, _ dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	var owned []dagql.AnyResult
	if g.Receiver != nil {
		value, err := attach(g.Receiver)
		if err != nil {
			return nil, err
		}
		g.Receiver = value.(dagql.AnyObjectResult)
		owned = append(owned, value)
	}
	if g.Workspace.Self() != nil {
		value, err := attach(g.Workspace)
		if err != nil {
			return nil, err
		}
		g.Workspace = value.(dagql.ObjectResult[*Workspace])
		owned = append(owned, value)
	}
	if g.Module.Self() != nil {
		value, err := attach(g.Module)
		if err != nil {
			return nil, err
		}
		g.Module = value.(dagql.ObjectResult[*Module])
		owned = append(owned, value)
	}
	if g.Unlabelled.Self() != nil {
		value, err := attach(g.Unlabelled)
		if err != nil {
			return nil, err
		}
		g.Unlabelled = value.(dagql.ObjectResult[*Generator])
		owned = append(owned, value)
	}
	if g.Result.Self() != nil {
		value, err := attach(g.Result)
		if err != nil {
			return nil, err
		}
		g.Result = value.(dagql.ObjectResult[*Changeset])
		owned = append(owned, value)
	}
	receiver, _ := g.Receiver.(dagql.ObjectResult[*ModuleObject])
	inputs, deps, err := attachFunctionInputs(ctx, receiver, g.Function, g.Inputs, attach)
	g.Inputs = inputs
	return append(owned, deps...), err
}
