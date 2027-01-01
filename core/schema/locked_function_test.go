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
	var arch, arches dagql.ObjectResult[*core.TypeDef]
	require.NoError(t, dag.Select(ctx, dag.Root(), &arch,
		dagql.Selector{Field: "typeDef"},
		dagql.Selector{Field: "withEnum", Args: []dagql.NamedInput{{Name: "name", Value: dagql.String("Arch")}}},
		dagql.Selector{Field: "withEnumMember", Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String("Arm")}, {Name: "value", Value: dagql.String("arm64")},
		}},
	))
	require.NoError(t, dag.Select(ctx, dag.Root(), &arches,
		dagql.Selector{Field: "typeDef"},
		dagql.Selector{Field: "withListOf", Args: []dagql.NamedInput{{Name: "elementType", Value: idInput(arch)}}},
	))
	for name, value := range map[string]string{"arches": `["Arm"]`, "named": `["ARM"]`, "none": `null`} {
		require.NoError(t, dag.Select(ctx, plan, &plan, dagql.Selector{Field: "withArg", Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(name)}, {Name: "typeDef", Value: idInput(arches)}, {Name: "defaultValue", Value: core.JSON(value)},
		}}))
	}
	var obj dagql.ObjectResult[*core.TypeDef]
	require.NoError(t, dag.Select(ctx, dag.Root(), &obj,
		dagql.Selector{Field: "typeDef"},
		dagql.Selector{Field: "withObject", Args: []dagql.NamedInput{{Name: "name", Value: dagql.String("Packages")}}},
		dagql.Selector{Field: "withFunction", Args: []dagql.NamedInput{{Name: "function", Value: idInput(plan)}}},
	))
	var defined dagql.ObjectResult[*core.Module]
	require.NoError(t, dag.Select(ctx, dag.Root(), &defined,
		dagql.Selector{Field: "module"},
		dagql.Selector{Field: "withEnum", Args: []dagql.NamedInput{{Name: "enum", Value: idInput(arch)}}},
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
		mod, err := withNamespacedDefinition(ctx, mod, defined.Self(), name)
		if fails != "" {
			require.ErrorContains(t, err, fails, name)
			continue
		}
		require.NoError(t, err, name)
		main, ok := mod.MainObject()
		require.True(t, ok)
		defaults := map[string]string{}
		for _, arg := range main.Functions[0].Self().Args {
			defaults[arg.Self().Name] = string(arg.Self().DefaultValue)
		}
		require.Equal(t, map[string]string{"arches": `["ARM"]`, "named": `["ARM"]`, "none": `null`}, defaults,
			"the members of an enum in the default of a list have the names that they have in the API")
	}
}
