package dagql

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"slices"

	"github.com/dagger/dagger/dagql/call"
	persistdb "github.com/dagger/dagger/dagql/persistdb"
	"github.com/dagger/dagger/engine/slog"
	"github.com/opencontainers/go-digest"
)

// What a save writes of the read index (cache_reads.go), and what a restore
// reads back of it.
//
// A read term is one call's reads: its target, the plan it read by and the
// classes of its answers. A save writes the terms whose target it keeps
// (read_terms and read_term_inputs), each plan one of them reads by once,
// whatever number of bases read by it (read_plans), and each base's last use
// of each of its plans (read_plan_slots), the latest for any set of
// non-revision inputs. A restore places each term under the inputs it names,
// where the bound keeps a base's plans for them, so that a plan's use decides
// only which plan of one set of inputs the bound drops. The classes the terms
// name are kept with them, so that a term names the same class after a
// restart: the classes of a scalar, a lock or a digest that no entry or term
// of the e-graph names. A restart restores each term under the number it was
// saved under, so that the save after it compares each with its row.
//
// What a term holds is fixed when it is indexed but its classes, which a union
// of classes changes (joinReadTermsLocked), and what a base used last, which
// a call that is answered notes under egraphMu held for reading, as an
// entry's last use is. A save reads each term, so it finds both, and a writer
// notes a term it changes (noteSavedReadTermLocked), not a plan's use.
//
// A restore makes each record as a call made it: the plan is made again from
// its steps and must have the digest it was saved under, and a record names no
// entry by a number of the cache that saved it (a step's literal that refers
// to a result is a recipe), so a row that doesn't hold to this, or names a
// target or a class the cache doesn't have, is left out with a log and the
// restore goes on: the record is a cache of what a function read, and one the
// restart loses is made again by the next call.

// noteSavedReadTermLocked notes that a write changed what a save writes of the
// read term numbered id, or that the term came or went. Requires egraphMu for
// writing.
func (c *Cache) noteSavedReadTermLocked(id readTermID) {
	if id == 0 || !c.persistNotes.taking() {
		return
	}
	c.persistNotes.readTerms = append(c.persistNotes.readTerms, id)
}

// persistReadTermRead is what a save read of one read term: present only if
// the cache held it.
type persistReadTermRead struct {
	id      readTermID
	present bool
	target  sharedResultID
	base    digest.Digest
	plan    *ReadPlan
	// lastUsed is when the term's base last used its plan for the term's
	// non-revision inputs, as of the read. A save writes the latest of the
	// uses of the terms that read by one plan of one base.
	lastUsed int64
	// inAt and inN are where the classes the term names are, in the read's
	// ids, resolved to their roots.
	inAt, inN int32
	fp        uint64
	term      *persistReadTermSnapshot
}

// persistReadTermSnapshot is a read term a save writes, with its inputs, and
// whether the database holds it already. rebuild is what its return is saved
// from.
type persistReadTermSnapshot struct {
	row     persistdb.MirrorReadTerm
	rebuild *ReadReturn
	inputs  []persistdb.MirrorReadTermInput
	held    bool
}

// persistReadSlotKey names a plan as a base holds it.
type persistReadSlotKey struct {
	base, plan string
}

func (k persistReadSlotKey) compare(o persistReadSlotKey) int {
	return cmp.Or(cmp.Compare(k.base, o.base), cmp.Compare(k.plan, o.plan))
}

// keptReadSlot is what the database holds of a base's use of a plan: which,
// and the fingerprint of its row.
type keptReadSlot struct {
	key persistReadSlotKey
	fp  uint64
}

// keptReadPlan is what the database holds of a plan: its digest, and whether
// its row is whole, which is to say a plan of that digest can be made of it. A
// row that is not whole is kept so that a save deletes it, or, if a read record
// reads by the plan, writes it again.
type keptReadPlan struct {
	digest string
	valid  bool
}

// holdsReadPlan reports whether the database holds a whole row of the plan.
func (k *persistKept) holdsReadPlan(planDigest string) bool {
	i, found := slices.BinarySearchFunc(k.readPlans, planDigest, func(p keptReadPlan, digest string) int { return cmp.Compare(p.digest, digest) })
	return found && k.readPlans[i].valid
}

// keptReadTermRow is a read term's row, all but its return and its inputs.
type keptReadTermRow struct {
	TargetResultID int64
	BaseSelfDigest string
	PlanDigest     string
	NonRevCount    int64
	HasReturn      bool
	OwnCall        bool
}

// readTermPrint fingerprints a read term's rows: its row and its inputs. The
// term's return is fixed once the term is indexed, so the print takes only
// whether it has one.
func readTermPrint(seed maphash.Seed, row persistdb.MirrorReadTerm, hasReturn bool, inputs rowsPrint) uint64 {
	return maphash.Comparable(seed, [2]uint64{rowPrint(seed, keptReadTermRow{
		TargetResultID: row.TargetResultID,
		BaseSelfDigest: row.BaseSelfDigest,
		PlanDigest:     row.PlanDigest,
		NonRevCount:    row.NonRevCount,
		HasReturn:      hasReturn,
		OwnCall:        row.OwnCall,
	}), inputs.value(seed)})
}

// readSlotPrint fingerprints a base's use of a plan: its last use.
func readSlotPrint(seed maphash.Seed, lastUsedAtUnixNano int64) uint64 {
	return rowPrint(seed, lastUsedAtUnixNano)
}

func (rd *persistRead) addReadTerm(t persistReadTermRead) {
	if rd.rereading {
		rd.again.readTerms = append(rd.again.readTerms, t)
	} else {
		rd.readTerms = append(rd.readTerms, t)
	}
}

// readReadTermLocked reads the read term numbered id, term or nil if the cache
// doesn't hold it. Requires egraphMu for reading.
func (c *Cache) readReadTermLocked(rd *persistRead, id readTermID, term *ReadTerm) {
	rd.units++
	if term == nil {
		rd.addReadTerm(persistReadTermRead{id: id})
		if rd.prints != nil {
			delete(rd.prints.readTerms, id)
		}
		return
	}
	seed := rd.seed
	t := persistReadTermRead{
		id:       id,
		present:  true,
		target:   term.targetID,
		base:     term.baseSelfDigest,
		plan:     term.slot.plan,
		lastUsed: term.slot.lastUsedAtUnixNano.Load(),
	}
	inputs := rd.readInputs[:0]
	var inputsPrint rowsPrint
	t.inAt = int32(len(rd.ids))
	for i, in := range term.inputEqIDs {
		root := c.eqClassRootLocked(in)
		rd.ids = append(rd.ids, root)
		row := persistdb.MirrorReadTermInput{ReadTermID: int64(id), Position: int64(i), InputEqClassID: int64(root)}
		inputsPrint.add(rowPrint(seed, row))
		inputs = append(inputs, row)
	}
	t.inN = int32(len(rd.ids)) - t.inAt
	rd.readInputs = inputs
	row := persistdb.MirrorReadTerm{
		ID:             int64(id),
		TargetResultID: int64(term.targetID),
		BaseSelfDigest: term.baseSelfDigest.String(),
		PlanDigest:     term.slot.plan.Digest.String(),
		NonRevCount:    int64(term.nonRev),
		OwnCall:        term.ownCall,
	}
	t.fp = readTermPrint(seed, row, term.rebuild != nil, inputsPrint)
	if rd.prints != nil {
		rd.prints.readTerms[id] = t.fp
	}
	if prev, held := keptAt(rd.kept.readTerms, &rd.cursor.readTerms, rd.rereading, uint64(id), keptUnitID); !held || prev.fp != t.fp {
		t.term = &persistReadTermSnapshot{row: row, rebuild: term.rebuild, inputs: slices.Clone(inputs), held: held}
	}
	rd.addReadTerm(t)
}

// assembleReads works out what a save writes of the read index, holding no
// lock: the terms whose target the save keeps (targetKept), the classes they
// name, which it adds to named, and the plans and bases' uses of them those
// terms need; what of each the database doesn't hold as it is, and what the
// database holds that the save no longer keeps. A plan or a return that
// can't be encoded leaves out the terms that need it, with a log: the save
// goes on without them.
func (rd *persistRead) assembleReads(snapshot *persistStateSnapshot, targetKept func(sharedResultID) bool, named map[eqClassID]struct{}) {
	// uses are the bases' uses of the plans the kept terms read by, each as
	// recently as any of its terms read it.
	uses := make(map[persistReadSlotKey]int64)
	planRows := make(map[string]*persistdb.MirrorReadPlan)
	keptTerms := persistKeptCursor[keptUnit]{list: rd.kept.readTerms, id: func(u keptUnit) uint64 { return u.id }}
	for i := range rd.readTerms {
		t := &rd.readTerms[i]
		if !t.present || !targetKept(t.target) {
			continue
		}
		planDigest := t.plan.Digest.String()
		if !rd.kept.holdsReadPlan(planDigest) {
			planRow, encoded := planRows[planDigest]
			if !encoded {
				if raw, err := encodeReadPlan(t.plan); err != nil {
					slog.Warn("dagql persistence: a read plan is not saved, nor the read records that read by it", "plan", planDigest, "err", err)
				} else {
					planRow = &persistdb.MirrorReadPlan{Digest: planDigest, PlanJSON: raw}
				}
				planRows[planDigest] = planRow
			}
			if planRow == nil {
				continue
			}
		}
		if t.term != nil && t.term.rebuild != nil {
			raw, err := encodeReadReturn(t.term.rebuild)
			if err != nil {
				slog.Warn("dagql persistence: a read record is not saved: its return can't be encoded", "term", t.id, "err", err)
				continue
			}
			t.term.row.ReturnJSON = raw
		}
		keptTerms.at(uint64(t.id))
		snapshot.next.readTerms = append(snapshot.next.readTerms, keptUnit{id: uint64(t.id), fp: t.fp})
		if t.term != nil {
			snapshot.readTerms = append(snapshot.readTerms, *t.term)
		}
		for _, id := range rd.ids[t.inAt : t.inAt+t.inN] {
			if id != 0 {
				named[id] = struct{}{}
			}
		}
		key := persistReadSlotKey{base: t.base.String(), plan: planDigest}
		uses[key] = max(uses[key], t.lastUsed)
	}
	snapshot.goneReadTerms = keptTerms.finish()

	keys := make([]persistReadSlotKey, 0, len(uses))
	for key := range uses {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, persistReadSlotKey.compare)
	snapshot.next.readSlots = make([]keptReadSlot, 0, len(keys))
	at := 0
	for _, key := range keys {
		for at < len(rd.kept.readSlots) && rd.kept.readSlots[at].key.compare(key) < 0 {
			snapshot.goneReadSlots = append(snapshot.goneReadSlots, rd.kept.readSlots[at].key)
			at++
		}
		fp := readSlotPrint(rd.seed, uses[key])
		if at < len(rd.kept.readSlots) && rd.kept.readSlots[at].key == key {
			if rd.kept.readSlots[at].fp == fp {
				snapshot.next.readSlots = append(snapshot.next.readSlots, keptReadSlot{key: key, fp: fp})
				at++
				continue
			}
			at++
		}
		snapshot.next.readSlots = append(snapshot.next.readSlots, keptReadSlot{key: key, fp: fp})
		snapshot.readSlots = append(snapshot.readSlots, persistdb.MirrorReadPlanSlot{
			BaseSelfDigest:     key.base,
			PlanDigest:         key.plan,
			LastUsedAtUnixNano: uses[key],
		})
	}
	for ; at < len(rd.kept.readSlots); at++ {
		snapshot.goneReadSlots = append(snapshot.goneReadSlots, rd.kept.readSlots[at].key)
	}

	// The plans the kept slots read by. The database holds a plan once it has
	// a whole row of it, whatever it was last saved for.
	//
	// The Cloud keeps no read terms, so none of its plans is a slot's: they are
	// those its records read by (keptPlans), which are written as the engine's
	// are, and no cache has both.
	planDigests := make([]string, len(keys), len(keys)+len(rd.keptPlans))
	for i, key := range keys {
		planDigests[i] = key.plan
	}
	keptPlans := make(map[string]*internedReadPlan, len(rd.keptPlans))
	for _, plan := range rd.keptPlans {
		keptPlans[plan.digest.String()] = plan
		planDigests = append(planDigests, plan.digest.String())
	}
	slices.Sort(planDigests)
	planDigests = slices.Compact(planDigests)
	snapshot.next.readPlans = make([]keptReadPlan, 0, len(planDigests))
	kept := planDigests[:0]
	for _, planDigest := range planDigests {
		if !rd.kept.holdsReadPlan(planDigest) {
			row := planRows[planDigest]
			if row == nil {
				// A plan the Cloud keeps is held compressed.
				raw, err := decompressKeptRead(keptPlans[planDigest].steps)
				if err != nil {
					slog.Warn("dagql persistence: a read plan of the Cloud is not saved, nor the read records that read by it", "plan", planDigest, "err", err)
					continue
				}
				row = &persistdb.MirrorReadPlan{Digest: planDigest, PlanJSON: raw}
			}
			snapshot.readPlans = append(snapshot.readPlans, *row)
		}
		snapshot.next.readPlans = append(snapshot.next.readPlans, keptReadPlan{digest: planDigest, valid: true})
		kept = append(kept, planDigest)
	}
	for _, plan := range rd.kept.readPlans {
		if _, held := slices.BinarySearch(kept, plan.digest); !held {
			snapshot.goneReadPlans = append(snapshot.goneReadPlans, plan.digest)
		}
	}
}

// encodeReadPlan is the form a plan is saved in: the JSON of its steps. A plan
// of no steps, which a function that read nothing of the commit has, is the
// empty list and never null, so that a plan always is a list.
func encodeReadPlan(plan *ReadPlan) ([]byte, error) {
	if len(plan.Steps) == 0 {
		return []byte("[]"), nil
	}
	return json.Marshal(plan.Steps)
}

// encodeReadReturn is the form a term's return is saved in.
func encodeReadReturn(ret *ReadReturn) ([]byte, error) {
	return json.Marshal(ret)
}

// errReadNamesResult is the error of a saved read record that names a result
// by its number in the cache that saved it, which no other cache's number
// stands for.
var errReadNamesResult = errors.New("it names a result by its number")

// readStepRefJSON is the form a ReadStepRef is saved in, in a plan and in a
// return: a literal that refers to a result is saved without the reference,
// and its recipe is saved beside it, as a call ID.
//
// A frame of a recipe refers to the frames it was made from, and a frame that
// is reached in more than one way (a call that is the receiver of another and
// is also taken as its argument) is one frame, shared. The JSON of the frames
// writes what each reference points to where it is, so it writes that frame
// once for each way it is reached: each call that reaches an earlier one in
// two ways doubles what is written, and a recipe of forty calls can be
// millions of frames. A call ID is saved as a DAG keyed by the digest of each
// call (call.ID.Encode), so a call is written once, and it is made into
// frames that share one another again (resultCallRefFromIDInput), as the
// recipe was made when the plan took it (standaloneReadRef).
type readStepRefJSON struct {
	Kind  ReadStepRefKind    `json:"kind"`
	Index uint16             `json:"index,omitempty"`
	Lit   *ResultCallLiteral `json:"lit,omitempty"`
	// Recipes are the recipes of the results Lit refers to, in the order Lit
	// is walked: a literal that refers to a result, then the items of a list
	// literal, then the fields of an object literal. Lit has no reference of
	// its own.
	Recipes []*call.ID `json:"recipes,omitempty"`
}

// MarshalJSON saves a step's reference as readStepRefJSON. A literal that
// refers to a result by its number, or whose recipe holds one, can't be saved:
// a number stands for the result in the cache that gave it, and for another
// result in any other.
func (ref ReadStepRef) MarshalJSON() ([]byte, error) {
	out := readStepRefJSON{Kind: ref.Kind, Index: ref.Index}
	if ref.Lit != nil {
		lit, err := detachReadLiteral(ref.Lit, &out.Recipes, newRecipeIDMemo())
		if err != nil {
			return nil, err
		}
		out.Lit = lit
	}
	return json.Marshal(out)
}

// detachReadLiteral is a copy of lit without the references of the literals
// that refer to a result, whose recipes it adds to recipes.
func detachReadLiteral(lit *ResultCallLiteral, recipes *[]*call.ID, memo *recipeIDMemo) (*ResultCallLiteral, error) {
	if lit == nil {
		return nil, nil
	}
	out := *lit
	if lit.Kind == ResultCallLiteralKindResultRef {
		ref := lit.ResultRef
		if err := ref.Validate(); err != nil {
			return nil, err
		}
		if ref.Call == nil {
			return nil, errReadNamesResult
		}
		id, err := ref.Call.recipeIDWithVisiting(context.Background(), nil, map[sharedResultID]struct{}{}, memo)
		if err != nil {
			return nil, fmt.Errorf("its recipe: %w", err)
		}
		*recipes = append(*recipes, id)
		out.ResultRef = nil
	}
	if lit.ListItems != nil {
		out.ListItems = make([]*ResultCallLiteral, len(lit.ListItems))
		for i, item := range lit.ListItems {
			var err error
			if out.ListItems[i], err = detachReadLiteral(item, recipes, memo); err != nil {
				return nil, err
			}
		}
	}
	if lit.ObjectFields != nil {
		out.ObjectFields = make([]*ResultCallArg, len(lit.ObjectFields))
		for i, field := range lit.ObjectFields {
			if field == nil {
				continue
			}
			value, err := detachReadLiteral(field.Value, recipes, memo)
			if err != nil {
				return nil, err
			}
			copied := *field
			copied.Value = value
			out.ObjectFields[i] = &copied
		}
	}
	return &out, nil
}

// UnmarshalJSON makes a step's reference of what MarshalJSON saved. The
// recipes of a literal are made into frames of one recipeCallMemo, so that the
// frames of a recipe that is reached in more than one way are shared, as they
// were when it was saved. Each recipe has at most maxReadRecipeCalls calls that
// no recipe before it has, since each was taken within that limit by itself
// (standaloneReadRef). A literal that refers to a result by its reference, or
// by the number of one, was not saved by MarshalJSON and is refused
// (errReadNamesResult).
func (ref *ReadStepRef) UnmarshalJSON(data []byte) error {
	var in readStepRefJSON
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	out := ReadStepRef{Kind: in.Kind, Index: in.Index, Lit: in.Lit}
	attach := readRecipesAttach{recipes: in.Recipes, memo: recipeCallMemo{}}
	if err := attach.literal(in.Lit); err != nil {
		return err
	}
	if attach.used != len(in.Recipes) {
		return fmt.Errorf("it has %d recipes for %d literals that refer to a result", len(in.Recipes), attach.used)
	}
	*ref = out
	return nil
}

// readRecipesAttach gives the literals of a decoded reference the results they
// refer to, from the recipes saved beside them.
type readRecipesAttach struct {
	recipes []*call.ID
	used    int
	memo    recipeCallMemo
}

func (a *readRecipesAttach) literal(lit *ResultCallLiteral) error {
	if lit == nil {
		return nil
	}
	if lit.Kind == ResultCallLiteralKindResultRef {
		switch {
		case lit.ResultRef != nil && lit.ResultRef.ResultID != 0:
			return errReadNamesResult
		case lit.ResultRef != nil:
			return errors.New("a literal that refers to a result is saved with its recipe beside it")
		case a.used >= len(a.recipes):
			return errors.New("it has fewer recipes than literals that refer to a result")
		}
		id := a.recipes[a.used]
		a.used++
		switch {
		case id == nil:
			return errors.New("a recipe is empty")
		case id.IsHandle():
			return errReadNamesResult
		}
		before := len(a.memo)
		ref, err := resultCallRefFromIDInput(context.Background(), id, a.memo)
		if err != nil {
			return fmt.Errorf("its recipe: %w", err)
		}
		if ref == nil {
			return errors.New("a recipe is empty")
		}
		if added := len(a.memo) - before; added > maxReadRecipeCalls {
			return fmt.Errorf("its recipe has %d calls, more than %d", added, maxReadRecipeCalls)
		}
		lit.ResultRef = ref
	}
	for _, item := range lit.ListItems {
		if err := a.literal(item); err != nil {
			return err
		}
	}
	for _, field := range lit.ObjectFields {
		if field != nil {
			if err := a.literal(field.Value); err != nil {
				return err
			}
		}
	}
	return nil
}

// decodeReadPlan makes the plan a row holds: the steps made again as a plan,
// which must have the digest the row is saved under, and refer to no result
// by its number.
func (c *Cache) decodeReadPlan(row persistdb.MirrorReadPlan) (*ReadPlan, error) {
	return c.decodeReadPlanJSON(row.Digest, row.PlanJSON)
}

// decodeReadPlanJSON makes the plan of steps in the form a plan is saved in
// (encodeReadPlan), which must have the digest planDigest. A plan a bundle
// carries is made the same way.
func (c *Cache) decodeReadPlanJSON(planDigest string, raw []byte) (*ReadPlan, error) {
	var steps []ReadStep
	if err := json.Unmarshal(raw, &steps); err != nil {
		return nil, fmt.Errorf("its steps can't be read: %w", err)
	}
	plan, err := NewReadPlan(steps, c.readRefDigest)
	if err != nil {
		return nil, err
	}
	if plan.Digest.String() != planDigest {
		return nil, fmt.Errorf("its steps have digest %s", plan.Digest)
	}
	return plan, nil
}

// decodeReadPlans makes the plans of the rows that decode. A row that doesn't
// is left out with a log, and the read records that read by it with it
// (restoreReadIndexLocked).
func (c *Cache) decodeReadPlans(rows []persistdb.MirrorReadPlan) map[string]*ReadPlan {
	plans := make(map[string]*ReadPlan, len(rows))
	for _, row := range rows {
		plan, err := c.decodeReadPlan(row)
		if err != nil {
			slog.Warn("dagql persistence: a saved read plan is left out", "plan", row.Digest, "err", err)
			continue
		}
		plans[row.Digest] = plan
	}
	return plans
}

// decodeReadReturn makes the return a row holds: how a call at another commit
// is given the target, which names only places of the plan it is a return of.
func decodeReadReturn(raw []byte, plan *ReadPlan) (*ReadReturn, error) {
	var ret ReadReturn
	if err := json.Unmarshal(raw, &ret); err != nil {
		return nil, fmt.Errorf("its return can't be read: %w", err)
	}
	if !ret.Rebind {
		return nil, errors.New("its return is saved though the call is given the target itself")
	}
	for _, ref := range ret.Refs {
		switch ref.Kind {
		case ReadRefLiteral:
			if ref.Lit == nil {
				return nil, errors.New("its return names a literal that has no value")
			}
		case ReadRefStep:
			if int(ref.Index) >= len(plan.Steps) {
				return nil, fmt.Errorf("its return names step %d of a plan of %d", ref.Index, len(plan.Steps))
			}
		case ReadRefSlot, ReadRefInput, ReadRefRoot:
		default:
			return nil, fmt.Errorf("its return names a place of kind %d", ref.Kind)
		}
	}
	return &ret, nil
}

// restoreReadIndexLocked indexes the read terms of the rows the database held,
// each under the number it was saved under. A row that doesn't hold to what a
// record is, or names a plan, a target or a class the cache doesn't have, is
// left out with a log, and the restore goes on. It returns how many it
// indexed and how many it left out. Requires egraphMu for writing, with the
// entries and the classes restored.
func (c *Cache) restoreReadIndexLocked(plans map[string]*ReadPlan, slotRows []persistdb.MirrorReadPlanSlot, termRows []persistdb.MirrorReadTerm, inputRows []persistdb.MirrorReadTermInput) (restored, dropped int) {
	lastUsed := make(map[persistReadSlotKey]int64, len(slotRows))
	for _, row := range slotRows {
		lastUsed[persistReadSlotKey{base: row.BaseSelfDigest, plan: row.PlanDigest}] = row.LastUsedAtUnixNano
	}
	inputs := make(map[int64][]persistdb.MirrorReadTermInput, len(termRows))
	for _, row := range inputRows {
		inputs[row.ReadTermID] = append(inputs[row.ReadTermID], row)
	}
	slices.SortFunc(termRows, func(a, b persistdb.MirrorReadTerm) int { return cmp.Compare(a.ID, b.ID) })
	var highest int64
	for _, row := range termRows {
		highest = max(highest, row.ID)
		err := c.restoreReadTermLocked(row, inputs[row.ID], plans, lastUsed)
		if err != nil {
			if dropped < 8 {
				slog.Warn("dagql persistence: a saved read record is left out", "term", row.ID, "target", row.TargetResultID, "err", err)
			}
			dropped++
			continue
		}
		restored++
	}
	if dropped > 8 {
		slog.Warn("dagql persistence: more saved read records are left out", "count", dropped-8)
	}
	// No number a row held is taken again before the save has dealt with it.
	if r := &c.reads; readTermID(highest) > r.nextTermID {
		r.nextTermID = readTermID(highest)
	}
	return restored, dropped
}

func (c *Cache) restoreReadTermLocked(row persistdb.MirrorReadTerm, inputRows []persistdb.MirrorReadTermInput, plans map[string]*ReadPlan, lastUsed map[persistReadSlotKey]int64) error {
	if row.ID <= 0 {
		return errors.New("it has no number")
	}
	plan := plans[row.PlanDigest]
	if plan == nil {
		return fmt.Errorf("it reads by plan %s, which the cache doesn't have", row.PlanDigest)
	}
	target := c.resultsByID[sharedResultID(row.TargetResultID)]
	if target == nil {
		return errors.New("its target is not in the cache")
	}
	if row.BaseSelfDigest == "" {
		return errors.New("it has no base")
	}
	slices.SortFunc(inputRows, func(a, b persistdb.MirrorReadTermInput) int { return cmp.Compare(a.Position, b.Position) })
	nonRev := int(row.NonRevCount)
	if row.NonRevCount < 0 || nonRev > len(inputRows) || len(inputRows)-nonRev != plan.frontier {
		return fmt.Errorf("it has %d classes, %d of them its inputs, for a plan of %d answers", len(inputRows), row.NonRevCount, plan.frontier)
	}
	classes := make([]eqClassID, len(inputRows))
	for i, in := range inputRows {
		if in.Position != int64(i) {
			return fmt.Errorf("it has no class at place %d", i)
		}
		classes[i] = c.findEqClassLocked(eqClassID(in.InputEqClassID))
		if classes[i] == 0 {
			return fmt.Errorf("it names class %d, which the cache doesn't have", in.InputEqClassID)
		}
	}
	rec := ReadRecord{
		BaseSelfDigest:   digest.Digest(row.BaseSelfDigest),
		Plan:             plan,
		NonRevInputEqIDs: classes[:nonRev],
		AnswerEqIDs:      classes[nonRev:],
		OwnCall:          row.OwnCall,
	}
	if len(row.ReturnJSON) > 0 {
		ret, err := decodeReadReturn(row.ReturnJSON, plan)
		if err != nil {
			return err
		}
		rec.Return = *ret
	}
	term, _, err := c.indexReadTermLocked(rec, target, lastUsed[persistReadSlotKey{base: row.BaseSelfDigest, plan: row.PlanDigest}], readTermID(row.ID))
	if err != nil {
		return err
	}
	if term == nil {
		return errors.New("its base keeps the plans it used last for its inputs")
	}
	if term.id != readTermID(row.ID) {
		return errors.New("it repeats a record")
	}
	return nil
}

// keptReadsFromImportedRows is what the database holds of the read index, as
// the rows were read: the fingerprints of each term's and base's use's rows,
// and each plan's row with whether it is whole (plans are those that decoded),
// whatever the restore made of them, so that the next save writes what the
// restore left out again, or deletes it.
func keptReadsFromImportedRows(seed maphash.Seed, kept *persistKept, planRows []persistdb.MirrorReadPlan, plans map[string]*ReadPlan, slotRows []persistdb.MirrorReadPlanSlot, termRows []persistdb.MirrorReadTerm, inputRows []persistdb.MirrorReadTermInput) {
	kept.readTerms = make([]keptUnit, len(termRows))
	inputs := make([]rowsPrint, len(termRows))
	for i, row := range termRows {
		kept.readTerms[i].id = uint64(row.ID)
	}
	slices.SortFunc(kept.readTerms, func(a, b keptUnit) int { return cmp.Compare(a.id, b.id) })
	termAt := func(id int64) int {
		i, found := slices.BinarySearchFunc(kept.readTerms, uint64(id), func(u keptUnit, id uint64) int { return cmp.Compare(u.id, id) })
		if !found {
			return -1
		}
		return i
	}
	for _, row := range inputRows {
		if i := termAt(row.ReadTermID); i >= 0 {
			inputs[i].add(rowPrint(seed, row))
		}
	}
	for _, row := range termRows {
		i := termAt(row.ID)
		kept.readTerms[i].fp = readTermPrint(seed, row, len(row.ReturnJSON) > 0, inputs[i])
	}

	kept.readPlans = make([]keptReadPlan, len(planRows))
	for i, row := range planRows {
		kept.readPlans[i] = keptReadPlan{digest: row.Digest, valid: plans[row.Digest] != nil}
	}
	slices.SortFunc(kept.readPlans, func(a, b keptReadPlan) int { return cmp.Compare(a.digest, b.digest) })

	kept.readSlots = make([]keptReadSlot, len(slotRows))
	for i, row := range slotRows {
		kept.readSlots[i] = keptReadSlot{
			key: persistReadSlotKey{base: row.BaseSelfDigest, plan: row.PlanDigest},
			fp:  readSlotPrint(seed, row.LastUsedAtUnixNano),
		}
	}
	slices.SortFunc(kept.readSlots, func(a, b keptReadSlot) int { return a.key.compare(b.key) })
}
