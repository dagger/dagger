package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/util/hashutil"
)

// The fields of a module object are collected as its SDK returned them, and
// what a function returns as the results made of that. The two are one content.
func TestAnSDKValueIsCollectedAsItsResultIs(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	mod := r.moduleOf("holder", "one", map[string]bool{})
	def := mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()

	typeDef := func(kind TypeDefKind) dagql.ObjectResult[*TypeDef] {
		return newTypeDefDetachedResult(t, r.f.dag, "sdk-value-"+string(kind), &TypeDef{Kind: kind})
	}
	primitive := func(kind TypeDefKind) ModType { return &PrimitiveType{Def: &TypeDef{Kind: kind}} }
	list := func(elem ModType) ModType {
		return &ListType{Elem: typeDef(TypeDefKindString), Underlying: elem}
	}
	optional := func(inner ModType) ModType {
		return &NullableType{InnerDef: typeDef(TypeDefKindString), Inner: inner}
	}
	str := primitive(TypeDefKindString)
	// the inner type of an optional primitive is made of the optional definition
	optionalStr := optional(&PrimitiveType{Def: (&TypeDef{Kind: TypeDefKindString}).WithOptional(true)})
	object := &ModuleObjectType{mod: mod, typeDef: def}

	enumDef := NewEnumTypeDef("Color", "", dagql.ObjectResult[*SourceMap]{})
	enumDef.Members = append(enumDef.Members, newTypeDefDetachedResult(t, r.f.dag, "sdk-value-red",
		NewEnumMemberTypeDef("Red", "red", "", nil, dagql.ObjectResult[*SourceMap]{})))
	enumMod := newTypeDefDetachedResult(t, r.f.dag, "sdk-value-enum-module", &Module{EnumDefs: dagql.ObjectResultArray[*TypeDef]{
		newTypeDefDetachedResult(t, r.f.dag, "sdk-value-enum-type", (&TypeDef{}).WithEnumTypeDef(
			newTypeDefDetachedResult(t, r.f.dag, "sdk-value-enum", enumDef))),
	}})
	enum := &ModuleEnumType{mod: enumMod, typeDef: enumDef}

	inline := map[string]any{"message": "hello", "private": []any{1, "two", nil}}
	held := r.publish(r.object(mod, map[string]any{"message": "held"}))
	heldID, err := held.ID()
	require.NoError(t, err)
	encoded, err := heldID.Encode()
	require.NoError(t, err)

	ctx := dagql.ContextWithCall(r.ctx, moduleObjectTestSyntheticCall("sdk-value", held.Self()))
	digests := map[string]string{}
	for _, tc := range []struct {
		name  string
		typ   ModType
		value any
	}{
		{"string", str, "a"},
		{"null string", str, nil},
		{"integer", primitive(TypeDefKindInteger), 3},
		{"float", primitive(TypeDefKindFloat), 1.5},
		{"boolean", primitive(TypeDefKindBoolean), true},
		{"void", primitive(TypeDefKindVoid), nil},
		{"optional string", optionalStr, "a"},
		{"absent optional string", optionalStr, nil},
		{"enum", enum, "Red"},
		{"null enum", enum, nil},
		{"null list", list(str), nil},
		{"list", list(str), []any{"a", "b"}},
		{"list with a null string", list(str), []any{"a", nil}},
		{"list of optional strings", list(optionalStr), []any{nil, "a", nil}},
		{"list of enums and nulls", list(enum), []any{nil, "Red", nil}},
		{"list of lists", list(list(str)), []any{[]any{"a"}, nil, []any{}, []any{"b", "c"}}},
		{"optional empty list", optional(list(str)), []any{}},
		{"inline object", object, inline},
		{"object by its ID", object, encoded},
		{"object by its result", object, held},
		{"null object", object, nil},
		{"optional object", optional(object), inline},
		{"optional object by its result", optional(object), held},
		{"list of objects and nulls", list(object), []any{inline, nil, held, encoded, nil}},
		{"list of optional objects", list(optional(object)), []any{nil, inline, held}},
	} {
		direct := NewCollectedContent(new(dagql.HeldDigests))
		require.NoError(t, direct.collectSDKResult(r.ctx, tc.typ, tc.value), tc.name)
		converted, err := tc.typ.ConvertFromSDKResult(ctx, tc.value)
		require.NoError(t, err, tc.name)
		ofResult := NewCollectedContent(new(dagql.HeldDigests))
		require.NoError(t, tc.typ.CollectContent(ctx, converted, ofResult), tc.name)
		require.Equal(t, ofResult.Digest(), direct.Digest(), tc.name)
		digests[tc.name] = direct.Digest().String()

		// What the walk describes of the value (DescribeModuleObject) is the same
		// too, and describing it changes no digest.
		describe := func(collect func(*CollectedContent) error) string {
			content := NewCollectedContent(new(dagql.HeldDigests))
			content.describer = &contentDescriber{}
			content.describer.open = &content.describer.root
			require.NoError(t, collect(content), tc.name)
			require.Equal(t, direct.Digest(), content.Digest(), "%s: describing changes no digest", tc.name)
			encoded, err := json.Marshal(content.describer.root.literal())
			require.NoError(t, err, tc.name)
			return string(encoded)
		}
		require.Equal(t,
			describe(func(content *CollectedContent) error { return tc.typ.CollectContent(ctx, converted, content) }),
			describe(func(content *CollectedContent) error { return content.collectSDKResult(r.ctx, tc.typ, tc.value) }),
			tc.name)
	}
	require.Equal(t, digests["object by its result"], digests["object by its ID"])
	require.NotEqual(t, digests["list"], digests["list with a null string"])
	require.NotEqual(t, digests["inline object"], digests["object by its result"])

	for name, value := range map[string]any{"a string for a list": "a", "an unknown enum member": []any{"Blue"}} {
		require.Error(t, NewCollectedContent(new(dagql.HeldDigests)).collectSDKResult(r.ctx, list(enum), value), name)
	}
}

// Text is collected as its JSON, whether or not encoding it changes it.
func TestTextIsCollectedAsItsJSON(t *testing.T) {
	t.Parallel()
	texts := []string{"", "TestCreate/with_a_name", strings.Repeat("a long text ", 1000), "é", "a\xffb", "\u2028"}
	for c := range 256 {
		texts = append(texts, "a"+string([]byte{byte(c)})+"b")
	}
	for _, text := range texts {
		encoded, err := json.Marshal(text)
		require.NoError(t, err)
		want := hashutil.NewHasher().WithBytes(encoded...).DigestAndClose()
		for _, value := range []any{text, dagql.String(text)} {
			content := NewCollectedContent(new(dagql.HeldDigests))
			require.NoError(t, content.CollectJSONable(value))
			require.Equal(t, want, content.Digest().String(), "%T %q", value, text)
		}
	}
}

// An object that two fields of a receiver hold is walked once. What the plan
// has of it is what it has of two equal objects: the content, the places, and
// whether there is a plan at all.
func TestAnObjectHeldTwiceIsCollectedAsTwoEqualOnesAre(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	r.f.dag.InstallObject(dagql.NewClass(r.f.dag, dagql.ClassOpts[*Workspace]{Typed: &Workspace{}}))
	installed := map[string]bool{}
	mod, dep := r.moduleOf("holder", "one", installed), r.moduleOf("dep", "one", installed)
	static, err := mod.Self().StaticImplementationDigest(r.ctx)
	require.NoError(t, err)
	collect := func(fields map[string]any) (digest string, places []uint64, uncheckable bool) {
		t.Helper()
		content := NewCollectedContent(new(dagql.HeldDigests))
		content.moduleDigests[mod.Self()] = scopedModule{digest: static}
		content.held = &heldObjects{}
		typ := &ModuleObjectType{mod: mod, typeDef: mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()}
		require.NoError(t, typ.CollectContent(r.ctx, r.object(mod, fields), content))
		for _, place := range content.held.results {
			places = append(places, resultID(t, place))
		}
		return content.Digest().String(), places, content.held.uncheckable
	}

	ws, later := r.workspaceOfSource(&WorkspaceSourceGitRef{}), r.workspaceOfSource(&WorkspaceSourceGitRef{})
	onHost := r.workspaceOfSource(NewWorkspaceSourceClientLocal("/src"))
	depObj := r.published(dep)
	wsID, depID, laterID := resultID(t, ws), resultID(t, depObj), resultID(t, later)
	for name, tc := range map[string]struct {
		fields      map[string]any
		places      []uint64
		uncheckable bool
	}{
		"nothing":                     {map[string]any{"name": "a"}, []uint64{laterID}, false},
		"a workspace":                 {map[string]any{"ws": ws}, []uint64{wsID, laterID}, false},
		"a client's workspace":        {map[string]any{"ws": onHost}, []uint64{laterID}, true},
		"an object of another module": {map[string]any{"dep": depObj}, []uint64{depID, laterID}, true},
		"both":                        {map[string]any{"a": depObj, "b": ws}, []uint64{depID, wsID, laterID}, true},
		"an object that holds both": {
			map[string]any{"in": r.publish(r.object(mod, map[string]any{"a": depObj, "b": ws}))}, []uint64{depID, wsID, laterID}, true},
	} {
		one, other := r.publish(r.object(mod, tc.fields)), r.publish(r.object(mod, tc.fields))
		require.NotEqual(t, resultID(t, one), resultID(t, other), name)
		ofTwo, placesOfTwo, uncheckable := collect(map[string]any{"left": one, "right": other, "z": later})
		require.Equal(t, tc.places, placesOfTwo, name)
		require.Equal(t, tc.uncheckable, uncheckable, name)
		ofOne, placesOfOne, uncheckable := collect(map[string]any{"left": one, "right": one, "z": later})
		require.Equal(t, tc.places, placesOfOne, name)
		require.Equal(t, tc.uncheckable, uncheckable, name)
		require.Equal(t, ofTwo, ofOne, name)
	}
}

// The hook plans a call on a receiver that holds an object of another module,
// which is a slot of the plan. It plans none where the receiver holds that
// object in two places, and keeps one place for it however many there are.
func TestAReceiverHoldingAnotherModulesObjectTwiceHasNoPlan(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	installed := map[string]bool{}
	mod, dep := r.moduleOf("holder", "one", installed), r.moduleOf("dep", "one", installed)
	ctx := dagql.ContextWithServer(r.ctx, r.f.dag)
	hook := r.hook(mod)
	hook.fn.metadata.ReturnType = newTypeDefDetachedResult(t, r.f.dag, "held-twice-return", &TypeDef{Kind: TypeDefKindString})
	prepare := func(receiver dagql.AnyResult) *dagql.ReadPlanCall {
		t.Helper()
		planned, err := hook.Prepare(ctx, &dagql.CallRequest{ResultCall: &dagql.ResultCall{
			Kind:     dagql.ResultCallKindField,
			Field:    "check",
			Receiver: &dagql.ResultCallRef{ResultID: resultID(t, receiver)},
		}})
		require.NoError(t, err)
		return planned
	}

	depObj := r.published(dep)
	held := r.publish(r.object(mod, map[string]any{"dep": depObj}))
	planned := prepare(held)
	require.NotNil(t, planned)
	require.Len(t, planned.Slots, 2)
	require.Equal(t, resultID(t, held), resultID(t, planned.Slots[0]))
	require.Equal(t, resultID(t, depObj), resultID(t, planned.Slots[1]))
	require.Nil(t, prepare(r.publish(r.object(mod, map[string]any{"left": depObj, "right": depObj}))))

	// Each object holds the one before twice, which is 2^12 places of depObj.
	for range 12 {
		held = r.publish(r.object(mod, map[string]any{"left": held, "right": held}))
	}
	content := NewCollectedContent(new(dagql.HeldDigests))
	content.held = &heldObjects{}
	require.NoError(t, (&ModuleObjectType{mod: mod, typeDef: held.Self().TypeDef}).CollectContent(ctx, held, content))
	require.Len(t, content.held.results, 1)
	require.Nil(t, prepare(held))
}

// An object is hashed under the digest its module counts by where it is met,
// which changes once an object of that module is met as another module's
// (collectHeld). So one that is met before and after is the content that two
// equal ones are, and so is an object that holds it.
func TestAnObjectMetAsItsOwnAndAsAnotherModulesIsCollectedAsTwoEqualOnesAre(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	installed := map[string]bool{}
	// one module that is loaded twice, whose objects are each other's own
	mod, again := r.moduleOf("holder", "one", installed), r.moduleOf("holder", "one", installed)
	dep := r.moduleOf("dep", "one", installed)
	static, err := mod.Self().StaticImplementationDigest(r.ctx)
	require.NoError(t, err)
	holding := func(held dagql.AnyResult) dagql.AnyResult {
		return r.publish(r.object(again, map[string]any{"held": held}))
	}

	one := r.published(again)
	for name, pair := range map[string][2]dagql.AnyResult{
		"the object":            {one, r.published(again)},
		"an object that has it": {holding(one), holding(one)},
	} {
		collect := func(nested dagql.AnyResult) string {
			t.Helper()
			later := r.publish(r.object(dep, map[string]any{"nested": nested}))
			receiver := r.object(mod, map[string]any{"first": pair[0], "later": later})
			content := NewCollectedContent(new(dagql.HeldDigests))
			content.moduleDigests[mod.Self()] = scopedModule{digest: static}
			content.held = &heldObjects{}
			typ := &ModuleObjectType{mod: mod, typeDef: receiver.Self().TypeDef}
			require.NoError(t, typ.CollectContent(r.ctx, receiver, content))
			require.False(t, content.held.uncheckable, name)
			require.Len(t, content.held.results, 2, name)
			return content.Digest().String()
		}
		require.NotEqual(t, resultID(t, pair[0]), resultID(t, pair[1]), name)
		require.Equal(t, collect(pair[1]), collect(pair[0]), name)
	}
}

// A walk counts the objects of a module by the digest its codeOf gives the
// module, wherever it meets them: in the object itself, in an inline object, in
// the object a field holds, and in one it holds twice, which a walk that keeps
// the objects it met (CollectedContent.objects) does not walk again. So the
// objects of a module at two commits are one content where codeOf is the code
// without the commit (checkObservation.codeWithoutCommit), and two where it is
// the code at the commit.
func TestAnObjectIsCollectedByTheCodeItsWalkGivesItsModule(t *testing.T) {
	t.Parallel()
	r := newRebindFixture(t)
	installed := map[string]bool{}
	first, second := r.moduleOf("holder", "one", installed), r.moduleOf("holder", "two", installed)
	atCommit := map[*Module]digest.Digest{first.Self(): "code at one", second.Self(): "code at two"}
	withoutCommit := map[*Module]digest.Digest{first.Self(): "code", second.Self(): "code"}

	// the walks of the objects of mod, which one holds, and of an inline one
	collect := func(mod dagql.ObjectResult[*Module], code map[*Module]digest.Digest, leaveOut bool) [2]string {
		t.Helper()
		typ := &ModuleObjectType{mod: mod, typeDef: mod.Self().ObjectDefs[0].Self().AsObject.Value.Self()}
		walk := func() *CollectedContent {
			content := NewCollectedContent(new(dagql.HeldDigests))
			content.codeOf = func(_ context.Context, mod dagql.ObjectResult[*Module]) (digest.Digest, bool, error) {
				return code[mod.Self()], true, nil
			}
			if leaveOut {
				content.leaveOut = func(context.Context, *call.ID) (digest.Digest, error) { return "stand-in", nil }
			}
			return content
		}
		inner := r.publish(r.object(mod, map[string]any{"name": "inner"}))
		held, inline := walk(), walk()
		require.NoError(t, typ.CollectContent(r.ctx, r.publish(r.object(mod, map[string]any{"left": inner, "right": inner})), held))
		require.NoError(t, inline.collectSDKResult(r.ctx, typ, map[string]any{"name": "inline"}))
		return [2]string{held.Digest().String(), inline.Digest().String()}
	}
	for _, leaveOut := range []bool{false, true} {
		withoutCommitAtOne, withoutCommitAtTwo := collect(first, withoutCommit, leaveOut), collect(second, withoutCommit, leaveOut)
		require.Equal(t, withoutCommitAtOne, withoutCommitAtTwo, "leaving out: %v", leaveOut)
		atCommitOne, atCommitTwo := collect(first, atCommit, leaveOut), collect(second, atCommit, leaveOut)
		for i := range atCommitOne {
			require.NotEqual(t, atCommitOne[i], atCommitTwo[i], "walk %d, leaving out: %v", i, leaveOut)
			require.NotEqual(t, atCommitOne[i], withoutCommitAtOne[i], "walk %d, leaving out: %v", i, leaveOut)
		}
	}
}
