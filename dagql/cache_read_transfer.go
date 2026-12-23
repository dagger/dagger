package dagql

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/slog"
	"github.com/opencontainers/go-digest"
)

// What a bundle carries of the read index (cache_reads.go).
//
// A cache that runs a module function records what the call read and the
// answers it got, as a read term of the entry the call returned. A bundle
// carries the terms of the calls that made an entry with the entry
// (TransferredValue.Reads), so that the cache that merges the entry answers a
// call of the function at another commit as the sender would.
//
// A term names its classes by number, which no other cache's numbers stand
// for. A class travels as digests, which the recipient puts in a class of its
// own: a call is found by the digests of its answers (readTermsForDigestsLocked),
// and the digest of an answer, the recipe digest of its entry (readAnswer), is
// in the class from the first of them. What a class holds
// besides digests, its entries, is not a part of what a record means: a
// record whose entries have gone is found as one whose entries are there
// (restoreReadIndexLocked keeps the classes that no entry holds).

// maxClassDigests is the most digests a transferred class may have: a sender
// names a class of a read record, or of a call's input, by the digests of one
// of its members and the labeled digests of the class, and a recipient that is
// sent more than a few has been sent something that is not a class.
const maxClassDigests = 8

// capturedRead is one term of an entry, as an export copies it under the graph
// lock: what is left to do to it, deriving the digests of its classes and
// writing its plan and its return, reads the cache and so is done with no lock
// held.
type capturedRead struct {
	base            digest.Digest
	plan            *ReadPlan
	ret             *ReadReturn
	nonRev, answers []capturedClass
}

// capturedClass is a class of a captured term: what its digests are made from.
type capturedClass struct {
	// frame is the call frame of the class's lowest-numbered member that
	// hasn't expired, if it has one.
	frame entryFrame
	// labeled are the class's labeled digests, manifest digests first, and
	// others, for a class no member holds, the digests it has, in order,
	// as many as a transferred class may have.
	labeled, others []string
	// has are recipes of the class's entries that the recipient of a
	// bundle holds or gets with it, other than anchor.
	has []string
	// anchor is, of an input's class of a bundle's call, the recipe of its
	// lowest-numbered unexpired entry that has one. Every list of the class
	// has it, or that entry's frame, so that the lists of two bundles share a
	// digest, and the recipient knows them for one class.
	anchor string
	// cut counts the digests others leaves out.
	cut int
}

// rankedExtraDigests returns a class's labeled digests in the order a list of
// the class's digests takes them: manifest digests, content digests, then the
// rest. With fewer than two there is no order to make, and it returns extras
// itself, so the caller doesn't change what it returns.
func rankedExtraDigests(extras []call.ExtraDigest) []call.ExtraDigest {
	if len(extras) < 2 {
		return extras
	}
	rank := func(extra call.ExtraDigest) int {
		switch extra.Label {
		case call.ExtraDigestLabelManifest:
			return 0
		case call.ExtraDigestLabelContent:
			return 1
		}
		return 2
	}
	extras = slices.Clone(extras)
	slices.SortFunc(extras, func(a, b call.ExtraDigest) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a.Label, b.Label), cmp.Compare(a.Digest, b.Digest))
	})
	return extras
}

// captureReadClassLocked copies what the digests of a class of a term are made
// from. Requires egraphMu, for reading or writing.
func (c *Cache) captureReadClassLocked(root eqClassID, nowUnix int64) capturedClass {
	var member *sharedResult
	for id := range c.outputEqClassResults.All(root) {
		res := c.resultsByID[id]
		if res == nil || c.resultExpiredAtLocked(res, nowUnix) {
			continue
		}
		if member == nil || res.id < member.id {
			member = res
		}
	}
	var class capturedClass
	if member != nil {
		class.frame = member.entryFrameLocked()
	}
	for _, extra := range rankedExtraDigests(c.eqClassExtraDigests[root]) {
		class.labeled = append(class.labeled, extra.Digest.String())
	}
	if member == nil {
		class.others = slices.Sorted(c.eqClassToDigests[root].All())
		if len(class.others) > maxClassDigests {
			class.cut = len(class.others) - maxClassDigests
			class.others = class.others[:maxClassDigests]
		}
	}
	return class
}

// digests are the digests a class travels by, in this order: first, if set,
// the digest a call's input is named by; the recipe digest of its member; the
// labeled digests of the class, which name a workspace read by its files
// before its content is known, and by its content once it is; and, for a class
// no member holds, such as a scalar's or a lock's, the digests it has. Every
// one is a digest the class has, which the receiver puts in a class of its own
// (classForDigestsLocked), and the digest of a read's answer is among them
// (readAnswer). There are no more than maxClassDigests, and neither first nor
// a manifest digest is ever one left out; left counts those that are. It reads
// the cache, so the caller holds no lock.
func (class capturedClass) digests(c *Cache, first string) (digests []string, left int) {
	add := func(dig digest.Digest, err error) {
		if err == nil && dig != "" && !slices.Contains(digests, dig.String()) {
			digests = append(digests, dig.String())
		}
	}
	add(digest.Digest(first), nil)
	if class.frame.ok() {
		add(class.frame.recipeDigest(c))
	}
	add(digest.Digest(class.anchor), nil)
	// One of what the recipient has goes before the labels, so that it is
	// never left out, and the rest after them.
	one, rest := class.has, []string(nil)
	if len(one) > 1 {
		one, rest = one[:1], one[1:]
	}
	for _, dig := range slices.Concat(one, class.labeled, rest, class.others) {
		add(digest.Digest(dig), nil)
	}
	left = class.cut
	if len(digests) > maxClassDigests {
		left += len(digests) - maxClassDigests
		digests = digests[:maxClassDigests]
	}
	return digests, left
}

// captureReadTermLocked copies a term. Requires egraphMu, for reading or
// writing.
func (c *Cache) captureReadTermLocked(term *ReadTerm, nowUnix int64) capturedRead {
	classes := func(roots []eqClassID) []capturedClass {
		out := make([]capturedClass, len(roots))
		for i, root := range roots {
			out[i] = c.captureReadClassLocked(root, nowUnix)
		}
		return out
	}
	return capturedRead{
		base:    term.baseSelfDigest,
		plan:    term.slot.plan,
		ret:     term.rebuild,
		nonRev:  classes(term.inputEqIDs[:term.nonRev]),
		answers: classes(term.inputEqIDs[term.nonRev:]),
	}
}

// captureOwnReadsLocked copies the terms of the calls that made the entry id.
// Requires egraphMu, for reading or writing.
func (c *Cache) captureOwnReadsLocked(id sharedResultID, nowUnix int64) []capturedRead {
	var reads []capturedRead
	for termID := range c.reads.termsByResult.All(id) {
		term := c.reads.terms[termID]
		if term == nil || !term.ownCall {
			continue
		}
		reads = append(reads, c.captureReadTermLocked(term, nowUnix))
	}
	return reads
}

// flatReadClasses is classes as one list, a class's digests joined, to order
// records by.
func flatReadClasses(classes [][]string) []string {
	out := make([]string, len(classes))
	for i, class := range classes {
		out[i] = strings.Join(class, ",")
	}
	return out
}

// transferredReads makes the records a bundle carries of the terms an export
// copied, in an order every export of the same terms has. A term whose plan or
// return can't be written is left out, with a log. steps holds each plan's
// steps once written, for the plans an export's rows share. It reads the
// cache, so the caller holds no lock.
func (c *Cache) transferredReads(reads []capturedRead, steps map[*ReadPlan]json.RawMessage) []TransferredRead {
	if len(reads) == 0 {
		return nil
	}
	out := make([]TransferredRead, 0, len(reads))
	for _, read := range reads {
		raw, ok := steps[read.plan]
		if !ok {
			var err error
			if raw, err = encodeReadPlan(read.plan); err != nil {
				slog.Warn("a read record is not sent: its plan can't be written", "plan", read.plan.Digest, "err", err)
				steps[read.plan] = nil
				continue
			}
			steps[read.plan] = raw
		}
		if raw == nil {
			continue
		}
		digests := func(classes []capturedClass) [][]string {
			out := make([][]string, len(classes))
			for i, class := range classes {
				out[i], _ = class.digests(c, "")
			}
			return out
		}
		sent := TransferredRead{Base: read.base, Plan: read.plan.Digest, Steps: raw, NonRev: digests(read.nonRev), Answers: digests(read.answers)}
		if read.ret != nil {
			ret, err := encodeReadReturn(read.ret)
			if err != nil {
				slog.Warn("a read record is not sent: its return can't be written", "plan", read.plan.Digest, "err", err)
				continue
			}
			sent.Return = ret
		}
		out = append(out, sent)
	}
	sortTransferredReads(out)
	return out
}

// sortTransferredReads puts the records of a bundle's entry or call in the
// order every bundle of the same records has, an engine's or the Cloud's.
func sortTransferredReads(reads []TransferredRead) {
	slices.SortFunc(reads, func(a, b TransferredRead) int {
		return cmp.Or(
			cmp.Compare(a.Base, b.Base),
			cmp.Compare(a.Plan, b.Plan),
			slices.Compare(flatReadClasses(a.NonRev), flatReadClasses(b.NonRev)),
			slices.Compare(flatReadClasses(a.Answers), flatReadClasses(b.Answers)),
		)
	})
}

// decodedRead is a TransferredRead whose plan and return are made again, which
// a merge indexes if its entry lands.
type decodedRead struct {
	base            digest.Digest
	plan            *ReadPlan
	ret             ReadReturn
	nonRev, answers [][]string
	// steps and retRaw are the plan's steps and the return as they were sent,
	// which the Cloud keeps as they are (kept).
	steps, retRaw json.RawMessage
	// kept is the record as the Cloud keeps it, made when the merge's cache is
	// the Cloud's.
	kept *preparedKeptRead
}

// sent is the record as it was sent.
func (d *decodedRead) sent() TransferredRead {
	return TransferredRead{Base: d.base, Plan: d.plan.Digest, Steps: d.steps, Return: d.retRaw, NonRev: d.nonRev, Answers: d.answers}
}

// decodeTransferredRead makes the plan and the return of a record again, as a
// restart does of a saved one (decodeReadPlanJSON, decodeReadReturn), and
// checks its classes. plans holds the plans a merge has made already, by their
// digests: a plan that many records read by is made once.
func (c *Cache) decodeTransferredRead(read TransferredRead, plans map[digest.Digest]*ReadPlan) (*decodedRead, error) {
	if read.Base == "" {
		return nil, errors.New("it has no base")
	}
	plan := plans[read.Plan]
	if plan == nil {
		var err error
		if plan, err = c.decodeReadPlanJSON(read.Plan.String(), read.Steps); err != nil {
			return nil, fmt.Errorf("plan %s: %w", read.Plan, err)
		}
		plans[read.Plan] = plan
	}
	out := &decodedRead{base: read.Base, plan: plan, nonRev: read.NonRev, answers: read.Answers, steps: read.Steps, retRaw: read.Return}
	if len(read.Return) > 0 {
		ret, err := decodeReadReturn(read.Return, plan)
		if err != nil {
			return nil, err
		}
		out.ret = *ret
	}
	if len(read.Answers) != plan.frontier {
		return nil, fmt.Errorf("it has %d answers for a plan of %d frontier steps", len(read.Answers), plan.frontier)
	}
	if err := checkReadClasses(read); err != nil {
		return nil, err
	}
	return out, nil
}

// checkReadClasses checks that each class of a record has the digests of one
// class, as many as a class travels by.
func checkReadClasses(read TransferredRead) error {
	for _, class := range slices.Concat(read.NonRev, read.Answers) {
		if err := checkTransferredClass(class); err != nil {
			return err
		}
	}
	return nil
}

// checkTransferredClass checks that class, the digests a bundle names a class
// by, has as many digests as a class travels by.
func checkTransferredClass(class []string) error {
	if len(class) == 0 || len(class) > maxClassDigests {
		return fmt.Errorf("a class has %d digests", len(class))
	}
	for _, dig := range class {
		// An algorithm:encoded form, which go-digest doesn't validate of the
		// xxh3 digests a recipe has.
		if algorithm, encoded, ok := strings.Cut(dig, ":"); !ok || algorithm == "" || encoded == "" {
			return fmt.Errorf("a class has %q, which is not a digest", dig)
		}
	}
	return nil
}

// prepareMergedReads makes the records of a bundle's values again, by
// ordinal: those of the calls that made each row's entry (reads) and those of
// the calls that returned it (returned). A record that can't be made, or has
// an entry no merge will land, is left out with a log: what a function read is
// a cache of what it does, and one record is no reason to refuse a bundle. The
// Cloud takes only those of the calls that made an entry, and keeps them as
// they were sent (decodedRead.kept): it learns the others from spans.
func (c *Cache) prepareMergedReads(bundle ValueBundle) (reads, returned map[uint64][]*decodedRead) {
	var (
		plans   = map[digest.Digest]*ReadPlan{}
		packed  map[digest.Digest][]byte
		refused int
		cause   error
	)
	if c.blobBacked {
		packed = map[digest.Digest][]byte{}
	}
	prepare := func(into *map[uint64][]*decodedRead, ordinal TransferOrdinal, list []TransferredRead) {
		for _, read := range list {
			decoded, err := c.decodeTransferredRead(read, plans)
			if err == nil && c.blobBacked {
				decoded.kept, err = prepareKeptRead(decoded.sent(), packed)
			}
			if err != nil {
				if refused == 0 {
					cause = err
				}
				refused++
				continue
			}
			if *into == nil {
				*into = map[uint64][]*decodedRead{}
			}
			(*into)[uint64(ordinal)] = append((*into)[uint64(ordinal)], decoded)
		}
	}
	for i := range bundle.Values {
		value := &bundle.Values[i]
		prepare(&reads, value.Ordinal, value.Reads)
		if !c.blobBacked {
			prepare(&returned, value.Ordinal, value.ReturnedReads)
		}
	}
	if refused > 0 {
		slog.Warn("a merge leaves out read records that can't be made again", "count", refused, "first", cause)
	}
	return reads, returned
}

// classForDigestsLocked is the class a transferred class stands for: the
// class of each digest, which the sender holds as one. Requires egraphMu for
// writing.
func (c *Cache) classForDigestsLocked(ctx context.Context, digests []string) eqClassID {
	ids := make([]eqClassID, len(digests))
	for i, dig := range digests {
		ids[i] = c.ensureEqClassForDigestLocked(ctx, dig)
	}
	if len(ids) == 1 {
		return ids[0]
	}
	return c.mergeEqClassesLocked(ctx, ids...)
}

// indexMergedReadLocked indexes a record a merge brought as a term of target,
// the entry a call returned: of the calls that made it when own is set, as the
// record of a value is. A record the cache refuses is left out, with a log.
// Requires egraphMu for writing.
func (c *Cache) indexMergedReadLocked(ctx context.Context, target *sharedResult, read *decodedRead, own bool) {
	classes := func(list [][]string) []eqClassID {
		ids := make([]eqClassID, len(list))
		for i, digests := range list {
			ids[i] = c.classForDigestsLocked(ctx, digests)
		}
		return ids
	}
	if _, _, err := c.indexReadRecordLocked(ReadRecord{
		BaseSelfDigest:   read.base,
		Plan:             read.plan,
		NonRevInputEqIDs: classes(read.nonRev),
		AnswerEqIDs:      classes(read.answers),
		Return:           read.ret,
		OwnCall:          own,
	}, target, time.Now().UnixNano()); err != nil {
		slog.Warn("a merged read record is left out: the cache refused it", "target", target.id, "plan", read.plan.Digest, "err", err)
	}
}
