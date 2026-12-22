package core

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
)

func TestSchemaOverlayDefaultValueDoesNotCoerce(t *testing.T) {
	for _, tc := range []struct {
		kind  TypeDefKind
		value any
		fits  bool
	}{
		{TypeDefKindInteger, json.Number("8"), true},
		{TypeDefKindInteger, "8", false},
		{TypeDefKindInteger, json.Number("1.5"), false},
		{TypeDefKindFloat, json.Number("1.5"), true},
		{TypeDefKindFloat, "1.5", false},
		{TypeDefKindBoolean, true, true},
		{TypeDefKindBoolean, "true", false},
		{TypeDefKindString, "x", true},
		{TypeDefKindString, json.Number("8"), false},
	} {
		_, err := (&Module{}).schemaOverlayDefaultValue(&TypeDef{Kind: tc.kind}, tc.value)
		require.Equal(t, tc.fits, err == nil, "%s %#v: %v", tc.kind, tc.value, err)
	}
}

func TestSchemaOverlayEntryNeedsAFunction(t *testing.T) {
	err := (&Module{NameField: "prefs"}).ApplySchemaOverlay(t.Context(), nil, []workspace.SchemaOverlayEntry{
		{Object: "Prefs", Argument: "jobs", DefaultValue: json.Number("8")},
	}, false)
	require.EqualError(t, err, "modules.prefs.schema-overlay[0]: function is required: a constructor argument takes a module setting instead")
}

func TestMayNameObject(t *testing.T) {
	overlay := func(value any) workspace.ModuleDefaults {
		return workspace.ModuleDefaults{SchemaOverlay: []workspace.SchemaOverlayEntry{{DefaultValue: value}}}
	}
	require.True(t, mayNameObject(overlay("env://TOKEN")))
	require.True(t, mayNameObject(overlay([]any{"./a", "./b"})))
	require.False(t, mayNameObject(overlay(json.Number("8"))))
	require.False(t, mayNameObject(overlay([]any{true})))
	require.True(t, mayNameObject(workspace.ModuleDefaults{Settings: map[string]any{"jobs": int64(8), "token": "env://TOKEN"}}))
	require.False(t, mayNameObject(workspace.ModuleDefaults{Settings: map[string]any{"jobs": int64(8), "race": true}}))
}

// A client's schema holds no overlay default: the engine fills it when a call
// omits the argument, as dagql fills the default that the schema would hold.
func TestSchemaOverlayFillsAScalarAsTheSchemaWould(t *testing.T) {
	fn := fillTestFunction(t, &Module{SchemaOverlay: []workspace.SchemaOverlayEntry{
		{Object: "Prefs", Function: "build", Argument: "platform", DefaultValue: "linux/aarch64"},
		{Object: "Prefs", Function: "build", Argument: "config", DefaultValue: `{"a":1}`},
	}}, "build", map[string]string{"platform": "Platform", "config": "JSON"})
	require.Equal(t, map[string]string{
		"platform": `"linux/arm64"`,
		"config":   `"{\"a\":1}"`,
	}, fillTestInputs(t, fn))
}

func TestSchemaOverlayRejectsAnExplicitNull(t *testing.T) {
	fn := fillTestFunction(t, &Module{SchemaOverlay: []workspace.SchemaOverlayEntry{
		{Object: "Prefs", Function: "build", Argument: "platform", DefaultValue: "linux/arm64"},
	}}, "build", map[string]string{"platform": "Platform"})
	null := dagql.DynamicOptional{Elem: fn.args["platform"].metadata.TypeDef.Self().ToInput()}
	err := fn.DynamicInputsForCall(t.Context(), nil, map[string]dagql.Input{"platform": null}, "", &dagql.CallRequest{
		ResultCall: &dagql.ResultCall{Args: []*dagql.ResultCallArg{{Name: "platform"}}},
	})
	require.ErrorContains(t, err, `argument "platform" cannot be null`)
}

func TestSchemaOverlayConfigValue(t *testing.T) {
	dag := newCoreDagqlServerForTest(t, &Query{})
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*TypeDef]{Typed: &TypeDef{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*ListTypeDef]{Typed: &ListTypeDef{}}))
	ints := &TypeDef{Kind: TypeDefKindList, AsList: dagql.NonNull(fillTestResult(t, dag, &ListTypeDef{
		ElementTypeDef: fillTestResult(t, dag, &TypeDef{Kind: TypeDefKindInteger}),
	}))}
	for _, tc := range []struct {
		typeDef *TypeDef
		value   any
		want    any
	}{
		{&TypeDef{Kind: TypeDefKindInteger}, JSON("8"), int64(8)},
		{&TypeDef{Kind: TypeDefKindFloat}, JSON("1"), float64(1)},
		{&TypeDef{Kind: TypeDefKindBoolean}, JSON("true"), true},
		{&TypeDef{Kind: TypeDefKindString}, JSON(`"a,b"`), "a,b"},
		{ints, JSON("[3]"), []any{int64(3)}},
	} {
		got, err := schemaOverlayConfigValue(tc.typeDef, tc.value)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	_, err := schemaOverlayConfigValue(ints, JSON(`["one"]`))
	require.Error(t, err)
}

// greeterTestModule is the greeter module. Greeter, its main object, takes a
// greeting and has hello(name, config); Loud, whose original name is not
// prefixed with the module's, has shout(name).
func greeterTestModule(t *testing.T) *Module {
	t.Helper()
	dag := newCoreDagqlServerForTest(t, &Query{})
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*TypeDef]{Typed: &TypeDef{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*ScalarTypeDef]{Typed: &ScalarTypeDef{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*ObjectTypeDef]{Typed: &ObjectTypeDef{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*Function]{Typed: &Function{}}))
	dag.InstallObject(dagql.NewClass(dag, dagql.ClassOpts[*FunctionArg]{Typed: &FunctionArg{}}))
	str := fillTestResult(t, dag, &TypeDef{Kind: TypeDefKindString})
	jsonDef := fillTestResult(t, dag, (&TypeDef{}).WithScalar(fillTestResult(t, dag, NewScalarTypeDef("JSON", ""))))
	arg := func(name string, typeDef dagql.ObjectResult[*TypeDef]) dagql.ObjectResult[*FunctionArg] {
		return fillTestResult(t, dag, &FunctionArg{Name: name, OriginalName: name, TypeDef: typeDef})
	}
	fn := func(name string, args ...dagql.ObjectResult[*FunctionArg]) dagql.ObjectResult[*Function] {
		return fillTestResult(t, dag, &Function{Name: name, OriginalName: name, Args: args})
	}
	object := func(obj *ObjectTypeDef) dagql.ObjectResult[*TypeDef] {
		return fillTestResult(t, dag, &TypeDef{Kind: TypeDefKindObject, AsObject: dagql.NonNull(fillTestResult(t, dag, obj))})
	}
	return &Module{
		NameField:    "greeter",
		OriginalName: "greeter",
		ObjectDefs: dagql.ObjectResultArray[*TypeDef]{
			object(&ObjectTypeDef{
				Name:         "Greeter",
				OriginalName: "Greeter",
				Constructor:  dagql.NonNull(fn("", arg("greeting", str))),
				Functions:    dagql.ObjectResultArray[*Function]{fn("hello", arg("name", str), arg("config", jsonDef))},
			}),
			object(&ObjectTypeDef{
				Name:         "GreeterLoud",
				OriginalName: "Loud",
				Functions:    dagql.ObjectResultArray[*Function]{fn("shout", arg("name", str))},
			}),
		},
	}
}

func TestLegacyCustomizationOverlayNeedsTheFunction(t *testing.T) {
	_, err := greeterTestModule(t).LegacyCustomizationOverlay(nil, &modules.ModuleConfigArgument{
		Function: []string{"build"}, Argument: "tag", Default: "latest",
	})
	require.EqualError(t, err, `function "build" not found`)
}

func TestLegacyCustomizationOverlayRoundTrips(t *testing.T) {
	mod := greeterTestModule(t)
	for _, tc := range []struct {
		argument string
		value    string
		want     any
	}{
		{"config", `{"a":1,"b":["x"]}`, `{"a":1,"b":["x"]}`},
		{"name", "a\x1b\vb", "a\x1b\vb"},
	} {
		entry, err := mod.LegacyCustomizationOverlay(nil, &modules.ModuleConfigArgument{
			Function: []string{"hello"}, Argument: tc.argument, Default: tc.value,
		})
		require.NoError(t, err)
		data, err := workspace.AppendSchemaOverlayEntry(nil, "greeter", entry)
		require.NoError(t, err)
		cfg, err := workspace.ParseConfig(data)
		require.NoError(t, err)
		require.Equal(t, tc.want, cfg.Modules["greeter"].SchemaOverlay[0].DefaultValue)
	}
}
