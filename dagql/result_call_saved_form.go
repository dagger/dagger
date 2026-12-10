package dagql

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/dagger/dagger/dagql/call"
)

// A frame names by its call an input that has no result (ResultCallRef.Call),
// and the frames of that call are shared wherever its recipe shares them. JSON
// has no way to say that a call was already written, so the JSON of a frame
// writes such a call once for every path to it (inlineCallBytes).
//
// A recipe ID does have a way: it holds each call once, by its digest
// (callpbv1.RecipeDAG). So an engine's save writes a call an argument names
// inline as its encoded ID (ResultCallLiteral.CallID) when an ID can stand for
// it, and a start reads the call back from the ID, with its frames shared
// again (loadCallIDs). Nothing but the JSON of a saved frame changes: the
// frame in memory names the call as it did, and so do the JSON of an export
// and of a blob-backed cache's records.
//
// An ID stands for a call when every frame of it is one an ID carries whole
// (callsAsIDs), and decoding the ID gives back the same frames
// (encodedCallID). What it does not stand for is written nested, as before:
//
//   - a call that names a result, by its number: the ID of one would hold the
//     result's own recipe in place of the reference to it;
//   - a call known only by its recipe digest (ResultCallKindRecipe), or a
//     synthetic one;
//   - a call with a sensitive argument, which an ID leaves out;
//   - a call whose frames carry what a frame knows of its field
//     (ProfileSkip, FollowsFromInputs), which an ID has no place for;
//   - a call a frame names as its receiver or its module, and not in an
//     argument: only an argument is ever given as a recipe and carried
//     through (InputSpec.LazyRef), and a literal has room to name the ID
//     where a reference has none.

// savedCallIDRow is the row a literal that names its call by ID
// (ResultCallLiteral.CallID) names in its ResultRef, as a save writes it. No
// store holds that row, and no entry depends on it. An engine that does not
// read the ID therefore reads a reference to a row the entry does not depend
// on, and refuses the store at import (validateStoredOwnership) for every
// such record: without it, it would read an argument that names nothing, and
// find that out only where it derives a digest of the frame.
const savedCallIDRow = ^uint64(0)

// maxSavedCallIDBytes is how long an encoded ID a save writes for a call can
// be (savedForm). An ID holds each call once, so its length is that of the
// recipe, and a start reads it back into as many frames as it has calls. The
// largest of one long agent session, the tool object of
// maxSavedInlineCallBytes, is two thirds of a megabyte.
const maxSavedCallIDBytes = 8 << 20

// inlineCallCounter estimates how many bytes of a frame's JSON are the calls
// the frame names inline, by visiting each frame once: a call is counted
// once for every path to it, as the JSON writes it, by adding what was
// counted for a frame wherever the frame is named again. The count doesn't
// grow past the limit and one.
type inlineCallCounter struct {
	// asIDs says the frame is written as an engine's save writes it
	// (savedForm): a call an argument names inline is written as its ID
	// when one can stand for it, and is not counted.
	asIDs    bool
	limit    int64
	writable callsAsIDs
	counted  map[*ResultCall]int64
}

// inputs counts the calls frame itself names inline, and not frame.
func (count *inlineCallCounter) inputs(frame *ResultCall) int64 {
	var n int64
	frame.inlineCalls(func(named *ResultCall, arg *ResultCallLiteral) bool {
		if arg != nil && count.asIDs && count.writtenAsID(named) {
			return true
		}
		// A sum of two counts that are at most the limit and one.
		n = min(n+count.call(named), count.limit+1)
		return n <= count.limit
	})
	return n
}

func (count *inlineCallCounter) writtenAsID(frame *ResultCall) bool {
	if count.writable == nil {
		count.writable = callsAsIDs{}
	}
	return count.writable.is(frame)
}

// call counts frame written out: its own JSON, and the calls it names
// inline.
func (count *inlineCallCounter) call(frame *ResultCall) int64 {
	if n, done := count.counted[frame]; done {
		return n
	}
	if count.counted == nil {
		count.counted = map[*ResultCall]int64{}
	}
	// A frame doesn't name itself. Were one to, it counts once.
	count.counted[frame] = 0
	n := min(count.inputs(frame)+frame.ownWrittenBytes(), count.limit+1)
	count.counted[frame] = n
	return n
}

// savedInlineCallBytes is inlineCallBytes for the JSON an engine's save
// writes for frame (savedForm): the calls it writes as IDs are not counted.
// Whether an ID is one a save writes, it finds as it encodes it
// (maxSavedCallIDBytes).
//
// It only reads the frame, and nothing of the cache.
func (frame *ResultCall) savedInlineCallBytes(limit int64) int64 {
	if frame == nil {
		return 0
	}
	count := inlineCallCounter{asIDs: true, limit: limit}
	return count.inputs(frame)
}

// callsAsIDs says of a call whether a recipe ID carries every frame of it
// whole, and remembers what it said of each frame. Whether the ID gives the
// call back is for the save to find as it encodes it (encodedCallID).
type callsAsIDs map[*ResultCall]bool

func (ids callsAsIDs) is(frame *ResultCall) bool {
	if ok, done := ids[frame]; done {
		return ok
	}
	// A frame doesn't name itself. One that did has no ID.
	ids[frame] = false
	ok := ids.frame(frame)
	ids[frame] = ok
	return ok
}

func (ids callsAsIDs) frame(frame *ResultCall) bool {
	if frame.Kind != ResultCallKindField || frame.Field == "" || frame.SyntheticOp != "" || frame.Recipe != "" ||
		frame.Type == nil || frame.ProfileSkip || frame.FollowsFromInputs {
		return false
	}
	for _, extra := range frame.ExtraDigests {
		if extra.Digest == "" {
			return false
		}
	}
	if frame.Receiver != nil && !ids.ref(frame.Receiver) {
		return false
	}
	if frame.Module != nil && !ids.ref(frame.Module.ResultRef) {
		return false
	}
	return ids.args(frame.Args) && ids.args(frame.ImplicitInputs)
}

func (ids callsAsIDs) ref(ref *ResultCallRef) bool {
	return ref != nil && ref.ResultID == 0 && ref.Call != nil && ids.is(ref.Call)
}

func (ids callsAsIDs) args(args []*ResultCallArg) bool {
	for _, arg := range args {
		if arg == nil || arg.IsSensitive || !ids.literal(arg.Value) {
			return false
		}
	}
	return true
}

func (ids callsAsIDs) literal(lit *ResultCallLiteral) bool {
	if lit == nil || lit.CallID != nil {
		return false
	}
	switch lit.Kind {
	case ResultCallLiteralKindNull, ResultCallLiteralKindBool, ResultCallLiteralKindInt, ResultCallLiteralKindFloat,
		ResultCallLiteralKindString, ResultCallLiteralKindBytes, ResultCallLiteralKindEnum, ResultCallLiteralKindDigestedString:
		return true
	case ResultCallLiteralKindResultRef:
		return ids.ref(lit.ResultRef)
	case ResultCallLiteralKindList:
		for _, item := range lit.ListItems {
			if !ids.literal(item) {
				return false
			}
		}
		return true
	case ResultCallLiteralKindObject:
		return ids.args(lit.ObjectFields)
	default:
		return false
	}
}

// savedForm returns frame as an engine's save writes it: with each call an
// argument names inline, in frame or in a call frame names inline and the
// save writes nested, named by its encoded ID (ResultCallLiteral.CallID) when
// an ID can stand for it. It is frame itself when there is no such call, and
// a copy of it otherwise: frame is not changed.
//
// The save left the calls it expected to write as IDs out of its count when
// it read the entry (savedInlineCallBytes). One whose ID does not give it
// back is written nested after all, and the save fails for a frame that then
// writes more nested than it may (maxSavedInlineCallBytes), as it does for
// one with an ID longer than it writes (maxSavedCallIDBytes): the save
// leaves the entry out, as one it cannot encode (persistRefusedRecords).
//
// It only reads the frame, and nothing of the cache: no call an ID stands
// for names a result.
func (frame *ResultCall) savedForm(ctx context.Context) (*ResultCall, error) {
	if frame == nil || frame.inlineCalls(func(*ResultCall, *ResultCallLiteral) bool { return false }) {
		return frame, nil
	}
	written := frame.clone()
	form := savedFormCalls{writable: callsAsIDs{}, visited: map[*ResultCall]struct{}{}}
	form.collect(written)
	if len(form.args) == 0 {
		return frame, nil
	}
	// Every ID is encoded before any literal is changed: a call written
	// nested where one names it can be part of a call written as an ID
	// where another does.
	encoded := make(map[*ResultCall]*string, len(form.args))
	nested := false
	for _, arg := range form.args {
		named := arg.ResultRef.Call
		if _, done := encoded[named]; done {
			continue
		}
		var id *string
		if enc, ok := encodedCallID(ctx, named); ok {
			if len(enc) > maxSavedCallIDBytes {
				return nil, fmt.Errorf("call frame names a call inline whose ID takes %d bytes to write, more than %d", len(enc), maxSavedCallIDBytes)
			}
			id = &enc
		}
		encoded[named] = id
		nested = nested || id == nil
	}
	for _, arg := range form.args {
		if id := encoded[arg.ResultRef.Call]; id != nil {
			arg.CallID, arg.ResultRef = id, &ResultCallRef{ResultID: savedCallIDRow}
		}
	}
	if nested && written.inlineCallBytes(maxSavedInlineCallBytes) > maxSavedInlineCallBytes {
		return nil, fmt.Errorf("call frame names a call inline that no ID gives back, and that takes more than %d bytes to write nested", maxSavedInlineCallBytes)
	}
	return written, nil
}

// savedFormCalls collects the literals of a frame that name a call an ID
// can stand for (callsAsIDs), in the frame and in the calls it names inline
// that are written nested.
type savedFormCalls struct {
	writable callsAsIDs
	visited  map[*ResultCall]struct{}
	args     []*ResultCallLiteral
}

func (form *savedFormCalls) collect(frame *ResultCall) {
	if _, done := form.visited[frame]; done {
		return
	}
	form.visited[frame] = struct{}{}
	frame.inlineCalls(func(named *ResultCall, arg *ResultCallLiteral) bool {
		if arg != nil && form.writable.is(named) {
			form.args = append(form.args, arg)
		} else {
			form.collect(named)
		}
		return true
	})
}

// encodedCallID returns the encoded recipe ID of the call named, and whether
// the ID stands for it: decoding it gives back frames that are the same as
// the call's, field for field, and that compute the content-preferred
// digests the call's frames carry.
func encodedCallID(ctx context.Context, named *ResultCall) (string, bool) {
	id, err := named.recipeID(ctx, nil)
	if err != nil {
		return "", false
	}
	encoded, err := id.Encode()
	if err != nil {
		return "", false
	}
	back, err := callFromEncodedID(encoded)
	if err != nil {
		return "", false
	}
	same := sameCalls{}
	if !same.frame(named, back) || !same.contentPreferred() {
		return "", false
	}
	return encoded, true
}

// callFromEncodedID returns the call an encoded recipe ID holds, as a load
// of that recipe carries an argument through (resultCallFromRecipeIDInput):
// its frames are shared wherever the recipe shares them.
func callFromEncodedID(encoded string) (*ResultCall, error) {
	var id call.ID
	if err := id.Decode(encoded); err != nil {
		return nil, err
	}
	if id.IsHandle() || id.Call() == nil {
		return nil, fmt.Errorf("encoded call ID holds no recipe")
	}
	// A recipe ID names no result: nothing of a context is read.
	frame, err := resultCallFromRecipeIDInput(context.Background(), &id, recipeCallMemo{})
	if err != nil {
		return nil, err
	}
	if frame == nil {
		return nil, fmt.Errorf("encoded call ID holds no call")
	}
	return frame, nil
}

// loadCallIDs gives frame, as decoded from the JSON of a saved frame, the
// calls that JSON names by their IDs (ResultCallLiteral.CallID): each
// literal names its call by reference again, as the frame the save wrote
// did. Each ID is decoded by itself, as an argument given as a recipe is.
//
// The calls the JSON wrote nested are a tree, each frame its own, and are
// visited for theirs. A decoded call holds no ID, and its frames are shared:
// it is not visited. A frame that names no call by ID costs a walk of its
// arguments, and nothing allocated.
func (frame *ResultCall) loadCallIDs() error {
	if frame == nil {
		return nil
	}
	if ref := frame.Receiver; ref != nil {
		if err := ref.Call.loadCallIDs(); err != nil {
			return err
		}
	}
	if mod := frame.Module; mod != nil && mod.ResultRef != nil {
		if err := mod.ResultRef.Call.loadCallIDs(); err != nil {
			return err
		}
	}
	for _, arg := range frame.Args {
		if arg != nil {
			if err := arg.Value.loadCallIDs(); err != nil {
				return err
			}
		}
	}
	for _, input := range frame.ImplicitInputs {
		if input != nil {
			if err := input.Value.loadCallIDs(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (lit *ResultCallLiteral) loadCallIDs() error {
	if lit == nil {
		return nil
	}
	if lit.CallID != nil {
		if ref := lit.ResultRef; lit.Kind != ResultCallLiteralKindResultRef ||
			ref != nil && (ref.ResultID != savedCallIDRow || ref.Call != nil) {
			return fmt.Errorf("%s literal names a call by its ID beside its value", lit.Kind)
		}
		named, err := callFromEncodedID(*lit.CallID)
		if err != nil {
			return fmt.Errorf("call ID: %w", err)
		}
		lit.ResultRef, lit.CallID = &ResultCallRef{Call: named}, nil
		return nil
	}
	if ref := lit.ResultRef; ref != nil {
		if err := ref.Call.loadCallIDs(); err != nil {
			return err
		}
	}
	for _, item := range lit.ListItems {
		if err := item.loadCallIDs(); err != nil {
			return err
		}
	}
	for _, field := range lit.ObjectFields {
		if field != nil {
			if err := field.Value.loadCallIDs(); err != nil {
				return err
			}
		}
	}
	return nil
}

// sameCalls compares a call with the one its ID decoded to, and remembers
// which frame of the second stands for each frame of the first.
type sameCalls map[*ResultCall]*ResultCall

// frame says whether b is a as an ID carries it: the same in everything a
// frame's JSON writes but the content-preferred digest it carries
// (contentPreferred).
func (same sameCalls) frame(a, b *ResultCall) bool {
	if a == nil || b == nil {
		return a == b
	}
	if stood, done := same[a]; done {
		return stood == b
	}
	same[a] = b
	if a.Kind != b.Kind || a.Field != b.Field || a.SyntheticOp != b.SyntheticOp || a.View != b.View || a.Nth != b.Nth ||
		a.ProfileSkip != b.ProfileSkip || a.FollowsFromInputs != b.FollowsFromInputs || a.Recipe != b.Recipe ||
		!slices.Equal(a.EffectIDs, b.EffectIDs) || !slices.Equal(a.ExtraDigests, b.ExtraDigests) {
		return false
	}
	for at, bt := a.Type, b.Type; at != nil || bt != nil; at, bt = at.Elem, bt.Elem {
		if at == nil || bt == nil || at.NamedType != bt.NamedType || at.NonNull != bt.NonNull {
			return false
		}
	}
	if (a.Module == nil) != (b.Module == nil) {
		return false
	}
	if a.Module != nil && (a.Module.Name != b.Module.Name || a.Module.Ref != b.Module.Ref || a.Module.Pin != b.Module.Pin ||
		!same.ref(a.Module.ResultRef, b.Module.ResultRef)) {
		return false
	}
	return same.ref(a.Receiver, b.Receiver) && same.args(a.Args, b.Args) && same.args(a.ImplicitInputs, b.ImplicitInputs)
}

func (same sameCalls) ref(a, b *ResultCallRef) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ResultID == 0 && b.ResultID == 0 && same.frame(a.Call, b.Call)
}

func (same sameCalls) args(a, b []*ResultCallArg) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] == nil || b[i] == nil || a[i].Name != b[i].Name || a[i].IsSensitive != b[i].IsSensitive ||
			!same.literal(a[i].Value, b[i].Value) {
			return false
		}
	}
	return true
}

func (same sameCalls) literal(a, b *ResultCallLiteral) bool {
	if a == nil || b == nil || a.Kind != b.Kind || a.CallID != nil || b.CallID != nil ||
		a.BoolValue != b.BoolValue || a.IntValue != b.IntValue || a.FloatValue != b.FloatValue ||
		a.StringValue != b.StringValue || !bytes.Equal(a.BytesValue, b.BytesValue) || a.EnumValue != b.EnumValue ||
		a.DigestedStringValue != b.DigestedStringValue || a.DigestedStringDigest != b.DigestedStringDigest ||
		len(a.ListItems) != len(b.ListItems) {
		return false
	}
	for i := range a.ListItems {
		if !same.literal(a.ListItems[i], b.ListItems[i]) {
			return false
		}
	}
	return same.ref(a.ResultRef, b.ResultRef) && same.args(a.ObjectFields, b.ObjectFields)
}

// contentPreferred says whether each frame an ID decoded to computes the
// content-preferred digest that the frame it stands for carries for its
// recipe (ResultCall.ContentPreferred): an ID has no place for the value, so
// a frame read back from one computes it. Its inputs are all calls named
// inline, which carry their content digests with them, so it computes the
// same wherever it is read.
func (same sameCalls) contentPreferred() bool {
	for a, b := range same {
		carried := a.carriedContentPreferred()
		if carried == nil {
			continue
		}
		recipe, err := b.deriveRecipeDigest(nil)
		if err != nil {
			return false
		}
		if carried.Recipe != recipe {
			// It is of another recipe: the frame does not use it.
			continue
		}
		computed, err := b.deriveContentPreferredDigest(nil)
		if err != nil || computed != carried.Digest {
			return false
		}
	}
	return true
}
