package core

import (
	"context"
	"sync"

	"github.com/dagger/dagger/dagql"
)

// ActiveModuleCall stands in a context for the module function a read plan is
// made again for (dagql.ReadPlanCall.Context): the calls of the plan run as
// that function's module makes them, though no client of it exists, so the
// accessors that say what module a call runs in (the engine's CurrentModule,
// ModuleParent and CurrentServedDeps) answer from it first.
//
// It carries the module at the commit of the call, and the modules that are
// served to its calls: the module's own dependencies and its own API, and what
// the steps of the plan have served since (UpdateDeps). A replay of a plan
// starts from the module's own, so each has an ActiveModuleCall of its own.
type ActiveModuleCall struct {
	module dagql.ObjectResult[*Module]

	mu   sync.Mutex
	deps *SchemaBuilder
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
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.deps
}

// UpdateDeps serves what update makes of the modules served now, as a step of
// the plan that serves a module does. It keeps them when update fails.
func (a *ActiveModuleCall) UpdateDeps(update func(*SchemaBuilder) (*SchemaBuilder, error)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	deps, err := update(a.deps)
	if err != nil {
		return err
	}
	a.deps = deps
	return nil
}

// ReplayContext is the context of the call at mod's commit that a plan is
// made again in: each use makes an ActiveModuleCall of its own, serving deps,
// so that what the steps of one plan serve is not what the next plan starts
// from. A workspace that the caller of the function bound is not bound in it, as it
// isn't for the requests of the function's module: they find the one of the session.
func ReplayContext(mod dagql.ObjectResult[*Module], deps *SchemaBuilder) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		ctx = WorkspaceToContext(ctx, dagql.ObjectResult[*Workspace]{})
		return WithActiveModuleCall(ctx, NewActiveModuleCall(mod, deps))
	}
}
