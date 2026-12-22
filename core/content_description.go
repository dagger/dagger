package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine"
	"github.com/opencontainers/go-digest"
)

// DescribedObjectOp is the operation of the call that describes a module
// object's content (see DescribeModuleObject).
const DescribedObjectOp = "content"

// DescribeModuleObject describes what the content digest of a module object is
// made of, in the form the engine uses for a call: a synthetic call of the
// object's type in its module, with each part of the object that the digest
// hashes as an argument, by name. It is made by the walk that makes the digest
// (ModuleObjectType.CollectContent), so the two take an object's parts by the
// same rules. Values are literals:
//
//   - a plain value is the scalar, list or object its JSON is;
//   - a result the digest takes as a whole, such as a directory, is a reference
//     to the result;
//   - an object of a module's own type that the digest takes by its fields is
//     a reference to a call that describes it in turn;
//   - a list item the digest leaves out, a null of a typed list, is a null, so
//     that the items after it keep their places.
//
// resultID is the result of the object, which obj is the value of. The object
// and the results its fields name are loaded in the caller's session, in the
// object's module's server, and no lazy value of a field is evaluated.
// Scoping the object's module can read the module's source, as making the
// digest does.
func DescribeModuleObject(ctx context.Context, resultID uint64, obj *ModuleObject) (*dagql.ResultCall, error) {
	if obj == nil || obj.TypeDef == nil || obj.Module.Self() == nil {
		return nil, fmt.Errorf("describe module object: no module or type")
	}
	srv, err := dagqlServerForModule(ctx, obj.Module)
	if err != nil {
		return nil, fmt.Errorf("describe module object: module server: %w", err)
	}
	// The calls the walk makes are the engine's own, not the client's.
	ctx = dagql.ContextWithServer(dagql.WithSkip(ctx), srv)
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("describe module object: %w", err)
	}
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("describe module object: %w", err)
	}
	res, err := cache.LoadResultByResultID(ctx, metadata.SessionID, srv, resultID)
	if err != nil {
		return nil, fmt.Errorf("describe module object: load: %w", err)
	}
	content := NewCollectedContent(new(dagql.HeldDigests))
	content.describer = &contentDescriber{}
	content.describer.open = &content.describer.root
	typ := &ModuleObjectType{mod: obj.Module, typeDef: obj.TypeDef}
	if err := typ.CollectContent(ctx, res, content); err != nil {
		return nil, fmt.Errorf("describe module object: %w", err)
	}
	if content.describer.root.object == nil {
		return nil, fmt.Errorf("describe module object: the walk described no object")
	}
	return content.describer.root.object, nil
}

// contentDescriber records what each part of a CollectedContent walk hashes,
// as the walk goes. A nil one records nothing, and a method of it that makes a
// value to record does so after it has seen it is not nil, so that a walk that
// records nothing allocates nothing for it.
type contentDescriber struct {
	root contentSlot
	// open is the slot the walk is filling.
	open *contentSlot
}

// contentSlot is where one value of the walk goes: the whole object, a field,
// a list item or a map entry.
type contentSlot struct {
	value *dagql.ResultCallLiteral
	// object is the module object the slot holds, if it holds one: a keyed
	// value in the slot is one of its fields.
	object *dagql.ResultCall
}

// leaf puts a value the walk hashed whole in the open slot.
func (d *contentDescriber) leaf(lit *dagql.ResultCallLiteral) {
	if d == nil {
		return
	}
	d.open.value = lit
}

// result puts the result with the number id, which the walk hashed by its
// digest, in the open slot, as a reference to it.
func (d *contentDescriber) result(id uint64) {
	if d == nil {
		return
	}
	d.leaf(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindResultRef, ResultRef: &dagql.ResultCallRef{ResultID: id}})
}

// standIn puts the digest that the walk hashed in place of a value in the open
// slot.
func (d *contentDescriber) standIn(dgst digest.Digest) {
	if d == nil {
		return
	}
	d.leaf(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindDigestedString, DigestedStringDigest: dgst})
}

// null puts a null the walk hashed in the open slot.
func (d *contentDescriber) null() {
	if d == nil {
		return
	}
	d.leaf(jsonLiteral(nil))
}

// json puts a value the walk hashed as JSON in the open slot, as the literal
// its JSON is. It takes enc as made, which leaks, so a caller that makes enc
// only for it checks for a nil describer first.
func (d *contentDescriber) json(enc []byte) error {
	if d == nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(enc))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("describe %s: %w", enc, err)
	}
	d.open.value = jsonLiteral(v)
	return nil
}

// jsonLiteral is the literal of a value decoded from JSON, with its numbers
// kept as json.Number.
func jsonLiteral(v any) *dagql.ResultCallLiteral {
	switch v := v.(type) {
	case nil:
		return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindNull}
	case bool:
		return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindBool, BoolValue: v}
	case string:
		return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindString, StringValue: v}
	case json.Number:
		return jsonNumber(v.String())
	case []any:
		list := &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindList, ListItems: make([]*dagql.ResultCallLiteral, len(v))}
		for i, item := range v {
			list.ListItems[i] = jsonLiteral(item)
		}
		return list
	case map[string]any:
		obj := &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindObject}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			obj.ObjectFields = append(obj.ObjectFields, &dagql.ResultCallArg{Name: k, Value: jsonLiteral(v[k])})
		}
		return obj
	}
	// encoding/json decodes nothing else.
	return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindNull}
}

// jsonNumber is the literal of a number as JSON spells it. Two numbers are
// the same literal exactly where they are spelled the same, as the digest
// hashes the spelling: an int or a float is one only where its value is
// spelled so. Any other spelling, such as 5.0 or an integer beyond int64, is
// a digest of it, which no string's literal is.
func jsonNumber(text string) *dagql.ResultCallLiteral {
	if i, err := strconv.ParseInt(text, 10, 64); err == nil && strconv.FormatInt(i, 10) == text {
		return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindInt, IntValue: i}
	}
	if f, err := strconv.ParseFloat(text, 64); err == nil {
		if enc, err := json.Marshal(f); err == nil && string(enc) == text {
			return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindFloat, FloatValue: f}
		}
	}
	return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindDigestedString, DigestedStringDigest: digest.FromString("number " + text)}
}

// object puts a module object in the open slot, whose fields the keyed values
// that follow are.
func (d *contentDescriber) object(typeName, moduleName string, moduleResult uint64) {
	if d == nil {
		return
	}
	module := &dagql.ResultCallModule{Name: moduleName}
	if moduleResult != 0 {
		module.ResultRef = &dagql.ResultCallRef{ResultID: moduleResult}
	}
	frame := &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: DescribedObjectOp,
		Type:        &dagql.ResultCallType{NamedType: typeName},
		Module:      module,
	}
	d.open.object = frame
	d.open.value = &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindResultRef, ResultRef: &dagql.ResultCallRef{Call: frame}}
}

// list and mapping put an empty list or map in the open slot, whose items or
// entries the indexed or keyed values that follow are.
func (d *contentDescriber) list() {
	if d == nil {
		return
	}
	d.leaf(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindList, ListItems: []*dagql.ResultCallLiteral{}})
}

func (d *contentDescriber) mapping() {
	if d == nil {
		return
	}
	d.leaf(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindObject})
}

// keyed describes the value that value collects as the field or map entry
// name of the open slot's object or map, or leaves it out of the description
// where describe is false.
func (d *contentDescriber) keyed(name string, describe bool, value func() error) error {
	if d == nil {
		return value()
	}
	slot, err := d.fill(value)
	if err != nil || !describe {
		return err
	}
	arg := &dagql.ResultCallArg{Name: name, Value: slot.literal()}
	switch parent := d.open; {
	case parent.object != nil:
		parent.object.Args = append(parent.object.Args, arg)
	case parent.value != nil && parent.value.Kind == dagql.ResultCallLiteralKindObject:
		parent.value.ObjectFields = append(parent.value.ObjectFields, arg)
	default:
		return fmt.Errorf("describe %q: a keyed value outside an object or a map", name)
	}
	return nil
}

// indexed describes the value that value collects as the next item of the
// open slot's list.
func (d *contentDescriber) indexed(value func() error) error {
	if d == nil {
		return value()
	}
	slot, err := d.fill(value)
	if err != nil {
		return err
	}
	return d.appendItem(slot.literal())
}

// skipped describes a null the walk leaves out of a list as the list's next
// item.
func (d *contentDescriber) skipped() {
	if d == nil {
		return
	}
	// The open slot is the list collectList made, so this does not fail.
	_ = d.appendItem(&dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindNull})
}

func (d *contentDescriber) appendItem(item *dagql.ResultCallLiteral) error {
	list := d.open.value
	if list == nil || list.Kind != dagql.ResultCallLiteralKindList {
		return fmt.Errorf("describe: a list item outside a list")
	}
	list.ListItems = append(list.ListItems, item)
	return nil
}

// fill runs value with a new slot open, and returns the slot.
func (d *contentDescriber) fill(value func() error) (*contentSlot, error) {
	parent := d.open
	slot := &contentSlot{}
	d.open = slot
	err := value()
	d.open = parent
	return slot, err
}

// literal is what the slot holds. A slot the walk wrote nothing in holds a null.
func (slot *contentSlot) literal() *dagql.ResultCallLiteral {
	if slot.value == nil {
		return &dagql.ResultCallLiteral{Kind: dagql.ResultCallLiteralKindNull}
	}
	return slot.value
}
