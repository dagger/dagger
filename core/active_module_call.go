package core

import (
	"context"

	"github.com/dagger/dagger/dagql"
)

// ActiveModuleCall stands in a context for the module function a read plan is
// made again for (dagql.ReadPlanCall.Context): the calls of the plan run as
// that function's module makes them, though no client of it exists, so the
// accessors that say what module a call runs in (the engine's CurrentModule,
// ModuleParent and CurrentServedDeps) answer from it first.
//
// It carries the module at the commit of the call, and the modules that are
// served to its calls: the module's own dependencies and its own API.
type ActiveModuleCall struct {
	module dagql.ObjectResult[*Module]
	deps   *SchemaBuilder
}

type activeModuleCallKey struct{}

// NewActiveModuleCall is the replay context of a call of a function of mod,
// serving deps.
func NewActiveModuleCall(mod dagql.ObjectResult[*Module], deps *SchemaBuilder) *ActiveModuleCall {
	return &ActiveModuleCall{module: mod, deps: deps}
}

// WithActiveModuleCall is ctx made for the replay of a call that active
// stands for.
func WithActiveModuleCall(ctx context.Context, active *ActiveModuleCall) context.Context {
	return context.WithValue(ctx, activeModuleCallKey{}, active)
}

// ActiveModuleCallFromContext is the replay context of ctx, when it is one.
func ActiveModuleCallFromContext(ctx context.Context) (*ActiveModuleCall, bool) {
	active, ok := ctx.Value(activeModuleCallKey{}).(*ActiveModuleCall)
	return active, ok && active != nil
}

// Module is the module of the function, at the commit the plan is made again
// for.
func (a *ActiveModuleCall) Module() dagql.ObjectResult[*Module] {
	return a.module
}

// Deps are the modules served to the calls of the plan.
func (a *ActiveModuleCall) Deps() *SchemaBuilder {
	return a.deps
}
