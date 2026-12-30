package core

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
)

// CollectedContent accumulates a rolling content hash while walking a module
// function's value tree. The content hash is used to compute content-addressed
// cache keys for Workspace-aware functions.
type CollectedContent struct {
	// hasher accumulates a rolling hash of all content found in the value
	// tree — both core object content digests and primitive scalar values.
	// Each implementor feeds its contribution directly, avoiding the need
	// to store intermediate values.
	hasher *hashutil.Hasher

	// moduleDigests are the implementation identities of the modules whose
	// object types were collected, so that each is scoped once.
	moduleDigests map[*Module]scopedModule

	// digests derives what the core objects that the value holds, and the modules
	// of its module objects, are counted by.
	digests dagql.InputDigests

	// held, when set, takes the objects of other modules served from a revision
	// that the collected value holds (collectHeld).
	held *heldObjects
	// leaveOut, if set, takes each observed directory in the value, whose
	// contents are then no part of the digest, and returns what stands for it.
	leaveOut func(context.Context, *call.ID) (digest.Digest, error)
	// codeOf, if set, is asked first for the digest a module's code is counted
	// by, and returns false for a module that has none but its
	// _implementationScoped's.
	codeOf func(context.Context, dagql.ObjectResult[*Module]) (digest.Digest, bool, error)

	// objects are the module objects already collected, so that an object held
	// in many places is walked once.
	objects map[collectedObject]objectContent

	// describer, if set, records what each part of the walk hashes, as a call
	// (see DescribeModuleObject).
	describer *contentDescriber

	digest digest.Digest
}

// collectedObject is one module object a result holds, as a type of a module
// reads it.
type collectedObject struct {
	result   uint64
	mod      *Module
	typeName string
}

// objectContent is what a module object was collected as.
type objectContent struct {
	digest digest.Digest
	// takesPlace is whether an object of another module that the object holds
	// took a place of the plan (collectHeld).
	takesPlace bool
}

// collectAgain collects the object that key names as it was collected before,
// and reports whether it was.
func (content *CollectedContent) collectAgain(key collectedObject) bool {
	collected, ok := content.objects[key]
	if !ok {
		return false
	}
	content.hasher.WithString(collected.digest.String())
	if collected.takesPlace {
		// Another walk of the object would meet that object of another
		// module again (collectHeld).
		content.held.uncheckable = true
	}
	return true
}

// scopedModule is a module as an object's content digest takes it: by its
// implementation.
type scopedModule struct {
	digest digest.Digest
	// resultID is the scoped module's result.
	resultID uint64
}

// NewCollectedContent collects content that counts each result it holds by digests.
func NewCollectedContent(digests dagql.InputDigests) *CollectedContent {
	return &CollectedContent{
		hasher:        hashutil.NewHasher(),
		moduleDigests: map[*Module]scopedModule{},
		digests:       digests,
		objects:       map[collectedObject]objectContent{},
	}
}

// part collects one part of the content apart from the rest, to be hashed into
// it by its digest.
func (content *CollectedContent) part() *CollectedContent {
	return &CollectedContent{
		hasher:        hashutil.NewHasher(),
		moduleDigests: content.moduleDigests,
		digests:       content.digests,
		held:          content.held,
		leaveOut:      content.leaveOut,
		codeOf:        content.codeOf,
		objects:       content.objects,
		describer:     content.describer,
	}
}

// Digest computes and finalizes the content digest.
func (content *CollectedContent) Digest() digest.Digest {
	if content.digest != "" {
		return content.digest
	}
	content.digest = digest.Digest(content.hasher.DigestAndClose())
	return content.digest
}

// CollectObjectType hashes which type an object is of, which its fields don't
// say: a module installed under two names names its types twice, and types of
// two modules can share a name. The cache takes results with one content digest
// for each other, so both the name and the module's implementation count.
func (content *CollectedContent) CollectObjectType(ctx context.Context, mod dagql.ObjectResult[*Module], typeName string) error {
	module, ok := content.moduleDigests[mod.Self()]
	if !ok && content.codeOf != nil {
		dgst, own, err := content.codeOf(ctx, mod)
		if err != nil {
			return fmt.Errorf("collect object type %q: module digest: %w", typeName, err)
		}
		if own {
			module, ok = scopedModule{digest: dgst}, true
			content.moduleDigests[mod.Self()] = module
		}
	}
	if !ok {
		scoped, err := ImplementationScopedModule(ctx, mod)
		if err != nil {
			return fmt.Errorf("collect object type %q: %w", typeName, err)
		}
		module.digest, err = content.digests.OfCode(ctx, scoped)
		if err != nil {
			return fmt.Errorf("collect object type %q: module digest: %w", typeName, err)
		}
		if content.describer != nil {
			if id, err := scoped.ID(); err == nil && id != nil {
				module.resultID = id.EngineResultID()
			}
		}
		content.moduleDigests[mod.Self()] = module
	}
	content.hasher.WithString(typeName).WithString(module.digest.String()).WithDelim()
	content.describer.object(typeName, mod.Self().Name(), module.resultID)
	return nil
}

// CollectID collects an ID, indicating whether it came from an unknown field.
func (content *CollectedContent) CollectID(ctx context.Context, idp *call.ID, unknown bool) error {
	return content.collectID(ctx, idp, unknown, dagql.ObjectResult[*Module]{})
}

// collectID collects an ID as CollectID does, except that an ID of an object of
// own, a module, is collected by the object's fields, as a field of its type
// is, and not by the call that made it. The module's functions receive and
// keep their own objects as IDs, and the same object made by another call is
// the same content.
func (content *CollectedContent) collectID(ctx context.Context, idp *call.ID, unknown bool, own dagql.ObjectResult[*Module]) error {
	if idp == nil {
		return nil
	}
	if collectedContentInvalidID(idp) {
		if unknown {
			// Unknown/private fields are collected on a best-effort basis only.
			// Some SDK paths can surface zero-value IDs for unset optional fields;
			// treat those as absent rather than crashing the engine.
			if err := content.CollectJSONable(nil); err != nil {
				return fmt.Errorf("collect id unknown-invalid-id fallback jsonable nil: %w", err)
			}
			return nil
		}
		return fmt.Errorf("invalid ID")
	}
	if !idp.IsHandle() {
		return fmt.Errorf("collect ID requires handle-form ID")
	}

	// An object of own that was collected before is not loaded again.
	if own.Self() != nil && idp.Type() != nil &&
		content.collectAgain(collectedObject{result: idp.EngineResultID(), mod: own.Self(), typeName: idp.Type().NamedType()}) {
		return nil
	}

	dag, err := CurrentDagqlServer(ctx)
	if err != nil {
		return fmt.Errorf("current dagql server: %w", err)
	}
	res, err := dag.LoadType(ctx, idp)
	if err != nil {
		return fmt.Errorf("load handle type: %w", err)
	}
	if obj, ok := dagql.UnwrapAs[*ModuleObject](res); ok {
		isOwn, err := isModuleObjectOf(ctx, obj, own)
		if err != nil {
			return fmt.Errorf("collect module object: %w", err)
		}
		if isOwn {
			// Load it as a field of its type is loaded, in the current result
			// scope.
			loaded, err := dag.Load(ctx, idp)
			if err != nil {
				return fmt.Errorf("load module object: %w", err)
			}
			typ := &ModuleObjectType{mod: obj.Module, typeDef: obj.TypeDef}
			return typ.CollectContent(ctx, loaded, content)
		}
		if content.held != nil && obj.Module.Self() != nil && obj.Module.Self().GetSource().CarriesRevision() {
			return content.collectHeld(ctx, dag, idp, obj)
		}
	}
	if ws, ok := dagql.UnwrapAs[*Workspace](res); ok && content.held != nil {
		switch readInputOf(ws) {
		case workspaceSlot:
			return content.collectHeldWorkspace(ctx, dag, idp)
		case workspaceNotKeyable:
			content.held.uncheckable = true
			return nil
		}
	}
	if _, ok := dagql.UnwrapAs[*ObservedDirectory](res); ok && content.leaveOut != nil {
		standIn, err := content.leaveOut(ctx, idp)
		if err != nil {
			return err
		}
		content.hasher.WithString(standIn.String())
		content.describer.standIn(standIn)
		return nil
	}
	dgst, err := content.digests.Of(ctx, res)
	if err != nil {
		return fmt.Errorf("collect ID: %w", err)
	}
	content.hasher.WithString(string(dgst))
	content.describer.result(idp.EngineResultID())
	return nil
}

// heldObjects are the objects of modules served from a revision of a Git tree
// that a value holds, and the workspaces of a Git tree, in the order they were
// met: the places a plan makes its calls on them from (ReadPlanCall.Slots).
type heldObjects struct {
	results []dagql.AnyResult
	// modules are the result IDs of those that are objects of other modules.
	modules map[uint64]struct{}
	// uncheckable is whether a call on the value is no record's: the value
	// holds a workspace whose files are a client's, which no commit decides,
	// or it holds an object of another module in two places, which a plan
	// can't tell apart.
	uncheckable bool
}

// collectHeld collects an object of another module that is served from a
// revision, as collectID collects an object of the module that holds it: by the
// object's fields, under what the module's code does apart from its revision
// (Module.StaticImplementationDigest), and not by the call that made it, which
// names the revision. The object is the same content at two commits when
// that and its fields are. It is kept as a place of the plan (heldObjects),
// since what a function reads of it is read at the commit.
//
// Only collectID reaches it, which is the collection of a private field: a
// field a type declares cannot hold an object of a module its own module
// depends on (validateObjectField refuses it). The static digest is set for
// the object's module for the rest of the collection, which an object of that
// module in a field of a local interface would also be hashed under.
func (content *CollectedContent) collectHeld(ctx context.Context, dag *dagql.Server, idp *call.ID, obj *ModuleObject) error {
	static, err := obj.Module.Self().StaticImplementationDigest(ctx)
	if err != nil {
		return fmt.Errorf("collect held module object: %w", err)
	}
	place, err := dagql.ResultOfRef(ctx, dag, &dagql.ResultCallRef{ResultID: idp.EngineResultID()})
	if err != nil {
		return fmt.Errorf("collect held module object: %w", err)
	}
	placeID, err := place.ID()
	if err != nil {
		return fmt.Errorf("collect held module object: %w", err)
	}
	content.held.placeModuleObject(place, placeID.EngineResultID())
	if counted, ok := content.moduleDigests[obj.Module.Self()]; ok && counted.digest != static && !content.held.uncheckable {
		// The module's objects count by another digest from here on, so what
		// was collected before is collected anew where it is met again. An
		// object whose walk this is part of is kept with a digest made under
		// both, which no plan has: the object placed here is in it, and is
		// met twice if it is.
		clear(content.objects)
	}
	content.moduleDigests[obj.Module.Self()] = scopedModule{digest: static}
	loaded, err := dag.Load(ctx, idp)
	if err != nil {
		return fmt.Errorf("load held module object: %w", err)
	}
	typ := &ModuleObjectType{mod: obj.Module, typeDef: obj.TypeDef}
	return typ.CollectContent(ctx, loaded, content)
}

// collectHeldWorkspace collects a workspace of a Git tree that a value holds:
// it is the commit itself, so what the content has of it is its place among the
// places of the plan (heldObjects), and not the call that made it, which names
// the commit. The place is the workspace the value keeps. A workspace that is
// held twice is one place, so that a record made with two is not given a call
// that has one.
func (content *CollectedContent) collectHeldWorkspace(ctx context.Context, dag *dagql.Server, idp *call.ID) error {
	place, err := dagql.ResultOfRef(ctx, dag, &dagql.ResultCallRef{ResultID: idp.EngineResultID()})
	if err != nil {
		return fmt.Errorf("collect held workspace: %w", err)
	}
	content.hasher.WithString("workspace").WithInt64(int64(content.held.place(place))).WithDelim()
	return nil
}

// place is the number of res among the places of the plan, which it joins when
// it is none yet.
func (held *heldObjects) place(res dagql.AnyResult) int {
	for i, have := range held.results {
		if sameAttachedResult(have, res) {
			return i
		}
	}
	held.results = append(held.results, res)
	return len(held.results) - 1
}

// placeModuleObject gives res, an object of another module whose result ID is id,
// a place of the plan. A plan can't have one result in two places, so there is
// none when res has a place already.
func (held *heldObjects) placeModuleObject(res dagql.AnyResult, id uint64) {
	if _, ok := held.modules[id]; ok {
		held.uncheckable = true
		return
	}
	if held.modules == nil {
		held.modules = map[uint64]struct{}{}
	}
	held.modules[id] = struct{}{}
	held.results = append(held.results, res)
}

func collectedContentInvalidID(idp *call.ID) bool {
	if idp == nil {
		return true
	}
	if idp.IsHandle() {
		return idp.EngineResultID() == 0 || idp.Type() == nil
	}
	return idp.Call() == nil
}

// CollectUnknown naively walks a typically JSON-decoded value, e.g. from a
// module object's private field. It attempts to decode any strings it
// encounters into IDs, and hashes everything into the rolling content hash.
//
// It is also used to content encode anything that is known to be JSONable.
func (content *CollectedContent) CollectUnknown(ctx context.Context, value any) error {
	return content.collectUnknown(ctx, value, dagql.ObjectResult[*Module]{})
}

// collectUnknown is CollectUnknown, collecting an ID of an object of own, a
// module, as collectID does.
func (content *CollectedContent) collectUnknown(ctx context.Context, value any, own dagql.ObjectResult[*Module]) error {
	switch value := value.(type) {
	case dagql.AnyResult:
		id, err := value.ID()
		if err != nil {
			return err
		}
		return content.collectID(ctx, id, true, own)
	case dagql.IDable:
		id, err := value.ID()
		if err != nil {
			return err
		}
		return content.collectID(ctx, id, true, own)
	case *call.ID:
		return content.collectID(ctx, value, true, own)
	case call.ID:
		return content.collectID(ctx, &value, true, own)
	case []any:
		content.hasher.WithString("list").WithInt64(int64(len(value)))
		return content.collectList(func() error {
			for i, value := range value {
				if err := content.CollectIndexed(i, func() error {
					return content.collectUnknown(ctx, value, own)
				}); err != nil {
					return err
				}
			}
			return nil
		})
	case map[string]any:
		content.hasher.WithString("map").WithInt64(int64(len(value)))
		content.describer.mapping()
		for _, k := range slices.Sorted(maps.Keys(value)) {
			if err := content.CollectKeyed(k, func() error {
				return content.collectUnknown(ctx, value[k], own)
			}); err != nil {
				return err
			}
		}
		return nil
	case string:
		// A string is an ID only if it decodes to one that refers to
		// something: some that are no ID decode to an empty one, and are
		// collected as what they say.
		var idp call.ID
		if err := idp.Decode(value); err == nil && !collectedContentInvalidID(&idp) {
			return content.collectID(ctx, &idp, true, own)
		}
		return content.CollectJSONable(value)
	default:
		return content.CollectJSONable(value)
	}
}

// collectSDKResult collects a value as an SDK returned it, which is how a module
// object keeps its fields. The content is the one that typ.CollectContent
// collects of the result typ.ConvertFromSDKResult makes of the value.
//
// A scalar, a list or an object kept inline is collected as it is. A result made
// for each of them would copy the call frame of the object that holds it, which
// is no part of the content, and a value holds many of them.
func (content *CollectedContent) collectSDKResult(ctx context.Context, typ ModType, value any) error {
	switch typ := typ.(type) {
	case ScalarModType:
		decoded, err := typ.DecodeSDKResult(ctx, value)
		if err != nil {
			return err
		}
		return content.CollectJSONable(decoded)

	case *NullableType:
		if value == nil {
			content.hasher.WithString("absent")
			content.describer.null()
			return nil
		}
		content.hasher.WithString("present")
		return content.collectSDKResult(ctx, typ.Inner, value)

	case *ListType:
		items, err := typ.sdkItems(value)
		if err != nil {
			return err
		}
		content.hasher.WithString("list").WithInt64(int64(len(items)))
		return content.collectList(func() error {
			for i, item := range items {
				if item == nil && convertsNullToNothing(typ.Underlying) {
					content.describer.skipped()
					continue
				}
				if err := content.CollectIndexed(i+1, func() error {
					return content.collectSDKResult(ctx, typ.Underlying, item)
				}); err != nil {
					return err
				}
			}
			return nil
		})

	case *ModuleObjectType:
		if fields, ok := value.(map[string]any); ok {
			obj, err := typ.inlineObject(ctx, fields)
			if err != nil {
				return err
			}
			_, err = typ.collectObject(ctx, obj, content)
			return err
		}
	}

	// The value is a result, or the ID of one: converting it makes none.
	converted, err := typ.ConvertFromSDKResult(ctx, value)
	if err != nil {
		return err
	}
	return typ.CollectContent(ctx, converted, content)
}

// CollectJSONable content hashes a JSON-marshalble value.
func (content *CollectedContent) CollectJSONable(value any) error {
	if text, ok := plainText(value); ok {
		content.hasher.WithString(`"` + text + `"`)
		if content.describer == nil {
			return nil
		}
		return content.describer.json([]byte(`"` + text + `"`))
	}
	bytes, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("json marshal %T: %w", value, err)
	}
	content.hasher.WithBytes(bytes...)
	return content.describer.json(bytes)
}

// plainText returns the text of a string whose JSON is that text in quotes, with
// nothing escaped. It is most of what objects hold, and not worth encoding.
func plainText(value any) (string, bool) {
	var text string
	switch value := value.(type) {
	case string:
		text = value
	case dagql.String:
		text = string(value)
	default:
		return "", false
	}
	for i := range len(text) {
		if c := text[i]; c < ' ' || c > '~' || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return "", false
		}
	}
	return text, true
}

// CollectIndexedUnknown hashes an unknown value, preceded by its array index
// and followed by a delimiter.
func (content *CollectedContent) CollectIndexed(i int, value func() error) error {
	content.hasher.WithInt64(int64(i))
	if err := content.describer.indexed(value); err != nil {
		return err
	}
	content.hasher.WithDelim()
	return nil
}

// CollectKeyedUnknown hashes an unknown value, preceded by its map key and
// followed by a delimiter. A key may hold any byte, the delimiter's too, so its
// length goes first.
func (content *CollectedContent) CollectKeyed(key string, value func() error) error {
	return content.collectKeyed(key, key, true, value)
}

// collectKeyed is CollectKeyed, describing the value under name, or not at all
// where describe is false.
func (content *CollectedContent) collectKeyed(key, name string, describe bool, value func() error) error {
	content.hasher.WithInt64(int64(len(key))).WithString(key)
	if err := content.describer.keyed(name, describe, value); err != nil {
		return err
	}
	content.hasher.WithDelim()
	return nil
}

// collectList collects the items of a list, which items collects: it hashes
// nothing of its own, and describes a list.
func (content *CollectedContent) collectList(items func() error) error {
	content.describer.list()
	return items()
}

// ModType wraps the core TypeDef type with schema specific concerns like ID conversion
// and tracking of the module in which the type was originally defined.
type ModType interface {
	// ConvertFromSDKResult converts a value returned from an SDK into values
	// expected by the server, including conversion of IDs to their "unpacked"
	// objects
	ConvertFromSDKResult(ctx context.Context, value any) (dagql.AnyResult, error)

	// ConvertToSDKInput converts a value from the server into a value expected
	// by the SDK, which may include converting objects to their IDs
	ConvertToSDKInput(ctx context.Context, value dagql.Typed) (any, error)

	// CollectContent walks the given value and hashes core object content and
	// primitive scalar values into the provided CollectedContent.
	CollectContent(ctx context.Context, value dagql.AnyResult, content *CollectedContent) error

	// SourceMod is the module in which this type was originally defined
	SourceMod() Mod

	// The core API TypeDef representation of this type
	TypeDef(context.Context) (dagql.ObjectResult[*TypeDef], error)

	// Kind is the kind of the TypeDef this type returns, known without
	// building it.
	Kind() TypeDefKind
}

// ScalarModType is a ModType of a primitive, a custom scalar or an enum, whose
// content is the JSON of its value.
type ScalarModType interface {
	ModType

	// DecodeSDKResult returns the value that ConvertFromSDKResult makes a
	// result of, or nil if it makes none.
	DecodeSDKResult(ctx context.Context, value any) (dagql.Input, error)
}

// convertScalar is ConvertFromSDKResult of a ScalarModType.
func convertScalar(ctx context.Context, typ ScalarModType, value any) (dagql.AnyResult, error) {
	decoded, err := typ.DecodeSDKResult(ctx, value)
	if err != nil || decoded == nil {
		return nil, err
	}
	return dagql.NewResultForCurrentCall(ctx, decoded)
}

// convertsNullToNothing is whether typ.ConvertFromSDKResult makes no result of
// null. The other types make one that says it is null, empty or zero.
func convertsNullToNothing(typ ModType) bool {
	switch typ := typ.(type) {
	case *ModuleEnumType:
		return true
	case *NullableType, *ListType:
		return false
	default:
		return typ.Kind() == TypeDefKindObject || typ.Kind() == TypeDefKindInterface
	}
}

// PrimitiveType are the basic types like string, int, bool, void, etc.
type PrimitiveType struct {
	Def *TypeDef
}

var _ ScalarModType = &PrimitiveType{}

func (t *PrimitiveType) ConvertFromSDKResult(ctx context.Context, value any) (dagql.AnyResult, error) {
	return convertScalar(ctx, t, value)
}

func (t *PrimitiveType) DecodeSDKResult(_ context.Context, value any) (dagql.Input, error) {
	// NB: we lean on the fact that all primitive types are also dagql.Inputs
	input := t.Def.ToInput()
	if value == nil {
		return input, nil
	}
	return input.Decoder().DecodeInput(value)
}

func (t *PrimitiveType) ConvertToSDKInput(ctx context.Context, value dagql.Typed) (any, error) {
	return value, nil
}

func (t *PrimitiveType) CollectContent(ctx context.Context, value dagql.AnyResult, content *CollectedContent) error {
	if value == nil {
		return content.CollectJSONable(nil)
	}
	return content.CollectJSONable(value.Unwrap())
}

func (t *PrimitiveType) SourceMod() Mod {
	return nil
}

func (t *PrimitiveType) Kind() TypeDefKind {
	return t.Def.Kind
}

func (t *PrimitiveType) TypeDef(ctx context.Context) (dagql.ObjectResult[*TypeDef], error) {
	dag, err := CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*TypeDef]{}, err
	}
	var inst dagql.ObjectResult[*TypeDef]
	if err := dag.Select(ctx, dag.Root(), &inst,
		dagql.Selector{Field: "typeDef"},
		dagql.Selector{
			Field: "withKind",
			Args: []dagql.NamedInput{
				{Name: "kind", Value: t.Def.Kind},
			},
		},
	); err != nil {
		return inst, err
	}
	if t.Def.Optional {
		if err := dag.Select(ctx, inst, &inst, dagql.Selector{
			Field: "withOptional",
			Args:  []dagql.NamedInput{{Name: "optional", Value: dagql.Boolean(true)}},
		}); err != nil {
			return inst, err
		}
	}
	return inst, nil
}

type ListType struct {
	Elem       dagql.ObjectResult[*TypeDef]
	Underlying ModType
}

var _ ModType = &ListType{}

func (t *ListType) ConvertFromSDKResult(ctx context.Context, value any) (dagql.AnyResult, error) {
	arr := dagql.DynamicResultArrayOutput{
		Elem: t.Elem.Self().ToTyped(),
	}
	list, err := t.sdkItems(value)
	if err != nil {
		return nil, err
	}
	if value == nil {
		slog.Debug("ListType.ConvertFromSDKResult: got nil value")
		// return an empty array, _not_ nil
		return dagql.NewResultForCurrentCall(ctx, arr)
	}
	arr.Values = make([]dagql.AnyResult, 0, len(list))
	for _, item := range list {
		// An item has no call of its own here. It is a detached result, and
		// it gets a row of its own only when something reads it as a result
		// (Result.NthValue), which names it by its list's row and its
		// position. A call built here would name only the position in the
		// item's innermost list, so the first items of two inner lists would
		// share one.
		converted, err := t.Underlying.ConvertFromSDKResult(ctx, item)
		if err != nil {
			return nil, err
		}
		arr.Values = append(arr.Values, converted)
	}
	return dagql.NewResultForCurrentCall(ctx, arr)
}

// sdkItems are the items of a list that an SDK returned, none for null.
func (t *ListType) sdkItems(value any) ([]any, error) {
	if value == nil {
		return nil, nil
	}
	list, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("ListType.ConvertFromSDKResult: expected []any, got %T", value)
	}
	return list, nil
}

func (t *ListType) ConvertToSDKInput(ctx context.Context, value dagql.Typed) (any, error) {
	return t.convertToSDKInput(ctx, value, t.Underlying.ConvertToSDKInput)
}

// convertToSDKInput converts a list value, each item by convert.
func (t *ListType) convertToSDKInput(ctx context.Context, value dagql.Typed, convert func(context.Context, dagql.Typed) (any, error)) (any, error) {
	if value == nil {
		return nil, nil
	}
	list, ok := value.(dagql.Enumerable)
	if !ok {
		return nil, fmt.Errorf("%T.ConvertToSDKInput: expected Enumerable, got %T: %#v", t, value, value)
	}
	resultList := make([]any, list.Len())
	for i := 1; i <= list.Len(); i++ {
		item, err := list.Nth(i)
		if err != nil {
			return nil, err
		}
		resultList[i-1], err = convert(ctx, item)
		if err != nil {
			return nil, err
		}
	}
	return resultList, nil
}

func (t *ListType) CollectContent(ctx context.Context, value dagql.AnyResult, content *CollectedContent) error {
	if value == nil {
		return content.CollectJSONable(nil)
	}

	list, ok := value.Unwrap().(dagql.Enumerable)
	if !ok {
		return fmt.Errorf("%T.CollectContent: expected Enumerable, got %T: %#v", t, value, value)
	}

	// An item that is null is left out, so the length is content too.
	content.hasher.WithString("list").WithInt64(int64(list.Len()))
	return content.collectList(func() error {
		for i := 1; i <= list.Len(); i++ {
			item, err := value.NthValue(ctx, i)
			if err != nil {
				return err
			}
			if item == nil {
				// Nothing is hashed for it, but the items after it are hashed
				// by their places, so it keeps its place in the description.
				content.describer.skipped()
				continue
			}

			if err := content.CollectIndexed(i, func() error {
				return t.Underlying.CollectContent(ctx, item, content)
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (t *ListType) SourceMod() Mod {
	return t.Underlying.SourceMod()
}

func (t *ListType) Kind() TypeDefKind {
	return TypeDefKindList
}

func (t *ListType) TypeDef(ctx context.Context) (dagql.ObjectResult[*TypeDef], error) {
	dag, err := CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*TypeDef]{}, err
	}
	elemID, err := t.Elem.ID()
	if err != nil {
		return dagql.ObjectResult[*TypeDef]{}, err
	}
	var inst dagql.ObjectResult[*TypeDef]
	if err := dag.Select(ctx, dag.Root(), &inst,
		dagql.Selector{Field: "typeDef"},
		dagql.Selector{
			Field: "withListOf",
			Args: []dagql.NamedInput{
				{Name: "elementType", Value: dagql.NewID[*TypeDef](elemID)},
			},
		},
	); err != nil {
		return inst, err
	}
	return inst, nil
}

type NullableType struct {
	InnerDef dagql.ObjectResult[*TypeDef]
	Inner    ModType
}

var _ ModType = &NullableType{}

func (t *NullableType) ConvertFromSDKResult(ctx context.Context, value any) (dagql.AnyResult, error) {
	if value != nil {
		val, err := t.Inner.ConvertFromSDKResult(ctx, value)
		if err != nil {
			return nil, err
		}
		return val.NullableWrapped(), nil
	}
	return dagql.NewResultForCurrentCall(ctx, dagql.DynamicNullable{
		Elem: t.InnerDef.Self().ToTyped(),
	})
}

func (t *NullableType) ConvertToSDKInput(ctx context.Context, value dagql.Typed) (any, error) {
	return t.convertToSDKInput(ctx, value, t.Inner.ConvertToSDKInput)
}

// convertToSDKInput converts an optional value, a present one by convert.
func (t *NullableType) convertToSDKInput(ctx context.Context, value dagql.Typed, convert func(context.Context, dagql.Typed) (any, error)) (any, error) {
	if value == nil {
		return nil, nil
	}
	if res, ok := value.(dagql.AnyResult); ok {
		val, present := res.DerefValue()
		if !present || val == nil {
			return nil, nil
		}
		return convert(ctx, val)
	}
	opt, ok := value.(dagql.Derefable)
	if !ok {
		return nil, fmt.Errorf("%T.ConvertToSDKInput: expected Derefable, got %T: %#v", t, value, value)
	}
	val, present := opt.Deref()
	if !present {
		return nil, nil
	}
	result, err := convert(ctx, val)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (t *NullableType) CollectContent(ctx context.Context, value dagql.AnyResult, content *CollectedContent) error {
	// Whether there is a value is content: no list and an empty one differ.
	if value != nil {
		if val, present := value.DerefValue(); present {
			content.hasher.WithString("present")
			return t.Inner.CollectContent(ctx, val, content)
		}
	}
	content.hasher.WithString("absent")
	content.describer.null()
	return nil
}

func (t *NullableType) SourceMod() Mod {
	return t.Inner.SourceMod()
}

func (t *NullableType) Kind() TypeDefKind {
	return t.Inner.Kind()
}

func (t *NullableType) TypeDef(ctx context.Context) (dagql.ObjectResult[*TypeDef], error) {
	dag, err := CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*TypeDef]{}, err
	}
	inst := t.InnerDef
	if err := dag.Select(ctx, inst, &inst, dagql.Selector{
		Field: "withOptional",
		Args:  []dagql.NamedInput{{Name: "optional", Value: dagql.Boolean(true)}},
	}); err != nil {
		return inst, err
	}
	return inst, nil
}
