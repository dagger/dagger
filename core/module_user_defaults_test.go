package core

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
)

func TestUserDefaultTargets(t *testing.T) {
	mod := greeterTestModule(t)
	targetNames := func(defaults *EnvFile) []string {
		targets, err := mod.UserDefaultTargets(t.Context(), defaults)
		require.NoError(t, err)
		var names []string
		for _, target := range targets {
			fn := ""
			if target.Function != nil {
				fn = target.Function.OriginalName
			}
			names = append(names, target.Object.OriginalName+"."+fn+"."+target.Arg.OriginalName)
		}
		return names
	}
	dag := newCoreDagqlServerForTest(t, &Query{})
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*Module]{Typed: &Module{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*ModuleSource]{Typed: &ModuleSource{}}))
	runtimeNames := func(defaults *EnvFile) []string {
		mod.Source = dagql.NonNull(fillTestResult(t, dag, &ModuleSource{UserDefaults: defaults}))
		modResult := fillTestResult(t, dag, mod)
		var names []string
		for _, objDef := range mod.ObjectDefs {
			obj := objDef.Self().AsObject.Value.Self()
			fns := obj.Functions
			if obj.Constructor.Valid {
				fns = append(dagql.ObjectResultArray[*Function]{obj.Constructor.Value}, fns...)
			}
			for _, fn := range fns {
				fnDefaults, err := (&ModuleFunction{mod: modResult, objDef: obj, metadata: fn.Self()}).UserDefaults(t.Context())
				require.NoError(t, err)
				for _, arg := range fn.Self().Args {
					_, ok, err := fnDefaults.LookupCaseInsensitive(t.Context(), arg.Self().Name)
					require.NoError(t, err)
					if ok {
						names = append(names, obj.OriginalName+"."+fn.Self().OriginalName+"."+arg.Self().OriginalName)
					}
				}
			}
		}
		return names
	}
	for _, tc := range []struct {
		variable string
		want     []string
	}{
		{"GREETING", []string{"Greeter..greeting"}},
		{"HELLO_NAME", []string{"Greeter.hello.name"}},
		{"hello_name", []string{"Greeter.hello.name"}},
		{"LOUD_SHOUT_NAME", []string{"Loud.shout.name"}},
		{"NAME", nil},
		{"GREETER_GREETING", nil},
	} {
		defaults := NewEnvFile(false).WithVariable(tc.variable, "")
		require.Equal(t, tc.want, targetNames(defaults), tc.variable)
		require.Equal(t, tc.want, runtimeNames(defaults), tc.variable)
	}

	prefixed, err := NewEnvFile(false).WithVariable("GREETER_HELLO_NAME", "").Namespace(t.Context(), "greeter")
	require.NoError(t, err)
	require.Equal(t, []string{"Greeter.hello.name"}, targetNames(prefixed))
}

func TestUserInputValue(t *testing.T) {
	mod := &Module{}
	for _, tc := range []struct {
		kind  TypeDefKind
		input string
		want  any
	}{
		{TypeDefKindString, "a,b", "a,b"},
		{TypeDefKindInteger, "8", 8},
		{TypeDefKindBoolean, "true", JSON("true")},
		{TypeDefKindObject, "./src", "./src"},
	} {
		got, err := mod.UserInputValue(&TypeDef{Kind: tc.kind}, tc.input)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	_, err := mod.UserInputValue(&TypeDef{Kind: TypeDefKindInteger}, "eight")
	require.Error(t, err)
	_, err = mod.UserInputValue(&TypeDef{Kind: TypeDefKindBoolean}, "yes")
	require.Error(t, err)
}
