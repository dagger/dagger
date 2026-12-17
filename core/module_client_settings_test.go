package core

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
)

func fillTestResult[T dagql.Typed](t *testing.T, dag *dagql.Server, self T) dagql.ObjectResult[T] {
	t.Helper()
	res, err := dagql.NewObjectResultForCall(self, dag, &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: "fill_test",
		Type:        dagql.NewResultCallType(self.Type()),
	})
	require.NoError(t, err)
	return res
}

// fillTestFunction is the function name of Prefs, the main object of mod,
// with an optional argument of each scalar type that scalars names by
// argument. Its arguments convert as PrimitiveType does, so a call input is
// the value as the argument's decoder gives it.
func fillTestFunction(t *testing.T, mod *Module, name string, scalars map[string]string) *ModuleFunction {
	t.Helper()
	dag := newCoreDagqlServerForTest(t, &Query{})
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*Module]{Typed: &Module{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*TypeDef]{Typed: &TypeDef{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*ScalarTypeDef]{Typed: &ScalarTypeDef{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*FunctionArg]{Typed: &FunctionArg{}}))
	fn := &Function{Name: name, OriginalName: name}
	args := map[string]*UserModFunctionArg{}
	for argName, scalar := range scalars {
		typeDef := (&TypeDef{}).WithScalar(fillTestResult(t, dag, NewScalarTypeDef(scalar, ""))).WithOptional(true)
		arg := &FunctionArg{Name: argName, OriginalName: argName, TypeDef: fillTestResult(t, dag, typeDef)}
		fn.Args = append(fn.Args, fillTestResult(t, dag, arg))
		args[argName] = &UserModFunctionArg{metadata: arg, modType: &PrimitiveType{Def: typeDef}}
	}
	mod.NameField, mod.OriginalName = "prefs", "prefs"
	return &ModuleFunction{
		mod:      fillTestResult(t, dag, mod),
		objDef:   &ObjectTypeDef{Name: "Prefs", OriginalName: "Prefs"},
		metadata: fn,
		args:     args,
	}
}

func fillTestInputs(t *testing.T, fn *ModuleFunction) map[string]string {
	t.Helper()
	inputs, err := fn.setCallInputs(t.Context(), &CallOpts{})
	require.NoError(t, err)
	values := map[string]string{}
	for _, input := range inputs {
		values[input.Name] = string(input.Value)
	}
	return values
}

// A client's schema holds no setting: the engine fills the value when a call
// omits it, as dagql fills a default that the schema holds.
func TestClientSettingFillsAScalarAsTheSchemaWould(t *testing.T) {
	fn := fillTestFunction(t, &Module{
		WorkspaceConfig:    map[string]any{"platform": "linux/aarch64"},
		ClientSettingNames: []string{"platform"},
	}, "", map[string]string{"platform": "Platform"})
	require.Equal(t, map[string]string{"platform": `"linux/arm64"`}, fillTestInputs(t, fn))
}

// An explicit null would reach a module that declared the argument non-null.
func TestClientSettingRejectsAnExplicitNull(t *testing.T) {
	fn := fillTestFunction(t, &Module{
		WorkspaceConfig:    map[string]any{"platform": "linux/arm64"},
		ClientSettingNames: []string{"platform"},
	}, "", map[string]string{"platform": "Platform"})
	null := dagql.DynamicOptional{Elem: fn.args["platform"].metadata.TypeDef.Self().ToInput()}
	err := fn.DynamicInputsForCall(t.Context(), nil, map[string]dagql.Input{"platform": null}, "", &dagql.CallRequest{
		ResultCall: &dagql.ResultCall{Args: []*dagql.ResultCallArg{{Name: "platform"}}},
	})
	require.ErrorContains(t, err, `argument "platform" cannot be null`)
}
