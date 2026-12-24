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

	// leaveOut, if set, takes each observed directory in the value, whose
	// contents are then no part of the digest, and returns what stands for it.
	leaveOut func(context.Context, *call.ID) (digest.Digest, error)

	// describer, if set, records what each part of the walk hashes, as a call
	// (see DescribeModuleObject).
	describer *contentDescriber

	digest digest.Digest
}

// scopedModule is a module as an object's content digest takes it: by its
// implementation.
type scopedModule struct {
	digest digest.Digest
	// resultID is the scoped module's result.
	resultID uint64
}

func NewCollectedContent() *CollectedContent {
	return &CollectedContent{
		hasher:        hashutil.NewHasher(),
		moduleDigests: map[*Module]scopedModule{},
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
	if !ok {
		scoped, err := ImplementationScopedModule(ctx, mod)
		if err != nil {
			return fmt.Errorf("collect object type %q: %w", typeName, err)
		}
		module.digest, err = scoped.ContentPreferredDigest(ctx)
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
	}
	if _, ok := dagql.UnwrapAs[*ObservedDirectory](res); ok && content.leaveOut != nil {
		standIn, err := content.leaveOut(ctx, idp)
		if err != nil {
			return err
		}
		content.hasher.WithString(standIn.String())
		content.describer.leaf(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindDigestedString, DigestedStringDigest: standIn})
		return nil
	}
	call, err := res.ResultCall()
	if err != nil {
		return fmt.Errorf("result call: %w", err)
	}
	dgst, err := call.ContentPreferredDigest(ctx)
	if err != nil {
		return fmt.Errorf("content preferred digest: %w", err)
	}
	content.hasher.WithString(string(dgst))
	content.describer.leaf(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindResultRef, ResultRef: &dagql.ResultCallRef{ResultID: idp.EngineResultID()}})
	return nil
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
// A list and an object are told apart even when they hold nothing: the cache
// takes values with one content digest for each other.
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
		content.hasher.WithString("[]")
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
		content.hasher.WithString("{}")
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
		var idp call.ID
		if err := idp.Decode(value); err == nil {
			return content.collectID(ctx, &idp, true, own)
		} else {
			return content.CollectJSONable(value)
		}
	default:
		return content.CollectJSONable(value)
	}
}

// CollectJSONable content hashes a JSON-marshalble value.
func (content *CollectedContent) CollectJSONable(value any) error {
	bytes, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("json marshal %T: %w", value, err)
	}
	content.hasher.WithBytes(bytes...)
	return content.describer.json(bytes)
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
// followed by a delimiter.
func (content *CollectedContent) CollectKeyed(key string, value func() error) error {
	return content.collectKeyed(key, key, true, value)
}

// collectKeyed is CollectKeyed, describing the value under name, or not at all
// where describe is false.
func (content *CollectedContent) collectKeyed(key, name string, describe bool, value func() error) error {
	content.hasher.WithString(key)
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

// PrimitiveType are the basic types like string, int, bool, void, etc.
type PrimitiveType struct {
	Def *TypeDef
}

var _ ModType = &PrimitiveType{}

func (t *PrimitiveType) ConvertFromSDKResult(ctx context.Context, value any) (dagql.AnyResult, error) {
	// NB: we lean on the fact that all primitive types are also dagql.Inputs
	input := t.Def.ToInput()
	if value == nil {
		return dagql.NewResultForCurrentCall(ctx, input)
	}

	retVal, err := input.Decoder().DecodeInput(value)
	if err != nil {
		return nil, err
	}
	return dagql.NewResultForCurrentCall(ctx, retVal)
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
	if value == nil {
		slog.Debug("ListType.ConvertFromSDKResult: got nil value")
		// return an empty array, _not_ nil
		return dagql.NewResultForCurrentCall(ctx, arr)
	}
	list, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("ListType.ConvertFromSDKResult: expected []any, got %T", value)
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

			itemCtx := ctx
			itemCall, err := item.ResultCall()
			if err != nil {
				return err
			}
			if itemCall != nil {
				itemCtx = dagql.ContextWithCall(ctx, itemCall)
			}

			if err := content.CollectIndexed(i, func() error {
				return t.Underlying.CollectContent(itemCtx, item, content)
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
	// A null is hashed as one, so it isn't taken for a value that adds
	// nothing, such as an empty list.
	if value == nil {
		return content.CollectJSONable(nil)
	}
	val, present := value.DerefValue()
	if !present {
		return content.CollectJSONable(nil)
	}
	return t.Inner.CollectContent(ctx, val, content)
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
