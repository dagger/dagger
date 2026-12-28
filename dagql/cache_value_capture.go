package dagql

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"sync"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/config"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sync/errgroup"
)

type capturedTransferRow struct {
	shared                                  *sharedResult
	version                                 capturedRowRevision
	imported                                bool
	frame                                   *ResultCall
	deps                                    []uint64
	transferRev, dependencyRev, requiredRev uint64
	// replacements is the entry's replacement count, read with the rest of
	// the row; a replacement also moves transferRev.
	replacements uint64
	expiry       int64
	record       PersistedRecord
	outputs      []CapturedCodecOutput
	ordinal      TransferOrdinal
	// children are the rows the walk reached from this one: its
	// dependencies.
	children []sharedResultID
	// transfer is the record as the bundle carries it, naming rows by the
	// engine's entry numbers.
	transfer PersistedRecord
	// parts are transfer's parts, if the bundle says them (ForStore).
	parts *TransferredRecordParts
	// held makes the row a held row: the selection's recipient knows it, so
	// the bundle carries no record for it, and names it by v, the V of its
	// value (deriveHeldValues).
	held bool
	v    digest.Digest
	// unbound is whether the entry was unbound at the walk, which its held
	// row says (HeldRow.Unbound).
	unbound bool
	// knownHeld marks a row of an export that selects parts held after its
	// walk (holdKnownRows), whose links to the rows below it go with it.
	knownHeld bool
	// overUnrun is whether the walk found an unrun step at or below the row
	// (ExportedRows.OverUnrun), and sentOverUnrun marks a held row whose
	// recipient last got it so (KnownRows).
	overUnrun, sentOverUnrun bool
	// links are, once the capture left out the rows nothing in its bundle
	// stands on (keepRows), the rows a held row it kept links to, by number,
	// in place of its dependencies.
	links []uint64
	// copied is set once record, outputs and version hold the row's copy. A
	// held row's record is copied only where the bundle reads it: its parts
	// (copy, copyLate).
	copied bool
	// reads are the terms of the calls that made the entry, as of the check
	// that found the row unchanged since the walk (checkCopied): a term indexed
	// after it moves the row's transfer revision. A held row has none.
	reads []capturedRead
	// run is the run the row's record names (capturedRunLocked), as of the
	// same check, which is after the record's copy: a run the copy shows any
	// of is named. A held row has none. runOfImage says that it is an engine
	// image's (sharedResult.runOfImage).
	run        *RunName
	runOfImage bool
}

// HeldCapturedClosure protects every exact source row while storage opens and
// provider consumption run outside graph and value locks. It holds no offer:
// a transferred record carries none, so an offer landing on a row of the
// closure, or retired from it, changes nothing the capture copies.
type HeldCapturedClosure struct {
	cache *Cache
	// rows and order are the rows of the closure, in dependency order; once
	// the capture has left out the roots it can't send (settle), only the
	// kept roots' rows.
	rows  map[sharedResultID]*capturedTransferRow
	order []*capturedTransferRow
	roots []TransferredRoot
	// selected are the selection's roots, in its order.
	selected []capturedRoot
	// blocked are the rows the capture can't capture now, or refuses, by
	// row: each with the row that blocks it, itself or one below it.
	blocked map[sharedResultID]blockedRow
	// walkedAgain counts the known rows walked anew because a step below them
	// hadn't run as they were sent (ExportedValues.WalkedAgain).
	walkedAgain int
	// dropped are the rows held for left-out roots only, released with the
	// others.
	dropped []*capturedTransferRow
	// linked is set once the capture left out the rows nothing in its bundle
	// stands on (keepRows): a held row it kept goes with its links, not its
	// dependencies.
	linked bool
	// unheld are the dependencies of the rows the walk found attaching,
	// which it walks but doesn't hold.
	unheld map[sharedResultID][]sharedResultID
	// outputs are the selection's outputs the closure holds.
	outputs []SelectedValueOutput
	// unwalked is set when a root was left out before its walk, its own
	// evaluation in flight (holdTransferClosure): an output below it lies
	// outside what the capture walked.
	unwalked bool
	// early are the held rows whose records the copy copies though nothing
	// may read them, as it copies every row it doesn't hold: those an
	// earlier pass found changed when it copied them late (copyLate).
	early map[sharedResultID]bool
	// copiedRows counts the records copied, and unpredicted those of them
	// that name a snapshot their row's owner links don't
	// (countUnpredictedLinks).
	copiedRows, unpredicted int
	// walkWait is the wait for egraphMu before the walk, and walk the walk
	// under it.
	walkWait    time.Duration
	walk        time.Duration
	releaseOnce sync.Once
	releaseErr  error
}

// capturedRoot is one selected root: the row it holds, its retention's
// expiry, and, for a root left out whatever its closure holds, why.
type capturedRoot struct {
	row    *sharedResult
	expiry int64
	err    *blockedRow
}

// blockedRow is why a row can't go: the row whose capture failed, what keeps
// it busy if it's busy, and its error.
type blockedRow struct {
	row  sharedResultID
	kind BusyKind
	err  error
}

// rowBlockedError ends the walk below a blocked row.
type rowBlockedError struct{ blockedRow }

func (err *rowBlockedError) Error() string { return err.err.Error() }

func (capture *HeldCapturedClosure) Release(ctx context.Context) error {
	if capture == nil {
		return nil
	}
	capture.releaseOnce.Do(func() {
		results := make([]*sharedResult, 0, len(capture.rows)+len(capture.dropped))
		for _, row := range capture.rows {
			results = append(results, row.shared)
		}
		for _, row := range capture.dropped {
			results = append(results, row.shared)
		}
		capture.releaseErr = errors.Join(capture.releaseErr, capture.releaseResults(ctx, results))
	})
	return capture.releaseErr
}

// releaseResults releases the ownership the capture holds of results, and
// collects those it leaves unowned.
func (capture *HeldCapturedClosure) releaseResults(ctx context.Context, results []*sharedResult) error {
	if len(results) == 0 {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	c := capture.cache
	c.lockGraphForCtx(ctx, workExport)
	var (
		queue collectionQueue
		err   error
	)
	for _, res := range results {
		q, releaseErr := c.decrementIncomingOwnershipLocked(ctx, res, nil)
		queue = append(queue, q...)
		err = errors.Join(err, releaseErr)
	}
	releases, collectErr := c.collectUnownedResultsLocked(ctx, queue)
	c.egraphMu.Unlock()
	return errors.Join(err, collectErr, runOnReleaseFuncs(ctx, releases))
}

// block marks a row the capture can't capture, or refuses: err is its error,
// and kind what keeps it busy, for a busy row.
func (capture *HeldCapturedClosure) block(id sharedResultID, kind BusyKind, err error) {
	if _, done := capture.blocked[id]; done {
		return
	}
	if !errors.Is(err, ErrPersistStateNotReady) {
		kind = ""
	}
	capture.blocked[id] = blockedRow{row: id, kind: kind, err: err}
}

// holdTransferClosure walks and holds the closure of every selected root. A
// row the walk can't capture, or refuses, blocks the roots that reach it,
// not the walk: the walk goes on with the other roots, and the rows it holds
// for the blocked ones are released with the rest. Only a selection that
// isn't one (no roots, a nil, detached or repeated root) fails it. A
// selection of no outputs holds each row its Known knows as a held row, with
// nothing below it, unless the recipient last got the row over an unrun step:
// such a row is held over the rows below it, which the walk goes on to. A
// selection of outputs walks and copies every row, since its parts and their
// owners are read from the records below the rows it holds (holdKnownRows).
//
//nolint:gocyclo // one classification per held result kind; splitting hides the order of the checks
func (c *Cache) holdTransferClosure(ctx context.Context, selection ValueSelection) (*HeldCapturedClosure, error) {
	capture := &HeldCapturedClosure{cache: c, rows: map[sharedResultID]*capturedTransferRow{}, blocked: map[sharedResultID]blockedRow{}, unheld: map[sharedResultID][]sharedResultID{}}
	known := selection.Known
	if len(selection.Outputs) > 0 {
		known = nil
	}
	// A root whose own evaluation is in flight can't be captured now,
	// whatever its closure holds, unless it goes as a held row: its record's
	// copy is refused
	// (evaluationInFlightLocked). It's left out before the walk, so
	// nothing below it is walked or copied for it: a remote cache service
	// asks for a running root every few seconds until it isn't busy, and
	// each capture walked and copied its whole closure only to leave it
	// out. Its lazy lock is taken here, before egraphMu, as the copy takes
	// it outside the walk. An evaluation that ends meanwhile leaves the root
	// out once more, as one that ends during a walk does.
	running := map[*sharedResult]blockedRow{}
	for _, root := range selection.Roots {
		if root == nil {
			continue
		}
		res := root.cacheSharedResult()
		if res == nil {
			continue
		}
		if err := res.evaluationInFlight(); err != nil {
			running[res] = blockedRow{row: res.id, kind: res.busyKind(), err: err}
		}
	}
	var walkStart time.Time
	for {
		lockStart := time.Now()
		c.lockGraphForCtx(ctx, workExport)
		walkStart = time.Now()
		capture.walkWait += walkStart.Sub(lockStart)
		// The walk reads the V that names a held row. Above an entry that took
		// a run, a step holds one that only this engine derives until it is
		// named again, so that comes first, as before a call.
		if !c.renamesPending.Load() {
			break
		}
		c.egraphMu.Unlock()
		c.renameAboveAdopted(ctx)
	}
	// seen is 1 while a row's walk is under way, 2 once it's done, and 3
	// once it's blocked.
	seen := map[sharedResultID]uint8{}
	// blocked ends a row's walk: the row is blocked by the one below it
	// whose walk failed, or by itself.
	blocked := func(id sharedResultID, cause blockedRow) error {
		seen[id] = 3
		capture.blocked[id] = cause
		return &rowBlockedError{cause}
	}
	// unbound memoizes unboundLocked over the walk, which holds egraphMu.
	unbound := map[sharedResultID]bool{}
	var walk func(sharedResultID, *sharedResult) error
	walk = func(id sharedResultID, res *sharedResult) error {
		if res == nil || res.id == 0 || c.resultsByID[res.id] != res {
			return blocked(id, blockedRow{row: id, err: fmt.Errorf("transfer capture: unregistered row")})
		}
		switch seen[res.id] {
		case 1:
			return blocked(res.id, blockedRow{row: res.id, err: fmt.Errorf("transfer capture: ownership cycle at %d", res.id)})
		case 2:
			return nil
		case 3:
			return &rowBlockedError{capture.blocked[res.id]}
		}
		if res.attachmentState() != resultAttachmentClean {
			// The dependencies it has so far are walked like any row's,
			// under the graph lock, but the row itself isn't held: its
			// roots are left out whatever its attachment adds later.
			seen[res.id] = 1
			var children []sharedResultID
			for _, id := range res.deps {
				children = append(children, id)
				_ = walk(id, c.resultsByID[id])
			}
			capture.unheld[res.id] = children
			return blocked(res.id, blockedRow{row: res.id, kind: BusyAttaching, err: fmt.Errorf("%w: result %d attachment", ErrPersistStateNotReady, res.id)})
		}
		frame := res.loadResultCall()
		if frame == nil || frame.Type == nil || frame.Type.NamedType == "Query" {
			return blocked(res.id, blockedRow{row: res.id, err: fmt.Errorf("transfer capture: row %d has no transferable frame", res.id)})
		}
		// A value bound to its session (BindToSession) is no use to another
		// cache, where its session doesn't exist, and what is built on it
		// shares its binding: the roots that reach it stay here.
		if res.boundSession != "" {
			return blocked(res.id, blockedRow{row: res.id, err: fmt.Errorf("transfer capture: row %d is bound to its session", res.id)})
		}
		// So do the roots that reach an entry closed for a mixed run, or one
		// computed from it, which a held row would offer without the walk
		// reaching the closed one.
		if mixedBeyond(res, nil) {
			return blocked(res.id, blockedRow{row: res.id, err: fmt.Errorf("transfer capture: row %d is closed for a mixed run, or computed from one that is", res.id)})
		}
		knows, sentOverUnrun := known.lookup(uint64(res.id), RowRevision{Replacements: res.replacements, Transfer: res.transferRevision, Dependencies: res.dependencyOwnershipRevision})
		if knows && !sentOverUnrun {
			c.incrementIncomingOwnershipLocked(ctx, res)
			row := &capturedTransferRow{shared: res, held: true, v: res.storedValue(), unbound: c.unboundLocked(res, unbound), imported: res.imported, frame: frame, expiry: res.expiresAtUnix, replacements: res.replacements, transferRev: res.transferRevision, dependencyRev: res.dependencyOwnershipRevision, requiredRev: res.requiredSessionResourcesGen.Load()}
			capture.rows[res.id] = row
			seen[res.id] = 2
			row.ordinal = TransferOrdinal(len(capture.order) + 1)
			capture.order = append(capture.order, row)
			return nil
		}
		seen[res.id] = 1
		if sentOverUnrun {
			capture.walkedAgain++
		}
		c.incrementIncomingOwnershipLocked(ctx, res)
		row := &capturedTransferRow{shared: res, held: sentOverUnrun, sentOverUnrun: sentOverUnrun, overUnrun: res.runState == entryUnrun, v: res.storedValue(), unbound: c.unboundLocked(res, unbound), imported: res.imported, frame: frame, expiry: res.expiresAtUnix, replacements: res.replacements, transferRev: res.transferRevision, dependencyRev: res.dependencyOwnershipRevision, requiredRev: res.requiredSessionResourcesGen.Load()}
		capture.rows[res.id] = row
		for _, id := range res.deps {
			row.deps = append(row.deps, uint64(id))
		}
		slices.Sort(row.deps)
		// Every child is walked, even past a blocked one, so that the
		// capture knows every row below the root: each busy row it reaches,
		// and each row whose selected output goes or is left out with it.
		// The row is blocked by the lowest-numbered blocked row below it.
		var cause *blockedRow
		below := func(id sharedResultID, child *sharedResult) {
			if child != nil {
				id = child.id
			}
			row.children = append(row.children, id)
			if err := walk(id, child); err != nil {
				stop := err.(*rowBlockedError)
				if cause == nil || stop.row < cause.row {
					cause = &stop.blockedRow
				}
				return
			}
			row.overUnrun = row.overUnrun || capture.rows[id].overUnrun
		}
		// A row's children here are its dependencies alone: a transferred
		// record carries no offers, so neither their owners nor what those
		// own go with it.
		for _, id := range res.deps {
			below(id, c.resultsByID[id])
		}
		if cause != nil {
			return blocked(res.id, *cause)
		}
		seen[res.id] = 2
		row.ordinal = TransferOrdinal(len(capture.order) + 1)
		capture.order = append(capture.order, row)
		return nil
	}
	roots := map[sharedResultID]bool{}
	var err error
	if len(selection.Roots) == 0 {
		err = fmt.Errorf("transfer capture: no roots")
	}
	now := c.clockNow().Unix()
	for _, root := range selection.Roots {
		if err != nil {
			break
		}
		if root == nil {
			err = fmt.Errorf("transfer capture: nil root")
			break
		}
		res := root.cacheSharedResult()
		if res == nil {
			err = fmt.Errorf("transfer capture: detached root")
			break
		}
		if roots[res.id] {
			err = fmt.Errorf("transfer capture: duplicate root")
			break
		}
		roots[res.id] = true
		selected := capturedRoot{row: res}
		if res.expiresAtUnix != 0 && res.expiresAtUnix <= now {
			selected.err = &blockedRow{row: res.id, err: fmt.Errorf("transfer capture: expired root %d", res.id)}
			capture.selected = append(capture.selected, selected)
			continue
		}
		// A root the selection's Known knows goes as a held row, whose
		// record isn't copied (walk): its evaluation keeps it from nothing.
		if b, ok := running[res]; ok && res.id != 0 && c.resultsByID[res.id] == res && !known.knowsLocked(res) {
			capture.blocked[res.id] = b
			capture.unwalked = true
			selected.err = &b
			capture.selected = append(capture.selected, selected)
			continue
		}
		if walkErr := walk(res.id, res); walkErr != nil {
			var stop *rowBlockedError
			if !errors.As(walkErr, &stop) {
				err = walkErr
				break
			}
			capture.selected = append(capture.selected, selected)
			continue
		}
		selected.expiry = res.expiresAtUnix
		if edge, ok := c.persistedEdgesByResult[res.id]; ok {
			selected.expiry = edge.expiresAtUnix
		}
		if selected.expiry != 0 && selected.expiry <= now {
			selected.err = &blockedRow{row: res.id, err: fmt.Errorf("expired retention edge for root %d", res.id)}
		}
		capture.selected = append(capture.selected, selected)
	}
	capture.walk = time.Since(walkStart)
	c.egraphMu.Unlock()
	if wcprof.Enabled(ctx) {
		wcprof.RecordOpAt(ctx, wcprof.OpKindRemoteCache, "remotecache.export.walk", wcprof.OpOpts{}, walkStart, walkStart.Add(capture.walk), profErrOutcome(err))
	}
	if err != nil {
		return nil, errors.Join(err, capture.Release(ctx))
	}
	return capture, nil
}

// copy copies the record of each walked row the bundle reads, without its
// offers, and checks that it still describes its row. It reads every row it
// carries in full, and of a held row only its parts: the rows on a selected
// output's way down (resolveSelectedRecord) are copied here, and the rows
// holding a snapshot a selected chain walks once the chains are open
// (copyLate). Every other held row is checked as a copied one is, but for
// its record: its evaluation isn't in flight, and checkCopied finds it as
// the walk did. A row it can't copy now, or refuses, or that changed
// meanwhile, is blocked, and copy goes on with the others; only the
// capture's own cancellation fails it.
func (capture *HeldCapturedClosure) copy(ctx context.Context, selection ValueSelection) error {
	cp := &closureCopy{capture: capture, ctx: ctx, copied: make([]bool, len(capture.order)), index: make(map[sharedResultID]int, len(capture.order))}
	for i, row := range capture.order {
		cp.index[row.shared.id] = i
	}
	selectedRows := make(map[sharedResultID]bool, len(selection.Outputs))
	for _, output := range selection.Outputs {
		if output.Result != nil && output.Result.cacheSharedResult() != nil {
			selectedRows[output.Result.cacheSharedResult().id] = true
		}
	}
	for i, row := range capture.order {
		switch {
		case row.held && !row.knownHeld:
			// Held at the walk: no record to copy; checkCopied still checks
			// that it hasn't changed since the walk.
			cp.copied[i] = true
		case row.knownHeld && !selectedRows[row.shared.id] && !capture.early[row.shared.id]:
			if err := row.shared.evaluationInFlight(); err != nil {
				cp.block(row, err)
				continue
			}
			cp.copied[i] = true
		default:
			if !cp.row(i) && ctx.Err() != nil {
				return context.Cause(ctx)
			}
		}
	}
	// A selected output's way down from its row goes through the records
	// below it: those are read for it, as its row's is.
	for _, output := range selection.Outputs {
		if output.Result == nil || output.Result.cacheSharedResult() == nil {
			continue
		}
		_, _, _ = resolveSelectedRecord(uint64(output.Result.cacheSharedResult().id), output.Address, cp.record)
		if err := context.Cause(ctx); err != nil {
			return err
		}
	}
	// Release each row's copy guards before comparing the next row.
	for i, row := range capture.order {
		if !cp.copied[i] || !row.copied {
			continue
		}
		if err := row.version.check(row.shared); err != nil {
			cp.block(row, err)
		}
	}
	capture.checkCopied(cp.copied, cp.block)
	// What keeps each busy row busy is read once no capture lock is held:
	// it takes the row's lazy lock.
	for _, row := range cp.busy {
		if b := capture.blocked[row.shared.id]; b.kind == "" && b.err != nil && errors.Is(b.err, ErrPersistStateNotReady) {
			b.kind = row.shared.busyKind()
			capture.blocked[row.shared.id] = b
		}
	}
	return context.Cause(ctx)
}

// closureCopy is one copy of a capture's closure: the rows of its order it
// copied or checked as copied, by position, and the busy rows it blocked.
type closureCopy struct {
	capture *HeldCapturedClosure
	ctx     context.Context
	copied  []bool
	index   map[sharedResultID]int
	busy    []*capturedTransferRow
}

// block blocks a row the copy can't capture now, or refuses. A blocked row
// isn't held: it stays blocked, as holdKnownRows leaves it.
func (cp *closureCopy) block(row *capturedTransferRow, err error) {
	cp.capture.block(row.shared.id, "", err)
	if row.knownHeld {
		row.held, row.knownHeld = false, false
	}
	if errors.Is(err, ErrPersistStateNotReady) {
		cp.busy = append(cp.busy, row)
	}
}

// row copies the record of the row at i, and reports whether it did. One it
// can't copy is blocked, unless the capture was cancelled.
func (cp *closureCopy) row(i int) bool {
	capture := cp.capture
	row := capture.order[i]
	rec, err := capture.cache.captureHeldPersistedRecord(cp.ctx, row.shared, row.imported, nil, &row.version)
	if err != nil {
		cp.copied[i] = false
		if cp.ctx.Err() == nil {
			cp.block(row, err)
		}
		return false
	}
	row.record = rec
	if hook := capture.cache.testTransferCopied; hook != nil {
		hook(uint64(row.shared.id))
	}
	row.outputs, err = mapTransferredOutputs(rec)
	if err != nil {
		cp.block(row, err)
		cp.copied[i] = false
		return false
	}
	row.copied = true
	capture.copiedRows++
	capture.countUnpredictedLinks(row)
	cp.copied[i] = true
	return true
}

// record is the record of the row numbered id, copied now if the copy held
// it without reading it, for a selected output's way down
// (resolveSelectedRecord).
func (cp *closureCopy) record(id uint64) (PersistedRecord, bool) {
	row := cp.capture.rows[sharedResultID(id)]
	if row == nil {
		return PersistedRecord{}, false
	}
	if !row.copied {
		i, ok := cp.index[row.shared.id]
		if !ok || !cp.copied[i] || !cp.row(i) {
			return PersistedRecord{}, false
		}
	}
	return row.record, true
}

// checkCopied checks, under the graph lock, that each copied row still has
// the ownership, frame and expiry the walk saw, and each kept root the
// retention it had: blockRow blocks a row that changed, and a root whose
// expiry changed is left out.
func (capture *HeldCapturedClosure) checkCopied(copied []bool, blockRow func(*capturedTransferRow, error)) {
	c := capture.cache
	now := c.clockNow().Unix()
	read := c.readGraphAs(workExport)
	defer read.Unlock()
	for i, row := range capture.order {
		if !copied[i] {
			continue
		}
		if c.rowMovedLocked(row) {
			blockRow(row, fmt.Errorf("%w: row %d ownership changed", ErrPersistStateNotReady, row.shared.id))
			continue
		}
		if !row.held {
			row.reads = c.captureOwnReadsLocked(row.shared.id, now)
			row.run = c.capturedRunLocked(row.shared)
			row.runOfImage = row.run != nil && row.shared.runOfImage
		}
	}
	for i := range capture.selected {
		root := &capture.selected[i]
		row := capture.rows[root.row.id]
		if root.err != nil || row == nil || row.ordinal == 0 {
			continue
		}
		expiry := row.shared.expiresAtUnix
		if edge, ok := c.persistedEdgesByResult[row.shared.id]; ok {
			expiry = edge.expiresAtUnix
		}
		if expiry != root.expiry || expiry != 0 && expiry <= now || row.expiry != 0 && row.expiry <= now {
			root.err = &blockedRow{row: row.shared.id, kind: BusyOther, err: fmt.Errorf("%w: root %d expiry changed", ErrPersistStateNotReady, row.shared.id)}
		}
	}
}

// evaluationInFlight refuses a capture of res while an evaluation of it or
// of a part of it runs, as its copy does (captureHeldPersistedRecord), for a
// held row whose record isn't read.
func (res *sharedResult) evaluationInFlight() error {
	lz := res.lazy.Load()
	if lz == nil {
		return nil
	}
	lz.mu.Lock()
	defer lz.mu.Unlock()
	return lz.evaluationInFlightLocked(res.id)
}

// ownedSnapshotLinks are the snapshots res holds, as its copy names them
// without encoding it (capturePartRecord): its owner links, which hold
// every snapshot it holds, borrowed ones too (syncResultSnapshotLeasesLocked),
// or the links its pending intent sets. visit stops at its first true.
func (res *sharedResult) ownedSnapshotLinks(visit func(PersistedSnapshotRefLink) bool) bool {
	res.payloadMu.RLock()
	defer res.payloadMu.RUnlock()
	links, intent := res.snapshotLinksLocked()
	if intent != nil {
		links = intent.Links
	}
	for _, link := range links {
		if visit(link) {
			return true
		}
	}
	return false
}

// countUnpredictedLinks counts a copied row whose record names a snapshot its
// owner links don't: a held row like it would hold that snapshot's parts
// unread, since the capture reads a held row's record for its prefixes only
// when its owner links name a walked snapshot (copyLate). It should never
// count.
func (capture *HeldCapturedClosure) countUnpredictedLinks(row *capturedTransferRow) {
	for _, link := range row.record.SnapshotLinks {
		if link.RefKey == "" {
			continue
		}
		if !row.shared.ownedSnapshotLinks(func(owned PersistedSnapshotRefLink) bool { return owned.RefKey == link.RefKey }) {
			capture.unpredicted++
			return
		}
	}
}

// copyLate copies, once the selected chains are open, the record of a held
// row whose parts the bundle reads because it holds a snapshot a selected
// chain walked, and checks that the row is still as the walk found it, as
// copy and checkCopied check a row they copy. A row that changed, or can't
// be copied now, returns its error; the capture then runs again with the
// row copied in its copy (early), where a change blocks the roots that
// reach it.
func (capture *HeldCapturedClosure) copyLate(ctx context.Context, row *capturedTransferRow) error {
	c := capture.cache
	rec, err := c.captureHeldPersistedRecord(ctx, row.shared, row.imported, nil, &row.version)
	if err != nil {
		return err
	}
	if hook := c.testTransferCopied; hook != nil {
		hook(uint64(row.shared.id))
	}
	if hook := c.testCopyLate; hook != nil && hook(row.shared) {
		return nil
	}
	outputs, err := mapTransferredOutputs(rec)
	if err != nil {
		return err
	}
	if err := row.version.check(row.shared); err != nil {
		return err
	}
	read := c.readGraphAs(workExport)
	moved := c.rowMovedLocked(row)
	read.Unlock()
	if moved {
		return fmt.Errorf("%w: row %d ownership changed", ErrPersistStateNotReady, row.shared.id)
	}
	row.record, row.outputs, row.copied = rec, outputs, true
	capture.copiedRows++
	capture.countUnpredictedLinks(row)
	return nil
}

// rowMovedLocked reports whether a walked row no longer has the
// registration, attachment, frame, expiry or revisions the walk saw.
// Requires egraphMu.
func (c *Cache) rowMovedLocked(row *capturedTransferRow) bool {
	res := row.shared
	return c.resultsByID[res.id] != res || res.attachmentState() != resultAttachmentClean || res.loadResultCall() != row.frame || res.expiresAtUnix != row.expiry || res.transferRevision != row.transferRev || res.dependencyOwnershipRevision != row.dependencyRev || res.requiredSessionResourcesGen.Load() != row.requiredRev
}

// busyKind is what keeps a row from being captured now, as its state says
// after a capture found it busy.
func (res *sharedResult) busyKind() BusyKind {
	if res.attachmentState() != resultAttachmentClean {
		return BusyAttaching
	}
	lz := res.lazy.Load()
	if lz == nil {
		return BusyOther
	}
	lz.mu.Lock()
	defer lz.mu.Unlock()
	groups := []*lazyGroupState{&lz.whole}
	for _, group := range lz.partGroups {
		groups = append(groups, group)
	}
	kind := BusyOther
	for _, group := range groups {
		switch {
		case group.attempt != nil && group.attempt.waiters > 0:
			return BusyRunning
		case group.attempt != nil:
			kind = BusyAbandoned
		case group.syncPending && kind == BusyOther:
			kind = BusyBookkeeping
		}
	}
	return kind
}

type SelectedChain struct {
	Ordinal  TransferOrdinal
	Address  PersistedPartAddress
	Layers   []snapshots.ExportLayer
	Provider content.InfoReaderProvider
}
type SelectedChains struct {
	Entries []SelectedChain
	// Stats sum what exporting the chains took.
	Stats  snapshots.ExportStats
	refs   []snapshots.ImmutableRef
	chains []*snapshots.ExportChain
	once   sync.Once
	err    error
}

func (chains *SelectedChains) Release(ctx context.Context) error {
	if chains == nil {
		return nil
	}
	chains.once.Do(func() {
		ctx = context.WithoutCancel(ctx)
		for _, chain := range chains.chains {
			chains.err = errors.Join(chains.err, chain.Release(ctx))
		}
		for _, ref := range chains.refs {
			chains.err = errors.Join(chains.err, ref.Release(ctx))
		}
	})
	return chains.err
}
func selectedCapturedOutput(capture *HeldCapturedClosure, selected SelectedValueOutput) (*capturedTransferRow, CapturedCodecOutput, error) {
	if selected.Result == nil || selected.Result.cacheSharedResult() == nil {
		return nil, CapturedCodecOutput{}, fmt.Errorf("detached selected output")
	}
	row := capture.rows[selected.Result.cacheSharedResult().id]
	if row == nil {
		return nil, CapturedCodecOutput{}, fmt.Errorf("output not captured")
	}
	id, address, err := resolveSelectedRecord(uint64(row.shared.id), selected.Address, func(id uint64) (PersistedRecord, bool) {
		row := capture.rows[sharedResultID(id)]
		if row == nil || !row.copied {
			return PersistedRecord{}, false
		}
		return row.record, true
	})
	if err != nil {
		return nil, CapturedCodecOutput{}, err
	}
	row = capture.rows[sharedResultID(id)]
	key, err := partAddressKey(address)
	if err != nil {
		return nil, CapturedCodecOutput{}, err
	}
	for _, out := range row.outputs {
		candidate, _ := partAddressKey(out.Address)
		if candidate == key {
			return row, out, nil
		}
	}
	return nil, CapturedCodecOutput{}, fmt.Errorf("row %d has no selected part %s", row.shared.id, key)
}

// selectedFileEntry is the entry of a File, which travels as its own content
// in a chain of its own.
type selectedFileEntry struct {
	entry int
	ref   snapshots.ImmutableRef
	path  string
}

// SelectedChainsPlan is the chains of the selected outputs chosen and not yet
// built: each entry has the snapshot it exports, held, and nothing is built or
// pinned. It says which snapshots each chain walks (SnapshotIDs) before Open
// builds the layers, which takes most of an export's time. A plan not opened is
// released with Release.
type SelectedChainsPlan struct {
	// chains has the entries and the refs held for them, which Open's
	// SelectedChains releases.
	chains       *SelectedChains
	chainResults []uint64
	// files are the entries of Files, each of which travels as its own
	// content in a chain of its own; batched indexes the others, which open
	// as one export, with the refs they export.
	files     []selectedFileEntry
	batched   []int
	batchRefs []snapshots.ImmutableRef
	// sameFile is each File entry's that is the same path in the same
	// snapshot as an earlier one, by entry: it shares that one's chain.
	sameFile map[int]int
}

// PlanSelectedChains chooses the chains of the selected outputs, holding each
// completed output's snapshot. It builds nothing. It releases what it held
// when it fails.
func PlanSelectedChains(ctx context.Context, capture *HeldCapturedClosure, outputs []SelectedValueOutput) (_ *SelectedChainsPlan, rerr error) {
	plan := &SelectedChainsPlan{chains: &SelectedChains{}, sameFile: map[int]int{}}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, plan.Release(ctx))
		}
	}()
	firstFile := map[[2]string]int{}
	seen := map[string]bool{}
	for _, selected := range outputs {
		row, out, err := selectedCapturedOutput(capture, selected)
		if err != nil {
			return nil, err
		}
		key, _ := partAddressKey(out.Address)
		key = fmt.Sprintf("%d:%s", row.ordinal, key)
		if seen[key] {
			return nil, fmt.Errorf("duplicate selected output %s", key)
		}
		seen[key] = true
		if out.State != "completed" {
			continue
		}
		if capture.cache.snapshotManager == nil {
			return nil, fmt.Errorf("completed output has no snapshot manager")
		}
		ref, err := capture.cache.snapshotManager.GetBySnapshotID(ctx, out.SnapshotID, snapshots.NoUpdateLastUsed)
		if err != nil {
			return nil, err
		}
		plan.chains.refs = append(plan.chains.refs, ref)
		plan.chainResults = append(plan.chainResults, uint64(row.shared.id))
		plan.chains.Entries = append(plan.chains.Entries, SelectedChain{Ordinal: row.ordinal, Address: out.Address})
		// A File is its content: it travels as a chain of its own, not as
		// the filesystem it was taken from.
		if out.ValueKind == "file" && out.Value != nil {
			entry := len(plan.chains.Entries) - 1
			if first, ok := firstFile[[2]string{out.SnapshotID, out.Value.Path}]; ok {
				plan.sameFile[entry] = first
				continue
			}
			firstFile[[2]string{out.SnapshotID, out.Value.Path}] = entry
			plan.files = append(plan.files, selectedFileEntry{entry: entry, ref: ref, path: out.Value.Path})
			continue
		}
		plan.batched = append(plan.batched, len(plan.chains.Entries)-1)
		plan.batchRefs = append(plan.batchRefs, ref)
	}
	return plan, nil
}

// SnapshotIDs are the snapshots each entry's chain walks, by entry, root
// first: the keys of the chain's Prefixes once Open has built it. A File's
// chain has none.
func (plan *SelectedChainsPlan) SnapshotIDs(ctx context.Context) ([][]string, error) {
	ids := make([][]string, len(plan.chains.Entries))
	for i, entry := range plan.batched {
		snapshotIDs, err := plan.batchRefs[i].ChainSnapshotIDs(ctx)
		if err != nil {
			return nil, err
		}
		ids[entry] = snapshotIDs
	}
	return ids, nil
}

// Renumber gives each entry the ordinal its row has in capture now, which
// a capture that left out rows (keepRows) has changed.
func (plan *SelectedChainsPlan) Renumber(capture *HeldCapturedClosure) {
	for i := range plan.chains.Entries {
		plan.chains.Entries[i].Ordinal = capture.rows[sharedResultID(plan.chainResults[i])].ordinal
	}
}

// Release releases the snapshots the plan holds. Open returns the same
// SelectedChains the plan holds them in, which releases once, so releasing the
// plan and the chains Open returned is the same release.
func (plan *SelectedChainsPlan) Release(ctx context.Context) error {
	return plan.chains.Release(ctx)
}

// Open builds the plan's chains. The SelectedChains it returns holds what the
// plan held, and its Release releases it. Open releases it too when it fails.
func (plan *SelectedChainsPlan) Open(ctx context.Context, cfg config.RefConfig) (_ *SelectedChains, rerr error) {
	chains, chainResults := plan.chains, plan.chainResults
	files, batched, batchRefs, sameFile := plan.files, plan.batched, plan.batchRefs, plan.sameFile
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, chains.Release(ctx))
		}
	}()
	// opened holds each entry's chain.
	opened := make([]*snapshots.ExportChain, len(chains.Entries))
	// The other outputs' chains open as one export, so that their layers
	// build together and a layer they share builds once. Each chain's
	// profile op spans its own builds; the export's op spans the rest.
	var work *snapshots.ChainWork
	if wcprof.Enabled(ctx) {
		chainOps := make([]*wcprof.Op, len(batchRefs))
		work = &snapshots.ChainWork{
			Begin: func(ctx context.Context, i int) context.Context {
				chainCtx, op := profBeginChain(ctx, chains.Entries[batched[i]].Address)
				chainOps[i] = op
				return chainCtx
			},
			End: func(i int, blobBytes int64, err error) {
				profEndChain(chainOps[i], blobBytes, chainResults[batched[i]], err)
			},
		}
	}
	// The Files' chains build at once with that export and with each
	// other, up to the layer builds at once a chain may run: each is a
	// snapshot of its own, whose one layer builds under the same gate as
	// the export's. Every chain opened is the entry's from here, so a
	// failure releases it with the others.
	eg, egCtx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		batch, err := snapshots.ExportChains(egCtx, batchRefs, work, cfg)
		if err != nil {
			return err
		}
		for i, entry := range batched {
			opened[entry] = batch[i]
		}
		return nil
	})
	eg.Go(func() error {
		fileGroup, fileCtx := errgroup.WithContext(egCtx)
		fileGroup.SetLimit(int(max(int64(cfg.Builds.Workers), 1)))
		for _, file := range files {
			fileGroup.Go(func() error {
				_, unlabel := wcprof.WithCPUKind(fileCtx, wcprof.CPUKindExportLayers)
				defer unlabel()
				// One still waiting for a slot when another fails doesn't
				// begin.
				if err := fileCtx.Err(); err != nil {
					return err
				}
				chainCtx, chainOp := profBeginChain(fileCtx, chains.Entries[file.entry].Address)
				chain, err := file.ref.ExportFileChain(chainCtx, cfg, file.path)
				var blobBytes int64
				if chain != nil {
					blobBytes = chain.Stats.BlobBytes
				}
				profEndChain(chainOp, blobBytes, chainResults[file.entry], err)
				opened[file.entry] = chain
				return err
			})
		}
		return fileGroup.Wait()
	})
	err := eg.Wait()
	// From here the chains are the entries', in their order, as the
	// outputs read them. A chain two entries share releases once, and
	// counts once in the stats.
	for entry, first := range sameFile {
		opened[entry] = opened[first]
	}
	chains.chains = opened
	if err != nil {
		return nil, err
	}
	for i, chain := range opened {
		if _, shared := sameFile[i]; !shared {
			chains.Stats.Add(chain.Stats)
		}
		chains.Entries[i].Layers, chains.Entries[i].Provider = chain.Layers, chain.Provider
	}
	return chains, nil
}

// prefixServedByDelegation reports whether a part's route delegates to a
// parent part the bundle offers, keyed "ordinal:address" in offered: then
// delegation serves the part, and it gets no prefix output of its own. A part
// that delegates to a part the bundle doesn't offer still gets one.
func prefixServedByDelegation(route LazyOperationRoute, rows map[sharedResultID]*capturedTransferRow, offered map[string]bool) bool {
	if route.Delegation == nil {
		return false
	}
	parent := rows[sharedResultID(route.Delegation.ParentResultID)]
	if parent == nil {
		return false
	}
	key, err := partAddressKey(route.Delegation.Address)
	if err != nil {
		return false
	}
	return offered[fmt.Sprintf("%d:%s", parent.ordinal, key)]
}

type ExportedValues struct {
	Bundle ValueBundle
	Chains *SelectedChains
	// ChainTime is the wall time spent choosing and opening the selected
	// chains, which may compress a layer the first time it is exported.
	ChainTime time.Duration
	// Phases are where the capture's time went.
	Phases ExportPhases
	// Sources maps bundle ordinals to held source rows; it is not transported.
	Sources []ImportedValue
	// LeftOut are the selection's roots the bundle leaves out, in the
	// selection's order.
	LeftOut []LeftOutRoot
	// Rows are the rows the bundle carries, for KnownRows once the recipient
	// says whether it merged them.
	Rows ExportedRows
	// LeftOutHeld counts the known rows the bundle leaves out, nothing in it
	// standing on them (keepRows), and KeptEveryRow is why it left out
	// none though it could have: a bug, empty but for one.
	LeftOutHeld  int
	KeptEveryRow string
	// WalkedAgain counts the rows the recipient knew that the walk went
	// through all the same, a step below them not having run when they were
	// sent (ExportedRows.OverUnrun).
	WalkedAgain int
	// CopiedRows counts the records the capture copied over its passes:
	// those of the rows it carries in full, and of the held rows whose parts
	// it reads. UnpredictedLinks counts those of them that name a snapshot
	// their row's owner links don't, which should never happen (copyLate),
	// and LateMoved the held rows a late copy found changed since their
	// walk, each of which cost the export a pass.
	CopiedRows, UnpredictedLinks, LateMoved int
}

// LeftOutRoot is a selected root a capture left out because its closure
// reaches a row it couldn't capture: Index is the root's position in the
// selection's Roots, Row that row's number, and Err its error. A row that
// can't be captured now reports ErrPersistStateNotReady, and Kind says what
// keeps it busy; any other error refuses the root, with no Kind.
type LeftOutRoot struct {
	Index int
	Row   uint64
	Kind  BusyKind
	Err   error
	// Busy are all the busy rows the root's closure reaches, by number,
	// each with what keeps it busy: Row is one of them, when Kind is set.
	Busy []BusyRow
}

// BusyRow is a row a capture found busy, what keeps it busy, and the
// capture's own error for it: which check found it busy, such as a change to
// the row during the capture.
type BusyRow struct {
	Row  uint64
	Kind BusyKind
	Err  error
}

// BusyKind is what keeps a row from being captured now.
type BusyKind string

const (
	// BusyRunning: an evaluation of the row is running, with a caller
	// waiting for it.
	BusyRunning BusyKind = "running"
	// BusyAbandoned: an evaluation of the row is still running with no
	// caller waiting for it: canceled, and not yet returned.
	BusyAbandoned BusyKind = "abandoned"
	// BusyBookkeeping: the row's evaluation succeeded, but its cache-side
	// bookkeeping didn't; only a later evaluation retries it.
	BusyBookkeeping BusyKind = "bookkeeping"
	// BusyAttaching: the row's dependencies are still being attached.
	BusyAttaching BusyKind = "attaching"
	// BusyOther: anything else, such as a guard its value holds or a change
	// to the row during the capture.
	BusyOther BusyKind = "other"
)

// RootsLeftOutError is a capture's error when it left out every root of
// its selection, or any root of a selection of EveryRoot: none was
// consumed.
type RootsLeftOutError struct {
	Roots []LeftOutRoot
}

func (err *RootsLeftOutError) Error() string {
	if len(err.Roots) == 1 {
		return err.Roots[0].Err.Error()
	}
	return fmt.Sprintf("%d roots left out: %v", len(err.Roots), err.Roots[0].Err)
}

// Unwrap is every left-out root's error, so that errors.Is finds
// ErrPersistStateNotReady when any root was busy.
func (err *RootsLeftOutError) Unwrap() []error {
	errs := make([]error, len(err.Roots))
	for i, root := range err.Roots {
		errs[i] = root.Err
	}
	return errs
}

// ExportPhases are where a capture that succeeded spent its time.
type ExportPhases struct {
	// WalkWait is the wait for the cache's graph lock, and Walk the walk of
	// the closure under it, which blocks lookups and installs meanwhile,
	// each summed over the captures. Every phase sums every pass, those an
	// export ran again included (copyLate).
	WalkWait time.Duration
	Walk     time.Duration
	// Copy is copying the closure's records, and Bundle checking them and
	// building the bundle of the kept roots' rows.
	Copy   time.Duration
	Bundle time.Duration
	// The bundle phase's steps, summed over its passes: holding the known
	// rows, checking the copied records, settling the roots, deriving the
	// values that name the held rows, and building the bundle's values.
	// BundlePasses counts the captures, one for each pass of the export
	// (copyLate).
	BundleKnown   time.Duration
	BundleCheck   time.Duration
	BundleSettle  time.Duration
	BundleRecipes time.Duration
	BundleValues  time.Duration
	BundlePasses  int
	// BundleKeep is leaving out of the capture the known rows nothing in its
	// bundle stands on (keepRows), once the chains are chosen and before the
	// bundle's values are built.
	BundleKeep time.Duration
}

// settle decides which selected roots the capture sends: those whose
// closure reaches no blocked row. Each other root is left out, with the
// blocked row it reaches; of several, the lowest-numbered. The closure then
// holds the kept roots' rows only, renumbered in dependency order, and the
// selected outputs on them. An output on a row only left-out roots reach is
// left out with them; one outside the closure is left out on request, and
// refuses the selection otherwise.
func (capture *HeldCapturedClosure) settle(selection ValueSelection) ([]LeftOutRoot, error) {
	// cause is the blocked row a row reaches, if any, memoized: rows share
	// most of their closures.
	causes := map[sharedResultID]*blockedRow{}
	var cause func(sharedResultID) *blockedRow
	cause = func(id sharedResultID) *blockedRow {
		if b, ok := capture.blocked[id]; ok {
			return &b
		}
		if c, done := causes[id]; done {
			return c
		}
		causes[id] = nil
		var found *blockedRow
		if row := capture.rows[id]; row != nil {
			for _, child := range row.children {
				if c := cause(child); c != nil && (found == nil || c.row < found.row) {
					found = c
				}
			}
		}
		causes[id] = found
		return found
	}
	var leftOut []LeftOutRoot
	keep := map[sharedResultID]bool{}
	var mark func(sharedResultID)
	mark = func(id sharedResultID) {
		if keep[id] {
			return
		}
		keep[id] = true
		for _, child := range capture.rows[id].children {
			mark(child)
		}
	}
	var kept []capturedRoot
	for i, root := range capture.selected {
		b := root.err
		if b == nil {
			b = cause(root.row.id)
		}
		if b != nil {
			leftOut = append(leftOut, LeftOutRoot{Index: i, Row: uint64(b.row), Kind: b.kind, Err: b.err, Busy: capture.busyBelow(root)})
			continue
		}
		mark(root.row.id)
		kept = append(kept, root)
	}
	order := make([]*capturedTransferRow, 0, len(keep))
	rows := make(map[sharedResultID]*capturedTransferRow, len(keep))
	for _, row := range capture.order {
		if keep[row.shared.id] {
			row.ordinal = TransferOrdinal(len(order) + 1)
			order = append(order, row)
			rows[row.shared.id] = row
		}
	}
	for id, row := range capture.rows {
		if !keep[id] {
			capture.dropped = append(capture.dropped, row)
		}
	}
	held := capture.rows
	capture.rows, capture.order = rows, order
	capture.roots = nil
	for _, root := range kept {
		capture.roots = append(capture.roots, TransferredRoot{Ordinal: rows[root.row.id].ordinal, ExpiresAtUnix: root.expiry})
	}
	return leftOut, capture.settleOutputs(selection, held)
}

// busyBelow are the busy rows a left-out root's closure reaches: the rows
// blocked by their own capture, with a busy kind, by number.
func (capture *HeldCapturedClosure) busyBelow(root capturedRoot) []BusyRow {
	var busy []BusyRow
	visited := map[sharedResultID]bool{}
	var visit func(sharedResultID)
	visit = func(id sharedResultID) {
		if visited[id] {
			return
		}
		visited[id] = true
		if b, ok := capture.blocked[id]; ok && b.row == id && b.kind != "" {
			busy = append(busy, BusyRow{Row: uint64(id), Kind: b.kind, Err: b.err})
		}
		children := capture.unheld[id]
		if row := capture.rows[id]; row != nil {
			children = row.children
		}
		for _, child := range children {
			visit(child)
		}
	}
	if root.err != nil && root.err.kind != "" {
		busy = append(busy, BusyRow{Row: uint64(root.err.row), Kind: root.err.kind, Err: root.err.err})
	}
	visit(root.row.id)
	slices.SortFunc(busy, func(x, y BusyRow) int { return cmp.Compare(x.Row, y.Row) })
	return slices.CompactFunc(busy, func(x, y BusyRow) bool { return x.Row == y.Row })
}

// settleOutputs keeps the selected outputs on the kept roots' rows. One on a
// row the walk held or blocked for left-out roots only is left out with
// them; one outside the closure is left out on request, and refuses the
// selection otherwise.
func (capture *HeldCapturedClosure) settleOutputs(selection ValueSelection, held map[sharedResultID]*capturedTransferRow) error {
	for _, output := range selection.Outputs {
		if output.Result == nil || output.Result.cacheSharedResult() == nil {
			return fmt.Errorf("selected output lies outside captured closure")
		}
		res := output.Result.cacheSharedResult()
		if row := capture.rows[res.id]; row != nil && row.shared == res {
			capture.outputs = append(capture.outputs, output)
			continue
		}
		if row := held[res.id]; row != nil && row.shared == res {
			continue
		}
		if _, blocked := capture.blocked[res.id]; blocked {
			continue
		}
		// One below a root left out before its walk lies outside the
		// walk, and is left out with it.
		if !selection.LeaveOutOutputsOutsideClosure && !capture.unwalked {
			return fmt.Errorf("selected output lies outside captured closure")
		}
	}
	return nil
}

// captureCopied holds the selected closure, holds the rows its recipient
// knows (holdKnownRows), and copies the records it reads, those of early too,
// adding the copy's time to phases. A capture that fails is released.
func (c *Cache) captureCopied(ctx context.Context, selection ValueSelection, early map[sharedResultID]bool, phases *ExportPhases) (*HeldCapturedClosure, error) {
	capture, err := c.holdTransferClosure(ctx, selection)
	if err != nil {
		return nil, err
	}
	capture.early = early
	knownStart := time.Now()
	capture.holdKnownRows(selection)
	copyStart := time.Now()
	phases.BundleKnown += copyStart.Sub(knownStart)
	err = capture.copy(ctx, selection)
	copied := time.Now()
	phases.Copy += copied.Sub(copyStart)
	profCopy(ctx, copyStart, copied, err)
	phases.WalkWait += capture.walkWait
	phases.Walk += capture.walk
	if err != nil {
		return nil, errors.Join(err, capture.Release(ctx))
	}
	return capture, nil
}

// deriveHeldValues gives each of the capture's held rows the V it is named
// by, where that is its frame's recipe digest. Deriving can read the cache,
// so it runs outside egraphMu; a frame's recipe is derived once.
func (capture *HeldCapturedClosure) deriveHeldValues() error {
	for _, row := range capture.order {
		if !row.held || row.v != "" {
			continue
		}
		recipe, err := row.frame.deriveRecipeDigest(capture.cache)
		if err != nil {
			return fmt.Errorf("held row %d value: %w", row.shared.id, err)
		}
		row.v = recipe
	}
	return nil
}

// holdKnownRows makes each walked row of an export that selects outputs a
// held row when the selection's Known knows it, as the walk found it. A held
// row carries no record in the bundle, but
// keeps its links to the rows below it, which go with it, and its parts: a
// selected part, a chain prefix and an owner sit on it or name it as they
// would on the row in full, and the Cloud checks its parts against its own
// copy of the row. So the copy reads a held row's record only for its parts
// (copy). A blocked row isn't held: it stays blocked.
func (capture *HeldCapturedClosure) holdKnownRows(selection ValueSelection) {
	known := selection.Known
	if known == nil || len(selection.Outputs) == 0 {
		return
	}
	for _, row := range capture.order {
		id := row.shared.id
		if row.held {
			continue
		}
		if _, blocked := capture.blocked[id]; blocked {
			continue
		}
		knows, sentOverUnrun := known.lookup(uint64(id), RowRevision{Replacements: row.replacements, Transfer: row.transferRev, Dependencies: row.dependencyRev})
		if !knows {
			continue
		}
		row.held, row.knownHeld, row.sentOverUnrun = true, true, sentOverUnrun
	}
}

// checkRecords checks each copied record as the bundle will carry it: its
// references, its normalization and its payload, the normalized payloads'
// references walked once (normalizeCheckedTransferRecord). One that fails
// refuses the roots that reach its row. For a store (ForStore), it reads the
// record's parts too, from the check's decodes of its payloads.
func (capture *HeldCapturedClosure) checkRecords(forStore bool) {
	for _, row := range capture.order {
		if _, blocked := capture.blocked[row.shared.id]; blocked || row.held {
			continue
		}
		if _, err := VisitEncodedReferences(row.record, func(ref *PersistedRef) error {
			if ref.RecipeID == nil && (ref.Kind == PersistedRefChild || ref.Kind == PersistedRefCall) && !slices.Contains(row.deps, ref.ResultID) {
				return fmt.Errorf("reference %s to %d is not a direct dependency", ref.Path, ref.ResultID)
			}
			return nil
		}); err != nil {
			capture.block(row.shared.id, "", fmt.Errorf("row %d: %w", row.shared.id, err))
			continue
		}
		memos := payloadMemos{}
		normalized, err := normalizeCheckedTransferRecord(row.record, row.deps, memos)
		if err == nil && forStore {
			var parts TransferredRecordParts
			parts, err = transferredPartsOf(normalized, memos)
			row.parts = &parts
		}
		if err != nil {
			capture.block(row.shared.id, BusyOther, fmt.Errorf("row %d: %w", row.shared.id, err))
			continue
		}
		row.transfer = normalized
	}
}

// WithExportedValues captures the selected closure and lends it to consume.
// It is a capture and never waits. It leaves out each root whose closure
// reaches a row it can't capture now, one with a task in flight (an
// evaluation or a part installation), or a row whose record it
// refuses, and lends consume the bundle of the others, naming the roots it
// left out (ExportedValues.LeftOut): the caller asks for those again later.
// With every root left out, or any root of a selection of EveryRoot, it
// consumes nothing and returns a RootsLeftOutError. It sends each row its
// Known knows as a held row; in a selection of outputs, a held row keeps its
// links to the rows below it and its parts (holdKnownRows), and its record is
// read only for its parts (copy).
func (c *Cache) WithExportedValues(ctx context.Context, selection ValueSelection, cfg config.RefConfig, consume func(context.Context, *ExportedValues) error) error {
	ctx = withCacheWork(ctx, workExport)
	op, err := c.beginCacheOperation()
	if err != nil {
		return err
	}
	defer op.finish(false)
	if consume == nil {
		return fmt.Errorf("nil transfer consumer")
	}
	// A held row whose parts the bundle reads once the chains are open, and
	// that changed since the walk, is copied in the copy of the export's
	// next pass, as every row it reads otherwise is: a change found there
	// blocks the roots that reach it (copyLate). Each pass copies more rows
	// there, so this ends.
	var passes exportPasses
	for {
		moved, err := c.exportPass(ctx, selection, cfg, &passes, consume)
		if err != nil || len(moved) == 0 {
			return err
		}
		if passes.early == nil {
			passes.early = map[sharedResultID]bool{}
		}
		for _, id := range moved {
			passes.early[id] = true
		}
		passes.lateMoved += len(moved)
	}
}

// exportPasses is what an export's passes share: where their time went, the
// rows they copy in their copy whatever reads them, and their counts.
type exportPasses struct {
	phases    ExportPhases
	early     map[sharedResultID]bool
	chainTime time.Duration
	// copiedRows, unpredicted and lateMoved sum the passes' captures'
	// (HeldCapturedClosure), and the rows found changed by a late copy.
	copiedRows, unpredicted, lateMoved int
}

// count adds a capture's counts to the passes'.
func (passes *exportPasses) count(capture *HeldCapturedClosure) {
	passes.copiedRows += capture.copiedRows
	passes.unpredicted += capture.unpredicted
}

// exportPass is one pass of WithExportedValues: it captures, chooses the
// chains of the outputs, leaves out the known rows nothing in the bundle
// stands on, builds the bundle and the chains, and lends them to consume,
// unless a held row it copies late, once the chains are chosen, changed since
// its walk: it then consumes nothing and returns those rows, for the next
// pass to copy early.
//
//nolint:gocyclo // one step per export phase over the held closure; splitting hides the order of the steps
func (c *Cache) exportPass(ctx context.Context, selection ValueSelection, cfg config.RefConfig, passes *exportPasses, consume func(context.Context, *ExportedValues) error) (moved []sharedResultID, rerr error) {
	phases := &passes.phases
	knownBefore := phases.BundleKnown
	capture, err := c.captureCopied(ctx, selection, passes.early, phases)
	if err != nil {
		return nil, err
	}
	// Holding the known rows is the bundle phase's first step, though it
	// runs before the copy, which it tells what to read.
	bundleNS := phases.BundleKnown - knownBefore
	phases.BundlePasses++
	passStart := time.Now()
	_, bundleOp := wcprof.BeginOp(ctx, wcprof.OpKindRemoteCache, "remotecache.export.bundle", wcprof.OpOpts{})
	capture.checkRecords(selection.ForStore)
	checked := time.Now()
	phases.BundleCheck += checked.Sub(passStart)
	leftOut, err := capture.settle(selection)
	settled := time.Now()
	phases.BundleSettle += settled.Sub(checked)
	if err == nil {
		err = capture.deriveHeldValues()
		phases.BundleRecipes += time.Since(settled)
	}
	if err != nil {
		bundleOp.EndErr(err)
		passes.count(capture)
		return nil, errors.Join(err, capture.Release(ctx))
	}
	defer func() { rerr = errors.Join(rerr, capture.Release(ctx)) }()
	if len(capture.roots) == 0 || (selection.EveryRoot && len(leftOut) > 0) {
		err = &RootsLeftOutError{Roots: leftOut}
		bundleOp.EndErr(err)
		return nil, err
	}
	// excluded is the time of this pass's bundle phase that other phases
	// count: choosing the chains, and the late copy.
	var excluded time.Duration
	finishBundle := func(err error) {
		phases.Bundle += bundleNS + time.Since(passStart) - excluded
		bundleOp.EndErr(err)
	}
	// The chains of the outputs are chosen now and built after the rows the
	// bundle carries are decided: the snapshots a chain walks tell which known
	// rows a part of the bundle stands on, and the rows it leaves out aren't
	// held while the layers build, which takes most of an export's time.
	planStart := time.Now()
	plan, err := PlanSelectedChains(ctx, capture, capture.outputs)
	if err != nil {
		passes.count(capture)
		finishBundle(err)
		return nil, err
	}
	defer func() {
		if plan != nil {
			rerr = errors.Join(rerr, plan.Release(ctx))
		}
	}()
	lineage, err := plan.SnapshotIDs(ctx)
	if err != nil {
		passes.count(capture)
		finishBundle(err)
		return nil, err
	}
	passes.chainTime += time.Since(planStart)
	excluded += time.Since(planStart)
	// walkedBy are the chains that walk each snapshot, in their order.
	walkedBy := map[string][]int{}
	for i, snapshotIDs := range lineage {
		for _, snapshotID := range snapshotIDs {
			walkedBy[snapshotID] = append(walkedBy[snapshotID], i)
		}
	}
	// A held row holding a snapshot a selected chain walked has parts the
	// bundle offers as the chain's prefixes: its record is read for them now.
	// One that changed since its walk ends this pass.
	lateStart := time.Now()
	for _, row := range capture.order {
		if !row.held || row.copied || !row.shared.ownedSnapshotLinks(func(link PersistedSnapshotRefLink) bool { return len(walkedBy[link.RefKey]) > 0 }) {
			continue
		}
		if err := capture.copyLate(ctx, row); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				passes.count(capture)
				finishBundle(cause)
				return nil, cause
			}
			moved = append(moved, row.shared.id)
		}
	}
	phases.Copy += time.Since(lateStart)
	excluded += time.Since(lateStart)
	passes.count(capture)
	if len(moved) > 0 {
		finishBundle(nil)
		return moved, nil
	}
	// Of the known rows, the bundle carries only those something in it
	// stands on, a needed held row linking past those on the way down. The
	// rows left out are released, and never built into values. The selected
	// outputs are found first: the rows on an output's way down may go.
	selectedOutputs, err := capture.resolveOutputs()
	if err != nil {
		finishBundle(err)
		return nil, err
	}
	owners, routes := newOwnerRows(capture), partRoutes{}
	keepStart := time.Now()
	leftOutHeld, keptAll := 0, ""
	if !c.testKeepEveryKnownRow && slices.ContainsFunc(capture.order, func(row *capturedTransferRow) bool { return row.held }) {
		needed, outputOwners, err := capture.neededRows(selectedOutputs, plan.chains.Entries, func(snapshotID string) []int { return walkedBy[snapshotID] }, owners, routes)
		if err != nil {
			finishBundle(err)
			return nil, err
		}
		leftOutHeld, keptAll = capture.keepRows(ctx, needed, outputOwners)
		owners.forgetLeftOut()
		plan.Renumber(capture)
	}
	phases.BundleKeep = time.Since(keepStart)
	relocate := func(ref *PersistedRef) error {
		if ref.RecipeID != nil || ref.ResultID == 0 {
			return nil
		}
		row := capture.rows[sharedResultID(ref.ResultID)]
		if row == nil {
			return fmt.Errorf("reference %d outside captured closure", ref.ResultID)
		}
		ref.ResultID = uint64(row.ordinal)
		return nil
	}
	// The bundle has a value for every row of the capture, and a capture of
	// the known rows below its roots has tens of thousands: appending them to
	// a slice one at a time allocated several times what they take, and held
	// two copies of them while it grew.
	valuesStart := time.Now()
	bundle := ValueBundle{Roots: capture.roots, Rows: make([]TransferredValue, 0, len(capture.order))}
	readSteps := map[*ReadPlan]json.RawMessage{}
	ids := bundleIdentities{capture: capture}
	for _, row := range capture.order {
		if row.held {
			value := TransferredValue{Ordinal: row.ordinal, Number: uint64(row.shared.id), Replacements: row.replacements, ExpiresAtUnix: row.expiry, Held: &HeldRow{V: row.v, Unbound: row.unbound}}
			// A row the walk stopped at has no dependencies here: it stands
			// for its closure. One it walked through, or one held after its
			// copy, keeps its links to the rows below it, those it links to if
			// the capture left out the rows nothing stands on.
			deps := row.deps
			if capture.linked {
				deps = row.links
			}
			for _, id := range deps {
				value.Deps = append(value.Deps, capture.rows[sharedResultID(id)].ordinal)
			}
			bundle.Rows = append(bundle.Rows, value)
			continue
		}
		// The record goes as the engine holds it, without its offers,
		// naming itself and its references by the engine's numbers, which
		// the receiver maps (transferSenderNumbers); its references were
		// checked against its dependencies when it was normalized
		// (checkRecords), and every dependency is a row of the bundle.
		value := TransferredValue{Ordinal: row.ordinal, Number: uint64(row.shared.id), Replacements: row.replacements, Record: row.transfer, ExpiresAtUnix: row.expiry, Run: row.run, RunOfImage: row.runOfImage, Parts: row.parts, Reads: c.transferredReads(row.reads, readSteps)}
		if selection.ForStore {
			identity, err := ids.plan(row, value)
			if err != nil {
				err = fmt.Errorf("row %d: %w", row.shared.id, err)
				finishBundle(err)
				return nil, err
			}
			value.About = aboutOf(row.transfer, *row.parts, identity)
		}
		for _, id := range row.deps {
			value.Deps = append(value.Deps, capture.rows[sharedResultID(id)].ordinal)
		}
		bundle.Rows = append(bundle.Rows, value)
	}
	// An export that runs again keeps the time its earlier passes spent.
	phases.BundleValues += time.Since(valuesStart)
	finishBundle(nil)
	chainStart := time.Now()
	chainsCtx, chainsOp := wcprof.BeginOp(ctx, wcprof.OpKindRemoteCache, "remotecache.export.chains", wcprof.OpOpts{})
	chains, err := plan.Open(chainsCtx, cfg)
	// The chains hold what the plan did, and release it, as when Open fails.
	plan = nil
	chainsOp.EndErr(err)
	passes.chainTime += time.Since(chainStart)
	if err != nil {
		return nil, err
	}
	defer func() { rerr = errors.Join(rerr, chains.Release(ctx)) }()
	// withOwner gives an output with a chain the owner of its offer: the
	// services it binds and the session resources its row's closure needs,
	// relocated to ordinals.
	withOwner := func(row *capturedTransferRow, output *TransferredOutput, value *SnapshotValue) error {
		ids, err := owners.of(row, value)
		if err != nil {
			return err
		}
		offer := PersistedPartOffer{Address: output.Address, Value: *value, Owner: PersistedOfferOwner{DependencyIDs: ids}}
		if err := visitPersistedPartOffer(&offer, nil, relocate); err != nil {
			return err
		}
		wire := WirePartValue(offer.Value)
		output.Value, output.Owner = &wire, &offer.Owner
		return nil
	}
	selected := map[string]bool{}
	// carriedBy names, for each of the chains, the bundle's output that
	// carries it, if one does: a prefix of the chain names it. entryOf is
	// the first chain of each selected output, by ordinal and part, and
	// prefixesOf the chains that walked each snapshot to a prefix of layers,
	// in their order, as planned: the rows the bundle carries are those the
	// plan's snapshots tell (walkedBy). A File whose content isn't its own,
	// as a symlink's, is exported as its snapshot's whole chain, whose
	// snapshots the plan doesn't name, so they are no part's prefix.
	carriedBy := make([]*ChainPrefix, len(chains.Entries))
	entryOf := chainEntryOf(chains.Entries)
	prefixesOf := map[string][]int{}
	for i := range chains.Entries {
		for snapshotID, n := range chains.chains[i].Prefixes {
			if n > 0 && slices.Contains(walkedBy[snapshotID], i) {
				prefixesOf[snapshotID] = append(prefixesOf[snapshotID], i)
			}
		}
	}
	for _, resolved := range selectedOutputs {
		row, out := resolved.row, resolved.out
		key, _ := partAddressKey(out.Address)
		selected[outputKey(row.ordinal, key)] = true
		output := TransferredOutput{Ordinal: row.ordinal, Address: out.Address, State: out.State}
		if i, ok := entryOf[outputKey(row.ordinal, key)]; ok {
			output.Chain = &OfferedChain{Layers: chains.Entries[i].Layers}
			carriedBy[i] = &ChainPrefix{Ordinal: row.ordinal, Address: out.Address}
		}
		if output.Chain != nil {
			if err := withOwner(row, &output, out.Value); err != nil {
				return nil, err
			}
		} else if out.Value != nil {
			value := *out.Value
			value.Services = slices.Clone(value.Services)
			for i := range value.Services {
				id := value.Services[i].ServiceResultID
				ref := PersistedRef{ResultID: id}
				if err := relocate(&ref); err != nil {
					return nil, err
				}
				value.Services[i].ServiceResultID = ref.ResultID
			}
			wire := WirePartValue(value)
			output.Value = &wire
		}
		bundle.Outputs = append(bundle.Outputs, output)
	}
	// Every other complete part of the closure whose snapshot a selected
	// chain walked is a prefix of that chain (design 6.1): an output too,
	// whose layers the selected chain already carries, so it opens no
	// snapshot and needs no upload of its own. It names the first such chain
	// an output of the bundle carries, instead of carrying the layers again;
	// when none does, it carries the first one's layers itself. A part whose
	// route delegates to a parent part the bundle offers gets none:
	// delegation serves it. Parents come before their children in the
	// capture's order.
	offered := map[string]bool{}
	for _, output := range bundle.Outputs {
		if output.Chain != nil {
			key, _ := partAddressKey(output.Address)
			offered[outputKey(output.Ordinal, key)] = true
		}
	}
	err = capture.prefixParts(func(snapshotID string) []int { return prefixesOf[snapshotID] }, selected, offered, routes, func(row *capturedTransferRow, out CapturedCodecOutput, walked []int) error {
		var layers []snapshots.ExportLayer
		var prefix *ChainPrefix
		for _, i := range walked {
			n := chains.chains[i].Prefixes[out.SnapshotID]
			if carriedBy[i] != nil {
				prefix = &ChainPrefix{Ordinal: carriedBy[i].Ordinal, Address: carriedBy[i].Address, Layers: n}
				break
			}
			if layers == nil {
				layers = chains.Entries[i].Layers[:n]
			}
		}
		output := TransferredOutput{Ordinal: row.ordinal, Address: out.Address, State: out.State, Prefix: prefix}
		if prefix == nil {
			output.Chain = &OfferedChain{Layers: layers}
		}
		if err := withOwner(row, &output, out.Value); err != nil {
			return err
		}
		bundle.Outputs = append(bundle.Outputs, output)
		key, _ := partAddressKey(out.Address)
		offered[outputKey(row.ordinal, key)] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	order := capture.order
	sources := make([]ImportedValue, len(order))
	rows := ExportedRows{Full: make(map[uint64]RowRevision, len(order))}
	for i, row := range order {
		sources[i] = ImportedValue{Ordinal: row.ordinal, ResultID: uint64(row.shared.id)}
		if row.overUnrun {
			if rows.OverUnrun == nil {
				rows.OverUnrun = map[uint64]bool{}
			}
			rows.OverUnrun[uint64(row.shared.id)] = true
		}
		if row.held {
			rows.Held = append(rows.Held, uint64(row.shared.id))
			continue
		}
		rows.Full[uint64(row.shared.id)] = RowRevision{Replacements: row.replacements, Transfer: row.transferRev, Dependencies: row.dependencyRev}
	}
	profExportedParts(ctx, bundle, sources)
	return nil, consume(ctx, &ExportedValues{Bundle: bundle, Chains: chains, ChainTime: passes.chainTime, Phases: *phases, CopiedRows: passes.copiedRows, UnpredictedLinks: passes.unpredicted, LateMoved: passes.lateMoved, Sources: sources, LeftOut: leftOut, Rows: rows, LeftOutHeld: leftOutHeld, KeptEveryRow: keptAll, WalkedAgain: capture.walkedAgain})
}

// rowGraph is the graph that decides which known rows a bundle carries
// (heldRowLinks, reachedRows): its rows by index, an index being the row's
// ordinal less one, and the edges a walk of its roots follows. An export's
// capture makes one, and a test makes one of a built bundle, so that the same
// code decides for both.
type rowGraph struct {
	// held marks the held rows.
	held []bool
	// deps are each row's dependencies: those of a row in full, which it
	// keeps, and those a held row has before the links it keeps are chosen.
	deps [][]int
	// roots are the rows of the roots, in their order.
	roots []int
	// owners are the rows each row's offers and its outputs' owners name,
	// which the bundle's check walks with the links (checkValueBundle).
	owners [][]int
}

// heldRowLinks returns, by index, the links each held row of graph keeps: its
// children that are needed, and links to needed rows further below it, the
// fewest that keep each root reaching every needed row it reached in the
// graph as it is. A row in full keeps all of its dependencies, and has no
// links here.
//
// A held row that isn't needed, a link on the way down to something needed,
// is then reached by nothing, and leaves the bundle. A row in full has only
// needed children, its dependencies, so every chain of such rows starts
// below a needed held row, and a link from one of those to the needed row
// at the chain's bottom stands in for the chain. A held row's links are no
// dependencies of the recipient's entry, which keeps its own
// (keepRows), so a link to a row further below says nothing a recipient
// reads otherwise. A needed row that lost a root is linked from
// the needed held row above it that gives it the most of the roots it lost,
// in turn, so that the bundle's live closure (liveClosure) for any set of
// its roots is the one it had.
//
// Roots are followed through dependencies alone: the Cloud drops a bundle's
// outputs and offers before it walks the roots' closure again
// (checkValueMerge), so a row an output's owner names has to be reached
// through dependencies all the same, as the links it went by did.
//
// Each row left out keeps, as where links past it can come from, only the
// needed held rows above it that its roots need, at most one a root, so
// what the walk holds grows with the rows and the roots, not with the paths.
func heldRowLinks(graph rowGraph, needed []bool) [][]int {
	n := len(graph.held)
	links := make([][]int, n)
	leaving := false
	for i := range links {
		if !graph.held[i] {
			continue
		}
		leaving = leaving || !needed[i]
		for _, j := range graph.deps[i] {
			if needed[j] {
				links[i] = append(links[i], j)
			}
		}
	}
	if !leaving || len(graph.roots) == 0 {
		return links
	}
	order, acyclic := bundleRowsTopDown(graph.deps)
	if !acyclic {
		// The recipient refuses a cycle (bundleClosure); the bundle goes with
		// every held row's links, for its check to say so.
		for i := range links {
			if graph.held[i] {
				links[i] = graph.deps[i]
			}
		}
		return links
	}
	parents := make([][]int, n)
	for i, below := range graph.deps {
		for _, j := range below {
			parents[j] = append(parents[j], i)
		}
	}
	reached := newRootSets(n, graph.roots)
	reached.pass(order, graph.deps)
	kept := newRootSets(n, graph.roots)
	// via are, for each row left out, the needed held rows above it that
	// together hold every root it was reached from.
	via := make([][]int, n)
	for _, i := range order {
		var pool []int
		for _, p := range parents[i] {
			switch {
			case !needed[p]:
				pool = append(pool, via[p]...)
			case graph.held[p]:
				pool = append(pool, p)
			}
		}
		if !needed[i] {
			via[i] = kept.cover(reached, i, pool)
			continue
		}
		for {
			best := kept.bestCover(reached, i, pool)
			if best < 0 {
				break
			}
			links[best] = append(links[best], i)
			kept.add(i, best)
		}
		// The kept links pass the roots on.
		below := graph.deps[i]
		if graph.held[i] {
			below = links[i]
		}
		for _, j := range below {
			kept.add(j, i)
		}
	}
	for i := range links {
		if len(links[i]) > 1 {
			slices.Sort(links[i])
			links[i] = slices.Compact(links[i])
		}
	}
	return links
}

// rootSets are, for each row of a graph by index, the graph's roots it is
// reached from, one bit a root.
type rootSets struct {
	words int
	bits  []uint64
}

// newRootSets returns the sets of n rows, each holding only itself, if it is
// one of the roots.
func newRootSets(n int, roots []int) rootSets {
	sets := rootSets{words: (len(roots) + 63) / 64}
	sets.bits = make([]uint64, n*sets.words)
	for k, i := range roots {
		sets.bits[i*sets.words+k/64] |= 1 << (k % 64)
	}
	return sets
}

// row returns row i's set.
func (sets rootSets) row(i int) []uint64 {
	return sets.bits[i*sets.words : (i+1)*sets.words]
}

// add adds from's roots to row i's.
func (sets rootSets) add(i, from int) {
	to, src := sets.row(i), sets.row(from)
	for w := range to {
		to[w] |= src[w]
	}
}

// pass gives each row, in order, every root of the rows it is walked from.
func (sets rootSets) pass(order []int, walks [][]int) {
	for _, i := range order {
		for _, j := range walks[i] {
			sets.add(j, i)
		}
	}
}

// bestCover returns, of candidates, the row that would give row i the most
// of the roots it had in reached and lacks in sets, or -1 when none gives
// any.
func (sets rootSets) bestCover(reached rootSets, i int, candidates []int) int {
	had, has := reached.row(i), sets.row(i)
	best, bestGain := -1, 0
	for _, a := range candidates {
		from := sets.row(a)
		gain := 0
		for w := range had {
			gain += bits.OnesCount64(had[w] &^ has[w] & from[w])
		}
		if gain > bestGain {
			best, bestGain = a, gain
		}
	}
	return best
}

// cover returns, of candidates, rows that together hold every root row i
// had in reached, as sets holds them, chosen as bestCover chooses, without
// changing row i's set: the needed rows above a row left out that a link
// past it can come from.
func (sets rootSets) cover(reached rootSets, i int, candidates []int) []int {
	had := reached.row(i)
	has := make([]uint64, sets.words)
	var chosen []int
	for {
		best, bestGain := -1, 0
		for _, a := range candidates {
			from := sets.row(a)
			gain := 0
			for w := range had {
				gain += bits.OnesCount64(had[w] &^ has[w] & from[w])
			}
			if gain > bestGain {
				best, bestGain = a, gain
			}
		}
		if best < 0 {
			return chosen
		}
		chosen = append(chosen, best)
		for w, b := range sets.row(best) {
			has[w] |= b
		}
	}
}

// bundleRowsTopDown returns the rows of a bundle's graph, by index, each
// before every row it goes to (walks), and whether the graph has no cycle.
func bundleRowsTopDown(walks [][]int) ([]int, bool) {
	n := len(walks)
	state := make([]uint8, n)
	order := make([]int, 0, n)
	acyclic := true
	var visit func(int)
	visit = func(i int) {
		switch state[i] {
		case 1:
			acyclic = false
			return
		case 2:
			return
		}
		state[i] = 1
		for _, j := range walks[i] {
			visit(j)
		}
		state[i] = 2
		order = append(order, i)
	}
	for i := range walks {
		visit(i)
	}
	slices.Reverse(order)
	return order, acyclic
}

// reachedRows marks, by index, the rows of graph its roots reach through the
// dependencies of rows in full, the links of held rows (heldRowLinks) and
// their owners, as the bundle's check walks it (checkValueBundle).
func reachedRows(graph rowGraph, links [][]int) []bool {
	kept := make([]bool, len(graph.held))
	next := slices.Clone(graph.roots)
	for len(next) > 0 {
		i := next[len(next)-1]
		next = next[:len(next)-1]
		if kept[i] {
			continue
		}
		kept[i] = true
		below := graph.deps[i]
		if graph.held[i] {
			below = links[i]
		}
		for _, list := range [][]int{below, graph.owners[i]} {
			for _, j := range list {
				if !kept[j] {
					next = append(next, j)
				}
			}
		}
	}
	return kept
}
