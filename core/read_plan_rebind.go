package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/dagger/dagger/dagql"
)

// An object a function of a module returns holds the module it is of, and its
// fields. At another commit the module is another result, and a result a field
// holds that the function made from the commit, or read through a handle to it,
// is another one. A call at that commit is given a copy: the object of its own
// module, with each field that holds a result the plan makes again set to what
// the plan made. Any other field is the function's value, which the reads the
// plan checks fix.

// moduleObjectBinding is where in the fields of an object each result the plan
// makes again sits: the path to it, and which of the return's Refs gives it.
// The cache keeps it as the bytes of its JSON (dagql.ReadReturn.Binding).
type moduleObjectBinding struct {
	Places []moduleObjectPlace `json:"places,omitempty"`
}

type moduleObjectPlace struct {
	Path []moduleObjectPathStep `json:"path"`
	Ref  int                    `json:"ref"`
}

// moduleObjectPathStep is a step into fields: a key of a map, or an index of a
// list.
type moduleObjectPathStep struct {
	Key   string `json:"key,omitempty"`
	Index int    `json:"index,omitempty"`
	IsKey bool   `json:"isKey,omitempty"`
}

// returnedObject says how a call at another commit is given obj, which a
// function of the hook's module returned. It is made again unless it holds a
// result that carries the commit that the plan has no place for, or is more than
// its fields and its module: a collection, or an object with an artifact view.
func (h *moduleReadHook) returnedObject(obj *ModuleObject, holdsCommit func(dagql.AnyResult) bool, place func(dagql.AnyResult) (dagql.ReadStepRef, bool)) (dagql.ReadReturn, error) {
	typ, ok := h.fn.returnType.(*ModuleObjectType)
	switch {
	case !ok, obj.Module.Self() == nil, obj.TypeDef == nil, typ.typeDef == nil:
		return dagql.ReadReturn{}, nil
	case obj.ArtifactView != nil, obj.CollectionBase != nil, obj.TypeDef.Collection != nil && obj.TypeDef.Collection.Enabled:
		return dagql.ReadReturn{}, nil
	case obj.TypeDef.OriginalName != typ.typeDef.OriginalName, !sameAttachedResult(obj.Module, h.fn.mod):
		return dagql.ReadReturn{}, nil
	}
	binding := &moduleObjectBinding{}
	var refs []dagql.ReadStepRef
	var walk func(path []moduleObjectPathStep, val any) bool
	walk = func(path []moduleObjectPathStep, val any) bool {
		switch v := val.(type) {
		case nil, bool, int, int64, float64, json.Number:
			return true
		case string:
			// A string that is an ID names a result by a recipe, or a result the
			// object was not attached to: neither is one the plan can make again.
			return !isEncodedCallID(v)
		case dagql.AnyResult:
			if ref, ok := place(v); ok {
				binding.Places = append(binding.Places, moduleObjectPlace{Path: slices.Clone(path), Ref: len(refs)})
				refs = append(refs, ref)
				return true
			}
			return !holdsTheCommit(v, holdsCommit)
		case []any:
			for i, item := range v {
				if !walk(append(path, moduleObjectPathStep{Index: i}), item) {
					return false
				}
			}
			return true
		case map[string]any:
			for _, key := range slices.Sorted(maps.Keys(v)) {
				if !walk(append(path, moduleObjectPathStep{Key: key, IsKey: true}), v[key]) {
					return false
				}
			}
			return true
		default:
			return false
		}
	}
	if !walk(nil, obj.Fields) {
		return dagql.ReadReturn{}, nil
	}
	encoded, err := json.Marshal(binding)
	if err != nil {
		return dagql.ReadReturn{}, fmt.Errorf("encode the binding of the object's fields: %w", err)
	}
	return dagql.ReadReturn{Reusable: true, Rebind: true, Refs: refs, Binding: encoded}, nil
}

// Rebind makes the object a call at another commit is given for target, an
// object a function of the hook's module returned at another one: the object of
// this commit's module, with the results the plan makes again where the target
// holds the results of the other. It is target itself if that holds all the same.
func (h *moduleReadHook) Rebind(ctx context.Context, _ *dagql.ReadPlanCall, ret dagql.ReadReturn, target dagql.AnyResult, at func(dagql.ReadStepRef) (dagql.AnyResult, error)) (dagql.AnyResult, error) {
	typ, ok := h.fn.returnType.(*ModuleObjectType)
	if !ok {
		return nil, fmt.Errorf("the function returns a %T, not a module object", h.fn.returnType)
	}
	old, ok := dagql.UnwrapAs[*ModuleObject](target)
	if !ok {
		return nil, fmt.Errorf("the record holds a %T, not a module object", target.Unwrap())
	}
	var binding moduleObjectBinding
	if err := json.Unmarshal(ret.Binding, &binding); err != nil {
		return nil, fmt.Errorf("decode the binding of the object's fields: %w", err)
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	same := equivalentResults(cache, old.Module, h.fn.mod)
	fields := cloneModuleObjectFields(old.Fields)
	for _, place := range binding.Places {
		if place.Ref < 0 || place.Ref >= len(ret.Refs) {
			return nil, fmt.Errorf("the binding names place %d of %d", place.Ref, len(ret.Refs))
		}
		res, err := at(ret.Refs[place.Ref])
		if err != nil {
			return nil, err
		}
		had, err := setModuleObjectField(fields, place.Path, res)
		if err != nil {
			return nil, err
		}
		held, ok := had.(dagql.AnyResult)
		same = same && ok && equivalentResults(cache, held, res)
	}
	if same {
		return target, nil
	}
	obj := &ModuleObject{Module: h.fn.mod, TypeDef: typ.typeDef, Fields: fields}
	res, err := dagql.NewResultForCurrentCall(ctx, obj)
	if err != nil {
		return nil, err
	}
	// as a result converted from an SDK is, so that the cache keeps the object's
	// own type
	var out dagql.AnyResult = res
	if dag, err := CurrentDagqlServer(ctx); err == nil {
		if selectable, err := dag.ToSelectable(ctx, res); err == nil {
			out = selectable
		}
	}
	// and with the content digest of the content it holds, as the function's
	// own return is given: a function that is given a workspace returns an
	// object that holds what the workspace is at its commit
	return h.fn.withReturnedContentDigest(ctx, out)
}

// cloneModuleObjectFields copies the maps and lists of fields, which Rebind
// sets results in, and shares the rest.
func cloneModuleObjectFields(fields map[string]any) map[string]any {
	out := make(map[string]any, len(fields))
	for key, val := range fields {
		out[key] = cloneModuleObjectValue(val)
	}
	return out
}

func cloneModuleObjectValue(val any) any {
	switch v := val.(type) {
	case map[string]any:
		return cloneModuleObjectFields(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneModuleObjectValue(item)
		}
		return out
	default:
		return val
	}
}

// equivalentResults is whether the cache holds two results to be interchangeable.
func equivalentResults(cache *dagql.Cache, a, b dagql.AnyResult) bool {
	aID, err := a.ID()
	if err != nil || aID == nil {
		return false
	}
	bID, err := b.ID()
	if err != nil || bID == nil {
		return false
	}
	return cache.EquivalentResults(aID.EngineResultID(), bID.EngineResultID())
}

// setModuleObjectField sets the value at path in fields, which holds a map or a
// list at each step, and returns the one that was there.
func setModuleObjectField(fields map[string]any, path []moduleObjectPathStep, val any) (had any, _ error) {
	var container any = fields
	for i, step := range path {
		last := i == len(path)-1
		switch c := container.(type) {
		case map[string]any:
			if !step.IsKey {
				return nil, fmt.Errorf("the path has an index where the object has a map")
			}
			if last {
				had, c[step.Key] = c[step.Key], val
				return had, nil
			}
			container = c[step.Key]
		case []any:
			if step.IsKey || step.Index < 0 || step.Index >= len(c) {
				return nil, fmt.Errorf("the path has no place %d in a list of %d", step.Index, len(c))
			}
			if last {
				had, c[step.Index] = c[step.Index], val
				return had, nil
			}
			container = c[step.Index]
		default:
			return nil, fmt.Errorf("the path goes through a %T", container)
		}
	}
	return nil, errors.New("the path is empty")
}
