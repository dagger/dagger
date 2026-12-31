package dagql

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/opencontainers/go-digest"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/util/hashutil"
)

type ResultCallKind string

const (
	ResultCallKindField     ResultCallKind = "field"
	ResultCallKindSynthetic ResultCallKind = "synthetic"
)

// A frame built from a client's request holds its field and argument names, and
// the string arguments that have no escape, as slices of the request's text: the
// GraphQL lexer returns each of them as a slice of its input, so each keeps the
// whole text alive, kilobytes for a name of a few bytes. The frame's bytes count
// the lengths of its strings, so the text would also be memory the estimate
// misses. cloneDetached makes the copy that the cache or a result keeps for
// good, with a copy of every string, and is used once, where a frame built from
// a request first becomes theirs. A clone (clone) of a frame that is theirs
// already shares its strings, which no one changes, so it copies none.

// internedString returns a copy of s that holds only its own bytes, and that the
// process shares with the other frames that hold the same name while the
// process holds one (unique), since a cache holds few distinct names and many
// frames. The sharing may end at a collection: the copy is never a slice of
// anything larger, and that is all the caller may rely on.
func internedString(s string) string { return handleString(internString(s)) }

type ResultCallType struct {
	NamedType string          `json:"namedType,omitempty"`
	NonNull   bool            `json:"nonNull,omitempty"`
	Elem      *ResultCallType `json:"elem,omitempty"`
}

func NewResultCallType(gqlType *ast.Type) *ResultCallType {
	if gqlType == nil {
		return nil
	}
	return &ResultCallType{
		NamedType: gqlType.NamedType,
		NonNull:   gqlType.NonNull,
		Elem:      NewResultCallType(gqlType.Elem),
	}
}

func (typ *ResultCallType) clone() *ResultCallType {
	return typ.cloneWith(nil)
}

// cloneWith is clone with memo's choice of whether the clone copies its names
// (memo may be nil, which shares them).
func (typ *ResultCallType) cloneWith(memo *resultCallCloneMemo) *ResultCallType {
	if typ == nil {
		return nil
	}
	return &ResultCallType{
		NamedType: memo.name(typ.NamedType),
		NonNull:   typ.NonNull,
		Elem:      typ.Elem.cloneWith(memo),
	}
}

func (typ *ResultCallType) toAST() *ast.Type {
	if typ == nil {
		return nil
	}
	return &ast.Type{
		NamedType: typ.NamedType,
		NonNull:   typ.NonNull,
		Elem:      typ.Elem.toAST(),
	}
}

type ResultCallRef struct {
	ResultID uint64      `json:"resultID,omitempty"`
	Call     *ResultCall `json:"call,omitempty"`

	// shared is a runtime-only fast path for attached result refs. It is not
	// persisted and must never be the sole source of truth for identity.
	shared *sharedResult

	// named is runtime-only: the number of the result an ID named, when the
	// cache resolved that ID to the result of another number (the lowest of its
	// output class, resultCallRefByResultID). A function's process names a
	// result by the number it was given, so what a function reads is recorded
	// under it (ReadCollector). It is no part of the reference's identity.
	named sharedResultID
}

type ResultCallModule struct {
	ResultRef *ResultCallRef `json:"resultRef,omitempty"`
	Name      string         `json:"name,omitempty"`
	Ref       string         `json:"ref,omitempty"`
	Pin       string         `json:"pin,omitempty"`
}

// resultCallCloneMemo makes clone() DAG-preserving. Frames are stored as shared
// DAGs (see recipeCallMemo), so a naive deep clone re-expands the shared sub-DAG
// into a tree — one clone of a large shared frame exploded to ~3.3e8 objects and
// ~28GB in a runaway. Keyed by the source *ResultCall (the only shared join
// point; the Arg/Literal/Ref wrappers above each ResultCall are not themselves
// shared), so each distinct source frame is cloned once and reused. The copy is
// still fully independent of the original (distinct nodes); only sharing *within*
// one clone is preserved, which is safe because frames are frozen provenance
// (never mutated in place below the top-level spine).
//
// The memo also counts the bytes the clone allocates (bytes), node by node as
// each is made, so the clone's size is known when the clone is done and nothing
// walks it again (result_call_bytes.go).
type resultCallCloneMemo struct {
	frames map[*ResultCall]*ResultCall
	bytes  int64
	// detach makes the clone hold a copy of each of its strings, instead of
	// sharing the original's (cloneDetached).
	detach bool
}

// name returns the name as the clone holds it: a copy when the clone detaches,
// and the same string otherwise. A nil memo shares.
func (memo *resultCallCloneMemo) name(s string) string {
	if memo == nil || !memo.detach {
		return s
	}
	return internedString(s)
}

// text returns the value as the clone holds it: a copy of its own bytes when
// the clone detaches, and the same string otherwise.
func (memo *resultCallCloneMemo) text(s string) string {
	if memo == nil || !memo.detach {
		return s
	}
	return strings.Clone(s)
}

func newResultCallCloneMemo() *resultCallCloneMemo {
	return &resultCallCloneMemo{frames: map[*ResultCall]*ResultCall{}}
}

func (mod *ResultCallModule) clone() *ResultCallModule {
	return mod.cloneWith(newResultCallCloneMemo())
}

func (mod *ResultCallModule) cloneWith(memo *resultCallCloneMemo) *ResultCallModule {
	if mod == nil {
		return nil
	}
	return &ResultCallModule{
		ResultRef: mod.ResultRef.cloneWith(memo),
		Name:      memo.name(mod.Name),
		Ref:       memo.name(mod.Ref),
		Pin:       memo.name(mod.Pin),
	}
}

type ResultCallArg struct {
	Name        string `json:"name,omitempty"`
	IsSensitive bool   `json:"isSensitive,omitempty"`
	// Code is set where Value refers to a module whose code the call runs
	// (InputSpec.Code). The call takes it as it takes its Module.
	Code  bool               `json:"code,omitempty"`
	Value *ResultCallLiteral `json:"value,omitempty"`
}

func (arg *ResultCallArg) cloneWith(memo *resultCallCloneMemo) *ResultCallArg {
	if arg == nil {
		return nil
	}
	cp := &ResultCallArg{
		Name:        memo.name(arg.Name),
		IsSensitive: arg.IsSensitive,
		Code:        arg.Code,
		Value:       arg.Value.cloneWith(memo),
	}
	memo.bytes += cp.nodeBytes()
	return cp
}

type ResultCallLiteralKind string

const (
	ResultCallLiteralKindNull           ResultCallLiteralKind = "null"
	ResultCallLiteralKindBool           ResultCallLiteralKind = "bool"
	ResultCallLiteralKindInt            ResultCallLiteralKind = "int"
	ResultCallLiteralKindFloat          ResultCallLiteralKind = "float"
	ResultCallLiteralKindString         ResultCallLiteralKind = "string"
	ResultCallLiteralKindBytes          ResultCallLiteralKind = "bytes"
	ResultCallLiteralKindEnum           ResultCallLiteralKind = "enum"
	ResultCallLiteralKindDigestedString ResultCallLiteralKind = "digested_string"
	ResultCallLiteralKindResultRef      ResultCallLiteralKind = "result_ref"
	ResultCallLiteralKindList           ResultCallLiteralKind = "list"
	ResultCallLiteralKindObject         ResultCallLiteralKind = "object"
)

type ResultCallLiteral struct {
	Kind ResultCallLiteralKind `json:"kind"`

	BoolValue   bool    `json:"boolValue,omitempty"`
	IntValue    int64   `json:"intValue,omitempty"`
	FloatValue  float64 `json:"floatValue,omitempty"`
	StringValue string  `json:"stringValue,omitempty"`
	BytesValue  []byte  `json:"bytesValue,omitempty"`
	EnumValue   string  `json:"enumValue,omitempty"`

	DigestedStringValue  string        `json:"digestedStringValue,omitempty"`
	DigestedStringDigest digest.Digest `json:"digestedStringDigest,omitempty"`

	ResultRef    *ResultCallRef       `json:"resultRef,omitempty"`
	ListItems    []*ResultCallLiteral `json:"listItems,omitempty"`
	ObjectFields []*ResultCallArg     `json:"objectFields,omitempty"`
}

func (lit *ResultCallLiteral) cloneWith(memo *resultCallCloneMemo) *ResultCallLiteral {
	if lit == nil {
		return nil
	}
	cp := &ResultCallLiteral{
		Kind:                 lit.Kind,
		BoolValue:            lit.BoolValue,
		IntValue:             lit.IntValue,
		FloatValue:           lit.FloatValue,
		StringValue:          memo.text(lit.StringValue),
		BytesValue:           slices.Clone(lit.BytesValue),
		EnumValue:            memo.name(lit.EnumValue),
		DigestedStringValue:  memo.text(lit.DigestedStringValue),
		DigestedStringDigest: lit.DigestedStringDigest,
		ResultRef:            lit.ResultRef.cloneWith(memo),
	}
	if len(lit.ListItems) > 0 {
		cp.ListItems = make([]*ResultCallLiteral, 0, len(lit.ListItems))
		for _, item := range lit.ListItems {
			cp.ListItems = append(cp.ListItems, item.cloneWith(memo))
		}
	}
	if len(lit.ObjectFields) > 0 {
		cp.ObjectFields = make([]*ResultCallArg, 0, len(lit.ObjectFields))
		for _, field := range lit.ObjectFields {
			cp.ObjectFields = append(cp.ObjectFields, field.cloneWith(memo))
		}
	}
	memo.bytes += cp.nodeBytes()
	return cp
}

type ResultCall struct {
	Kind        ResultCallKind  `json:"kind"`
	Type        *ResultCallType `json:"type,omitempty"`
	Field       string          `json:"field,omitempty"`
	SyntheticOp string          `json:"syntheticOp,omitempty"`
	View        call.View       `json:"view,omitempty"`
	Nth         int64           `json:"nth,omitempty"`
	EffectIDs   []string        `json:"effectIDs,omitempty"`
	// ExtraDigests are the original extra digests explicitly attached when this
	// call/result was first created. They are useful provenance, but they are
	// not the authoritative merged digest state. The cache/e-graph remains the
	// source of truth for the full merged output-equivalence digest set.
	ExtraDigests   []call.ExtraDigest `json:"extraDigests,omitempty"`
	Receiver       *ResultCallRef     `json:"receiver,omitempty"`
	Module         *ResultCallModule  `json:"module,omitempty"`
	Args           []*ResultCallArg   `json:"args,omitempty"`
	ImplicitInputs []*ResultCallArg   `json:"implicitInputs,omitempty"`

	// ProfileSkip records that the wcprof OTel second source must NOT profile this
	// call: the reflection / schema-walk class that normal telemetry already hides
	// and that, when profiled, dominates OTel volume on a module-load workload.
	// (Native wcprof is opt-in/dev-only and keeps full detail — it ignores this bit.) It is set once, before the frame is
	// used, by core.AroundFunc from the static profileSkip(receiverType, field)
	// predicate, and it travels with the frame through clone()/fork() and JSON
	// persistence — so every singleflight joiner, every derived (nth-element) child,
	// every adopted/copied/imported result carries the producer's decision without a
	// per-site provenance audit. It is a pure function of the recipe, so it is
	// EXCLUDED from every digest (recipeDigest / contentPreferredDigest /
	// selfDigestAndInputRefs / callPB / recipeID) — two frames with the same recipe
	// necessarily agree on it, so excluding it is consistent, and it must never enter
	// callKey/callDigest/concurrencyKey. Only the OTel emit gates in cache.go read it;
	// native wcprof is opt-in/dev-only and keeps full detail (not gated). See
	// profileSkip in core/telemetry.go.
	ProfileSkip bool `json:"profileSkip,omitempty"`

	// FollowsFromInputs is the field's declaration that its result is a
	// function of its inputs and arguments alone (FieldSpec.FollowsFromInputs),
	// set when the frame is built. Like ProfileSkip it is a pure function of
	// the recipe, travels with the frame through clone, fork and records,
	// and enters no digest. A record carries it, so another cache, or the
	// Cloud, reads it without the schema.
	FollowsFromInputs bool `json:"followsFromInputs,omitempty"`

	// ContentAlone records of an object of a module that its content digest is
	// made of what the object holds alone. That of any other object that a call
	// made counts the call as well (core.ModuleFunction.withReturnedContentDigest).
	// It belongs to the content digest in ExtraDigests, so read it through
	// IdentifiedByContentAlone. It enters no digest, and the cache finds and joins
	// nothing by it.
	ContentAlone bool `json:"contentAlone,omitempty"`

	// Trivial is set where the call only takes a part out of its receiver
	// (FieldSpec.Trivial), as reading a module object's field does. It travels
	// with the frame as FollowsFromInputs does, and enters no digest.
	Trivial bool `json:"trivial,omitempty"`

	// ContentPreferred is the content-preferred digest an engine computed
	// for this frame, with the recipe digest of the frame it computed it for.
	// A clone writes it (cloneWith): from the frame's own memo once it has
	// been computed, or as the source carried it. So an engine's records, in
	// its exports and its store, carry the value it used, and an engine that
	// receives the record uses that value for a frame of the same recipe with
	// no content digest of its own (contentPreferredDigestWithVisiting), as
	// an engine that hits its own entry uses that entry's memo. The value
	// otherwise depends on the content digests the walk's refs happen to
	// carry on each engine, and core derives identities other calls see from
	// it, such as a service's hostname. A clone that changes the frame's
	// recipe leaves it unused; a fork, which derives a new frame, drops it.
	// It enters no digest.
	//
	// Where the frame's content digest counts a run, WithDigestOver sets this to
	// the frame's content name (contentName). That stays with the content digest,
	// also in a fork.
	ContentPreferred *ResultCallContentPreferred `json:"contentPreferred,omitempty"`

	// recipeDigest is memoized once the frame has reached its finalized
	// semantic shape. Do not mutate the frame after calling RecipeDigest.
	recipeDigestOnce sync.Once
	recipeDigestErr  error
	recipeDigest     digest.Digest
	// recipeDigestDerived is set once recipeDigest and recipeDigestErr are,
	// so that derivedRecipeDigest can read them without deriving them.
	recipeDigestDerived atomic.Bool

	// moduleResultIDs memoizes ModuleResultIDs for this frame, valid only for the
	// value of registeredFrameReplacements it was computed in.
	moduleResultIDs atomic.Pointer[moduleResultIDsMemo]

	// contentPreferredTelemetryDigest memoizes ContentPreferredDigestForTelemetry
	// for this frame, valid only for the frame generation it was computed in
	// (see resultCallFrameGeneration).
	contentPreferredTelemetryDigest atomic.Pointer[contentPreferredDigestMemo]

	// contentPreferredDigest is memoized once the frame has reached its
	// finalized semantic shape. Do not mutate the frame after calling
	// ContentPreferredDigest.
	contentPreferredDigestOnce sync.Once
	contentPreferredDigestErr  error
	contentPreferredDigest     digest.Digest
	// contentPreferredComputed is the memo with the frame's recipe digest,
	// set once a frame with no content digest has it: what a clone carries
	// as ContentPreferred.
	contentPreferredComputed atomic.Pointer[ResultCallContentPreferred]

	// ownBytes is the memory the frame takes that no other frame shares, its
	// spine, which the cache counts while a result holds the frame
	// (result_call_bytes.go). A clone sets it as it makes the frame, a fork when
	// it is made, and sealBytes sets it for a frame decoded or changed after its
	// clone. For a frame made some other way it is 0 until the frame is first
	// held, when it is measured. It is set before the frame is published and
	// changes only by a seal that runs before then.
	ownBytes atomic.Int64
	// nodes is the record of the memory of the nodes the frame shares with its
	// forks, which a clone or a decode made with the frame, and which every fork
	// of the frame points at. It is set before the frame is published and never
	// changes after. It is nil for a frame made some other way, which counts all
	// of its memory as its own (chargedBytes).
	nodes *frameNodes
	// holders is how many results of the cache hold the frame. The cache
	// counts the frame while it is above 0: it adds the frame's bytes when a
	// first result holds the frame and takes them away when the last lets go
	// (hold, unhold). A count and not a payer, so that results can share a frame
	// without a copy and one of them going leaves the others holding it.
	holders atomic.Int32
}

// ResultCallContentPreferred is a content-preferred digest an engine
// computed for a frame of a recipe (ResultCall.ContentPreferred).
type ResultCallContentPreferred struct {
	Recipe digest.Digest `json:"recipe"`
	Digest digest.Digest `json:"digest"`
	// Content is the content digest that Digest is the content name of
	// (contentName). It is empty where Digest was derived from the frame.
	Content digest.Digest `json:"content,omitempty"`
}

// carriedContentPreferred is what a clone of the frame carries: the value
// computed for this frame, or else the one it carries.
func (frame *ResultCall) carriedContentPreferred() *ResultCallContentPreferred {
	if computed := frame.contentPreferredComputed.Load(); computed != nil {
		return computed
	}
	return frame.ContentPreferred
}

// contentName is the frame's content name: what a content-preferred digest counts
// the frame by instead of its content digest, because that digest counts a run
// (WithDigestOver). It is nil for a frame that has none, or that has got another
// content digest since.
func (frame *ResultCall) contentName() *ResultCallContentPreferred {
	name := frame.ContentPreferred
	if name == nil || name.Content == "" || name.Content != frame.ContentDigest() {
		return nil
	}
	return name
}

// IdentifiedByContentAlone reports whether the frame is of an object of a module
// that has a content digest made of what it holds alone. The recipes of two such
// objects differ by what the objects hold, and those of any other two by the calls
// that made them (Query.__recipeDifferences).
func (frame *ResultCall) IdentifiedByContentAlone() bool {
	return frame != nil && frame.ContentAlone && frame.ContentDigest() != ""
}

// preferredContent is what a content-preferred digest counts a frame with a
// content digest by: its content name, or else that digest. It is "" for a frame
// with no content digest.
func (frame *ResultCall) preferredContent() digest.Digest {
	if name := frame.contentName(); name != nil {
		return name.Digest
	}
	return frame.ContentDigest()
}

type ResultCallStructuralInputRef struct {
	Result *ResultCallRef
	Digest digest.Digest
	// Code marks the module the call runs, which the cache takes as code
	// (cache_value_digest.go).
	Code bool
}

// clone returns a deep copy of frame, with the bytes it holds recorded on it.
// The copy shares the frame's strings.
func (frame *ResultCall) clone() *ResultCall {
	return frame.cloneFor(false)
}

// cloneDetached is clone with a copy of every string of the frame, so that the
// copy keeps nothing of the text the frame's strings are slices of. Use it
// where a frame built from a request first becomes the cache's or a result's,
// and clone for the copies made after that.
func (frame *ResultCall) cloneDetached() *ResultCall {
	return frame.cloneFor(true)
}

// cloneElement is clone for the frame of the nth element of the list that the
// frame is the call of: the clone has the element's number and the list's
// element type, in place of the list's type, and it records the bytes of that
// frame with the one walk of the clone, as clone does.
func (frame *ResultCall) cloneElement(nth int) *ResultCall {
	if frame == nil {
		return nil
	}
	memo := newResultCallCloneMemo()
	cp := frame.cloneWith(memo)
	cp.Nth = int64(nth)
	// An item is read out of the list's value (FieldSpec.FollowsFromInputs).
	cp.FollowsFromInputs = true
	// The list's extra digests name the list. The walk counted them.
	memo.bytes -= int64(cap(cp.ExtraDigests))*extraDigestBytes + extraDigestStringBytes(cp.ExtraDigests)
	cp.ExtraDigests = nil
	if cp.Type != nil {
		// The walk counted the list's type, which the element's frame has no
		// node for.
		memo.bytes -= resultCallTypeBytes + int64(len(cp.Type.NamedType))
		cp.Type = cp.Type.Elem
	}
	cp.recordBytes(memo.bytes)
	return cp
}

func (frame *ResultCall) cloneFor(detach bool) *ResultCall {
	if frame == nil {
		return nil
	}
	memo := newResultCallCloneMemo()
	memo.detach = detach
	cp := frame.cloneWith(memo)
	cp.recordBytes(memo.bytes)
	return cp
}

func (frame *ResultCall) cloneWith(memo *resultCallCloneMemo) *ResultCall {
	if frame == nil {
		return nil
	}
	if cp := memo.frames[frame]; cp != nil {
		return cp
	}
	cp := &ResultCall{
		Kind:         frame.Kind,
		Type:         frame.Type.cloneWith(memo),
		Field:        memo.name(frame.Field),
		SyntheticOp:  memo.name(frame.SyntheticOp),
		View:         call.View(memo.name(string(frame.View))),
		Nth:          frame.Nth,
		EffectIDs:    slices.Clone(frame.EffectIDs),
		ExtraDigests: slices.Clone(frame.ExtraDigests),
		ProfileSkip:  frame.ProfileSkip,
		// A pure function of the recipe, as ProfileSkip is.
		FollowsFromInputs: frame.FollowsFromInputs,
		ContentAlone:      frame.ContentAlone,
		Trivial:           frame.Trivial,
		// Immutable once set, so the clone shares it.
		ContentPreferred: frame.carriedContentPreferred(),
	}
	// Register before recursing so a shared (or, defensively, cyclic) sub-DAG
	// resolves to this same clone instead of being re-expanded into a tree.
	memo.frames[frame] = cp
	cp.Receiver = frame.Receiver.cloneWith(memo)
	cp.Module = frame.Module.cloneWith(memo)
	if len(frame.Args) > 0 {
		cp.Args = make([]*ResultCallArg, 0, len(frame.Args))
		for _, arg := range frame.Args {
			cp.Args = append(cp.Args, arg.cloneWith(memo))
		}
	}
	if len(frame.ImplicitInputs) > 0 {
		cp.ImplicitInputs = make([]*ResultCallArg, 0, len(frame.ImplicitInputs))
		for _, arg := range frame.ImplicitInputs {
			cp.ImplicitInputs = append(cp.ImplicitInputs, arg.cloneWith(memo))
		}
	}
	memo.bytes += cp.nodeBytes()
	return cp
}

func (frame *ResultCall) fork() *ResultCall {
	if frame == nil {
		return nil
	}
	fork := &ResultCall{
		Kind:           frame.Kind,
		Type:           frame.Type,
		Field:          frame.Field,
		SyntheticOp:    frame.SyntheticOp,
		View:           frame.View,
		Nth:            frame.Nth,
		EffectIDs:      slices.Clone(frame.EffectIDs),
		ExtraDigests:   slices.Clone(frame.ExtraDigests),
		Receiver:       frame.Receiver,
		Module:         frame.Module,
		Args:           slices.Clone(frame.Args),
		ImplicitInputs: slices.Clone(frame.ImplicitInputs),
		// ProfileSkip is a pure function of the recipe, so a derived (nth-element)
		// fork inherits the producer's decision; the element's own immediate
		// receiver is the list (not a reflection type), so recomputing here would
		// wrongly profile a reflection-list walk — inheritance is the correct rule.
		ProfileSkip:       frame.ProfileSkip,
		FollowsFromInputs: frame.FollowsFromInputs,
		// The fork has the content digest that these two belong to. The name is
		// immutable.
		ContentAlone:     frame.ContentAlone,
		ContentPreferred: frame.contentName(),
		Trivial:          frame.Trivial,
	}
	// What the fork allocated is its spine and four slices. The rest of it is
	// the nodes it shares with the source, which the record of them counts for
	// as long as a held frame uses them.
	fork.nodes = frame.nodes
	fork.ownBytes.Store(fork.forkBytes())
	return fork
}

// forkItem is fork for the call of the nth (1-based) item of the list frame
// records, with the list's type and receiver for the caller to set. The list's
// extra digests name the list: an item found or posted by one would be taken
// for it.
func (frame *ResultCall) forkItem(nth int) *ResultCall {
	item := frame.fork()
	item.Nth = int64(nth)
	// An item is read out of the list's value (FieldSpec.FollowsFromInputs).
	item.FollowsFromInputs = true
	item.ExtraDigests = nil
	item.ContentAlone = false
	item.ContentPreferred = nil
	item.ownBytes.Store(item.forkBytes())
	return item
}

func (frame *ResultCall) RecipeDigest(ctx context.Context) (digest.Digest, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return "", err
	}
	return frame.deriveRecipeDigest(c)
}

func (frame *ResultCall) deriveRecipeDigest(c *Cache) (digest.Digest, error) {
	return frame.recipeDigestWithVisiting(c, map[sharedResultID]struct{}{})
}

func (frame *ResultCall) ContentDigest() digest.Digest {
	if frame == nil {
		return ""
	}
	var last digest.Digest
	for _, extra := range frame.ExtraDigests {
		if extra.Label != call.ExtraDigestLabelContent || extra.Digest == "" {
			continue
		}
		last = extra.Digest
	}
	return last
}

// ContentPreferredDigest is the historical runtime identity used by services
// and other core objects. Telemetry uses ContentPreferredDigestForTelemetry,
// which matches recipe encoding and observes content learned by inputs later.
// It counts an input by its content name, its content digest or its recipe,
// whichever run of the input's call this is, so that a service has one hostname
// wherever it is started and whenever its commands have run. So it doesn't say
// that two values are equal: a digest that does counts what they hold by
// HeldDigest.
func (frame *ResultCall) ContentPreferredDigest(ctx context.Context) (digest.Digest, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return "", err
	}
	return frame.deriveContentPreferredDigest(c)
}

func (frame *ResultCall) deriveContentPreferredDigest(c *Cache) (digest.Digest, error) {
	return frame.contentPreferredDigestWithVisiting(c, map[sharedResultID]struct{}{})
}

func (frame *ResultCall) Inputs(ctx context.Context) ([]digest.Digest, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	return frame.inputs(c)
}

func (frame *ResultCall) inputs(c *Cache) ([]digest.Digest, error) {
	if frame == nil {
		return nil, nil
	}

	seen := map[digest.Digest]struct{}{}
	var inputs []digest.Digest
	see := func(dig digest.Digest) {
		if dig == "" {
			return
		}
		if _, ok := seen[dig]; ok {
			return
		}
		seen[dig] = struct{}{}
		inputs = append(inputs, dig)
	}

	if frame.Receiver != nil {
		receiverDigest, err := recipeDigestForResultCallRef(c, frame.Receiver, map[sharedResultID]struct{}{})
		if err != nil {
			return nil, fmt.Errorf("receiver: %w", err)
		}
		see(receiverDigest)
	}

	var walkLiteral func(*ResultCallLiteral) error
	walkLiteral = func(lit *ResultCallLiteral) error {
		if lit == nil {
			return nil
		}
		switch lit.Kind {
		case ResultCallLiteralKindResultRef:
			dig, err := recipeDigestForResultCallRef(c, lit.ResultRef, map[sharedResultID]struct{}{})
			if err != nil {
				return err
			}
			see(dig)
		case ResultCallLiteralKindDigestedString:
			see(lit.DigestedStringDigest)
		case ResultCallLiteralKindList:
			for _, item := range lit.ListItems {
				if err := walkLiteral(item); err != nil {
					return err
				}
			}
		case ResultCallLiteralKindObject:
			for _, field := range lit.ObjectFields {
				if field == nil {
					continue
				}
				if err := walkLiteral(field.Value); err != nil {
					return err
				}
			}
		}
		return nil
	}

	for _, arg := range frame.Args {
		if arg == nil {
			continue
		}
		if err := walkLiteral(arg.Value); err != nil {
			return nil, fmt.Errorf("arg %q: %w", arg.Name, err)
		}
	}
	for _, input := range frame.ImplicitInputs {
		if input == nil {
			continue
		}
		if err := walkLiteral(input.Value); err != nil {
			return nil, fmt.Errorf("implicit input %q: %w", input.Name, err)
		}
	}

	return inputs, nil
}

func (frame *ResultCall) RecipeID(ctx context.Context) (*call.ID, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	return frame.recipeID(ctx, c)
}

// recipeIDMemo deduplicates recipe-ID *reconstruction* (frame -> *call.ID) within
// a single top-level rebuild — the inverse direction of recipeCallMemo. The
// visiting map is only a cycle guard (it deletes each entry as it unwinds), so
// without this a shared node reached via N paths rebuilds its entire *call.ID
// subtree N times, unrolling the DAG into a tree (~2.6e8 objects / tens of GB on a
// resumed agent/LLM session). call.IDs are immutable and content-addressed —
// Append already shares receiver pointers and ToProto serializes to a
// digest-keyed DAG — so reusing one *call.ID per shared node is safe and matches
// the canonical form. Keyed by sharedResultID for by-ID refs (the dominant shared
// case) and by *ResultCall identity for inline frames.
type recipeIDMemo struct {
	byResult map[sharedResultID]*call.ID
	byFrame  map[*ResultCall]*call.ID
	// byRecipeAlone makes IDs that name no value (call.ExtraDigestLabelValue),
	// for what goes by the recipe: how a call was asked, whatever answered it.
	byRecipeAlone bool
}

func newRecipeIDMemo() *recipeIDMemo {
	return &recipeIDMemo{
		byResult: map[sharedResultID]*call.ID{},
		byFrame:  map[*ResultCall]*call.ID{},
	}
}

func (frame *ResultCall) recipeID(ctx context.Context, c *Cache) (*call.ID, error) {
	return frame.recipeIDWithVisiting(ctx, c, map[sharedResultID]struct{}{}, newRecipeIDMemo(), "")
}

// recipeIDWithValue is recipeID with value as the call's value digest when
// non-empty, avoiding a redundant With(WithValueDigest) clone and callKey
// derivation.
func (frame *ResultCall) recipeIDWithValue(ctx context.Context, c *Cache, value digest.Digest) (*call.ID, error) {
	return frame.recipeIDWithVisiting(ctx, c, map[sharedResultID]struct{}{}, newRecipeIDMemo(), value)
}

// recipeIDAlone is recipeID without the values its calls were taken over.
func (frame *ResultCall) recipeIDAlone(ctx context.Context, c *Cache) (*call.ID, error) {
	memo := newRecipeIDMemo()
	memo.byRecipeAlone = true
	return frame.recipeIDWithVisiting(ctx, c, map[sharedResultID]struct{}{}, memo, "")
}

func (frame *ResultCall) CallPB(ctx context.Context) (*callpbv1.Call, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	return frame.callPB(c)
}

func (frame *ResultCall) callPB(c *Cache) (*callpbv1.Call, error) {
	if frame == nil {
		return nil, fmt.Errorf("nil result call")
	}
	field, err := resultCallIdentityField(frame)
	if err != nil {
		return nil, err
	}
	if frame.Type == nil {
		return nil, fmt.Errorf("missing call type")
	}
	callDigest, err := frame.deriveRecipeDigest(c)
	if err != nil {
		return nil, fmt.Errorf("call digest: %w", err)
	}

	pbCall := &callpbv1.Call{
		Type:      resultCallTypePB(frame.Type),
		Field:     field,
		Nth:       frame.Nth,
		View:      frame.View.String(),
		Digest:    callDigest.String(),
		EffectIds: slices.Clone(frame.EffectIDs),
	}
	if frame.Receiver != nil {
		receiverDigest, err := recipeDigestForResultCallRef(c, frame.Receiver, map[sharedResultID]struct{}{})
		if err != nil {
			return nil, fmt.Errorf("receiver digest: %w", err)
		}
		pbCall.ReceiverDigest = receiverDigest.String()
	}
	if frame.Module != nil && frame.Module.ResultRef != nil {
		moduleDigest, err := recipeDigestForResultCallRef(c, frame.Module.ResultRef, map[sharedResultID]struct{}{})
		if err != nil {
			return nil, fmt.Errorf("module digest: %w", err)
		}
		pbCall.Module = &callpbv1.Module{
			CallDigest: moduleDigest.String(),
			Name:       frame.Module.Name,
			Ref:        frame.Module.Ref,
			Pin:        frame.Module.Pin,
		}
	}
	pbCall.ExtraDigests = append(pbCall.ExtraDigests, resultCallExtraDigestsPB(frame.ExtraDigests)...)
	for _, arg := range frame.Args {
		if arg == nil {
			continue
		}
		pbArg, err := resultCallArgPB(c, arg)
		if err != nil {
			return nil, fmt.Errorf("arg %q: %w", arg.Name, err)
		}
		pbCall.Args = append(pbCall.Args, pbArg)
	}
	for _, input := range frame.ImplicitInputs {
		if input == nil {
			continue
		}
		pbArg, err := resultCallArgPB(c, input)
		if err != nil {
			return nil, fmt.Errorf("implicit input %q: %w", input.Name, err)
		}
		pbCall.ImplicitInputs = append(pbCall.ImplicitInputs, pbArg)
	}
	return pbCall, nil
}

// RecipeCalls returns the calls of the frame's recipe DAG, root first, as
// ToProto gathers them from the frame's RecipeID: one call per recipe digest,
// with the effect IDs and extra digests of every occurrence merged, but
// without the values that ID names (call.ExtraDigestLabelValue), since these
// calls are telemetry, which goes by recipe. skip is asked about every digest
// but the root's; a skipped digest is left out, and
// so is whatever part of the DAG is reachable only through it. Skipped
// subtrees are never visited, so a walk that skips what an earlier walk
// covered costs only the frames that are new.
//
// Each call is encoded by callPB, so one shape differs from ToProto: a
// sensitive field inside an object literal is redacted here, where the
// recipe ID keeps its value. No caller builds such a field today (object
// literals reach frames with every field non-sensitive), and redacting it is
// what the span copy of the same call already does.
func (frame *ResultCall) RecipeCalls(ctx context.Context, skip func(digest string) bool) ([]*callpbv1.Call, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	walk := &recipeCallsWalk{
		ctx:      ctx,
		c:        c,
		root:     frame,
		skip:     skip,
		byDigest: map[string]*callpbv1.Call{},
		skipped:  map[string]struct{}{},
	}
	if err := walk.visit(frame); err != nil {
		return nil, err
	}
	return walk.calls, nil
}

type recipeCallsWalk struct {
	ctx      context.Context
	c        *Cache
	root     *ResultCall
	skip     func(string) bool
	byDigest map[string]*callpbv1.Call
	skipped  map[string]struct{}
	calls    []*callpbv1.Call
}

// visit follows recipeIDWithVisiting's order (receiver, module, arguments,
// implicit inputs), which is also the order ID.gatherCalls merges repeated
// digests in.
func (walk *recipeCallsWalk) visit(frame *ResultCall) error {
	if frame == nil {
		return fmt.Errorf("rebuild recipe calls: nil frame")
	}
	dgst, err := frame.deriveRecipeDigest(walk.c)
	if err != nil {
		return err
	}
	key := dgst.String()
	if existing, ok := walk.byDigest[key]; ok {
		call.MergeGatheredCall(existing, &callpbv1.Call{
			EffectIds:    frame.EffectIDs,
			ExtraDigests: resultCallExtraDigestsPB(frame.ExtraDigests),
		})
		return nil
	}
	if _, ok := walk.skipped[key]; ok {
		return nil
	}
	if frame != walk.root && walk.skip != nil && walk.skip(key) {
		walk.skipped[key] = struct{}{}
		return nil
	}
	pb, err := frame.callPB(walk.c)
	if err != nil {
		return err
	}
	call.NormalizeGatheredCall(pb)
	walk.byDigest[key] = pb
	walk.calls = append(walk.calls, pb)

	if frame.Receiver != nil {
		if err := walk.visitRef(frame, frame.Receiver); err != nil {
			return fmt.Errorf("receiver: %w", err)
		}
	}
	if frame.Module != nil {
		if frame.Module.ResultRef == nil {
			return fmt.Errorf("module: missing result ref")
		}
		if err := walk.visitRef(frame, frame.Module.ResultRef); err != nil {
			return fmt.Errorf("module: %w", err)
		}
	}
	// Like Argument.gatherCalls, sensitive arguments are not followed.
	for _, arg := range frame.Args {
		if arg == nil || arg.Value == nil || arg.IsSensitive {
			continue
		}
		if err := walk.visitLiteral(frame, arg.Value); err != nil {
			return fmt.Errorf("args: %w", err)
		}
	}
	for _, input := range frame.ImplicitInputs {
		if input == nil || input.Value == nil || input.IsSensitive {
			continue
		}
		if err := walk.visitLiteral(frame, input.Value); err != nil {
			return fmt.Errorf("implicit inputs: %w", err)
		}
	}
	return nil
}

func (walk *recipeCallsWalk) visitRef(frame *ResultCall, ref *ResultCallRef) error {
	if err := ref.Validate(); err != nil {
		return err
	}
	if ref.Call != nil {
		return walk.visit(ref.Call)
	}
	if walk.c == nil {
		return fmt.Errorf("cannot resolve result ref %d without cache", ref.ResultID)
	}
	refFrame := ref.loadSharedCall()
	if refFrame == nil {
		refFrame = walk.c.resultCallByResultID(sharedResultID(ref.ResultID))
	}
	if refFrame == nil {
		walk.c.traceRecipeIDRebuildFailed(walk.ctx, frame, ref, "missing_result_call_frame")
		return fmt.Errorf("missing result call frame for shared result %d", ref.ResultID)
	}
	return walk.visit(refFrame)
}

func (walk *recipeCallsWalk) visitLiteral(frame *ResultCall, lit *ResultCallLiteral) error {
	switch lit.Kind {
	case ResultCallLiteralKindResultRef:
		return walk.visitRef(frame, lit.ResultRef)
	case ResultCallLiteralKindList:
		for _, item := range lit.ListItems {
			if item == nil {
				continue
			}
			if err := walk.visitLiteral(frame, item); err != nil {
				return err
			}
		}
	case ResultCallLiteralKindObject:
		for _, field := range lit.ObjectFields {
			if field == nil || field.Value == nil || field.IsSensitive {
				continue
			}
			if err := walk.visitLiteral(frame, field.Value); err != nil {
				return err
			}
		}
	}
	return nil
}

// resultCallExtraDigestsPB is a call's extra digests as telemetry sends them,
// which goes by recipe: not the value an inline call names.
func resultCallExtraDigestsPB(extras []call.ExtraDigest) []*callpbv1.ExtraDigest {
	var out []*callpbv1.ExtraDigest
	for _, extra := range extras {
		if extra.Digest == "" || extra.Label == call.ExtraDigestLabelValue {
			continue
		}
		out = append(out, &callpbv1.ExtraDigest{
			Digest: extra.Digest.String(),
			Label:  extra.Label,
		})
	}
	return out
}

func resultCallTypePB(typ *ResultCallType) *callpbv1.Type {
	if typ == nil {
		return nil
	}
	return &callpbv1.Type{
		NamedType: typ.NamedType,
		NonNull:   typ.NonNull,
		Elem:      resultCallTypePB(typ.Elem),
	}
}

func resultCallArgPB(c *Cache, arg *ResultCallArg) (*callpbv1.Argument, error) {
	if arg == nil {
		return nil, nil
	}
	// Redact sensitive args from the telemetry/call protobuf, mirroring
	// redactedArgForID on the call.ID path. Without this, sensitive values such
	// as setSecret(plaintext:) are emitted verbatim to telemetry and rendered
	// in the CLI progress output.
	if arg.IsSensitive {
		return &callpbv1.Argument{
			Name:  arg.Name,
			Value: &callpbv1.Literal{Value: &callpbv1.Literal_String_{String_: "***"}},
		}, nil
	}
	lit, err := resultCallLiteralPB(c, arg.Value)
	if err != nil {
		return nil, err
	}
	return &callpbv1.Argument{
		Name:  arg.Name,
		Value: lit,
	}, nil
}

func resultCallLiteralPB(c *Cache, lit *ResultCallLiteral) (*callpbv1.Literal, error) {
	if lit == nil {
		return &callpbv1.Literal{Value: &callpbv1.Literal_Null{Null: true}}, nil
	}
	switch lit.Kind {
	case ResultCallLiteralKindNull:
		return &callpbv1.Literal{Value: &callpbv1.Literal_Null{Null: true}}, nil
	case ResultCallLiteralKindBool:
		return &callpbv1.Literal{Value: &callpbv1.Literal_Bool{Bool: lit.BoolValue}}, nil
	case ResultCallLiteralKindInt:
		return &callpbv1.Literal{Value: &callpbv1.Literal_Int{Int: lit.IntValue}}, nil
	case ResultCallLiteralKindFloat:
		return &callpbv1.Literal{Value: &callpbv1.Literal_Float{Float: lit.FloatValue}}, nil
	case ResultCallLiteralKindString:
		return &callpbv1.Literal{Value: &callpbv1.Literal_String_{String_: lit.StringValue}}, nil
	case ResultCallLiteralKindBytes:
		return &callpbv1.Literal{Value: &callpbv1.Literal_Bytes{Bytes: slices.Clone(lit.BytesValue)}}, nil
	case ResultCallLiteralKindEnum:
		return &callpbv1.Literal{Value: &callpbv1.Literal_Enum{Enum: lit.EnumValue}}, nil
	case ResultCallLiteralKindDigestedString:
		return &callpbv1.Literal{Value: &callpbv1.Literal_DigestedString{
			DigestedString: &callpbv1.DigestedString{
				Value:  lit.DigestedStringValue,
				Digest: lit.DigestedStringDigest.String(),
			},
		}}, nil
	case ResultCallLiteralKindResultRef:
		dig, err := recipeDigestForResultCallRef(c, lit.ResultRef, map[sharedResultID]struct{}{})
		if err != nil {
			return nil, err
		}
		return &callpbv1.Literal{Value: &callpbv1.Literal_CallDigest{CallDigest: dig.String()}}, nil
	case ResultCallLiteralKindList:
		values := make([]*callpbv1.Literal, 0, len(lit.ListItems))
		for _, item := range lit.ListItems {
			pbItem, err := resultCallLiteralPB(c, item)
			if err != nil {
				return nil, err
			}
			values = append(values, pbItem)
		}
		return &callpbv1.Literal{Value: &callpbv1.Literal_List{
			List: &callpbv1.List{Values: values},
		}}, nil
	case ResultCallLiteralKindObject:
		fields := make([]*callpbv1.Argument, 0, len(lit.ObjectFields))
		for _, field := range lit.ObjectFields {
			if field == nil {
				continue
			}
			pbField, err := resultCallArgPB(c, field)
			if err != nil {
				return nil, err
			}
			fields = append(fields, pbField)
		}
		return &callpbv1.Literal{Value: &callpbv1.Literal_Object{
			Object: &callpbv1.Object{Values: fields},
		}}, nil
	default:
		return nil, fmt.Errorf("unknown result call literal kind %q", lit.Kind)
	}
}

func (frame *ResultCall) ReceiverCall(ctx context.Context) (*ResultCall, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	return frame.receiverCall(c)
}

// RefCall returns the call of the result ref names, one of the frame's
// arguments, as ReceiverCall does the receiver's.
func (frame *ResultCall) RefCall(ctx context.Context, ref *ResultCallRef) (*ResultCall, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	return frame.refCall(c, ref)
}

// ReceiverCallIn is ReceiverCall with the engine cache already in hand, for
// walks that resolve a whole chain of receivers.
func (frame *ResultCall) ReceiverCallIn(c *Cache) (*ResultCall, error) {
	return frame.receiverCall(c)
}

func (frame *ResultCall) receiverCall(c *Cache) (*ResultCall, error) {
	if frame == nil || frame.Receiver == nil {
		return nil, nil
	}
	return frame.refCall(c, frame.Receiver)
}

func (frame *ResultCall) refCall(c *Cache, ref *ResultCallRef) (*ResultCall, error) {
	if err := ref.Validate(); err != nil {
		return nil, err
	}
	if ref.Call != nil {
		return ref.Call, nil
	}
	if target := ref.loadSharedCall(); target != nil {
		return target, nil
	}
	if c == nil {
		return nil, fmt.Errorf("cannot resolve result ref %d without cache", ref.ResultID)
	}
	target := c.resultCallByResultID(sharedResultID(ref.ResultID))
	if target == nil {
		return nil, fmt.Errorf("missing result call frame for shared result %d", ref.ResultID)
	}
	return target, nil
}

func (frame *ResultCall) recipeDigestWithVisiting(c *Cache, visiting map[sharedResultID]struct{}) (digest.Digest, error) {
	if frame == nil {
		return "", nil
	}
	frame.recipeDigestOnce.Do(func() {
		frame.recipeDigest, frame.recipeDigestErr = frame.DigestWithInputs(func(ref *ResultCallRef) (digest.Digest, error) {
			return recipeDigestForResultCallRef(c, ref, visiting)
		})
		frame.recipeDigestDerived.Store(true)
	})
	return frame.recipeDigest, frame.recipeDigestErr
}

// knowRecipeDigest gives the frame recipe as its recipe digest without
// deriving it, unless it has one already: a merge's frame takes the digest
// the merge derived for its record as it prepared it. It is set once, as a
// derived one is.
func (frame *ResultCall) knowRecipeDigest(recipe digest.Digest) {
	if frame == nil || recipe == "" {
		return
	}
	frame.recipeDigestOnce.Do(func() {
		frame.recipeDigest = recipe
		frame.recipeDigestDerived.Store(true)
	})
}

// derivedRecipeDigest returns the frame's recipe digest, or the error
// deriving it gave, and whether it has been derived. It never derives it, so
// a caller holding the cache's graph lock can call it: deriving resolves an
// input known only by its result ID under that lock.
func (frame *ResultCall) derivedRecipeDigest() (digest.Digest, bool, error) {
	if frame == nil {
		return "", true, nil
	}
	if !frame.recipeDigestDerived.Load() {
		return "", false, nil
	}
	return frame.recipeDigest, true, frame.recipeDigestErr
}

// DigestWithInputs encodes the call as its recipe digest does, with refDigest
// standing for each result the call references. Sharing the encoding gives a
// digest over refDigest's own rules exactly recipe identity where they agree
// with the recipe's.
func (frame *ResultCall) DigestWithInputs(refDigest func(*ResultCallRef) (digest.Digest, error)) (digest.Digest, error) {
	return frame.digestWithInputsLeaving(refDigest, nil)
}

// digestWithInputsLeaving is DigestWithInputs without the implicit inputs that
// leaveOut names: their bytes are left out of the hash, so a frame that has
// none of them, or whose leaveOut names none, hashes as DigestWithInputs does.
func (frame *ResultCall) digestWithInputsLeaving(refDigest func(*ResultCallRef) (digest.Digest, error), leaveOut func(name string) bool) (digest.Digest, error) {
	return frame.digestInputsFor(refDigest, refDigest, leaveOut)
}

// digestWithInputsAndModule is DigestWithInputs with the module the call runs
// taken by moduleDigestOf, whether it is the call's Module or an argument
// (ResultCallArg.Code).
func (frame *ResultCall) digestWithInputsAndModule(refDigest, moduleDigestOf func(*ResultCallRef) (digest.Digest, error)) (digest.Digest, error) {
	return frame.digestInputsFor(refDigest, moduleDigestOf, nil)
}

// digestInputsFor is DigestWithInputs with the module the call runs taken by
// moduleDigestOf, and without the implicit inputs that leaveOut names.
func (frame *ResultCall) digestInputsFor(refDigest, moduleDigestOf func(*ResultCallRef) (digest.Digest, error), leaveOut func(name string) bool) (digest.Digest, error) {
	field, err := resultCallIdentityField(frame)
	if err != nil {
		return "", err
	}
	if frame.Type == nil {
		return "", fmt.Errorf("missing call type")
	}

	h := hashutil.NewHasher()

	if frame.Receiver != nil {
		receiverDigest, err := refDigest(frame.Receiver)
		if err != nil {
			if h != nil {
				h.Close()
			}
			return "", fmt.Errorf("receiver: %w", err)
		}
		h = h.WithString(receiverDigest.String())
	}
	h = h.WithDelim()

	h = appendResultCallTypeBytes(h, frame.Type).
		WithDelim()

	h = h.WithString(field).
		WithDelim()

	for _, arg := range frame.Args {
		arg = redactedCallArgForDigest(arg)
		if arg == nil {
			continue
		}
		nextH, err := appendResultCallArgBytes(arg, h, refDigest, moduleDigestOf)
		if err != nil {
			if h != nil {
				h.Close()
			}
			return "", fmt.Errorf("args: %w", err)
		}
		h = nextH
		h = h.WithDelim()
	}
	h = h.WithDelim()

	for _, input := range frame.ImplicitInputs {
		input = redactedCallArgForDigest(input)
		if input == nil || leaveOut != nil && leaveOut(input.Name) {
			continue
		}
		nextH, err := appendResultCallArgBytes(input, h, refDigest, moduleDigestOf)
		if err != nil {
			if h != nil {
				h.Close()
			}
			return "", fmt.Errorf("implicit inputs: %w", err)
		}
		h = nextH
		h = h.WithDelim()
	}
	h = h.WithDelim()

	if frame.Module != nil && frame.Module.ResultRef != nil {
		moduleDigest, err := moduleDigestOf(frame.Module.ResultRef)
		if err != nil {
			if h != nil {
				h.Close()
			}
			return "", fmt.Errorf("module: %w", err)
		}
		h = h.WithString(moduleDigest.String())
	}
	h = h.WithDelim()

	h = h.WithInt64(frame.Nth).
		WithDelim()

	h = h.WithString(frame.View.String()).
		WithDelim()

	return digest.Digest(h.DigestAndClose()), nil
}

func (frame *ResultCall) contentPreferredDigestWithVisiting(c *Cache, visiting map[sharedResultID]struct{}) (digest.Digest, error) {
	if frame == nil {
		return "", nil
	}

	frame.contentPreferredDigestOnce.Do(func() {
		if content := frame.preferredContent(); content != "" {
			frame.contentPreferredDigest = content
			return
		}
		// The recipe digest keys the value a record carries to frames of
		// that recipe: a frame derived from a clone has another.
		recipe, recipeErr := frame.deriveRecipeDigest(c)
		if carried := frame.ContentPreferred; carried != nil && recipeErr == nil && carried.Recipe == recipe {
			frame.contentPreferredDigest = carried.Digest
			frame.contentPreferredComputed.Store(carried)
			return
		}

		field, err := resultCallIdentityField(frame)
		if err != nil {
			frame.contentPreferredDigestErr = err
			return
		}
		if frame.Type == nil {
			frame.contentPreferredDigestErr = fmt.Errorf("missing call type")
			return
		}

		h := hashutil.NewHasher()

		if frame.Receiver != nil {
			receiverDigest, err := contentPreferredDigestForResultCallRef(c, frame.Receiver, visiting)
			if err != nil {
				if h != nil {
					h.Close()
				}
				frame.contentPreferredDigestErr = fmt.Errorf("receiver: %w", err)
				return
			}
			h = h.WithString(receiverDigest.String())
		}
		h = h.WithDelim()

		h = appendResultCallTypeBytes(h, frame.Type).
			WithDelim()

		h = h.WithString(field).
			WithDelim()

		for _, arg := range frame.Args {
			arg = redactedCallArgForDigest(arg)
			if arg == nil {
				continue
			}
			nextH, err := appendResultCallArgContentPreferredBytes(c, arg, h, visiting)
			if err != nil {
				if h != nil {
					h.Close()
				}
				frame.contentPreferredDigestErr = fmt.Errorf("args: %w", err)
				return
			}
			h = nextH
			h = h.WithDelim()
		}
		h = h.WithDelim()

		for _, input := range frame.ImplicitInputs {
			input = redactedCallArgForDigest(input)
			if input == nil {
				continue
			}
			nextH, err := appendResultCallArgContentPreferredBytes(c, input, h, visiting)
			if err != nil {
				if h != nil {
					h.Close()
				}
				frame.contentPreferredDigestErr = fmt.Errorf("implicit inputs: %w", err)
				return
			}
			h = nextH
			h = h.WithDelim()
		}

		if frame.Module != nil && frame.Module.ResultRef != nil {
			moduleDigest, err := contentPreferredDigestForResultCallRef(c, frame.Module.ResultRef, visiting)
			if err != nil {
				if h != nil {
					h.Close()
				}
				frame.contentPreferredDigestErr = fmt.Errorf("module: %w", err)
				return
			}
			h = h.WithString(moduleDigest.String())
		}
		h = h.WithDelim()

		h = h.WithInt64(frame.Nth).
			WithDelim()

		h = h.WithString(frame.View.String()).
			WithDelim()

		frame.contentPreferredDigest = digest.Digest(h.DigestAndClose())
		if recipeErr == nil {
			frame.contentPreferredComputed.Store(&ResultCallContentPreferred{Recipe: recipe, Digest: frame.contentPreferredDigest})
		}
	})
	return frame.contentPreferredDigest, frame.contentPreferredDigestErr
}

func (frame *ResultCall) SelfDigestAndInputRefs(ctx context.Context) (digest.Digest, []ResultCallStructuralInputRef, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return "", nil, err
	}
	return frame.selfDigestAndInputRefs(c)
}

func (frame *ResultCall) selfDigestAndInputRefs(c *Cache) (digest.Digest, []ResultCallStructuralInputRef, error) {
	return frame.structuralSelfDigestAndInputRefs(c, true)
}

// pairingDigest is the structural self digest derived with implicit inputs
// excluded: the engine-authored cross-run pairing anchor
// (telemetryattrs.CachePairingDigestAttr). Sharing one parameterized derivation
// with selfDigestAndInputRefs keeps the two digests structurally identical by
// construction — for a frame with no implicit inputs they are equal.
func (frame *ResultCall) pairingDigest(c *Cache) (digest.Digest, error) {
	dig, _, err := frame.structuralSelfDigestAndInputRefs(c, false)
	return dig, err
}

func (frame *ResultCall) structuralSelfDigestAndInputRefs(c *Cache, includeImplicitInputs bool) (digest.Digest, []ResultCallStructuralInputRef, error) {
	if frame == nil {
		return "", nil, nil
	}

	field, err := resultCallIdentityField(frame)
	if err != nil {
		return "", nil, err
	}
	if frame.Type == nil {
		return "", nil, fmt.Errorf("result call frame %q: missing type", field)
	}

	var inputRefs []ResultCallStructuralInputRef
	h := hashutil.NewHasher()

	if frame.Receiver != nil {
		inputRefs = append(inputRefs, ResultCallStructuralInputRef{
			Result: frame.Receiver,
		})
	}
	h = h.WithDelim()

	h = appendResultCallTypeBytes(h, frame.Type).
		WithDelim()

	h = h.WithString(field).
		WithDelim()

	for _, arg := range frame.Args {
		arg = redactedCallArgForDigest(arg)
		if arg == nil {
			continue
		}
		nextH, nextInputRefs, err := appendResultCallArgSelfRefs(c, arg, h, inputRefs)
		if err != nil {
			if h != nil {
				h.Close()
			}
			return "", nil, fmt.Errorf("result call frame %q args: %w", field, err)
		}
		h = nextH
		inputRefs = nextInputRefs
		h = h.WithDelim()
	}
	h = h.WithDelim()

	if includeImplicitInputs {
		for _, input := range frame.ImplicitInputs {
			input = redactedCallArgForDigest(input)
			if input == nil {
				continue
			}
			nextH, nextInputRefs, err := appendResultCallArgSelfRefs(c, input, h, inputRefs)
			if err != nil {
				if h != nil {
					h.Close()
				}
				return "", nil, fmt.Errorf("result call frame %q implicit inputs: %w", field, err)
			}
			h = nextH
			inputRefs = nextInputRefs
			h = h.WithDelim()
		}
	}

	if frame.Module != nil {
		if frame.Module.ResultRef == nil {
			if h != nil {
				h.Close()
			}
			return "", nil, fmt.Errorf("result call frame %q module: missing result ref", field)
		}
		inputRefs = append(inputRefs, ResultCallStructuralInputRef{
			Result: frame.Module.ResultRef,
			Code:   true,
		})
	}
	h = h.WithDelim()

	h = h.WithInt64(frame.Nth).
		WithDelim()

	h = h.WithString(frame.View.String()).
		WithDelim()

	for _, ref := range inputRefs {
		if err := ref.Validate(); err != nil {
			if h != nil {
				h.Close()
			}
			return "", nil, fmt.Errorf("result call frame %q structural inputs: %w", field, err)
		}
	}

	return digest.Digest(h.DigestAndClose()), inputRefs, nil
}

func (frame *ResultCall) AllEffectIDs() ([]string, error) {
	// FIXME: effect IDs are currently broken and only feed telemetry. Re-implement
	// them properly before restoring recursive effect traversal over result-call
	// refs and inputs.
	return []string{}, nil
}

func (ref ResultCallStructuralInputRef) Validate() error {
	switch {
	case ref.Result != nil && ref.Digest != "":
		return fmt.Errorf("structural input ref cannot have both result and digest")
	case ref.Result != nil:
		return ref.Result.Validate()
	case ref.Result == nil && ref.Digest == "":
		return fmt.Errorf("structural input ref must have either result or digest")
	default:
		return nil
	}
}

// InputDigest names the input as the call asked for it: the recipe digest of a
// result, or the digest itself. The cache keys a call by the result's V
// instead (inputValue).
func (ref ResultCallStructuralInputRef) InputDigest(ctx context.Context) (digest.Digest, error) {
	c, err := EngineCache(ctx)
	if err != nil {
		return "", err
	}
	return ref.digestBy(func(result *ResultCallRef) (digest.Digest, error) {
		return recipeDigestForResultCallRef(c, result, map[sharedResultID]struct{}{})
	})
}

// inputValue is the digest the cache takes the input by: the V of a result,
// the code digest of the module the call runs (cache_value_digest.go), or the
// digest itself.
func (ref ResultCallStructuralInputRef) inputValue(c *Cache) (digest.Digest, error) {
	if ref.Code {
		return ref.digestBy((&keyDerivation{c: c}).codeOfRef)
	}
	return ref.digestBy(c.valueDigestOfRef)
}

func (ref ResultCallStructuralInputRef) digestBy(resultDigest func(*ResultCallRef) (digest.Digest, error)) (digest.Digest, error) {
	switch {
	case ref.Result != nil && ref.Digest != "":
		return "", fmt.Errorf("structural input ref cannot have both result and digest")
	case ref.Result != nil:
		return resultDigest(ref.Result)
	case ref.Digest != "":
		return ref.Digest, nil
	default:
		return "", fmt.Errorf("structural input ref must have either result or digest")
	}
}

func (ref *ResultCallRef) cloneWith(memo *resultCallCloneMemo) *ResultCallRef {
	if ref == nil {
		return nil
	}
	memo.bytes += resultCallRefBytes
	return &ResultCallRef{
		ResultID: ref.ResultID,
		Call:     ref.Call.cloneWith(memo),
		shared:   ref.shared,
		named:    ref.named,
	}
}

func (ref *ResultCallRef) loadSharedCall() *ResultCall {
	if ref == nil || ref.shared == nil {
		return nil
	}
	return ref.shared.loadResultCall()
}

func (ref *ResultCallRef) Validate() error {
	if ref == nil {
		return fmt.Errorf("missing result ref")
	}
	switch {
	case ref.ResultID != 0 && ref.Call != nil:
		return fmt.Errorf("result ref cannot have both result ID and call")
	case ref.ResultID == 0 && ref.Call == nil:
		return fmt.Errorf("missing result ref")
	default:
		return nil
	}
}

func resultCallIdentityField(frame *ResultCall) (string, error) {
	if frame == nil {
		return "", fmt.Errorf("missing result call frame")
	}
	switch frame.Kind {
	case ResultCallKindSynthetic:
		if frame.SyntheticOp == "" {
			return "", fmt.Errorf("synthetic result call frame missing synthetic op")
		}
		return frame.SyntheticOp, nil
	default:
		if frame.Field == "" {
			return "", fmt.Errorf("field result call frame missing field")
		}
		return frame.Field, nil
	}
}

func recipeDigestForCachedResult(c *Cache, resultID sharedResultID, visiting map[sharedResultID]struct{}) (digest.Digest, error) {
	if resultID == 0 {
		return "", fmt.Errorf("missing result ref")
	}
	if c == nil {
		return "", fmt.Errorf("cannot resolve result ref %d without cache", resultID)
	}
	if _, seen := visiting[resultID]; seen {
		return "", fmt.Errorf("cycle while reconstructing recipe digest for shared result %d", resultID)
	}
	read := c.readGraphAs(workOther)
	res := c.resultsByID[resultID]
	var frame *ResultCall
	if res != nil {
		frame = res.loadResultCall()
	}
	read.Unlock()
	if res == nil {
		return "", fmt.Errorf("missing shared result %d", resultID)
	}
	if frame == nil {
		return "", fmt.Errorf("missing result call frame for shared result %d", resultID)
	}

	visiting[resultID] = struct{}{}
	defer delete(visiting, resultID)

	return frame.recipeDigestWithVisiting(c, visiting)
}

func recipeDigestForResultCallRef(c *Cache, ref *ResultCallRef, visiting map[sharedResultID]struct{}) (digest.Digest, error) {
	if err := ref.Validate(); err != nil {
		return "", err
	}
	if ref.Call != nil {
		return ref.Call.recipeDigestWithVisiting(c, visiting)
	}
	if frame := ref.loadSharedCall(); frame != nil {
		return frame.recipeDigestWithVisiting(c, visiting)
	}
	return recipeDigestForCachedResult(c, sharedResultID(ref.ResultID), visiting)
}

func contentPreferredDigestForCachedResult(c *Cache, resultID sharedResultID, visiting map[sharedResultID]struct{}) (digest.Digest, error) {
	if resultID == 0 {
		return "", fmt.Errorf("missing result ref")
	}
	if c == nil {
		return "", fmt.Errorf("cannot resolve result ref %d without cache", resultID)
	}
	if _, seen := visiting[resultID]; seen {
		return "", fmt.Errorf("cycle while reconstructing content-preferred digest for shared result %d", resultID)
	}
	read := c.readGraphAs(workOther)
	res := c.resultsByID[resultID]
	var frame *ResultCall
	if res != nil {
		frame = res.loadResultCall()
	}
	read.Unlock()
	if res == nil {
		return "", fmt.Errorf("missing shared result %d", resultID)
	}
	if frame == nil {
		return "", fmt.Errorf("missing result call frame for shared result %d", resultID)
	}

	visiting[resultID] = struct{}{}
	defer delete(visiting, resultID)

	return frame.contentPreferredDigestWithVisiting(c, visiting)
}

func contentPreferredDigestForResultCallRef(c *Cache, ref *ResultCallRef, visiting map[sharedResultID]struct{}) (digest.Digest, error) {
	if err := ref.Validate(); err != nil {
		return "", err
	}
	if ref.Call != nil {
		return ref.Call.contentPreferredDigestWithVisiting(c, visiting)
	}
	if frame := ref.loadSharedCall(); frame != nil {
		return frame.contentPreferredDigestWithVisiting(c, visiting)
	}
	return contentPreferredDigestForCachedResult(c, sharedResultID(ref.ResultID), visiting)
}

func appendResultCallTypeBytes(h *hashutil.Hasher, typ *ResultCallType) *hashutil.Hasher {
	for curType := typ; curType != nil; curType = curType.Elem {
		h = h.WithString(curType.NamedType)
		if curType.NonNull {
			h = h.WithByte(2)
		} else {
			h = h.WithByte(1)
		}
		h = h.WithDelim()
	}
	return h
}

func redactedCallArgForDigest(arg *ResultCallArg) *ResultCallArg {
	if arg == nil {
		return nil
	}
	if !arg.IsSensitive {
		return arg
	}
	return &ResultCallArg{
		Name:  arg.Name,
		Value: &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: "***"},
	}
}

func appendResultCallArgBytes(
	arg *ResultCallArg,
	h *hashutil.Hasher,
	refDigest, moduleDigestOf func(*ResultCallRef) (digest.Digest, error),
) (*hashutil.Hasher, error) {
	h = h.WithString(arg.Name)
	if arg.Code {
		refDigest = moduleDigestOf
	}
	nextH, err := appendResultCallLiteralBytes(arg.Value, h, refDigest)
	if err != nil {
		return h, fmt.Errorf("failed to write argument %q to hash: %w", arg.Name, err)
	}
	return nextH, nil
}

func appendResultCallArgContentPreferredBytes(
	c *Cache,
	arg *ResultCallArg,
	h *hashutil.Hasher,
	visiting map[sharedResultID]struct{},
) (*hashutil.Hasher, error) {
	h = h.WithString(arg.Name)
	nextH, err := appendResultCallLiteralContentPreferredBytes(c, arg.Value, h, visiting)
	if err != nil {
		return h, fmt.Errorf("failed to write argument %q to hash: %w", arg.Name, err)
	}
	return nextH, nil
}

func appendResultCallArgSelfRefs(
	c *Cache,
	arg *ResultCallArg,
	h *hashutil.Hasher,
	inputs []ResultCallStructuralInputRef,
) (*hashutil.Hasher, []ResultCallStructuralInputRef, error) {
	h = h.WithString(arg.Name)
	nextH, nextInputs, err := appendResultCallLiteralSelfRefs(c, arg.Value, h, inputs)
	if err != nil {
		return h, inputs, fmt.Errorf("failed to write argument %q to hash: %w", arg.Name, err)
	}
	if arg.Code {
		nextInputs[len(nextInputs)-1].Code = true
	}
	return nextH, nextInputs, nil
}

func appendResultCallLiteralBytes(
	lit *ResultCallLiteral,
	h *hashutil.Hasher,
	refDigest func(*ResultCallRef) (digest.Digest, error),
) (*hashutil.Hasher, error) {
	var err error
	switch {
	case lit == nil || lit.Kind == ResultCallLiteralKindNull:
		const prefix = '1'
		h = h.WithByte(prefix).WithByte(1)
	case lit.Kind == ResultCallLiteralKindResultRef:
		const prefix = '0'
		dig, err := refDigest(lit.ResultRef)
		if err != nil {
			return nil, fmt.Errorf("result ref digest: %w", err)
		}
		h = h.WithByte(prefix).WithString(dig.String())
	case lit.Kind == ResultCallLiteralKindBool:
		const prefix = '2'
		h = h.WithByte(prefix)
		if lit.BoolValue {
			h = h.WithByte(1)
		} else {
			h = h.WithByte(2)
		}
	case lit.Kind == ResultCallLiteralKindEnum:
		const prefix = '3'
		h = h.WithByte(prefix).WithString(lit.EnumValue)
	case lit.Kind == ResultCallLiteralKindInt:
		const prefix = '4'
		h = h.WithByte(prefix).WithInt64(lit.IntValue)
	case lit.Kind == ResultCallLiteralKindFloat:
		const prefix = '5'
		h = h.WithByte(prefix).WithFloat64(lit.FloatValue)
	case lit.Kind == ResultCallLiteralKindString:
		const prefix = '6'
		h = h.WithByte(prefix).WithString(lit.StringValue)
	case lit.Kind == ResultCallLiteralKindBytes:
		const prefix = 'A'
		h = h.WithByte(prefix).WithBytes(lit.BytesValue...)
	case lit.Kind == ResultCallLiteralKindList:
		const prefix = '7'
		h = h.WithByte(prefix)
		for _, elem := range lit.ListItems {
			h, err = appendResultCallLiteralBytes(elem, h, refDigest)
			if err != nil {
				return nil, err
			}
		}
	case lit.Kind == ResultCallLiteralKindObject:
		const prefix = '8'
		h = h.WithByte(prefix)
		for _, field := range lit.ObjectFields {
			h, err = appendResultCallArgBytes(field, h, refDigest, refDigest)
			if err != nil {
				return nil, err
			}
			h = h.WithDelim()
		}
	case lit.Kind == ResultCallLiteralKindDigestedString:
		const prefix = '9'
		h = h.WithByte(prefix)
		if lit.DigestedStringDigest != "" {
			h = h.WithString(lit.DigestedStringDigest.String())
		}
	default:
		return nil, fmt.Errorf("unknown result call frame literal kind %q", lit.Kind)
	}
	h = h.WithDelim()
	return h, nil
}

func appendResultCallLiteralContentPreferredBytes(
	c *Cache,
	lit *ResultCallLiteral,
	h *hashutil.Hasher,
	visiting map[sharedResultID]struct{},
) (*hashutil.Hasher, error) {
	var err error
	switch {
	case lit == nil || lit.Kind == ResultCallLiteralKindNull:
		const prefix = '1'
		h = h.WithByte(prefix).WithByte(1)
	case lit.Kind == ResultCallLiteralKindResultRef:
		const prefix = '0'
		dig, err := contentPreferredDigestForResultCallRef(c, lit.ResultRef, visiting)
		if err != nil {
			return nil, fmt.Errorf("result ref content-preferred digest: %w", err)
		}
		h = h.WithByte(prefix).WithString(dig.String())
	case lit.Kind == ResultCallLiteralKindBool:
		const prefix = '2'
		h = h.WithByte(prefix)
		if lit.BoolValue {
			h = h.WithByte(1)
		} else {
			h = h.WithByte(2)
		}
	case lit.Kind == ResultCallLiteralKindEnum:
		const prefix = '3'
		h = h.WithByte(prefix).WithString(lit.EnumValue)
	case lit.Kind == ResultCallLiteralKindInt:
		const prefix = '4'
		h = h.WithByte(prefix).WithInt64(lit.IntValue)
	case lit.Kind == ResultCallLiteralKindFloat:
		const prefix = '5'
		h = h.WithByte(prefix).WithFloat64(lit.FloatValue)
	case lit.Kind == ResultCallLiteralKindString:
		const prefix = '6'
		h = h.WithByte(prefix).WithString(lit.StringValue)
	case lit.Kind == ResultCallLiteralKindBytes:
		const prefix = 'A'
		h = h.WithByte(prefix).WithBytes(lit.BytesValue...)
	case lit.Kind == ResultCallLiteralKindList:
		const prefix = '7'
		h = h.WithByte(prefix)
		for _, elem := range lit.ListItems {
			h, err = appendResultCallLiteralContentPreferredBytes(c, elem, h, visiting)
			if err != nil {
				return nil, err
			}
		}
	case lit.Kind == ResultCallLiteralKindObject:
		const prefix = '8'
		h = h.WithByte(prefix)
		for _, field := range lit.ObjectFields {
			h, err = appendResultCallArgContentPreferredBytes(c, field, h, visiting)
			if err != nil {
				return nil, err
			}
			h = h.WithDelim()
		}
	case lit.Kind == ResultCallLiteralKindDigestedString:
		const prefix = '9'
		h = h.WithByte(prefix)
		if lit.DigestedStringDigest != "" {
			h = h.WithString(lit.DigestedStringDigest.String())
		}
	default:
		return nil, fmt.Errorf("unknown result call frame literal kind %q", lit.Kind)
	}
	h = h.WithDelim()
	return h, nil
}

func appendResultCallLiteralSelfRefs(
	c *Cache,
	lit *ResultCallLiteral,
	h *hashutil.Hasher,
	inputs []ResultCallStructuralInputRef,
) (*hashutil.Hasher, []ResultCallStructuralInputRef, error) {
	var err error
	switch {
	case lit == nil || lit.Kind == ResultCallLiteralKindNull:
		const prefix = '1'
		h = h.WithByte(prefix).WithByte(1)
	case lit.Kind == ResultCallLiteralKindResultRef:
		const prefix = '0'
		h = h.WithByte(prefix)
		inputs = append(inputs, ResultCallStructuralInputRef{
			Result: lit.ResultRef,
		})
	case lit.Kind == ResultCallLiteralKindBool:
		const prefix = '2'
		h = h.WithByte(prefix)
		if lit.BoolValue {
			h = h.WithByte(1)
		} else {
			h = h.WithByte(2)
		}
	case lit.Kind == ResultCallLiteralKindEnum:
		const prefix = '3'
		h = h.WithByte(prefix).WithString(lit.EnumValue)
	case lit.Kind == ResultCallLiteralKindInt:
		const prefix = '4'
		h = h.WithByte(prefix).WithInt64(lit.IntValue)
	case lit.Kind == ResultCallLiteralKindFloat:
		const prefix = '5'
		h = h.WithByte(prefix).WithFloat64(lit.FloatValue)
	case lit.Kind == ResultCallLiteralKindString:
		const prefix = '6'
		h = h.WithByte(prefix).WithString(lit.StringValue)
	case lit.Kind == ResultCallLiteralKindBytes:
		const prefix = 'A'
		h = h.WithByte(prefix).WithBytes(lit.BytesValue...)
	case lit.Kind == ResultCallLiteralKindList:
		const prefix = '7'
		h = h.WithByte(prefix)
		for _, elem := range lit.ListItems {
			h, inputs, err = appendResultCallLiteralSelfRefs(c, elem, h, inputs)
			if err != nil {
				return nil, nil, err
			}
		}
	case lit.Kind == ResultCallLiteralKindObject:
		const prefix = '8'
		h = h.WithByte(prefix)
		for _, field := range lit.ObjectFields {
			h, inputs, err = appendResultCallArgSelfRefs(c, field, h, inputs)
			if err != nil {
				return nil, nil, err
			}
			h = h.WithDelim()
		}
	case lit.Kind == ResultCallLiteralKindDigestedString:
		const prefix = '9'
		h = h.WithByte(prefix)
		if lit.DigestedStringDigest != "" {
			inputs = append(inputs, ResultCallStructuralInputRef{Digest: lit.DigestedStringDigest})
		}
	default:
		return nil, nil, fmt.Errorf("unknown result call frame literal kind %q", lit.Kind)
	}
	h = h.WithDelim()
	return h, inputs, nil
}

func (c *Cache) RecipeIDForCall(ctx context.Context, frame *ResultCall) (*call.ID, error) {
	if frame == nil {
		return nil, fmt.Errorf("rebuild recipe ID: nil call")
	}
	return frame.recipeID(ctx, c)
}

func (c *Cache) RecipeDigestForCall(frame *ResultCall) (digest.Digest, error) {
	if frame == nil {
		return "", fmt.Errorf("derive recipe digest: nil call")
	}
	return frame.deriveRecipeDigest(c)
}

// resultCallByResultID returns the cache-owned immutable result-call frame for
// the given shared result. Callers must treat the returned frame as read-only.
func (c *Cache) resultCallByResultID(resultID sharedResultID) *ResultCall {
	if resultID == 0 {
		return nil
	}
	read := c.readGraphAs(workOther)
	defer read.Unlock()
	res := c.resultsByID[resultID]
	if res == nil {
		return nil
	}
	return res.loadResultCall()
}

func (frame *ResultCall) recipeIDWithVisiting(ctx context.Context, c *Cache, visiting map[sharedResultID]struct{}, memo *recipeIDMemo, valueOverride digest.Digest) (*call.ID, error) {
	if frame == nil {
		return nil, fmt.Errorf("rebuild recipe ID: nil frame")
	}
	if memo != nil {
		if cached, ok := memo.byFrame[frame]; ok {
			if valueOverride != "" && !memo.byRecipeAlone {
				return cached.With(call.WithValueDigest(valueOverride)), nil
			}
			return cached, nil
		}
	}
	field := frame.Field
	if frame.Kind == ResultCallKindSynthetic {
		field = frame.SyntheticOp
	}
	if field == "" {
		return nil, fmt.Errorf("rebuild recipe ID: missing field")
	}

	var (
		receiverID *call.ID
		mod        *call.Module
	)
	if frame.Receiver != nil {
		id, err := frame.resolveRefRecipeID(ctx, c, frame.Receiver, visiting, memo)
		if err != nil {
			return nil, fmt.Errorf("receiver: %w", err)
		}
		receiverID = id
	}
	if frame.Module != nil {
		if frame.Module.ResultRef == nil {
			return nil, fmt.Errorf("module: missing result ref")
		}
		modID, err := frame.resolveRefRecipeID(ctx, c, frame.Module.ResultRef, visiting, memo)
		if err != nil {
			return nil, fmt.Errorf("module: %w", err)
		}
		mod = call.NewModule(modID, frame.Module.Name, frame.Module.Ref, frame.Module.Pin)
	}

	args, err := frame.callArgs(ctx, c, frame.Args, visiting, memo)
	if err != nil {
		return nil, fmt.Errorf("args: %w", err)
	}
	implicitInputs, err := frame.callArgs(ctx, c, frame.ImplicitInputs, visiting, memo)
	if err != nil {
		return nil, fmt.Errorf("implicit inputs: %w", err)
	}

	byRecipeAlone := memo != nil && memo.byRecipeAlone
	valueDigest, err := frame.recipeIDValueDigest(c, byRecipeAlone, valueOverride)
	if err != nil {
		return nil, err
	}

	opts := make([]call.IDOpt, 0, 6+len(frame.ExtraDigests)+1)
	opts = append(opts,
		call.WithView(frame.View),
		call.WithNth(int(frame.Nth)),
		call.WithEffectIDs(frame.EffectIDs),
		call.WithArgs(args...),
		call.WithImplicitInputs(implicitInputs...),
		call.WithModule(mod),
	)
	for _, extra := range frame.ExtraDigests {
		if extra.Digest == "" {
			continue
		}
		if extra.Label == call.ExtraDigestLabelValue && (byRecipeAlone || valueDigest != "") {
			continue
		}
		opts = append(opts, call.WithExtraDigest(extra))
	}
	if valueDigest != "" {
		opts = append(opts, call.WithValueDigest(valueDigest))
	}

	rebuilt := receiverID.Append(frame.Type.toAST(), field, opts...)
	if rebuilt == nil {
		return nil, fmt.Errorf("rebuild recipe ID: append returned nil")
	}
	if memo != nil && valueOverride == "" {
		memo.byFrame[frame] = rebuilt
	}
	return rebuilt, nil
}

func (frame *ResultCall) recipeIDValueDigest(c *Cache, byRecipeAlone bool, valueOverride digest.Digest) (digest.Digest, error) {
	if byRecipeAlone {
		return "", nil
	}
	if valueOverride != "" {
		return valueOverride, nil
	}
	if c == nil || valueOfExtras(frame.ExtraDigests) != "" {
		return "", nil
	}
	// An ID keeps one call for a recipe digest, so a call over values apart
	// from their recipes names its K, which tells them apart, unless it was
	// written inline with the value it names. An entry's own V takes its place
	// (resolveRefRecipeID, Result.RecipeID). Without a cache, every call
	// referred to is inline, and nothing is apart.
	recipe, err := frame.deriveRecipeDigest(c)
	if err != nil {
		return "", fmt.Errorf("rebuild recipe ID: %w", err)
	}
	key, err := c.callKey(frame)
	if err != nil {
		return "", fmt.Errorf("rebuild recipe ID: %w", err)
	}
	if key == recipe {
		return "", nil
	}
	return key, nil
}

func (frame *ResultCall) resolveRefRecipeID(ctx context.Context, c *Cache, ref *ResultCallRef, visiting map[sharedResultID]struct{}, memo *recipeIDMemo) (*call.ID, error) {
	if err := ref.Validate(); err != nil {
		return nil, err
	}
	if ref.Call != nil {
		return ref.Call.recipeIDWithVisiting(ctx, c, visiting, memo, "")
	}
	if c == nil {
		return nil, fmt.Errorf("cannot resolve result ref %d without cache", ref.ResultID)
	}
	refID := sharedResultID(ref.ResultID)
	if memo != nil {
		if cached, ok := memo.byResult[refID]; ok {
			return cached, nil
		}
	}
	refFrame := ref.loadSharedCall()
	if refFrame == nil {
		refFrame = c.resultCallByResultID(refID)
	}
	if refFrame == nil {
		c.traceRecipeIDRebuildFailed(ctx, frame, ref, "missing_result_call_frame")
		return nil, fmt.Errorf("missing result call frame for shared result %d", ref.ResultID)
	}
	if _, seen := visiting[refID]; seen {
		return nil, fmt.Errorf("cycle while reconstructing recipe ID for shared result %d", ref.ResultID)
	}
	visiting[refID] = struct{}{}
	defer delete(visiting, refID)
	var valueOverride digest.Digest
	if memo == nil || !memo.byRecipeAlone {
		if name := c.nameOfRef(ref); name != nil && name.v != "" {
			valueOverride = name.v
		}
	}
	id, err := refFrame.recipeIDWithVisiting(ctx, c, visiting, memo, valueOverride)
	if err != nil {
		return nil, err
	}
	if memo != nil {
		memo.byResult[refID] = id
	}
	return id, nil
}

func (frame *ResultCall) callArgs(
	ctx context.Context,
	c *Cache,
	frameArgs []*ResultCallArg,
	visiting map[sharedResultID]struct{},
	memo *recipeIDMemo,
) ([]*call.Argument, error) {
	if len(frameArgs) == 0 {
		return nil, nil
	}
	args := make([]*call.Argument, 0, len(frameArgs))
	for _, frameArg := range frameArgs {
		if frameArg == nil || frameArg.Value == nil {
			continue
		}
		lit, err := frame.callLiteral(ctx, c, frameArg.Value, visiting, memo)
		if err != nil {
			return nil, err
		}
		args = append(args, call.NewArgument(frameArg.Name, lit, frameArg.IsSensitive))
	}
	return args, nil
}

func (frame *ResultCall) callLiteral(
	ctx context.Context,
	c *Cache,
	frameLit *ResultCallLiteral,
	visiting map[sharedResultID]struct{},
	memo *recipeIDMemo,
) (call.Literal, error) {
	if frameLit == nil {
		return nil, fmt.Errorf("missing literal")
	}
	switch frameLit.Kind {
	case ResultCallLiteralKindNull:
		return call.NewLiteralNull(), nil
	case ResultCallLiteralKindBool:
		return call.NewLiteralBool(frameLit.BoolValue), nil
	case ResultCallLiteralKindInt:
		return call.NewLiteralInt(frameLit.IntValue), nil
	case ResultCallLiteralKindFloat:
		return call.NewLiteralFloat(frameLit.FloatValue), nil
	case ResultCallLiteralKindString:
		return call.NewLiteralString(frameLit.StringValue), nil
	case ResultCallLiteralKindBytes:
		return call.NewLiteralBytes(frameLit.BytesValue), nil
	case ResultCallLiteralKindEnum:
		return call.NewLiteralEnum(frameLit.EnumValue), nil
	case ResultCallLiteralKindDigestedString:
		return call.NewLiteralDigestedString(frameLit.DigestedStringValue, frameLit.DigestedStringDigest), nil
	case ResultCallLiteralKindResultRef:
		id, err := frame.resolveRefRecipeID(ctx, c, frameLit.ResultRef, visiting, memo)
		if err != nil {
			return nil, err
		}
		return call.NewLiteralID(id), nil
	case ResultCallLiteralKindList:
		items := make([]call.Literal, 0, len(frameLit.ListItems))
		for _, item := range frameLit.ListItems {
			lit, err := frame.callLiteral(ctx, c, item, visiting, memo)
			if err != nil {
				return nil, err
			}
			items = append(items, lit)
		}
		return call.NewLiteralList(items...), nil
	case ResultCallLiteralKindObject:
		fields := make([]*call.Argument, 0, len(frameLit.ObjectFields))
		for _, field := range frameLit.ObjectFields {
			if field == nil || field.Value == nil {
				continue
			}
			lit, err := frame.callLiteral(ctx, c, field.Value, visiting, memo)
			if err != nil {
				return nil, err
			}
			fields = append(fields, call.NewArgument(field.Name, lit, field.IsSensitive))
		}
		return call.NewLiteralObject(fields...), nil
	default:
		return nil, fmt.Errorf("unknown result call frame literal kind %q", frameLit.Kind)
	}
}
