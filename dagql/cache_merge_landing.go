package dagql

import (
	"cmp"
	"context"
	"slices"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/util/hashutil"
)

// A merge lands each record on the entry that holds the value the record is,
// as a cache that had computed it would have:
//
//   - a step that follows from its inputs on the entry holding its K, which
//     is the record's call over the Vs of the entries its dependencies land
//     on;
//   - a step that can differ and has run on the entry holding the V of its
//     run, or a new entry where there is none, which is current for K only
//     where K has none. The unrun entries it answers then take its run
//     (adoptRunsLocked);
//   - a step that can differ and hasn't run on the current entry of K, as a
//     local publication does, or else a new unrun entry.
//
// A record is installed on an entry that has a V only where the record has
// that V: any other gets a new entry, and the old one keeps its V for what
// stands on it. A record never lands on an entry closed for a mixed run. A
// held row is the entry it names (HeldRow), and the rows above it take the V
// that entry holds.

// mergeNaming is what a merge's record is, beside its recipe.
type mergeNaming struct {
	// canDiffer is whether the record's step can differ, and run the run it
	// names, if it names one.
	canDiffer bool
	run       *RunName
}

func (n mergeNaming) unrun() bool { return n.canDiffer && n.run == nil }

// mergeIdentity is what the records of a merge that land on one entry share:
// for a step that can differ and has run, the V of its run; else its K. A held
// row names its own entry, and shares it with no record.
type mergeIdentity struct {
	canDiffer, ran bool
	name           digest.Digest
}

// mergeGroup is the records of a merge that are of one value (mergeIdentity):
// best decides where all of them land, and members are all of them where there
// are two or more.
type mergeGroup struct {
	best    *mergeRow
	members []*mergeRow
}

// mergeLanding names the rows of one decision of a merge, by ordinal.
type mergeLanding struct {
	c      *Cache
	commit *valueMergeCommit
	// v is the V of each row named so far that isn't its recipe digest.
	v []digest.Digest
	// recipes are the recipe digests of the frames of the entries the rows
	// land on, as far as they are read (recipeOf).
	recipes []digest.Digest
}

func (l *mergeLanding) value(id uint64) digest.Digest {
	if v := l.v[id]; v != "" {
		return v
	}
	if v := l.keptHeldValue(id); v != "" {
		return v
	}
	return l.commit.prep.recipe(id)
}

// keptHeldValue is the V of the entry of the held row id that merge only keeps
// (valueMergeCommit.heldAt), where it isn't the row's recipe, and "" for any
// other row. It is read from the entry, so that such a row has nothing in v.
func (l *mergeLanding) keptHeldValue(id uint64) digest.Digest {
	res := l.commit.keptHeldEntry(id)
	if res == nil {
		return ""
	}
	if v := res.storedValue(); v != l.commit.prep.recipe(id) {
		return v
	}
	return ""
}

func (l *mergeLanding) setValue(id uint64, v digest.Digest) {
	if v == l.commit.prep.recipe(id) {
		v = ""
	}
	l.v[id] = v
}

// apart reports whether row's K can be another digest than its recipe: a row
// it refers to holds another V than its recipe, or a module it names has its
// code named by a content digest.
func (l *mergeLanding) apart(row *mergeRow) bool {
	if row.plan.codeApart {
		return true
	}
	return slices.ContainsFunc(row.plan.over, func(dep uint64) bool {
		return l.v[dep] != "" || l.keptHeldValue(dep) != ""
	})
}

// ordinal is the row a private reference names (privateMergeCache).
func (l *mergeLanding) ordinal(ref *ResultCallRef) uint64 {
	return ref.ResultID - l.commit.prep.firstID + 1
}

// refDigests are keyDerivation.ofRef and codeOfRef over the names the rows
// have, for what row's frame refers to.
func (l *mergeLanding) refDigests(row *mergeRow) (of, code func(*ResultCallRef) (digest.Digest, error)) {
	of = func(ref *ResultCallRef) (digest.Digest, error) {
		if err := ref.Validate(); err != nil {
			return "", err
		}
		if ref.Call != nil {
			return ref.Call.digestWithInputsAndModule(of, code)
		}
		return l.value(l.ordinal(ref)), nil
	}
	code = func(ref *ResultCallRef) (digest.Digest, error) {
		if ref.Call != nil {
			if content := ref.Call.ContentDigest(); content != "" {
				return content, nil
			}
		} else if content, ok := row.plan.codes[l.ordinal(ref)]; ok {
			return content, nil
		}
		return of(ref)
	}
	return of, code
}

// key is row's K over the names the rows have.
func (l *mergeLanding) key(row *mergeRow) (digest.Digest, error) {
	if !l.apart(row) {
		return row.plan.recipe, nil
	}
	of, code := l.refDigests(row)
	return row.plan.frame.digestWithInputsAndModule(of, code)
}

// inputs are row's term inputs over the names the rows have.
func (l *mergeLanding) inputs(row *mergeRow) ([]digest.Digest, error) {
	if !l.apart(row) {
		return row.plan.inputs, nil
	}
	of, code := l.refDigests(row)
	inputs := make([]digest.Digest, len(row.plan.inputRefs))
	for i, ref := range row.plan.inputRefs {
		resolve := of
		if ref.Code {
			resolve = code
		}
		dig, err := ref.digestBy(resolve)
		if err != nil {
			return nil, err
		}
		inputs[i] = dig
	}
	return inputs, nil
}

// recipeOf is the recipe digest the frame of the entry row id lands on
// derives. A record installs its frame over the entries the rows below it
// land on, and one of them can hold another frame than the sender's, of the
// same value. Requires egraphMu.
func (l *mergeLanding) recipeOf(id uint64) (digest.Digest, error) {
	if recipe := l.recipes[id]; recipe != "" {
		return recipe, nil
	}
	row := l.commit.byOrdinal[id]
	if row == nil {
		return l.commit.prep.recipe(id), nil
	}
	recipe := row.plan.recipe
	lands := row
	for lands.lands != nil {
		lands = lands.lands
	}
	switch {
	case l.commit.prep.held[id]:
		// Its entry's frame derives it (resolveHeldRows).
	case lands != row && lands.action.installs():
		var err error
		if recipe, err = l.recipeOf(lands.ordinal); err != nil {
			return "", err
		}
	case row.action.installs():
		moved := false
		for _, dep := range row.plan.over {
			below, err := l.recipeOf(dep)
			if err != nil {
				return "", err
			}
			moved = moved || below != l.commit.prep.recipe(dep)
		}
		if moved {
			var ofRef func(*ResultCallRef) (digest.Digest, error)
			ofRef = func(ref *ResultCallRef) (digest.Digest, error) {
				if err := ref.Validate(); err != nil {
					return "", err
				}
				if ref.Call != nil {
					return ref.Call.DigestWithInputs(ofRef)
				}
				return l.recipeOf(l.ordinal(ref))
			}
			var err error
			if recipe, err = row.plan.frame.DigestWithInputs(ofRef); err != nil {
				return "", err
			}
		}
	case l.c.currentEntryForRecipeLocked(recipe) != row.res:
		// Kept on an entry found by its value.
		if frame := row.res.loadResultCall(); frame != nil {
			if held, derived, err := frame.derivedRecipeDigest(); derived && err == nil {
				recipe = held
			}
		}
	}
	l.recipes[id] = recipe
	return recipe, nil
}

func (l *mergeLanding) naming(row *mergeRow) mergeNaming {
	if l.commit.prep.held[row.ordinal] {
		return mergeNaming{}
	}
	n := mergeNaming{canDiffer: row.plan.frame.canDiffer()}
	if n.canDiffer {
		n.run = row.value.Run
	}
	return n
}

// identity names row over the names of the rows below it, and names row for
// the rows above it. A step that hasn't run gets a name that stands for it
// until the entry it lands on is decided.
func (l *mergeLanding) identity(row *mergeRow) (mergeIdentity, error) {
	if l.commit.prep.held[row.ordinal] {
		if cur := l.c.preparedHeldEntryLocked(l.commit.prep, row.ordinal); cur != nil {
			l.setValue(row.ordinal, cur.storedValue())
		}
		return mergeIdentity{}, nil
	}
	key, err := l.key(row)
	if err != nil {
		return mergeIdentity{}, err
	}
	n := l.naming(row)
	id := mergeIdentity{canDiffer: n.canDiffer, ran: n.run != nil, name: key}
	switch {
	case n.run != nil:
		id.name = row.plan.runValue
		l.setValue(row.ordinal, id.name)
	case n.canDiffer:
		l.setValue(row.ordinal, hashutil.HashStrings("unrun", key.String()))
	default:
		l.setValue(row.ordinal, key)
	}
	return id, nil
}

// currentOfValue reports whether cur, the current entry of the call key v,
// holds the value v. An entry that stores no V has its recipe digest as its V.
func currentOfValue(cur *sharedResult, v digest.Digest) bool {
	stored := cur.storedValue()
	return (stored == "" || stored == v) && !mixedBeyond(cur, nil)
}

// entryOfValueLocked returns the entry of the value v that a record of it or a
// held row lands on: one that is unexpired at nowUnix, then an expired one; of
// those alike, one whose run is complete, then the lowest numbered. An expired
// entry stays while something holds it, and would otherwise stand before the one
// that a lookup finds. Requires egraphMu.
func (c *Cache) entryOfValueLocked(v digest.Digest, nowUnix int64) *sharedResult {
	// rank is lower for the entry to prefer.
	rank := func(res *sharedResult) (rank int) {
		if c.resultExpiredAtLocked(res, nowUnix) {
			rank = 2
		}
		if res.runState != entryRan {
			rank++
		}
		return rank
	}
	var best *sharedResult
	for id := range c.entriesOfClassLocked(c.graph.Find(v)) {
		res := c.resultsByID[id]
		if res == nil || namedValueDigest(res) != v || mixedBeyond(res, nil) {
			continue
		}
		if best == nil || cmp.Or(cmp.Compare(rank(res), rank(best)), cmp.Compare(res.id, best.id)) < 0 {
			best = res
		}
	}
	return best
}

// mergeTargetLocked returns the entry row's record lands on, or nil for a new
// one. Requires egraphMu.
func (c *Cache) mergeTargetLocked(n mergeNaming, row *mergeRow, now int64) *sharedResult {
	cur := c.currentEntryForRecipeLocked(row.key)
	switch {
	case !n.canDiffer:
		if cur != nil && currentOfValue(cur, row.key) {
			return cur
		}
		return c.entryOfValueLocked(row.key, now)
	case n.run != nil:
		if held := c.entryOfValueLocked(row.plan.runValue, now); held != nil {
			return held
		}
		// The call's current entry gives way to an unexpired record where it
		// holds an expired value, as it does to a publication.
		if cur != nil && !row.expired && c.resultExpiredAtLocked(cur, now) {
			return cur
		}
	case cur != nil && !mixedBeyond(cur, nil):
		return cur
	}
	return nil
}

// landMergeRowsLocked decides each of commit's rows, in dependency order: the
// entry it lands on, what it does there, and the names it takes. It changes
// nothing. Requires egraphMu.
func (c *Cache) landMergeRowsLocked(commit *valueMergeCommit) error {
	// Ordinals are 1 to the count of the bundle's rows (checkValueBundle).
	ordinals := len(commit.prep.bundle.Rows) + 1
	names := &mergeLanding{c: c, commit: commit, v: make([]digest.Digest, ordinals), recipes: make([]digest.Digest, ordinals)}
	if err := names.groupRecords(); err != nil {
		return err
	}

	claimed := map[*sharedResult]*mergeRow{}
	var decide func(*mergeRow) error
	decide = func(row *mergeRow) error {
		// A held row is in no group: it is decided alone.
		if row.group != nil {
			row = row.group.best
		}
		if row.decided {
			return nil
		}
		row.decided = true
		for _, dep := range row.value.Deps {
			if below := commit.byOrdinal[uint64(dep)]; below != nil {
				if err := decide(below); err != nil {
					return err
				}
			}
		}
		if err := c.decideMergeGroupLocked(names, row, claimed); err != nil {
			return err
		}
		// A row above any of the group's records is keyed over the V their
		// entry holds.
		if row.group == nil || row.group.members == nil {
			names.setValue(row.ordinal, row.v)
			return nil
		}
		for _, member := range row.group.members {
			names.setValue(member.ordinal, row.v)
		}
		return nil
	}
	for _, row := range commit.rows {
		if err := decide(row); err != nil {
			return err
		}
	}

	for _, row := range commit.rows {
		if row.group == nil || row.group.best == row {
			continue
		}
		b := row.group.best
		// Its parts are admitted against the value the entry holds after
		// the merge: the best record's, or the one the entry keeps.
		row.action, row.target, row.res, row.lands = mergeKeep, b.res, b.res, b
		row.keptExpired = b.keptExpired || b.action.installs() && b.expired
		row.v, row.canDiffer = b.v, b.canDiffer
	}
	// A record kept beside the best one is taught as its own call, over the
	// same names as any other.
	for _, row := range commit.rows {
		if row.group == nil || row.group.best == row {
			continue
		}
		var err error
		if row.key, err = names.key(row); err != nil {
			return err
		}
		if row.inputs, err = names.inputs(row); err != nil {
			return err
		}
	}
	for _, row := range commit.rows {
		if !row.action.installs() {
			continue
		}
		var err error
		if row.recipe, err = names.recipeOf(row.ordinal); err != nil {
			return err
		}
	}
	return nil
}

// groupRecords reads each row's identity and puts the records that are of one
// value in one group (mergeRow.group). They are decided once, by their best:
// the first unexpired one in dependency order, or the first if all have
// expired. The others land on the same entry.
func (l *mergeLanding) groupRecords() error {
	commit := l.commit
	records := 0
	for _, row := range commit.rows {
		if !commit.prep.held[row.ordinal] {
			records++
		}
	}
	// groups has room for every record, so that a pointer into it stays good.
	groups := make([]mergeGroup, 0, records)
	byIdentity := make(map[mergeIdentity]*mergeGroup, records)
	for _, row := range commit.rows {
		id, err := l.identity(row)
		if err != nil {
			return err
		}
		if commit.prep.held[row.ordinal] {
			continue
		}
		group := byIdentity[id]
		if group == nil {
			groups = append(groups, mergeGroup{best: row})
			group = &groups[len(groups)-1]
			byIdentity[id] = group
		} else {
			if group.members == nil {
				group.members = []*mergeRow{group.best}
			}
			group.members = append(group.members, row)
			if group.best.expired && !row.expired {
				group.best = row
			}
		}
		row.group = group
	}
	return nil
}

// decideMergeGroupLocked decides the best record of its value, and names it
// for the rows above. claimed holds the entries other records of the merge
// install on. Requires egraphMu.
func (c *Cache) decideMergeGroupLocked(names *mergeLanding, row *mergeRow, claimed map[*sharedResult]*mergeRow) error {
	commit := names.commit
	prep, now := commit.prep, commit.now
	fresh := sharedResultID(prep.firstID + row.ordinal - 1)
	if prep.held[row.ordinal] {
		c.decideMergeRowLocked(row, c.preparedHeldEntryLocked(prep, row.ordinal), false, now, fresh)
		row.key, row.v = row.plan.recipe, names.value(row.ordinal)
		return nil
	}
	var err error
	if row.key, err = names.key(row); err != nil {
		return err
	}
	if row.inputs, err = names.inputs(row); err != nil {
		return err
	}
	n := names.naming(row)
	row.canDiffer = n.canDiffer

	cur := c.mergeTargetLocked(n, row, now)
	if other := claimed[cur]; cur != nil && other != nil {
		if n.unrun() {
			// It is answered with what the current entry of its call takes.
			row.action, row.target, row.res, row.v, row.lands = mergeKeep, other.res, other.res, other.v, other
			names.setValue(row.ordinal, row.v)
			return nil
		}
		cur = nil
	}
	// The record's V: none for a step that hasn't run.
	v := row.key
	if n.canDiffer {
		v = row.plan.runValue
	}
	var other bool
	if cur != nil {
		held := namedValueDigest(cur)
		other = held != "" && held != v
	}
	c.decideMergeRowLocked(row, cur, other, now, fresh)

	switch {
	case row.action == mergeKeep:
		// An entry that stores no V holds the value of its call's key.
		row.v = cmp.Or(row.res.storedValue(), row.key)
	case n.run != nil:
		row.v = row.plan.runValue
	case !n.canDiffer:
		row.v = row.key
	default:
		entry := &sharedResult{id: row.res.id, replacements: row.res.replacements}
		if row.action == mergeReplace {
			entry.replacements++
		}
		row.v = c.ownRunName(entry).Value()
	}
	names.setValue(row.ordinal, row.v)
	if cur != nil && row.action.installs() && row.action != mergeRetire {
		claimed[cur] = row
	}
	return nil
}

// landedParts is what a merge reads of the parts of a record to say what run
// an entry holds, of the parts the record's step makes: whether one is
// pending, whether one carries its bytes, and the keys of those with no
// offer. A record carries no bytes, so a part without an offer
// isn't there to take: the record doesn't say whether it is one the sender
// computed. A part the step only copies, such as a container's read-only
// mount, says nothing of its run: whoever takes the run copies its own.
type landedParts struct {
	pending, bytes bool
	lacking        []string
	// files are those of lacking that are files of the run: the record declares
	// them pending, and they are not metadata.
	files []string
	// ofImage says that the engine image ships the record: its call is passed
	// by for want of the files, and what the image made of them, which it
	// ships with files of its own, isn't (awaitsFilesLocked).
	ofImage bool
}

// landedPartsOf reads the parts of a record from its outputs, the offers it
// carries and the keys of the parts it copies.
func landedPartsOf(outputs []CapturedCodecOutput, offers []PersistedPartOffer, copied map[string]bool) (landedParts, error) {
	offered := make(map[string]bool, len(offers))
	for _, offer := range offers {
		key, err := partAddressKey(offer.Address)
		if err != nil {
			return landedParts{}, err
		}
		offered[key] = true
	}
	var parts landedParts
	for _, output := range outputs {
		if output.State != "pending" && output.State != "completed" {
			continue
		}
		key, err := partAddressKey(output.Address)
		if err != nil {
			return landedParts{}, err
		}
		if copied[key] {
			continue
		}
		if output.State == "pending" {
			parts.pending = true
		} else {
			parts.bytes = true
		}
		if !offered[key] {
			parts.lacking = append(parts.lacking, key)
			if output.State == "pending" && output.Address.Part != "metadata" {
				parts.files = append(parts.files, key)
			}
		}
	}
	return parts, nil
}

// carriedLandedParts is landedPartsOf for a record left unprepared, from the
// parts its value carries.
func carriedLandedParts(row *TransferredValue) landedParts {
	copied := make(map[string]bool, len(row.Parts.Copied))
	for _, key := range partAddressKeys(row.Parts.Copied) {
		copied[key] = true
	}
	parts, err := carriedParts(row.Parts, row.Record.Envelope.PendingOffers, copied)
	if err != nil {
		// A part with no valid address: its entry takes no run.
		return landedParts{}
	}
	return parts
}

// carriedParts is landedPartsOf over the parts a record's value carries.
func carriedParts(carried *TransferredRecordParts, offers []PersistedPartOffer, copied map[string]bool) (landedParts, error) {
	absent := map[string]bool{}
	var outputs []CapturedCodecOutput
	for _, part := range carried.Declared {
		key, err := partAddressKey(part.Address)
		if err != nil {
			return landedParts{}, err
		}
		if part.State == "absent" {
			absent[key] = true
		} else {
			outputs = append(outputs, CapturedCodecOutput{Address: part.Address, State: part.State})
		}
	}
	for _, address := range carried.Complete {
		key, err := partAddressKey(address)
		if err != nil {
			return landedParts{}, err
		}
		if !absent[key] {
			// The metadata's complete state is its own (recordParts.at):
			// the record holds it, and it has no bytes.
			state := "completed"
			if address.Part == "metadata" {
				state = "metadata"
			}
			outputs = append(outputs, CapturedCodecOutput{Address: address, State: state})
		}
	}
	return landedPartsOf(outputs, offers, copied)
}

// landRunLocked says what run the entry row installs on holds, for a record of
// a step that can differ. A record that names its run holds it, as an entry
// that took another's does: its own step would run it again. It gives the run
// to unrun entries only if every part its step makes is there to take, with an
// offer each. Requires egraphMu for writing.
func (c *Cache) landRunLocked(prep *valueMergePrep, row *mergeRow) {
	res := row.res
	// The merge notes what the entry answers once it has its dependencies and
	// its offers (noteAwaitingLocked).
	delete(c.lackingParts, res.id)
	// The record may bind an entry that was here unbound.
	c.open.changes.Add(1)
	if !row.canDiffer {
		return
	}
	parts := prep.landed[row.ordinal]
	switch {
	case row.value.Run != nil:
		if len(parts.lacking) > 0 {
			res.runState = entryAdopted
			parts.ofImage = prep.from == imageCacheID
			c.lacksLocked(res.id, parts)
		} else {
			res.runState = entryRan
		}
	case parts.bytes:
		// Parts of a run the sender doesn't name.
		res.runState = entryAdopted
	case parts.pending:
		res.runState = entryUnrun
	default:
		res.runState = entryRunNone
	}
}

// lacksLocked notes the parts of its run that the entry id lacks. Requires
// egraphMu for writing.
func (c *Cache) lacksLocked(id sharedResultID, parts landedParts) {
	if c.lackingParts == nil {
		c.lackingParts = map[sharedResultID]landedParts{}
	}
	c.lackingParts[id] = parts
}

// savedLacksLocked is what a save says the entry id lacks of its run: nothing,
// but for an entry the engine image ships. Requires egraphMu.
func (c *Cache) savedLacksLocked(id sharedResultID) *PersistedLacks {
	parts := c.lackingParts[id]
	if !parts.ofImage {
		return nil
	}
	return &PersistedLacks{Parts: parts.lacking, Files: parts.files}
}

// completeLandedRunLocked has an entry that a record installed with a part of
// its run missing (lackingParts) give that run, and answer its call, once offers
// back every such part: the service can send a record before it stores its parts,
// and offer them later, with the record again or on a held row. The unrun entries
// of its call take the run then. Requires egraphMu for writing.
func (c *Cache) completeLandedRunLocked(ctx context.Context, res *sharedResult) {
	lacking, ok := c.lackingParts[res.id]
	// Until a replacement is finished, the entry still has the old value's
	// settled parts: finishMergedReplacement completes it then.
	if !ok || res.runState != entryAdopted || c.resultsByID[res.id] != res || res.attachmentState() == resultAttachmentOpen {
		return
	}
	if unbackedPartsLocked(res, lacking.lacking) {
		return
	}
	res.runState = entryRan
	c.forgetLackingLocked(res)
	c.noteSavedEntryLocked(res.id)
	c.joinRunsOfLocked(ctx, res)
}

// unbackedPartsLocked reports whether one of the parts keys of res is neither
// offered to it nor complete. Requires egraphMu.
func unbackedPartsLocked(res *sharedResult, keys []string) bool {
	offered := map[string]bool{}
	for key := range res.partOffersLocked() {
		offered[key] = true
	}
	var complete []string
	// Until a replacement is finished, the entry still has the old value's
	// settled parts, which back nothing of the new one's.
	if res.attachmentState() != resultAttachmentOpen {
		complete = completePartKeysLocked(res)
	}
	return slices.ContainsFunc(keys, func(key string) bool { return !offered[key] && !slices.Contains(complete, key) })
}

// forgetLackingLocked records that res lacks no part of its run. Requires
// egraphMu for writing.
func (c *Cache) forgetLackingLocked(res *sharedResult) {
	delete(c.lackingParts, res.id)
	c.noteAwaitingLocked(res)
}

// noteAwaitingLocked brings awaitingFiles up to date for res, and for what
// depends on it, after what res lacks or what it depends on may have changed. A
// lookup passes an awaiting entry by, and what was computed over it: a session
// that took what was read out of a run with a file that isn't there to take
// would hold a second run of the step as soon as it needed that file. So the
// call runs again, as on an engine that was sent no record. Requires egraphMu
// for writing.
//
// An image ships the records below its results without their files, such as the
// commands that made them. Those await their files too, but what the image made
// of them doesn't: a result it ships has its own files at hand, and is found
// without them by the platform it is declared for or by its content.
func (c *Cache) noteAwaitingLocked(res *sharedResult) {
	if len(c.lackingParts) == 0 && len(c.awaitingFiles) == 0 {
		return
	}
	queue := []*sharedResult{res}
	for len(queue) > 0 {
		res, queue = queue[0], queue[1:]
		_, was := c.awaitingFiles[res.id]
		if was == c.awaitsFilesLocked(res) {
			continue
		}
		if was {
			delete(c.awaitingFiles, res.id)
		} else {
			if c.awaitingFiles == nil {
				c.awaitingFiles = map[sharedResultID]struct{}{}
			}
			c.awaitingFiles[res.id] = struct{}{}
		}
		// A save leaves an awaiting entry out.
		c.noteSavedEntryLocked(res.id)
		for _, id := range res.depParents {
			if parent := c.resultsByID[id]; parent != nil {
				queue = append(queue, parent)
			}
		}
	}
}

// awaitsFilesLocked reports whether res is one of awaitingFiles, by what it
// lacks itself or by what its dependencies await. Requires egraphMu.
func (c *Cache) awaitsFilesLocked(res *sharedResult) bool {
	if parts := c.lackingParts[res.id]; len(parts.files) > 0 && unbackedPartsLocked(res, parts.files) {
		return true
	}
	return slices.ContainsFunc(res.deps, func(dep sharedResultID) bool {
		_, awaiting := c.awaitingFiles[dep]
		return awaiting && !c.lackingParts[dep].ofImage
	})
}

// indexLandedLocked makes the entry row installs on the current entry of its K
// where that has none. Requires egraphMu for writing.
func (c *Cache) indexLandedLocked(row *mergeRow) {
	if c.currentEntryForRecipeLocked(row.key) == nil {
		c.indexRecipeLocked(row.key, row.res)
	}
}
