package dagql

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/vektah/gqlparser/v2/ast"
)

type resultCallOptionalInput interface {
	resultCallOptionalValue() (Input, bool)
}

type resultCallArrayInput interface {
	resultCallArrayValues() []Input
}

type resultCallInputObject interface {
	resultCallInputObjectFields() []inputObjectField
}

func idInputDebugString(id *call.ID) string {
	if id == nil {
		return "<nil>"
	}
	if id.IsHandle() {
		return id.Display()
	}
	return string(id.Digest())
}

func resultCallRefFromResult(ctx context.Context, res AnyResult) (*ResultCallRef, error) {
	if res == nil {
		return nil, fmt.Errorf("nil result")
	}
	if typ := res.Type(); typ != nil && typ.Name() == "Query" {
		return nil, nil
	}
	shared := res.cacheSharedResult()
	var frame *ResultCall
	if shared != nil {
		frame = shared.loadResultCall()
	}
	if shared == nil || frame == nil {
		if cache, err := EngineCache(ctx); err == nil {
			reason := "missing_shared_result"
			if shared != nil {
				reason = "missing_result_call_frame"
			}
			cache.traceResultCallRefFromResultFailed(ctx, res, reason)
		}
		return nil, fmt.Errorf("result %T has no call frame", res)
	}
	if shared.id == 0 {
		return &ResultCallRef{Call: frame.clone()}, nil
	}
	return &ResultCallRef{ResultID: uint64(shared.id), shared: shared}, nil
}

// recipeCallMemo deduplicates recipe-ID expansion within a single top-level
// decode. Call IDs are content-addressed and acyclic, and a given digest and
// value (call.ID.RecipeValueKey) always denote the exact same call, so the
// expanded *ResultCall for them can be shared across every reference to it
// within one build: frames are treated as
// frozen provenance (cloned/forked before any mutation), so sharing is safe and
// collapses a heavily-shared ID DAG back into a DAG instead of unrolling it into
// an exponentially larger tree. Without it, resuming a long agent/LLM session —
// whose accumulated state is one big DAG with a base object referenced by a long
// receiver chain and many args — expands to ~10^8 frames and tens of GB. The memo
// is created fresh per top-level decode and used single-threaded down the
// synchronous expansion, matching the plain visiting maps already threaded
// through the digest helpers (e.g. recipeDigestWithVisiting).
type recipeCallMemo map[string]*ResultCall

func resultCallRefFromIDInput(ctx context.Context, id *call.ID, memo recipeCallMemo) (*ResultCallRef, error) {
	if id == nil {
		return nil, fmt.Errorf("nil ID input")
	}
	if memo == nil {
		memo = recipeCallMemo{}
	}
	if !id.IsHandle() {
		if ref, err := heldRefFromIDInput(ctx, id); err != nil || ref != nil {
			return ref, err
		}
		// A recipe (inline) ID inlines its entire sub-DAG. Without memoization a
		// shared node (a base object reached via a long receiver chain and many
		// args) is re-expanded once per path, unrolling the DAG into a tree. Expand
		// each distinct recipe digest once and share the resulting frame.
		key := id.RecipeValueKey()
		if ctx.Value(lazyRefArgKey{}) != nil {
			// Writing this one loads nothing, so it doesn't stand for the one a
			// use outside a lazy-ref argument writes.
			key = "lazy " + key
		}
		if frame, ok := memo[key]; ok {
			if frame == nil {
				return nil, nil
			}
			return &ResultCallRef{Call: frame}, nil
		}
		frame, err := resultCallFromRecipeIDInput(ctx, id, memo)
		if err != nil {
			return nil, err
		}
		memo[key] = frame
		if frame == nil {
			return nil, nil
		}
		return &ResultCallRef{Call: frame}, nil
	}
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve ID input %q: current client metadata: %w", idInputDebugString(id), err)
	}
	if clientMetadata.SessionID == "" {
		return nil, fmt.Errorf("resolve ID input %q: empty session ID", idInputDebugString(id))
	}
	cache, err := EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve ID input %q: current dagql cache: %w", idInputDebugString(id), err)
	}
	ref, err := cache.resultCallRefByResultID(ctx, clientMetadata.SessionID, id.EngineResultID())
	if err != nil {
		return nil, fmt.Errorf("resolve ID input %q: %w", idInputDebugString(id), err)
	}
	return ref, nil
}

type lazyRefArgKey struct{}

// withLazyRefArg is for writing a lazy-ref argument (InputSpec.LazyRef), of the
// call being made or of one written inline in it. The resolver gets its recipe
// and never a handle, so a result the argument refers to is held and its value
// is not loaded (heldRefFromIDInput): loading it would decode its object and its
// dependencies, which the call doesn't need.
func withLazyRefArg(ctx context.Context) context.Context {
	return context.WithValue(ctx, lazyRefArgKey{}, true)
}

// heldRefFromIDInput is a reference to the result the cache takes the recipe ID
// id for, which the session then holds: where the cache holds the value id
// names of its call (takesByValue), the call is taken as a result is, so that
// what is keyed by it and what loads it mean one result. It returns none
// otherwise, and the call is written inline.
//
// A value named below a call written inline is keyed here and loaded by recipe
// ID later: should its entry stop being servable to the session in between, the
// load takes another run under this one's name. A load by handle can't.
func heldRefFromIDInput(ctx context.Context, id *call.ID) (*ResultCallRef, error) {
	values := id.ValueDigests()
	if len(values) == 0 {
		return nil, nil
	}
	cache, err := EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("take the values of %s: %w", idInputDebugString(id), err)
	}
	var sessionID string
	if clientMetadata, err := engine.ClientMetadataFromContext(ctx); err == nil {
		sessionID = clientMetadata.SessionID
	}
	byValue, err := cache.takesByValue(sessionID, values)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", idInputDebugString(id), err)
	}
	srv := CurrentDagqlServer(ctx)
	if !byValue || sessionID == "" || srv == nil {
		return nil, nil
	}
	var loadWith TypeResolver
	if ctx.Value(lazyRefArgKey{}) == nil {
		loadWith = srv
	}
	resultID, err := cache.holdValue(ctx, sessionID, loadWith, values[0])
	if err != nil || resultID == 0 {
		return nil, err
	}
	return cache.resultCallRefByResultID(ctx, sessionID, uint64(resultID))
}

// declaringSpec is the field of the recipe ID id, whose declarations hold for the
// ID's call. A field that the schema of srv doesn't have declares nothing, and
// nor does a module's: its field is the one in its module's schema, which a field
// of the same name here says nothing of.
func declaringSpec(srv *Server, id *call.ID) (FieldSpec, bool) {
	if srv == nil || id.Module() != nil {
		return FieldSpec{}, false
	}
	return srv.recipeFieldSpec(id)
}

// takeDeclarations gives frame, the call of the recipe ID id, what its field and
// arguments declare of it: that it follows from its inputs
// (FieldSpec.FollowsFromInputs, InputSpec.DeclaresFollowsFromInputs), and which
// arguments are code (InputSpec.Code).
func (frame *ResultCall) takeDeclarations(ctx context.Context, id *call.ID) {
	spec, ok := declaringSpec(CurrentDagqlServer(ctx), id)
	if !ok {
		return
	}
	spec.markCodeArgs(frame.Args)
	frame.FollowsFromInputs = spec.followsFromInputs(frame.Args) &&
		(spec.FollowsWithdrawn == nil || !spec.FollowsWithdrawn(id))
}

func resultCallFromRecipeIDInput(ctx context.Context, id *call.ID, memo recipeCallMemo) (*ResultCall, error) {
	if id == nil {
		return nil, nil
	}
	if id.IsHandle() {
		return nil, fmt.Errorf("handle-form IDs cannot be converted to inline recipe calls: %s", idInputDebugString(id))
	}

	var callType *ResultCallType
	if id.Type() != nil {
		callType = NewResultCallType(id.Type().ToAST())
	}
	frame := &ResultCall{
		Kind:      ResultCallKindField,
		Type:      callType,
		Field:     id.Field(),
		View:      id.View(),
		Nth:       id.Nth(),
		EffectIDs: id.EffectIDs(),
		// A value the ID names that the cache holds is a result, referred
		// to as one (heldRefFromIDInput). One written inline names none here.
		ExtraDigests: withoutValueDigests(id.ExtraDigests()),
	}

	if receiver := id.Receiver(); receiver != nil {
		receiverRef, err := resultCallRefFromIDInput(ctx, receiver, memo)
		if err != nil {
			return nil, fmt.Errorf("receiver: %w", err)
		}
		frame.Receiver = receiverRef
	}
	if mod := id.Module(); mod != nil {
		modRef, err := resultCallRefFromIDInput(ctx, mod.ID(), memo)
		if err != nil {
			return nil, fmt.Errorf("module: %w", err)
		}
		frame.Module = &ResultCallModule{
			ResultRef: modRef,
			Name:      mod.Name(),
			Ref:       mod.Ref(),
			Pin:       mod.Pin(),
		}
	}
	var lazyRefs map[string]bool
	if srv := CurrentDagqlServer(ctx); srv != nil {
		lazyRefs = srv.lazyRefArgNames(id)
	}
	for _, arg := range id.Args() {
		argCtx := ctx
		if lazyRefs[arg.Name()] {
			argCtx = withLazyRefArg(ctx)
		}
		converted, err := resultCallArgFromRecipeArgument(argCtx, arg, memo)
		if err != nil {
			return nil, fmt.Errorf("arg %q: %w", arg.Name(), err)
		}
		frame.Args = append(frame.Args, converted)
	}
	for _, input := range id.ImplicitInputs() {
		converted, err := resultCallArgFromRecipeArgument(ctx, input, memo)
		if err != nil {
			return nil, fmt.Errorf("implicit input %q: %w", input.Name(), err)
		}
		frame.ImplicitInputs = append(frame.ImplicitInputs, converted)
	}
	frame.takeDeclarations(ctx, id)
	frame.clearDeclarationOverOpenInputs()
	return frame, nil
}

func resultCallArgFromRecipeArgument(ctx context.Context, arg *call.Argument, memo recipeCallMemo) (*ResultCallArg, error) {
	if arg == nil {
		return nil, nil
	}
	value, err := resultCallLiteralFromRecipeLiteral(ctx, arg.Value(), memo)
	if err != nil {
		return nil, err
	}
	return &ResultCallArg{
		Name:        arg.Name(),
		IsSensitive: arg.IsSensitive(),
		Value:       value,
	}, nil
}

// Symmetric with resultCallLiteralFromCallLiteral; the two differ in how
// structural input digests get resolved, and in that this one threads a
// recipeCallMemo.
func resultCallLiteralFromRecipeLiteral(ctx context.Context, lit call.Literal, memo recipeCallMemo) (*ResultCallLiteral, error) {
	switch v := lit.(type) {
	case nil:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindNull}, nil
	case *call.LiteralNull:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindNull}, nil
	case *call.LiteralBool:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindBool, BoolValue: v.Value()}, nil
	case *call.LiteralInt:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindInt, IntValue: v.Value()}, nil
	case *call.LiteralFloat:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindFloat, FloatValue: v.Value()}, nil
	case *call.LiteralString:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: v.Value()}, nil
	case *call.LiteralBytes:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindBytes, BytesValue: v.Value()}, nil
	case *call.LiteralEnum:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindEnum, EnumValue: v.Value()}, nil
	case *call.LiteralDigestedString:
		return &ResultCallLiteral{
			Kind:                 ResultCallLiteralKindDigestedString,
			DigestedStringValue:  v.Value(),
			DigestedStringDigest: v.Digest(),
		}, nil
	case *call.LiteralID:
		ref, err := resultCallRefFromIDInput(ctx, v.Value(), memo)
		if err != nil {
			return nil, err
		}
		return &ResultCallLiteral{
			Kind:      ResultCallLiteralKindResultRef,
			ResultRef: ref,
		}, nil
	case *call.LiteralList:
		items := make([]*ResultCallLiteral, 0, v.Len())
		for _, item := range v.Values() {
			converted, err := resultCallLiteralFromRecipeLiteral(ctx, item, memo)
			if err != nil {
				return nil, err
			}
			items = append(items, converted)
		}
		return &ResultCallLiteral{
			Kind:      ResultCallLiteralKindList,
			ListItems: items,
		}, nil
	case *call.LiteralObject:
		fields := make([]*ResultCallArg, 0, v.Len())
		for _, field := range v.Args() {
			converted, err := resultCallLiteralFromRecipeLiteral(ctx, field.Value(), memo)
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", field.Name(), err)
			}
			fields = append(fields, &ResultCallArg{
				Name:        field.Name(),
				IsSensitive: field.IsSensitive(),
				Value:       converted,
			})
		}
		return &ResultCallLiteral{
			Kind:         ResultCallLiteralKindObject,
			ObjectFields: fields,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported recipe input literal %T", lit)
	}
}

func resultCallArgFromInput(ctx context.Context, name string, input Input, sensitive bool) (*ResultCallArg, error) {
	if input == nil {
		return nil, fmt.Errorf("nil input for arg %q", name)
	}
	lit, err := resultCallLiteralFromInput(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("arg %q: %w", name, err)
	}
	return &ResultCallArg{
		Name:        name,
		IsSensitive: sensitive,
		Value:       lit,
	}, nil
}

func resultCallLiteralFromInput(ctx context.Context, input Input) (*ResultCallLiteral, error) {
	if input == nil {
		return &ResultCallLiteral{Kind: ResultCallLiteralKindNull}, nil
	}
	if idable, ok := UnwrapAs[IDable](input); ok {
		id, err := idable.ID()
		if err != nil {
			return nil, fmt.Errorf("ID input %T is invalid: %w", input, err)
		}
		ref, err := resultCallRefFromIDInput(ctx, id, recipeCallMemo{})
		if err != nil {
			return nil, err
		}
		return &ResultCallLiteral{
			Kind:      ResultCallLiteralKindResultRef,
			ResultRef: ref,
		}, nil
	}
	if opt, ok := input.(resultCallOptionalInput); ok {
		val, valid := opt.resultCallOptionalValue()
		if !valid {
			return &ResultCallLiteral{Kind: ResultCallLiteralKindNull}, nil
		}
		return resultCallLiteralFromInput(ctx, val)
	}
	if arr, ok := input.(resultCallArrayInput); ok {
		values := arr.resultCallArrayValues()
		items := make([]*ResultCallLiteral, 0, len(values))
		for _, value := range values {
			item, err := resultCallLiteralFromInput(ctx, value)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		return &ResultCallLiteral{
			Kind:      ResultCallLiteralKindList,
			ListItems: items,
		}, nil
	}
	if obj, ok := input.(resultCallInputObject); ok {
		decodedFields := obj.resultCallInputObjectFields()
		if decodedFields == nil {
			return nil, fmt.Errorf("input object %T is missing decoded fields", input)
		}
		fields := make([]*ResultCallArg, 0, len(decodedFields))
		for _, field := range decodedFields {
			arg, err := resultCallArgFromInput(ctx, field.name, field.value, false)
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", field.name, err)
			}
			fields = append(fields, arg)
		}
		return &ResultCallLiteral{
			Kind:         ResultCallLiteralKindObject,
			ObjectFields: fields,
		}, nil
	}
	return resultCallLiteralFromCallLiteral(ctx, input.ToLiteral())
}

// Symmetric with resultCallLiteralFromRecipeLiteral; the two differ in how
// structural input digests get resolved.
func resultCallLiteralFromCallLiteral(ctx context.Context, lit call.Literal) (*ResultCallLiteral, error) {
	switch v := lit.(type) {
	case nil:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindNull}, nil
	case *call.LiteralNull:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindNull}, nil
	case *call.LiteralBool:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindBool, BoolValue: v.Value()}, nil
	case *call.LiteralInt:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindInt, IntValue: v.Value()}, nil
	case *call.LiteralFloat:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindFloat, FloatValue: v.Value()}, nil
	case *call.LiteralString:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: v.Value()}, nil
	case *call.LiteralBytes:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindBytes, BytesValue: v.Value()}, nil
	case *call.LiteralEnum:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindEnum, EnumValue: v.Value()}, nil
	case *call.LiteralDigestedString:
		return &ResultCallLiteral{
			Kind:                 ResultCallLiteralKindDigestedString,
			DigestedStringValue:  v.Value(),
			DigestedStringDigest: v.Digest(),
		}, nil
	case *call.LiteralID:
		ref, err := resultCallRefFromIDInput(ctx, v.Value(), recipeCallMemo{})
		if err != nil {
			return nil, err
		}
		return &ResultCallLiteral{
			Kind:      ResultCallLiteralKindResultRef,
			ResultRef: ref,
		}, nil
	case *call.LiteralList:
		items := make([]*ResultCallLiteral, 0, v.Len())
		for _, item := range v.Values() {
			converted, err := resultCallLiteralFromCallLiteral(ctx, item)
			if err != nil {
				return nil, err
			}
			items = append(items, converted)
		}
		return &ResultCallLiteral{
			Kind:      ResultCallLiteralKindList,
			ListItems: items,
		}, nil
	case *call.LiteralObject:
		fields := make([]*ResultCallArg, 0, v.Len())
		for _, field := range v.Args() {
			converted, err := resultCallLiteralFromCallLiteral(ctx, field.Value())
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", field.Name(), err)
			}
			fields = append(fields, &ResultCallArg{
				Name:        field.Name(),
				IsSensitive: field.IsSensitive(),
				Value:       converted,
			})
		}
		return &ResultCallLiteral{
			Kind:         ResultCallLiteralKindObject,
			ObjectFields: fields,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported input literal %T", lit)
	}
}

// boundInput is input as the field takes it, where arg, written from it, refers
// to a result for a value input names (heldRefFromIDInput): the field then gets
// that result's handle in the ID's place, and loads the one the call is keyed
// by. A lazy-ref argument is carried by its recipe, not loaded, and stays.
func boundInput(ctx context.Context, argSpec InputSpec, input Input, arg *ResultCallArg) (Input, error) {
	if argSpec.LazyRef || !namesValues(input) {
		return input, nil
	}
	val, err := inputValueFromResultCallLiteralWithIDs(ctx, arg.Value, lazyIDFromResultCallRef)
	if err != nil {
		return nil, fmt.Errorf("arg %q: %w", argSpec.Name, err)
	}
	bound, err := argSpec.Type.Decoder().DecodeInput(val)
	if err != nil {
		return nil, fmt.Errorf("arg %q value using %T: %w", argSpec.Name, argSpec.Type.Decoder(), err)
	}
	return bound, nil
}

// namesValues reports whether input holds a recipe ID that names a value of its
// call. It walks input as resultCallLiteralFromInput does: the literal of an
// input can't be read where it holds a handle ID.
func namesValues(input Input) bool {
	if input == nil {
		return false
	}
	if idable, ok := UnwrapAs[IDable](input); ok {
		id, err := idable.ID()
		return err == nil && id != nil && !id.IsHandle() && len(id.ValueDigests()) > 0
	}
	if opt, ok := input.(resultCallOptionalInput); ok {
		val, valid := opt.resultCallOptionalValue()
		return valid && namesValues(val)
	}
	if arr, ok := input.(resultCallArrayInput); ok {
		return slices.ContainsFunc(arr.resultCallArrayValues(), namesValues)
	}
	if obj, ok := input.(resultCallInputObject); ok {
		return slices.ContainsFunc(obj.resultCallInputObjectFields(), func(field inputObjectField) bool {
			return namesValues(field.value)
		})
	}
	return false
}

func handleIDFromResultCallRef(ctx context.Context, ref *ResultCallRef) (*call.ID, error) {
	if err := ref.Validate(); err != nil {
		return nil, err
	}
	cache, err := EngineCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve result ref: %w", err)
	}
	if ref.Call != nil {
		// The handle names the result the caller's session would be served
		// for the call. Without a session, only a result that requires no
		// session resources does.
		var sessionID string
		if md, err := engine.ClientMetadataFromContext(ctx); err == nil {
			sessionID = md.SessionID
		}
		resultID, err := cache.resultIDForCall(ctx, sessionID, ref.Call)
		if err != nil {
			// The inline recipe has no attached result in the e-graph — e.g.
			// a client-supplied recipe-form handle (rebuilt from telemetry)
			// whose producing call's results were released. Hand back the
			// recipe form itself: the consumer then evaluates it on use,
			// exactly as node(id:) on the same handle would, instead of
			// refusing an argument that is perfectly addressable. The
			// pre-resolved ResultID is only a shortcut; the recipe is the
			// truth.
			recipeID, recipeErr := ref.Call.RecipeID(ctx)
			if recipeErr != nil {
				return nil, errors.Join(err, fmt.Errorf("rebuild recipe ID: %w", recipeErr))
			}
			return recipeID, nil
		}
		ref = &ResultCallRef{ResultID: uint64(resultID)}
	}
	lookup, err := cache.sharedResultByResultID(ctx, "", sharedResultID(ref.ResultID), sharedResultLookupExact)
	if err != nil {
		return nil, err
	}
	var gqlType *ast.Type
	if frame := lookup.res.loadResultCall(); frame != nil && frame.Type != nil {
		gqlType = frame.Type.toAST()
	}
	if gqlType == nil && lookup.res.self != nil {
		gqlType = lookup.res.self.Type()
	}
	if gqlType == nil {
		return nil, fmt.Errorf("result ref %d is missing a GraphQL type", ref.ResultID)
	}
	return call.NewEngineResultID(ref.ResultID, call.NewType(gqlType)), nil
}

func inputValueFromResultCallLiteral(ctx context.Context, lit *ResultCallLiteral) (any, error) {
	return inputValueFromResultCallLiteralWithIDs(ctx, lit, handleIDFromResultCallRef)
}

// lazyIDFromResultCallRef preserves inline recipes even when their results are
// still cached. Turning one into a handle loses the lazy argument's provenance
// and can force a resource-bearing object from another session to load eagerly.
// Explicit handles (such as currentNode) retain their existing behavior.
func lazyIDFromResultCallRef(ctx context.Context, ref *ResultCallRef) (*call.ID, error) {
	if err := ref.Validate(); err != nil {
		return nil, err
	}
	if ref.Call != nil {
		return ref.Call.RecipeID(ctx)
	}
	return handleIDFromResultCallRef(ctx, ref)
}

func inputValueFromResultCallLiteralWithIDs(ctx context.Context, lit *ResultCallLiteral, idFromRef func(context.Context, *ResultCallRef) (*call.ID, error)) (any, error) {
	if lit == nil {
		return nil, nil
	}
	switch lit.Kind {
	case ResultCallLiteralKindNull:
		return nil, nil
	case ResultCallLiteralKindBool:
		return lit.BoolValue, nil
	case ResultCallLiteralKindInt:
		return lit.IntValue, nil
	case ResultCallLiteralKindFloat:
		return lit.FloatValue, nil
	case ResultCallLiteralKindString:
		return lit.StringValue, nil
	case ResultCallLiteralKindBytes:
		return slices.Clone(lit.BytesValue), nil
	case ResultCallLiteralKindEnum:
		return lit.EnumValue, nil
	case ResultCallLiteralKindDigestedString:
		return lit.DigestedStringValue, nil
	case ResultCallLiteralKindResultRef:
		return idFromRef(ctx, lit.ResultRef)
	case ResultCallLiteralKindList:
		values := make([]any, 0, len(lit.ListItems))
		for _, item := range lit.ListItems {
			val, err := inputValueFromResultCallLiteralWithIDs(ctx, item, idFromRef)
			if err != nil {
				return nil, err
			}
			values = append(values, val)
		}
		return values, nil
	case ResultCallLiteralKindObject:
		values := make(map[string]any, len(lit.ObjectFields))
		for _, field := range lit.ObjectFields {
			if field == nil {
				continue
			}
			val, err := inputValueFromResultCallLiteralWithIDs(ctx, field.Value, idFromRef)
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", field.Name, err)
			}
			values[field.Name] = val
		}
		return values, nil
	default:
		return nil, fmt.Errorf("unsupported frame literal kind %q", lit.Kind)
	}
}
