package dagql

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
)

// The read index: what a function's calls read, kept so that a call of the
// function can be answered again at another commit of its module.
//
// A call is kept by what it read and by what those reads returned. What it
// read is a ReadPlan: steps, in order, each a call to make again, with its
// arguments as the caller wrote them. What the reads returned is a class of
// the e-graph for each step that returns a value the call depends on (a
// frontier step), and one for each input of the call that is not the module's
// own (a non-revision input). A ReadTerm ties the result the call returned,
// the term's target, to its plan and classes: a call whose plan's steps
// return the same classes, at another commit, is answered by the target.
//
// A function reads in the same way at every commit, so its calls share a
// plan: a function that reads one file at a hundred commits has one plan and
// a hundred terms. A base (BaseSelfDigest, what fixes the function's own
// implementation) keeps at most maxReadPlansPerInputs plans for each set of
// non-revision inputs, the ones used last (boundedBucket), and a plan stays
// while any term has it. A call is answered only by a plan that has terms with
// its own inputs, so the plans of one set of inputs are the ones a lookup for
// that set tries, and the plans of another set, which it never tries, neither
// cost it a check nor drop its own: a function called on a hundred workspaces
// keeps the plans of each.
//
// A term is not a term of the e-graph (egraphTerm). Two terms with the same
// plan and classes are two answers to one question, not one answer: unioning
// their targets' classes would say that two calls returned the same value
// because they read the same, when the function's result can still differ in
// what it did not read. So a union of classes re-keys the terms that name
// them (joinReadTermsLocked) and unions nothing.
//
// A term uses the class of each of its inputs, so that no class it names is
// freed while it is indexed (cache_eqclass_uses.go), and it leaves with its
// target (removeReadTermsOfResultLocked), which is the only thing that ends
// it but the bound on a base's plans. No operation keeps a class number across
// a hold of the cache: a record's classes are the ones its hold took them in.
//
// The index is in memory and guarded by egraphMu, as the e-graph is. Its
// lookups (readPlansLocked, readTermsLocked) only read, so a reader holding
// egraphMu for reading may use them.

const (
	// maxReadPlansPerInputs is the most plans a base keeps for one set of
	// non-revision inputs.
	maxReadPlansPerInputs = 8
	// maxStepsPerPlan is the most steps a plan has. A function that reads
	// more is not kept (ErrReadPlanTooLarge).
	maxStepsPerPlan = 1024
)

// ErrReadPlanTooLarge is returned for a plan of more than maxStepsPerPlan
// steps.
var ErrReadPlanTooLarge = fmt.Errorf("read plan has more than %d steps", maxStepsPerPlan)

// ReadStepKind is what a step of a plan does.
type ReadStepKind uint8

const (
	// ReadStepCall selects a field of its receiver, with the arguments the
	// caller wrote, and returns the result.
	ReadStepCall ReadStepKind = iota + 1
	// ReadStepWorkspaceLock reads which workspace lock applies to the client the
	// function runs in at the commit (ReadPlanCall.WorkspaceLockIdentity). It
	// has no receiver, field or arguments, and is always a frontier step: the
	// lock a function's lookups were pinned by is what it read of the commit,
	// and a call at another commit that reads the same lock reads the same.
	ReadStepWorkspaceLock
)

// ReadStepRefKind is what a ReadStepRef names.
type ReadStepRefKind uint8

const (
	// ReadRefLiteral is a value that does not depend on the revision the
	// plan was recorded at: Lit.
	ReadRefLiteral ReadStepRefKind = iota + 1
	// ReadRefSlot is the Index'th input of the call the plan is for that
	// carries the revision, at the revision the plan is made again for.
	ReadRefSlot
	// ReadRefStep is the result of the plan's Index'th step.
	ReadRefStep
	// ReadRefRoot is the root of the schema, which a step that selects a
	// field of Query takes as its receiver.
	ReadRefRoot
	// ReadRefInput is the Index'th input of the call the plan is for that is a
	// result of the cache and does not carry the revision
	// (ReadPlanCall.NonRevInputs), as the call the plan is made again for has
	// it. A plan takes such an input by its place, as it takes a slot: the
	// recipe of the input at the commit the plan was recorded at would name
	// that commit's.
	ReadRefInput
)

// ReadStepRef is a receiver or an argument of a step: a value or a place a
// value is taken from when the step is made again.
//
// The JSON tags of the three types below, and ReadStepRef's methods
// (readStepRefJSON), are the form a plan is saved in (encodeReadPlan); a
// plan's digest is not of this form, so a change of it changes no digest.
type ReadStepRef struct {
	Kind  ReadStepRefKind    `json:"kind"`
	Index uint16             `json:"index,omitempty"`
	Lit   *ResultCallLiteral `json:"lit,omitempty"`
}

// ReadStepArg is an argument of a step, as the caller wrote it.
type ReadStepArg struct {
	Name  string      `json:"name"`
	Value ReadStepRef `json:"value"`
}

// ReadStep is one call of a plan.
type ReadStep struct {
	Kind     ReadStepKind  `json:"kind"`
	Receiver ReadStepRef   `json:"receiver"`
	Field    string        `json:"field,omitempty"`
	View     call.View     `json:"view,omitempty"`
	Nth      int64         `json:"nth,omitempty"`
	Args     []ReadStepArg `json:"args,omitempty"`
	// Frontier is whether the call's result is a value the recorded call
	// depends on, checked when the plan is made again. A step that is not
	// derives a handle that a later step takes as its receiver or argument.
	Frontier bool `json:"frontier,omitempty"`
}

// ReadPlan is what a function's call read: steps, made again in order. It
// does not change once made, so the cache and a record share it. Its Digest
// is of the steps alone: it is the same for two calls that read the same,
// whatever they returned.
type ReadPlan struct {
	Digest digest.Digest
	Steps  []ReadStep

	// frontier is how many steps are frontier steps, and bytes the plan's
	// estimated size in memory.
	frontier int
	bytes    int64
	// lock is whether the plan has a step that reads the workspace lock
	// (ReadStepWorkspaceLock), which covers the reads of the lock that the
	// steps made again at another commit make.
	lock bool
	// leaf is for each step whether it is a leaf: a call that is a frontier
	// step, whose answer the plan compares, and that no later step takes. What
	// the call returned has no other place in the plan, though a record's
	// return may still name it (ReadReturn.Refs). A step that is not a leaf and
	// has no result stops the plan where it is, before the steps between it and
	// the step that takes it are made.
	leaf []bool
}

// isLeaf is whether step i is a leaf of the plan (ReadPlan.leaf).
func (p *ReadPlan) isLeaf(i int) bool { return i >= 0 && i < len(p.leaf) && p.leaf[i] }

// NewReadPlan makes the plan of steps. refDigest gives the digest a literal
// that refers to a result is made with, which the plan's digest must not take
// from a number that is only the cache's own. It returns ErrReadPlanTooLarge
// for more than maxStepsPerPlan steps.
func NewReadPlan(steps []ReadStep, refDigest func(*ResultCallRef) (digest.Digest, error)) (*ReadPlan, error) {
	if len(steps) > maxStepsPerPlan {
		return nil, ErrReadPlanTooLarge
	}
	plan := &ReadPlan{Steps: slices.Clone(steps), bytes: cacheMetadataReadPlanEstimatedBytes}
	h := hashutil.NewHasher().WithString("ReadPlan")
	fail := func(err error) (*ReadPlan, error) {
		h.Close()
		return nil, err
	}
	for i, step := range steps {
		if step.Frontier {
			plan.frontier++
		}
		if step.Kind == ReadStepWorkspaceLock {
			if plan.lock {
				return fail(fmt.Errorf("read plan step %d: the plan reads the workspace lock twice", i))
			}
			plan.lock = true
		}
		plan.Steps[i].Args = slices.Clone(step.Args)
		var err error
		h, err = hashReadStep(h.WithDelim(), step, i, true, refDigest, &plan.bytes)
		if err != nil {
			return fail(fmt.Errorf("read plan step %d: %w", i, err))
		}
	}
	plan.Digest = digest.Digest(h.DigestAndClose())
	plan.leaf = make([]bool, len(plan.Steps))
	for i, step := range plan.Steps {
		plan.leaf[i] = step.Kind == ReadStepCall && step.Frontier
	}
	for _, step := range plan.Steps {
		for _, at := range readStepRefs(step) {
			if int(at) < len(plan.leaf) {
				plan.leaf[at] = false
			}
		}
	}
	return plan, nil
}

// hashReadStep writes step to h as the i'th step of a plan, and adds its
// estimated size to bytes. A step may take only the results of the steps
// before it. With indexed, it writes which step a reference to a result of a
// step names, as a plan's digest does. Without, it writes only that the
// reference is one, so that the digest does not depend on the place of the
// steps in the plan.
func hashReadStep(h *hashutil.Hasher, step ReadStep, i int, indexed bool, refDigest func(*ResultCallRef) (digest.Digest, error), bytes *int64) (*hashutil.Hasher, error) {
	switch step.Kind {
	case ReadStepCall:
	case ReadStepWorkspaceLock:
		// It takes nothing and names no field: what it returns is the answer.
		if !step.Frontier || step.Field != "" || len(step.Args) != 0 || step.Receiver != (ReadStepRef{}) {
			return h, errors.New("a step that reads the workspace lock is a frontier step with no receiver, field or arguments")
		}
		*bytes += cacheMetadataReadStepEstimatedBytes
		return h.WithByte(byte(step.Kind)).WithByte(1), nil
	default:
		return h, fmt.Errorf("unknown kind %d", step.Kind)
	}
	*bytes += cacheMetadataReadStepEstimatedBytes + int64(len(step.Field)+len(step.View))
	h = h.WithByte(byte(step.Kind)).WithString(step.Field).WithString(step.View.String()).WithInt64(step.Nth)
	if step.Frontier {
		h = h.WithByte(1)
	} else {
		h = h.WithByte(0)
	}
	var err error
	h, err = appendReadStepRef(h, step.Receiver, i, indexed, refDigest, bytes)
	if err != nil {
		return h, fmt.Errorf("receiver: %w", err)
	}
	h = h.WithInt64(int64(len(step.Args)))
	for _, arg := range step.Args {
		*bytes += cacheMetadataReadArgEstimatedBytes + int64(len(arg.Name))
		h, err = appendReadStepRef(h.WithDelim().WithString(arg.Name), arg.Value, i, indexed, refDigest, bytes)
		if err != nil {
			return h, fmt.Errorf("argument %q: %w", arg.Name, err)
		}
	}
	return h, nil
}

// appendReadStepRef writes ref to h, and adds its estimated size to bytes. A
// step may take only the results of the steps before it.
func appendReadStepRef(h *hashutil.Hasher, ref ReadStepRef, step int, indexed bool, refDigest func(*ResultCallRef) (digest.Digest, error), bytes *int64) (*hashutil.Hasher, error) {
	h = h.WithByte(byte(ref.Kind))
	switch ref.Kind {
	case ReadRefLiteral:
		if ref.Lit == nil {
			return h, errors.New("literal has no value")
		}
		*bytes += readLiteralBytes(ref.Lit)
		if _, err := appendResultCallLiteralBytes(ref.Lit, h, refDigest); err != nil {
			return h, err
		}
		return h, nil
	case ReadRefSlot, ReadRefInput:
		return h.WithInt64(int64(ref.Index)), nil
	case ReadRefRoot:
		return h, nil
	case ReadRefStep:
		if int(ref.Index) >= step {
			return h, fmt.Errorf("refers to step %d, which is not before it", ref.Index)
		}
		if !indexed {
			return h, nil
		}
		return h.WithInt64(int64(ref.Index)), nil
	default:
		return h, fmt.Errorf("unknown reference kind %d", ref.Kind)
	}
}

// readLiteralBytes estimates the memory of a literal and what it holds,
// the recipe of a result it refers to included.
func readLiteralBytes(lit *ResultCallLiteral) int64 {
	return readLiteralBytesSeen(lit, nil)
}

func readLiteralBytesSeen(lit *ResultCallLiteral, seen map[*ResultCall]struct{}) int64 {
	if lit == nil {
		return 0
	}
	n := cacheMetadataReadLiteralEstimatedBytes +
		int64(len(lit.StringValue)+len(lit.BytesValue)+len(lit.EnumValue)+len(lit.DigestedStringValue))
	if lit.ResultRef != nil && lit.ResultRef.Call != nil {
		if seen == nil {
			seen = make(map[*ResultCall]struct{})
		}
		n += readFrameBytes(lit.ResultRef.Call, seen)
	}
	for _, item := range lit.ListItems {
		n += readLiteralBytesSeen(item, seen)
	}
	for _, field := range lit.ObjectFields {
		if field != nil {
			n += int64(len(field.Name)) + readLiteralBytesSeen(field.Value, seen)
		}
	}
	return n
}

// readFrameBytes estimates the memory of the recipe a frame is, each call of it
// once.
func readFrameBytes(frame *ResultCall, seen map[*ResultCall]struct{}) int64 {
	if frame == nil {
		return 0
	}
	if _, ok := seen[frame]; ok {
		return 0
	}
	seen[frame] = struct{}{}
	n := cacheMetadataReadFrameEstimatedBytes + int64(len(frame.Field)+len(frame.View)) +
		cacheMetadataReadDigestEstimatedBytes*int64(len(frame.EffectIDs)+len(frame.ExtraDigests))
	if frame.Receiver != nil {
		n += readFrameBytes(frame.Receiver.Call, seen)
	}
	if frame.Module != nil {
		n += int64(len(frame.Module.Name) + len(frame.Module.Ref) + len(frame.Module.Pin))
		if frame.Module.ResultRef != nil {
			n += readFrameBytes(frame.Module.ResultRef.Call, seen)
		}
	}
	for _, args := range [][]*ResultCallArg{frame.Args, frame.ImplicitInputs} {
		for _, arg := range args {
			if arg != nil {
				n += cacheMetadataReadArgEstimatedBytes + int64(len(arg.Name)) + readLiteralBytesSeen(arg.Value, seen)
			}
		}
	}
	return n
}

// ReadRecord is a call's reads: the plan it read by, and the classes of its
// non-revision inputs and of what each of the plan's frontier steps
// returned, in order. The classes are those of the hold of the cache that
// indexes the record.
type ReadRecord struct {
	BaseSelfDigest   digest.Digest
	Plan             *ReadPlan
	NonRevInputEqIDs []eqClassID
	AnswerEqIDs      []eqClassID
	// Return is how a call at another commit is given the target, when it is
	// rebuilt (ReadReturn.Rebind). Its Refs name steps of Plan.
	Return ReadReturn
	// OwnCall is whether the call made its target's entry: the entry's recipe
	// is the call's. A call another call's entry answered is not.
	OwnCall bool
}

type readTermID uint64

// ReadTerm is one call's reads, indexed: its target, the result that call
// returned, the plan and the classes.
type ReadTerm struct {
	id             readTermID
	baseSelfDigest digest.Digest
	slot           *readPlanSlot
	// inputEqIDs are the roots of the classes of the non-revision inputs, of
	// which there are nonRev, followed by those of the answers.
	inputEqIDs []eqClassID
	nonRev     int
	targetID   sharedResultID
	// rebuild is how the target is rebuilt for a call at another commit, or nil
	// when the call is given the target itself.
	rebuild *ReadReturn
	// ownCall is whether a call that made the target's entry read this record.
	ownCall bool
}

// readPlanSlot is a plan as one base holds it for one set of non-revision
// inputs, with when that base last used it for them. The plan is shared by the
// slots that read by it (heldReadPlan), and the use is not.
type readPlanSlot struct {
	// plan is the one the index holds for its digest once the slot is held.
	plan *ReadPlan
	base digest.Digest
	// nonRev are the roots of the classes of the inputs, which every term of
	// the slot has as its own (ReadTerm.inputEqIDs), and bucket is the key of
	// the bucket that holds the slot (readPlansKey of base and nonRev). A
	// union of classes changes both (joinReadTermsLocked).
	nonRev []eqClassID
	bucket string
	// lastUsedAtUnixNano is atomic so that a reader holding egraphMu for
	// reading can note a use.
	lastUsedAtUnixNano atomic.Int64
	// held is whether its bucket has it, and its bytes are counted.
	held bool
}

// heldReadPlan is a plan the index holds for the slots that read by it. It is
// one plan, and its bytes are counted once, for as many slots as read by it:
// a function called on many sets of inputs keeps a slot for each, and the
// same plan.
type heldReadPlan struct {
	plan *ReadPlan
	refs int
}

// readPlansKey is the key of the bucket that holds the plans of a base for a
// set of non-revision inputs, whose classes are roots. It is made of the base
// and the classes themselves, so that no two sets of inputs have one key.
func readPlansKey(base digest.Digest, nonRev []eqClassID) string {
	key := make([]byte, 0, len(base)+1+8*len(nonRev))
	key = append(key, base...)
	key = append(key, 0)
	for _, in := range nonRev {
		key = binary.LittleEndian.AppendUint64(key, uint64(in))
	}
	return string(key)
}

// readSlotBytes estimates the memory a held slot takes, the plan it holds not
// included.
func readSlotBytes(slot *readPlanSlot) int64 {
	return cacheMetadataReadSlotEstimatedBytes + cacheMetadataReadSlotInputEstimatedBytes*int64(len(slot.nonRev))
}

// touch notes that the plan was used at now.
func (s *readPlanSlot) touch(now int64) {
	for {
		last := s.lastUsedAtUnixNano.Load()
		if now <= last || s.lastUsedAtUnixNano.CompareAndSwap(last, now) {
			return
		}
	}
}

// readPlanBucket is the rule by which a base keeps its plans for one set of
// non-revision inputs.
var readPlanBucket = boundedBucket[*readPlanSlot]{
	bound:    maxReadPlansPerInputs,
	identity: func(s *readPlanSlot) digest.Digest { return s.plan.Digest },
	lastUsed: func(s *readPlanSlot) int64 { return s.lastUsedAtUnixNano.Load() },
}

// readIndex is the cache's read index. Guarded by egraphMu.
type readIndex struct {
	// plansByBucket are each base's plans for each set of non-revision
	// inputs, as readPlanBucket keeps them, by readPlansKey.
	plansByBucket map[string][]*readPlanSlot
	// plans are the plans the held slots read by, by digest.
	plans      map[digest.Digest]*heldReadPlan
	terms      map[readTermID]*ReadTerm
	nextTermID readTermID
	// termsByKey are the terms with a prefix of their answers: a term is
	// under a key for each count of its answers from none to all
	// (readTermKeys), so that a plan being made again is checked step by
	// step against what was kept, and the last step finds the terms.
	termsByKey idSetIndex[string, readTermID]
	// termsByResult are each result's terms: those it is the target of.
	termsByResult idSetIndex[sharedResultID, readTermID]
	// termsBySlot are the terms of each plan, as a base holds it.
	termsBySlot idSetIndex[*readPlanSlot, readTermID]
	// inputEqClassToTerms are the terms that name each class, for the repair
	// that follows a union.
	inputEqClassToTerms idSetIndex[eqClassID, readTermID]
	// bytes is the estimated size of the plans and slots held and the terms
	// indexed.
	bytes int64
	// slack counts the keys deleted from the index's plain maps, as the graph's
	// do (graphMapSlack). The tables of the indexes count their own.
	slack readIndexSlack
}

// readIndexSlack are the counts of the read index's plain maps.
type readIndexSlack struct {
	plansByBucket mapSlack
	plans         mapSlack
	terms         mapSlack
}

// holdSlot counts a slot a bucket now keeps: the plan it reads by is the one
// the index holds for its digest, and its bytes are counted with it.
func (r *readIndex) holdSlot(slot *readPlanSlot) {
	if slot.held {
		return
	}
	slot.held = true
	held := r.plans[slot.plan.Digest]
	if held == nil {
		if r.plans == nil {
			r.plans = make(map[digest.Digest]*heldReadPlan)
		}
		held = &heldReadPlan{plan: slot.plan}
		r.plans[slot.plan.Digest] = held
		r.bytes += held.plan.bytes
	}
	held.refs++
	slot.plan = held.plan
	r.bytes += readSlotBytes(slot)
}

// dropSlot ends the count of a slot: its bytes, and its plan's when no other
// slot reads by it.
func (r *readIndex) dropSlot(slot *readPlanSlot) {
	if !slot.held {
		return
	}
	slot.held = false
	r.bytes -= readSlotBytes(slot)
	if held := r.plans[slot.plan.Digest]; held != nil {
		if held.refs--; held.refs == 0 {
			deleteCounted(r.plans, slot.plan.Digest, &r.slack.plans)
			r.bytes -= held.plan.bytes
		}
	}
}

// readKeyStart is the key of the terms of base and plan that have the given
// non-revision inputs, whatever they answered: the key of no answers. The
// classes are roots.
func readKeyStart(base, plan digest.Digest, nonRev []eqClassID) string {
	h := hashutil.NewHasher().WithString("ReadTerm").WithString(base.String()).WithString(plan.String()).WithInt64(int64(len(nonRev)))
	for _, in := range nonRev {
		h = h.WithUint64(uint64(in))
	}
	return h.DigestAndClose()
}

// readKeyAdvance is the key of the terms under key that answered answer, a
// root, at the step after the last one key has.
func readKeyAdvance(key string, answer eqClassID) string {
	return hashutil.NewHasher().WithString("ReadTerm.answer").WithString(key).WithUint64(uint64(answer)).DigestAndClose()
}

// readTermKeys are the keys a term is indexed under, one for each count of
// its answers from none to all: the last is the term's whole key.
func readTermKeys(base, plan digest.Digest, nonRev int, inputs []eqClassID) []string {
	keys := make([]string, 0, len(inputs)-nonRev+1)
	key := readKeyStart(base, plan, inputs[:nonRev])
	keys = append(keys, key)
	for _, answer := range inputs[nonRev:] {
		key = readKeyAdvance(key, answer)
		keys = append(keys, key)
	}
	return keys
}

func (t *ReadTerm) keys() []string {
	return readTermKeys(t.baseSelfDigest, t.slot.plan.Digest, t.nonRev, t.inputEqIDs)
}

// readTermBytes estimates the memory a term and its entries in the indexes
// take.
func readTermBytes(t *ReadTerm) int64 {
	n := cacheMetadataReadTermEstimatedBytes + cacheMetadataReadTermInputEstimatedBytes*int64(len(t.inputEqIDs))
	if t.rebuild != nil {
		n += t.rebuild.bytes()
	}
	return n
}

// indexReadRecordLocked indexes rec as what the call that returned target
// read, and returns the term, which is the term already indexed when the same
// target was indexed for the same plan and classes, and how many plans the
// bound evicted to keep it. now is the time of the call, which the base's use
// of the plan is noted at. It indexes nothing, and returns no term, when the
// bound of plans the base keeps for the call's inputs would drop this one at
// once (it was used before the others): that is a plan evicted too.
//
// The classes of rec are those of this hold of the cache, and target is in
// the cache. Requires egraphMu for writing.
func (c *Cache) indexReadRecordLocked(rec ReadRecord, target *sharedResult, now int64) (*ReadTerm, int, error) {
	return c.indexReadTermLocked(rec, target, now, 0)
}

// indexReadTermLocked is indexReadRecordLocked, which gives the term a number
// of its own. A restore (restoreReadIndexLocked) gives it the number it was
// saved under, so that what a save wrote of it is still its row.
func (c *Cache) indexReadTermLocked(rec ReadRecord, target *sharedResult, now int64, id readTermID) (_ *ReadTerm, evicted int, _ error) { //nolint:gocyclo // the record is checked, found or indexed in one hold of the graph lock
	switch {
	case rec.BaseSelfDigest == "":
		return nil, 0, errors.New("read record has no base")
	case rec.Plan == nil:
		return nil, 0, errors.New("read record has no plan")
	case len(rec.AnswerEqIDs) != rec.Plan.frontier:
		return nil, 0, fmt.Errorf("read record has %d answers for a plan of %d frontier steps", len(rec.AnswerEqIDs), rec.Plan.frontier)
	case target == nil || target.id == 0 || c.resultsByID[target.id] != target:
		return nil, 0, errors.New("read record's target is not in the cache")
	}
	inputs := make([]eqClassID, 0, len(rec.NonRevInputEqIDs)+len(rec.AnswerEqIDs))
	for _, id := range slices.Concat(rec.NonRevInputEqIDs, rec.AnswerEqIDs) {
		root := c.findEqClassLocked(id)
		if root == 0 {
			return nil, 0, fmt.Errorf("read record names class %d, which is not a class", id)
		}
		inputs = append(inputs, root)
	}
	nonRev := len(rec.NonRevInputEqIDs)
	base := rec.BaseSelfDigest
	r := &c.reads

	bucket := readPlansKey(base, inputs[:nonRev])
	members := r.plansByBucket[bucket]
	var slot *readPlanSlot
	for _, member := range members {
		if member.plan.Digest == rec.Plan.Digest {
			slot = member
			break
		}
	}
	if slot == nil {
		slot = &readPlanSlot{plan: rec.Plan, base: base, nonRev: slices.Clone(inputs[:nonRev]), bucket: bucket}
	}
	slot.touch(now)

	keys := readTermKeys(base, slot.plan.Digest, nonRev, inputs)
	if slot.held {
		for id := range r.termsByKey.All(keys[len(keys)-1]) {
			if term := r.terms[id]; term != nil && term.targetID == target.id && term.slot == slot && slices.Equal(term.inputEqIDs, inputs) && term.nonRev == nonRev {
				if rec.OwnCall && !term.ownCall {
					term.ownCall = true
					target.transferRevision++
					c.noteSavedReadTermLocked(term.id)
				}
				return term, 0, nil
			}
		}
	}

	before := slices.Clone(members)
	held := readPlanBucket.hold(members, slot)
	if len(held) == 0 {
		deleteCounted(r.plansByBucket, bucket, &r.slack.plansByBucket)
	} else {
		if r.plansByBucket == nil {
			r.plansByBucket = make(map[string][]*readPlanSlot)
		}
		r.plansByBucket[bucket] = held
	}
	for _, old := range before {
		if !slices.Contains(held, old) {
			c.releaseReadPlanLocked(old)
			evicted++
		}
	}
	if !slices.Contains(held, slot) {
		return nil, evicted + 1, nil
	}
	r.holdSlot(slot)

	if id == 0 {
		r.nextTermID++
		id = r.nextTermID
	} else if id > r.nextTermID {
		r.nextTermID = id
	}
	term := &ReadTerm{
		id:             id,
		baseSelfDigest: base,
		slot:           slot,
		inputEqIDs:     inputs,
		nonRev:         nonRev,
		targetID:       target.id,
		ownCall:        rec.OwnCall,
	}
	if rec.Return.Rebind {
		ret := rec.Return
		term.rebuild = &ret
	}
	if r.terms == nil {
		r.terms = make(map[readTermID]*ReadTerm)
	}
	r.terms[term.id] = term
	for _, in := range inputs {
		c.useEqClassLocked(in)
		r.inputEqClassToTerms.Insert(in, term.id)
	}
	for _, key := range keys {
		r.termsByKey.Insert(key, term.id)
	}
	r.termsByResult.Insert(target.id, term.id)
	r.termsBySlot.Insert(slot, term.id)
	r.bytes += readTermBytes(term)
	if term.ownCall {
		// A bundle carries the reads of the calls that made an entry with it
		// (TransferredValue.Reads): a recipient that knows the entry at an
		// earlier revision is sent them.
		target.transferRevision++
	}
	c.noteSavedReadTermLocked(term.id)
	return term, evicted, nil
}

// releaseReadPlanLocked ends a base's hold of a plan the bound evicted or no
// term has any more: its terms leave, and its bytes are not counted. Requires
// egraphMu for writing.
func (c *Cache) releaseReadPlanLocked(slot *readPlanSlot) {
	if !slot.held {
		return
	}
	r := &c.reads
	r.dropSlot(slot)
	c.leaveReadBucketLocked(slot)
	for _, id := range slices.Collect(r.termsBySlot.All(slot)) {
		if term := r.terms[id]; term != nil {
			c.removeReadTermLocked(term)
		}
	}
}

// leaveReadBucketLocked takes a slot out of the bucket that holds it, if it is
// in it. Requires egraphMu for writing.
func (c *Cache) leaveReadBucketLocked(slot *readPlanSlot) {
	r := &c.reads
	if members := r.plansByBucket[slot.bucket]; slices.Contains(members, slot) {
		if members = readPlanBucket.remove(members, slot); len(members) == 0 {
			deleteCounted(r.plansByBucket, slot.bucket, &r.slack.plansByBucket)
		} else {
			r.plansByBucket[slot.bucket] = members
		}
	}
}

// removeReadTermLocked takes a term out of the index and ends its uses of its
// classes. A plan that no term has leaves with the last one. Requires
// egraphMu for writing.
func (c *Cache) removeReadTermLocked(term *ReadTerm) {
	r := &c.reads
	for _, key := range term.keys() {
		r.termsByKey.Remove(key, term.id)
	}
	r.termsByResult.Remove(term.targetID, term.id)
	r.termsBySlot.Remove(term.slot, term.id)
	for _, in := range term.inputEqIDs {
		r.inputEqClassToTerms.Remove(in, term.id)
	}
	deleteCounted(r.terms, term.id, &r.slack.terms)
	if target := c.resultsByID[term.targetID]; target != nil && term.ownCall {
		target.transferRevision++
	}
	c.noteSavedReadTermLocked(term.id)
	r.bytes -= readTermBytes(term)
	for _, in := range term.inputEqIDs {
		c.unuseEqClassLocked(in)
	}
	if r.termsBySlot.Size(term.slot) == 0 {
		c.releaseReadPlanLocked(term.slot)
	}
}

// removeReadTermsOfResultLocked removes the terms whose target is the
// result that left the cache. Requires egraphMu for writing.
func (c *Cache) removeReadTermsOfResultLocked(resultID sharedResultID) {
	r := &c.reads
	for _, id := range slices.Collect(r.termsByResult.All(resultID)) {
		if term := r.terms[id]; term != nil {
			c.removeReadTermLocked(term)
		}
	}
}

// joinReadTermsLocked re-keys the terms that name rb, a class a union has
// just joined into ra, which are then the terms that name ra: their inputs
// are the roots, and their keys are made again from them. The plans a base
// keeps for non-revision inputs that name rb are kept for ra now
// (rejoinReadSlotsLocked). It unions nothing. Requires egraphMu for writing.
func (c *Cache) joinReadTermsLocked(ra, rb eqClassID) {
	r := &c.reads
	named := r.inputEqClassToTerms.Members(rb)
	if named.Size() == 0 {
		return
	}
	var moved map[*readPlanSlot]struct{}
	for id := range named.All() {
		term := r.terms[id]
		if term == nil {
			continue
		}
		if slices.Contains(term.slot.nonRev, rb) {
			if moved == nil {
				moved = make(map[*readPlanSlot]struct{})
			}
			moved[term.slot] = struct{}{}
		}
		oldKeys := term.keys()
		for i, in := range term.inputEqIDs {
			if in == rb {
				term.inputEqIDs[i] = ra
			}
		}
		c.noteSavedReadTermLocked(id)
		newKeys := term.keys()
		for i := range oldKeys {
			if oldKeys[i] != newKeys[i] {
				r.termsByKey.Remove(oldKeys[i], id)
				r.termsByKey.Insert(newKeys[i], id)
			}
		}
	}
	r.inputEqClassToTerms.Move(rb, ra)
	// The slots are rekept once the class's terms are moved: a plan the bound
	// drops takes its terms out of the table that was iterated above.
	c.rejoinReadSlotsLocked(ra, rb, moved)
}

// rejoinReadSlotsLocked keeps the slots whose non-revision inputs named rb,
// which a union joined into ra, under the classes of their inputs now. Two
// sets of inputs that were two are one set when the same class is in the same
// place of both: the base's plans for them are one bucket, and a plan that both
// had is one slot with the terms of both and the later use. The rest are held
// under the bound as a plan indexed for the set would be, so that the plans
// used longest ago are evicted with their terms. The slots are the ones whose
// terms joinReadTermsLocked found naming rb. Requires egraphMu for writing.
func (c *Cache) rejoinReadSlotsLocked(ra, rb eqClassID, moved map[*readPlanSlot]struct{}) {
	if len(moved) == 0 {
		return
	}
	r := &c.reads
	slots := slices.SortedFunc(maps.Keys(moved), func(a, b *readPlanSlot) int {
		return cmp.Or(cmp.Compare(a.plan.Digest, b.plan.Digest), cmp.Compare(a.bucket, b.bucket))
	})
	for _, slot := range slots {
		c.leaveReadBucketLocked(slot)
		for i, in := range slot.nonRev {
			if in == rb {
				slot.nonRev[i] = ra
			}
		}
		slot.bucket = readPlansKey(slot.base, slot.nonRev)
		members := r.plansByBucket[slot.bucket]
		if same := slices.IndexFunc(members, func(m *readPlanSlot) bool { return m.plan.Digest == slot.plan.Digest }); same >= 0 {
			c.mergeReadSlotsLocked(members[same], slot)
			continue
		}
		before := slices.Clone(members)
		held := readPlanBucket.hold(members, slot)
		if r.plansByBucket == nil {
			r.plansByBucket = make(map[string][]*readPlanSlot)
		}
		r.plansByBucket[slot.bucket] = held
		for _, old := range before {
			if !slices.Contains(held, old) {
				c.releaseReadPlanLocked(old)
			}
		}
		if !slices.Contains(held, slot) {
			c.releaseReadPlanLocked(slot)
		}
	}
}

// mergeReadSlotsLocked ends from, a slot that a union made a slot of the same
// plan for the same inputs as into: into has its terms, and the use of the
// later of the two. from has left its bucket already. Requires egraphMu for
// writing.
func (c *Cache) mergeReadSlotsLocked(into, from *readPlanSlot) {
	r := &c.reads
	into.touch(from.lastUsedAtUnixNano.Load())
	for _, id := range slices.Collect(r.termsBySlot.All(from)) {
		if term := r.terms[id]; term != nil {
			r.termsBySlot.Remove(from, id)
			r.termsBySlot.Insert(into, id)
			term.slot = into
		}
	}
	r.dropSlot(from)
}

// readPlansLocked returns the plans a base keeps for the non-revision inputs
// with these classes, which need not be roots, the one used last first. A
// class that is not one has no plans. A reader holding egraphMu for reading
// may call it, and note a plan's use (touch) when the plan answers a call: a
// plan that is only tried is not used.
func (c *Cache) readPlansLocked(base digest.Digest, nonRev []eqClassID) []*readPlanSlot {
	roots := make([]eqClassID, len(nonRev))
	for i, id := range nonRev {
		if roots[i] = c.eqClassRootLocked(id); roots[i] == 0 {
			return nil
		}
	}
	return readPlanBucket.list(c.reads.plansByBucket[readPlansKey(base, roots)], nil, nil)
}

// readTermsLocked returns the terms of base and plan that have the given
// non-revision inputs and begin with the given answers, which are some or all
// of the plan's. The classes need not be roots. A term is the cache's own, to
// be read while the lock is held. A reader holding egraphMu for reading may
// call it.
func (c *Cache) readTermsLocked(base, plan digest.Digest, nonRev, answers []eqClassID) []*ReadTerm {
	roots := make([]eqClassID, 0, len(nonRev)+len(answers))
	for _, id := range slices.Concat(nonRev, answers) {
		root := c.eqClassRootLocked(id)
		if root == 0 {
			return nil
		}
		roots = append(roots, root)
	}
	key := readKeyStart(base, plan, roots[:len(nonRev)])
	for _, answer := range roots[len(nonRev):] {
		key = readKeyAdvance(key, answer)
	}
	var found []*ReadTerm
	for id := range c.reads.termsByKey.Items(key) {
		term := c.reads.terms[id]
		if term != nil && term.baseSelfDigest == base && term.slot.plan.Digest == plan &&
			term.nonRev == len(nonRev) && len(term.inputEqIDs) >= len(roots) &&
			slices.Equal(term.inputEqIDs[:len(roots)], roots) {
			found = append(found, term)
		}
	}
	return found
}

// readIndexErrorsLocked checks the index against itself: every slot held is
// held once, in the bucket of its base and inputs, within the bound, and has a
// term; every term is in each table that names it, names only live roots, and
// has the inputs of its slot; every plan is held for as many slots as read by
// it; no table has more than the terms give it; and the bytes are the sum of
// what is held. Requires egraphMu.
//
//nolint:gocyclo // One check for each rule of the index; splitting them would hide that together they say what the index holds.
func (c *Cache) readIndexErrorsLocked() []error {
	r := &c.reads
	var errs []error
	bad := func(format string, args ...any) {
		if len(errs) < 10 {
			errs = append(errs, fmt.Errorf("read index: "+format, args...))
		}
	}
	var bytes int64
	slots := 0
	refs := map[digest.Digest]int{}
	for key, members := range r.plansByBucket {
		if len(members) == 0 || len(members) > maxReadPlansPerInputs {
			bad("a bucket holds %d plans", len(members))
		}
		seen := map[digest.Digest]bool{}
		for _, slot := range members {
			slots++
			bytes += readSlotBytes(slot)
			refs[slot.plan.Digest]++
			held := r.plans[slot.plan.Digest]
			switch {
			case !slot.held || slot.bucket != key || readPlansKey(slot.base, slot.nonRev) != key:
				bad("a bucket of base %s holds a plan it does not claim", slot.base)
			case seen[slot.plan.Digest]:
				bad("a bucket of base %s holds plan %s twice", slot.base, slot.plan.Digest)
			case r.termsBySlot.Size(slot) == 0:
				bad("a bucket of base %s holds plan %s with no term", slot.base, slot.plan.Digest)
			case held == nil || held.plan != slot.plan:
				bad("a bucket of base %s holds plan %s, which is not the one the index holds", slot.base, slot.plan.Digest)
			}
			for _, in := range slot.nonRev {
				if c.eqClassRootLocked(in) != in {
					bad("a bucket of base %s names class %d, which is not a root", slot.base, in)
				}
			}
			seen[slot.plan.Digest] = true
		}
	}
	for dig, held := range r.plans {
		bytes += held.plan.bytes
		if held.plan.Digest != dig || held.refs != refs[dig] {
			bad("plan %s is held for %d slots, %d read by it", dig, held.refs, refs[dig])
		}
	}
	if r.termsBySlot.Len() != slots {
		bad("%d plans have terms, %d are held", r.termsBySlot.Len(), slots)
	}
	var keyEntries, inputEntries int
	for id, term := range r.terms {
		bytes += readTermBytes(term)
		if term.id != id || !term.slot.held || term.baseSelfDigest != term.slot.base || !slices.Contains(r.plansByBucket[term.slot.bucket], term.slot) {
			bad("term %d is not under a plan its base holds", id)
		}
		if term.nonRev != len(term.slot.nonRev) || term.nonRev > len(term.inputEqIDs) || !slices.Equal(term.inputEqIDs[:term.nonRev], term.slot.nonRev) {
			bad("term %d has other inputs than its plan's", id)
		}
		if c.resultsByID[term.targetID] == nil {
			bad("term %d's target %d is not in the cache", id, term.targetID)
		}
		if !r.termsByResult.Contains(term.targetID, id) || !r.termsBySlot.Contains(term.slot, id) {
			bad("term %d is not under its target and its plan", id)
		}
		for _, key := range term.keys() {
			keyEntries++
			if !r.termsByKey.Contains(key, id) {
				bad("term %d is not under one of its keys", id)
			}
		}
		for i, in := range term.inputEqIDs {
			if c.eqClassRootLocked(in) != in {
				bad("term %d names class %d, which is not a root", id, in)
			}
			if !r.inputEqClassToTerms.Contains(in, id) {
				bad("term %d is not under the class it names", id)
			}
			if !slices.Contains(term.inputEqIDs[:i], in) {
				inputEntries++
			}
		}
	}
	if got := indexEntries(&r.termsByKey); got != keyEntries {
		bad("the keys table has %d entries, the terms' keys are %d", got, keyEntries)
	}
	if got := indexEntries(&r.termsByResult); got != len(r.terms) {
		bad("the results table has %d entries for %d terms", got, len(r.terms))
	}
	if got := indexEntries(&r.termsBySlot); got != len(r.terms) {
		bad("the plans table has %d entries for %d terms", got, len(r.terms))
	}
	if got := indexEntries(&r.inputEqClassToTerms); got != inputEntries {
		bad("the classes table has %d entries, the terms' classes are %d", got, inputEntries)
	}
	if bytes != r.bytes {
		bad("counted %d bytes, held %d", r.bytes, bytes)
	}
	return errs
}

// indexEntries is how many members the keys of table have in all.
func indexEntries[K comparable, V cmp.Ordered](table *idSetIndex[K, V]) (n int) {
	for _, members := range table.Entries() {
		n += members.Size()
	}
	return n
}
