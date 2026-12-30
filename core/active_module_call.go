package core

import (
	"context"
	"fmt"
	"sync"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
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

// RefuseReplay fails, for the reason why, a step of a read plan that is made again, and
// does nothing outside of one. A resolver calls it before it does more than read, as a
// plan may not be what the function does this time. No other call that waits for the
// step's gets the error: it makes the call itself.
func RefuseReplay(ctx context.Context, why string) error {
	if _, replaying := ActiveModuleCallFromContext(ctx); !replaying {
		return nil
	}
	dagql.DeclineReuse(ctx)
	return fmt.Errorf("a read plan is not made again: %s", why)
}

// RefuseUnpinnedReplay is RefuseReplay for a lookup that the workspace's lock has no pin
// for, and that would record one. A plan records none, so what it looked up must not
// answer a call that has to. It may look it up where its calls have keys of its own:
// those of the client that it opened, or of its scope (dagql.WithPlanCacheScope).
func RefuseUnpinnedReplay(ctx context.Context, operation string) error {
	if dagql.InPlanCacheScope(ctx) {
		return nil
	}
	if own, ok := ctx.Value(planClientKey{}).(string); ok {
		if md, err := engine.ClientMetadataFromContext(ctx); err == nil && md.ClientID == own {
			return nil
		}
	}
	return RefuseReplay(ctx, operation+" would record a pin in the workspace lock")
}

// planClientKey is the ID of the client that a plan opened for its calls (replayClient).
type planClientKey struct{}

// RefusePlanClient is RefuseReplay for what only the client that a plan opened for its calls
// must not do, which has no host and is given no credentials. A field that a plan calls
// again (dagql.ReadMetadata.Repeatable) says so before it would read that client's host, or
// run what a module declares. What an SDK built into the engine declares may run
// (WithBuiltinSDK).
func RefusePlanClient(ctx context.Context, why string) error {
	if ofBuiltinSDK(ctx) || !ofPlanClient(ctx) {
		return nil
	}
	return RefuseReplay(ctx, why)
}

type builtinSDKKey struct{}

// WithBuiltinSDK is ctx for loading an SDK that is built into the engine. The modules that
// it is made of are the engine's own code, whoever asks for the SDK.
func WithBuiltinSDK(ctx context.Context) context.Context {
	return context.WithValue(ctx, builtinSDKKey{}, true)
}

// ofBuiltinSDK reports whether ctx is of the load of such an SDK.
func ofBuiltinSDK(ctx context.Context) bool {
	builtin, _ := ctx.Value(builtinSDKKey{}).(bool)
	return builtin
}

// ofPlanClient reports whether ctx is of a call that such a client makes, or of the work of
// one, whichever client the work goes on as.
func ofPlanClient(ctx context.Context) bool {
	return ctx.Value(planClientKey{}) != nil
}

// withPlanClient is ctx, a request of the client that a plan opened for its calls.
func withPlanClient(ctx context.Context) (context.Context, error) {
	md, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return context.WithValue(ctx, planClientKey{}, md.ClientID), nil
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
