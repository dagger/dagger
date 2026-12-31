package templates

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// The engine is told the default of a list only for a locked function.
func TestLockedFunctionRegistersListDefaults(t *testing.T) {
	t.Parallel()
	c := &entrypointFuncCtx{module: &TypedefModule{Enums: map[string]*TypedefEnum{
		"Arch": {Name: "Arch", Values: map[string]*TypedefEnumValue{"Arm": {Name: "Arm", Value: "arm64"}}},
	}}}
	fn := &TypedefFunction{
		Name:       "plan",
		ReturnType: &TypedefType{Kind: KindString},
		Arguments: []*TypedefArgument{{
			Name:         "packages",
			Type:         &TypedefType{Kind: KindList, TypeDef: &TypedefType{Kind: KindString}},
			DefaultValue: json.RawMessage(`["git","curl"]`),
		}, {
			Name:         "arches",
			Type:         &TypedefType{Kind: KindList, TypeDef: &TypedefType{Kind: KindEnum, Name: "Arch"}},
			DefaultValue: json.RawMessage(`["arm64"]`),
		}},
	}
	const registered = `defaultValue: JSON.stringify(["git","curl"])`

	fn.Cache = "session"
	require.NotContains(t, c.renderFunctionExpr(fn), registered)
	require.Contains(t, c.renderFunctionExpr(fn), ".withOptional(true)")

	fn.Cache = "lock"
	require.Contains(t, c.renderFunctionExpr(fn), registered)
	require.Contains(t, c.renderFunctionExpr(fn), `defaultValue: JSON.stringify(["Arm"])`)
	require.Contains(t, c.renderFunctionExpr(fn), ".withCachePolicy(FunctionCachePolicy.Lock)")
}
