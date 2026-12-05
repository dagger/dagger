package core

import (
	"context"
	"fmt"
	"slices"

	"github.com/dagger/dagger/dagql"
	"github.com/vektah/gqlparser/v2/ast"
)

// Generator retains a generation function without running it.
type Generator struct {
	// A module's generation function is kept as the call to make: the object
	// it is on, its arguments, and the workspace it runs in. Generators of the
	// same call by the same client are the same, whatever listed them.
	Receiver  dagql.ObjectResult[*ModuleObject]
	Function  string
	Inputs    []CallInput
	Workspace dagql.ObjectResult[*Workspace]

	// Any other generator is kept as its artifact: a core generation function,
	// which takes the workspace as its input, or one whose receiver could not
	// be constructed, so that running it reports why.
	Artifact       *Artifact
	Arguments      JSON
	ArtifactInputs []dagql.AnyObjectResult

	// Address selects the generator, and StaleAddress its staleness check.
	Address      string
	StaleAddress string
	Result       dagql.ObjectResult[*Changeset]
}

// NewGenerator is the generator of a generator artifact, or of its staleness
// check, kept as the artifact.
func NewGenerator(a *Artifact, arguments JSON) (*Generator, error) {
	a = a.Clone()
	if a.TypeName == "Check" && a.Node != nil && a.Node.Name == "stale" && a.Node.Parent != nil && a.Node.Parent.ObjectType() != nil && a.Node.Parent.ObjectType().Name == "Generator" {
		a.Node = a.Node.Parent
		a.Path = a.Path[:len(a.Path)-1]
		a.TypeName, a.Directives = "Generator", a.Node.Directives
		a.setStaticDimensions()
	}
	if a.TypeName != "Generator" {
		return nil, fmt.Errorf("expected Generator, got %s", a.TypeName)
	}
	return &Generator{Artifact: a, Arguments: arguments}, nil
}

// GeneratorFieldName is the hidden field that plans a module's generation
// function: it returns the function's Generator without running it.
func GeneratorFieldName(function string) string {
	return "__generator_" + function
}

// RunFunction selects the generation function on its receiver into dest, in
// the context the generator was planned in: the client of its workspace, that
// workspace, and the receiver's artifact view.
func (g *Generator) RunFunction(ctx context.Context, dest any) error {
	if g.Workspace.Self() != nil {
		var err error
		ctx, err = WorkspaceClientContext(ctx, g.Workspace.Self())
		if err != nil {
			return err
		}
		ctx = WorkspaceToContext(ctx, g.Workspace)
	}
	if scope := g.Receiver.Self().ResultScope(); scope != nil {
		ctx = dagql.WithResultScope(ctx, scope)
	}
	// The function is the work asked for, not engine machinery.
	return selectRetainedFunction(dagql.WithNonInternalTelemetry(ctx), g.Receiver, g.Function, g.Function, g.Inputs, dest)
}

func (*Generator) Type() *ast.Type { return &ast.Type{NamedType: "Generator", NonNull: true} }
func (*Generator) TypeDescription() string {
	return "A generation function and its staleness check. Reading changeset runs the function."
}
func (g *Generator) Clone() *Generator {
	cp := *g
	if g.Artifact != nil {
		cp.Artifact = g.Artifact.Clone()
	}
	cp.Inputs = slices.Clone(g.Inputs)
	cp.ArtifactInputs = slices.Clone(g.ArtifactInputs)
	return &cp
}
func (g *Generator) AttachDependencyResults(ctx context.Context, owner dagql.AnyResult, attach func(dagql.AnyResult) (dagql.AnyResult, error)) ([]dagql.AnyResult, error) {
	var owned []dagql.AnyResult
	if g.Artifact != nil {
		deps, err := g.Artifact.AttachDependencyResults(ctx, owner, attach)
		if err != nil {
			return nil, err
		}
		owned = append(owned, deps...)
	}
	if g.Receiver.Self() != nil {
		result, err := attach(g.Receiver)
		if err != nil {
			return nil, err
		}
		g.Receiver = result.(dagql.ObjectResult[*ModuleObject])
		owned = append(owned, result)
	}
	if g.Workspace.Self() != nil {
		result, err := attach(g.Workspace)
		if err != nil {
			return nil, err
		}
		g.Workspace = result.(dagql.ObjectResult[*Workspace])
		owned = append(owned, result)
	}
	inputs, deps, err := attachCallInputs(ctx, g.Receiver, g.Function, g.Inputs, attach)
	if err != nil {
		return nil, err
	}
	g.Inputs = inputs
	owned = append(owned, deps...)
	for i, input := range g.ArtifactInputs {
		result, err := attach(input)
		if err != nil {
			return nil, err
		}
		g.ArtifactInputs[i] = result.(dagql.AnyObjectResult)
		owned = append(owned, result)
	}
	if g.Result.Self() != nil {
		result, err := attach(g.Result)
		if err != nil {
			return nil, err
		}
		g.Result = result.(dagql.ObjectResult[*Changeset])
		owned = append(owned, result)
	}
	return owned, nil
}
