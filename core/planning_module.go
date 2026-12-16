package core

import (
	"context"
	"fmt"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/slog"
	"github.com/opencontainers/go-digest"
)

type planningModuleKey struct{}

// WithPlanningModule binds into ctx, for a run, the module load that a caller
// planned a check or generator through. A zero module binds nothing.
//
// A plan is shared by every caller whose receiver has the same implementation
// (see Module._implementationScoped), so its receiver holds the load of
// whichever caller planned first. The functions a run starts, and the
// +defaultPath arguments they and their dependencies resolve, read through
// that load's sources, which are the first planner's. Only an object labelled
// for one caller holds a load (see Check.__withAddress and
// Generator.__withWorkspace), and a run of it goes through that load instead
// (see planningServer).
func WithPlanningModule(ctx context.Context, mod dagql.ObjectResult[*Module]) context.Context {
	if mod.Self() == nil {
		return ctx
	}
	return context.WithValue(ctx, planningModuleKey{}, mod)
}

func planningModuleFromContext(ctx context.Context) (dagql.ObjectResult[*Module], bool) {
	mod, ok := ctx.Value(planningModuleKey{}).(dagql.ObjectResult[*Module])
	return mod, ok && mod.Self() != nil
}

// planningServer is the module server that a run of a plan's receiver goes
// through, and the receiver bound to that server's class.
//
// With a module load bound into ctx (see WithPlanningModule), that is the
// load's own copy of the receiver's module: the module in the load, or among
// its dependencies, with the same implementation. Without one, or when the load
// has no such module or can't be used, it is the receiver's own module, as it
// is for a plan that no label carries to a run. A load that can't be used is
// logged, and does not fail the run, as the run then goes where it went before
// loads were carried.
func planningServer(ctx context.Context, receiver dagql.ObjectResult[*ModuleObject]) (*dagql.Server, dagql.ObjectResult[*ModuleObject], error) {
	if load, ok := planningModuleFromContext(ctx); ok {
		srv, bound, used, err := serverInLoad(ctx, load, receiver)
		switch {
		case err == nil && used:
			return srv, bound, nil
		case err != nil && ctx.Err() != nil:
			return nil, receiver, err
		case err != nil:
			slog.WarnContext(ctx, "running in the plan's own module: the caller's load can't be used",
				"module", receiver.Self().Module.Self().Name(), "error", err)
		}
	}
	srv, err := dagqlServerForModule(ctx, receiver.Self().Module)
	return srv, receiver, err
}

// serverInLoad is planningServer's server and bound receiver in load, and
// whether load has the receiver's module to use.
func serverInLoad(ctx context.Context, load dagql.ObjectResult[*Module], receiver dagql.ObjectResult[*ModuleObject]) (_ *dagql.Server, _ dagql.ObjectResult[*ModuleObject], used bool, _ error) {
	mod, found, err := moduleInLoad(ctx, load, receiver.Self().Module)
	if err != nil || !found {
		return nil, receiver, false, err
	}
	srv, err := dagqlServerForModule(ctx, mod)
	if err != nil {
		return nil, receiver, false, err
	}
	// A receiver is bound to the class of the server that made it. The load's
	// own server runs the function with the load's module, as for any other
	// revision of a module (see RebindModuleObjectState).
	class, ok := srv.ObjectType(receiver.Self().TypeDef.Name)
	if !ok {
		return nil, receiver, false, fmt.Errorf("module %q has no type %q", mod.Self().Name(), receiver.Self().TypeDef.Name)
	}
	bound, err := class.New(receiver)
	if err != nil {
		return nil, receiver, false, fmt.Errorf("bind the receiver to the class of module %q: %w", mod.Self().Name(), err)
	}
	typed, ok := bound.(dagql.ObjectResult[*ModuleObject])
	if !ok {
		return nil, receiver, false, fmt.Errorf("a receiver bound to the class of module %q is a %T", mod.Self().Name(), bound)
	}
	return srv, typed, true, nil
}

// moduleInLoad finds the module in load, or among its dependencies, with the
// same implementation as want. It reports none when there is none, and when
// two have different contexts, as either would then read another's files: a
// wrong module is the fault a load is carried to avoid, and none is as before.
//
// Modules of one implementation share one source and so one context, whatever
// they are called. Two with different contexts take two dependencies of
// different roots that have the same path, files and origin.
func moduleInLoad(ctx context.Context, load, want dagql.ObjectResult[*Module]) (dagql.ObjectResult[*Module], bool, error) {
	var none dagql.ObjectResult[*Module]
	wanted, err := moduleImplementationDigest(ctx, want)
	if err != nil {
		return none, false, err
	}
	var matches []dagql.ObjectResult[*Module]
	seen := map[uint64]bool{}
	queue := []dagql.ObjectResult[*Module]{load}
	for len(queue) > 0 {
		mod := queue[0]
		queue = queue[1:]
		id, err := mod.ID()
		if err != nil {
			return none, false, err
		}
		if seen[id.EngineResultID()] {
			continue
		}
		seen[id.EngineResultID()] = true
		if mod.Self().Source.Valid && mod.Self().Source.Value.Self() != nil {
			have, err := moduleImplementationDigest(ctx, mod)
			if err != nil {
				return none, false, err
			}
			if have == wanted {
				matches = append(matches, mod)
			}
		}
		if mod.Self().Deps != nil {
			for _, dep := range mod.Self().Deps.Mods() {
				if res := dep.ModuleResult(); res.Self() != nil {
					queue = append(queue, res)
				}
			}
		}
	}
	if len(matches) == 0 {
		slog.DebugContext(ctx, "the caller's load has no module of the plan's implementation", "module", want.Self().Name())
		return none, false, nil
	}
	first, err := contextSourceResultID(matches[0])
	if err != nil {
		return none, false, err
	}
	for _, other := range matches[1:] {
		if id, err := contextSourceResultID(other); err != nil {
			return none, false, err
		} else if id != first {
			slog.WarnContext(ctx, "the caller's load has modules of the plan's implementation with different contexts",
				"module", want.Self().Name(), "modules", len(matches))
			return none, false, nil
		}
	}
	return matches[0], true, nil
}

// contextSourceResultID identifies the context a module's +defaultPath
// arguments resolve against: the result of its context source, or 0 for none.
func contextSourceResultID(mod dagql.ObjectResult[*Module]) (uint64, error) {
	source := mod.Self().ContextSource
	if !source.Valid || source.Value.Self() == nil {
		return 0, nil
	}
	id, err := source.Value.ID()
	if err != nil {
		return 0, fmt.Errorf("context source of module %q: %w", mod.Self().Name(), err)
	}
	return id.EngineResultID(), nil
}

// moduleImplementationDigest is the canonical identity of a module's
// implementation, which equal modules share wherever they are loaded.
func moduleImplementationDigest(ctx context.Context, mod dagql.ObjectResult[*Module]) (digest.Digest, error) {
	scoped, err := ImplementationScopedModule(ctx, mod)
	if err != nil {
		return "", err
	}
	return scoped.ContentPreferredDigest(ctx)
}
