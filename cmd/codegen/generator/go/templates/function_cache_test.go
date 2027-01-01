package templates

import (
	"fmt"
	"go/types"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/cmd/codegen/introspection"
)

func TestFunctionCachePragma(t *testing.T) {
	generated := func(pragma string, policies ...string) (string, error) {
		funcs := buildTestFuncs(t, "test", map[string]string{"main.go": `package main

type Test struct{}

// Plan plans.
//
// +cache="` + pragma + `"
func (t *Test) Plan(pkgs []string) string { return "" }
`})
		policy := &introspection.Type{Kind: introspection.TypeKindEnum, Name: "FunctionCachePolicy"}
		for _, name := range policies {
			policy.EnumValues = append(policy.EnumValues, introspection.EnumValue{Name: name})
		}
		funcs.fullSchema = &introspection.Schema{Types: introspection.Types{policy}}
		var typeDef string
		err := funcs.visitTypes(false, &visitorFuncs{
			RootVisitor: func(string) error { return nil },
			StructVisitor: func(_ *parseState, _ *types.Named, _ *types.TypeName, spec *parsedObjectType, _ *types.Struct) error {
				code, err := spec.TypeDefCode()
				typeDef = fmt.Sprintf("%#v", code)
				return err
			},
			IfaceVisitor: func(*parseState, *types.Named, *types.TypeName, *parsedIfaceType, *types.Interface) error { return nil },
			EnumVisitor:  func(*parseState, *types.Named, *types.TypeName, *parsedEnumType, *types.Basic) error { return nil },
		})
		return typeDef, err
	}

	for pragma, want := range map[string]string{
		"never":   "WithCachePolicy(dagger.FunctionCachePolicyNever)",
		"session": "WithCachePolicy(dagger.FunctionCachePolicyPerSession)",
		"lock":    "WithCachePolicy(dagger.FunctionCachePolicyLock)",
		"5m":      `WithCachePolicy(dagger.FunctionCachePolicyDefault, dagger.FunctionWithCachePolicyOpts{TimeToLive: "5m"})`,
	} {
		src, err := generated(pragma, "DEFAULT", "PER_SESSION", "NEVER", "LOCK")
		require.NoError(t, err)
		require.Contains(t, src, want)
	}

	// The API of an engine from before the policy.
	_, err := generated("lock", "DEFAULT", "PER_SESSION", "NEVER")
	require.ErrorContains(t, err, `cache pragma "lock" on Plan needs an engineVersion of v1.0.2 or later`)
}
