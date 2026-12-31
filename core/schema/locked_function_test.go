package schema

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/dagql"
)

// An SDK defines the objects of a module before the module has a name, so which of them is the
// main one, the only one that can have a locked function, is known once they are in the one that
// has.
func TestModuleWithLockedFunction(t *testing.T) {
	t.Parallel()
	ctx, dag := newNestingTestServer(t, "")

	var str dagql.ObjectResult[*core.TypeDef]
	require.NoError(t, dag.Select(ctx, dag.Root(), &str,
		dagql.Selector{Field: "typeDef"},
		dagql.Selector{Field: "withKind", Args: []dagql.NamedInput{{Name: "kind", Value: core.TypeDefKindString}}},
	))
	var plan dagql.ObjectResult[*core.Function]
	require.NoError(t, dag.Select(ctx, dag.Root(), &plan,
		dagql.Selector{Field: "function", Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String("plan")}, {Name: "returnType", Value: idInput(str)},
		}},
		dagql.Selector{Field: "withCachePolicy", Args: []dagql.NamedInput{{Name: "policy", Value: core.FunctionCachePolicyLock}}},
	))
	var obj dagql.ObjectResult[*core.TypeDef]
	require.NoError(t, dag.Select(ctx, dag.Root(), &obj,
		dagql.Selector{Field: "typeDef"},
		dagql.Selector{Field: "withObject", Args: []dagql.NamedInput{{Name: "name", Value: dagql.String("Packages")}}},
		dagql.Selector{Field: "withFunction", Args: []dagql.NamedInput{{Name: "function", Value: idInput(plan)}}},
	))
	var defined dagql.ObjectResult[*core.Module]
	require.NoError(t, dag.Select(ctx, dag.Root(), &defined,
		dagql.Selector{Field: "module"},
		dagql.Selector{Field: "withObject", Args: []dagql.NamedInput{{Name: "object", Value: idInput(obj)}}},
	))

	query, err := core.CurrentQuery(ctx)
	require.NoError(t, err)
	// The definition is added to the module in a call of the engine's.
	ctx = dagql.ContextWithCall(core.ContextWithQuery(ctx, query), &dagql.ResultCall{
		Kind: dagql.ResultCallKindSynthetic, SyntheticOp: "as-module", Type: dagql.NewResultCallType((&core.Module{}).Type()),
	})
	for name, fails := range map[string]string{"packages": "", "other": "main object"} {
		mod := query.NewModule()
		mod.NameField, mod.OriginalName = name, name
		mod.Source = dagql.NonNull(objectResult(t, dag, "source", &core.ModuleSource{}))
		_, err := withNamespacedDefinition(ctx, mod, defined.Self(), name)
		if fails == "" {
			require.NoError(t, err, name)
		} else {
			require.ErrorContains(t, err, fails, name)
		}
	}
}
