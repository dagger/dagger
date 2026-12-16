package schema

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
	"github.com/vektah/gqlparser/v2/ast"
)

type generatorSchema struct{}

func (s generatorSchema) Install(srv *dagql.Server) {
	srv.InstallObject(dagql.NewClass[*core.Generator](srv).View(AfterVersion("v1.0.0-0")))
	stale := dagql.NodeFunc("stale", s.stale).FollowsFromInputs().Doc("A check that passes when this generator would produce no changes.")
	stale.Spec.Directives = append(stale.Spec.Directives, &ast.Directive{Name: "check"})
	dagql.Fields[*core.Generator]{
		// Generating dispatches the module function that is the generator, inside
		// the resolver: a function that calls one stays at its commit.
		dagql.NodeFunc("changeset", s.changeset).DoNotCache("Use the generation function cache policy.").Reevaluate().PinCaller().Doc("Run the generator and return its changes."),
		// Each completed generator has its own identity. Its source function
		// still controls whether generation itself is cached.
		dagql.NodeFunc("sync", s.sync).WithInput(dagql.PerCallInput).PinCaller().Doc("Run the generator and retain its result."),
		dagql.NodeFunc("__withWorkspace", s.withWorkspace).FollowsFromInputs().Doc("A label of this generator for the caller that planned it in a workspace, and through a module load. Running the label binds that workspace and its client, and that load. The generator under it, which equal plans share, holds none of them."),
		stale,
	}.Install(srv)
}

// withWorkspace labels a generator for the caller that planned it in
// args.Workspace, and through the module load args.Module, if it names one.
// The generator under the label holds neither, so every client that plans the
// same function shares it, and a run of the label binds its caller's own
// workspace and client, and module load (see core.Generator.Changeset).
func (generatorSchema) withWorkspace(ctx context.Context, parent dagql.ObjectResult[*core.Generator], args struct {
	Workspace dagql.ID[*core.Workspace]
	Module    dagql.Optional[dagql.ID[*core.Module]]
}) (*core.Generator, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	workspace, err := args.Workspace.Load(ctx, srv)
	if err != nil {
		return nil, fmt.Errorf("load the workspace of a generator label: %w", err)
	}
	label := *parent.Self()
	label.Workspace = workspace
	label.Module = dagql.ObjectResult[*core.Module]{}
	if args.Module.Valid {
		label.Module, err = args.Module.Value.Load(ctx, srv)
		if err != nil {
			return nil, fmt.Errorf("load the module of a generator label: %w", err)
		}
	}
	if label.Unlabelled.Self() == nil {
		label.Unlabelled = parent
	}
	return &label, nil
}

func (generatorSchema) changeset(ctx context.Context, parent dagql.ObjectResult[*core.Generator], _ struct{}) (dagql.ObjectResult[*core.Changeset], error) {
	return parent.Self().Changeset(ctx)
}
func (generatorSchema) stale(_ context.Context, parent dagql.ObjectResult[*core.Generator], _ struct{}) (*core.Check, error) {
	return &core.Check{Generator: parent, Assertion: dagql.NonNull(dagql.String("generated files are up to date"))}, nil
}
func (generatorSchema) sync(ctx context.Context, parent dagql.ObjectResult[*core.Generator], _ struct{}) (*core.Generator, error) {
	srv, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, err
	}
	var changes dagql.ObjectResult[*core.Changeset]
	// Running the generator is the work sync was asked for, not engine
	// machinery: keep its span, and the function call beneath it, visible.
	if err := srv.Select(dagql.WithNonInternalTelemetry(ctx), parent, &changes, dagql.Selector{Field: "changeset"}); err != nil {
		return nil, err
	}
	var completed dagql.AnyResult
	if err := srv.Select(ctx, changes, &completed, dagql.Selector{Field: "sync"}); err != nil {
		return nil, err
	}
	result := *parent.Self()
	result.Result = changes
	// A completion has an identity of its own, and a label's plan is not it:
	// __recipeDifferences looks through a label to the plan, so a completion
	// that still named the plan would compare equal to every other completion
	// of it.
	result.Unlabelled = dagql.ObjectResult[*core.Generator]{}
	return &result, nil
}
