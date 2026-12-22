package dagql

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// CapturePersistedRecord copies one registered row without evaluating it or
// opening its snapshots. The returned record owns its bytes and still uses
// local result IDs. It is the encoding step of live metadata export, not a
// portable graph: callers must separately capture and relocate its references.
// A row being evaluated reports ErrPersistStateNotReady; unstarted work is
// encoded with its original inputs.
func (c *Cache) CapturePersistedRecord(ctx context.Context, result AnyResult) (PersistedRecord, error) {
	if result == nil || result.cacheSharedResult() == nil {
		return PersistedRecord{}, fmt.Errorf("capture persisted record: detached result")
	}
	return c.captureRowRecord(ctx, result.cacheSharedResult())
}

// captureRowRecord is CapturePersistedRecord for a row.
func (c *Cache) captureRowRecord(ctx context.Context, shared *sharedResult) (PersistedRecord, error) {
	var record PersistedRecord
	version, err := c.holdRowForCapture(ctx, shared, func(imported bool, offers []PersistedPartOffer, version *capturedRowRevision) error {
		var err error
		record, err = c.captureHeldPersistedRecord(ctx, shared, imported, offers, version)
		return err
	})
	if version == nil {
		return PersistedRecord{}, err
	}
	return record, err
}

// describeRowParts returns the descriptors of the row's locally complete
// parts, as describePartRecord reports them for the record captureRowRecord
// would capture now, and the revision they describe. The row is held, and
// refused, as captureRowRecord holds and refuses it, but objects that
// describe their own parts, and those of a family that describes none, aren't
// encoded.
func (c *Cache) describeRowParts(ctx context.Context, shared *sharedResult) ([]PartDescriptor, *capturedRowRevision, error) {
	return c.describeRowPartsHeld(ctx, shared, func(capture captureFunc) (*capturedRowRevision, error) {
		return c.holdRowForCapture(ctx, shared, capture)
	})
}

// describeRowPartsHeld is describeRowParts with the row held by hold.
func (c *Cache) describeRowPartsHeld(ctx context.Context, shared *sharedResult, hold captureHold) ([]PartDescriptor, *capturedRowRevision, error) {
	var parts []PartDescriptor
	version, err := hold(func(imported bool, offers []PersistedPartOffer, version *capturedRowRevision) error {
		// The lazy state's mu keeps an evaluation from starting while the
		// parts are described.
		lz := shared.lazyState()
		lz.mu.Lock()
		defer lz.mu.Unlock()
		if err := lz.evaluationInFlightLocked(shared.id); err != nil {
			return err
		}
		var err error
		parts, err = c.describeHeldParts(ctx, shared, imported, offers, version)
		return err
	})
	if version == nil {
		return nil, nil, err
	}
	return parts, version, err
}

// captureFunc captures a held row's record, or what it needs of it: it is
// given what the hold read of the row and the revision to record.
type captureFunc func(imported bool, offers []PersistedPartOffer, version *capturedRowRevision) error

// captureHold runs a capture with its row held (holdRowForCapture,
// heldCaptureRow.run), and returns the revision it checked.
type captureHold func(capture captureFunc) (*capturedRowRevision, error)

// holdRowForCapture runs capture with the row held as capturing its record
// requires: under a cache operation, registered, attached, and owned until
// capture returns. It then checks the revision capture recorded, and returns
// it.
func (c *Cache) holdRowForCapture(ctx context.Context, shared *sharedResult, capture func(imported bool, offers []PersistedPartOffer, version *capturedRowRevision) error) (_ *capturedRowRevision, rerr error) {
	op, err := c.beginCacheOperation()
	if err != nil {
		return nil, err
	}
	defer op.finish(false)
	held, release := c.holdRowsForCapture(ctx, []*sharedResult{shared})
	defer func() {
		rerr = errors.Join(rerr, release())
	}()
	return held[0].run(capture)
}

// holdOwnedRowForCapture is holdRowForCapture for a row its caller owns, as
// the caller of a span's end owns the entry the span reports: a call's
// session tracks its result, and a lazy evaluation's session holds the entry
// it evaluates. It holds the row with one more ownership while the caller's
// stands (retainOwned), which keeps the row registered and takes no graph
// lock, and refuses a row nothing owns any more. A dependency attachment in
// flight is read under the row's own mutex. The row's pending offers aren't
// read: no description of the row's complete parts reads them.
func (c *Cache) holdOwnedRowForCapture(ctx context.Context, shared *sharedResult, capture captureFunc) (_ *capturedRowRevision, rerr error) {
	op, err := c.beginCacheOperation()
	if err != nil {
		return nil, err
	}
	defer op.finish(false)
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if shared.id == 0 || !c.retainOwned(ctx, shared) {
		return nil, fmt.Errorf("capture persisted record: result %d is not owned in this cache", shared.id)
	}
	defer func() {
		rerr = errors.Join(rerr, c.releaseOwned(ctx, shared))
	}()
	switch shared.attachmentState() {
	case resultAttachmentOpen:
		return nil, fmt.Errorf("%w: result %d dependency attachment", ErrPersistStateNotReady, shared.id)
	case resultAttachmentFailed:
		return nil, fmt.Errorf("capture persisted record: result %d dependency attachment failed", shared.id)
	}
	// A replacement in place sets imported with the value, under payloadMu;
	// the capture's revision check refuses a record a replacement changed.
	shared.payloadMu.RLock()
	imported := shared.imported
	shared.payloadMu.RUnlock()
	return heldCaptureRow{row: shared, imported: imported}.run(capture)
}

// capturePieceRows is how many rows holdRowsForCapture takes, or lets go, in
// one hold of egraphMu for writing: a count, not a time, so that a hold is
// the same on every machine. Taking a row checks it and counts one owner,
// microseconds; a piece is under a millisecond.
const capturePieceRows = 256

// heldCaptureRow is a row holdRowsForCapture took for a capture: what its
// hold read of it, or why it refused it.
type heldCaptureRow struct {
	row      *sharedResult
	imported bool
	offers   []PersistedPartOffer
	err      error
}

// run runs capture with the row held, as holdRowForCapture does, and checks
// the revision it recorded.
func (h heldCaptureRow) run(capture captureFunc) (*capturedRowRevision, error) {
	if h.err != nil {
		return nil, h.err
	}
	version := new(capturedRowRevision)
	if err := capture(h.imported, h.offers, version); err != nil {
		return nil, err
	}
	if err := version.check(h.row); err != nil {
		return nil, err
	}
	return version, nil
}

// holdRowsForCapture holds rows as capturing their records requires,
// registered, attached, and owned, each as holdRowForCapture holds one, in
// holds of egraphMu for writing of capturePieceRows rows each: a writer
// waits for egraphMu's readers, and a merge's commit captures thousands of
// targets, which took two holds each. It returns each row's hold, in the
// order given, and release, which lets them go in the same pieces, collects
// what that leaves unowned, and returns any error doing so. The caller holds
// a cache operation until release returns.
func (c *Cache) holdRowsForCapture(ctx context.Context, rows []*sharedResult) ([]heldCaptureRow, func() error) {
	held := make([]heldCaptureRow, len(rows))
	if err := context.Cause(ctx); err != nil {
		for i, row := range rows {
			held[i] = heldCaptureRow{row: row, err: err}
		}
		return held, func() error { return nil }
	}
	piece := capturePieceRows
	if c.capturePieceSize > 0 {
		piece = c.capturePieceSize
	}
	var owned []*sharedResult
	for start := 0; start < len(rows); start += piece {
		if c.testCaptureWriteLock != nil {
			c.testCaptureWriteLock()
		}
		c.lockGraphForCtx(ctx, workPart)
		for i := start; i < min(start+piece, len(rows)); i++ {
			shared := rows[i]
			held[i].row = shared
			if shared.id == 0 || c.resultsByID[shared.id] != shared {
				held[i].err = fmt.Errorf("capture persisted record: result %d is not registered in this cache", shared.id)
				continue
			}
			switch shared.attachmentState() {
			case resultAttachmentOpen:
				held[i].err = fmt.Errorf("%w: result %d dependency attachment", ErrPersistStateNotReady, shared.id)
				continue
			case resultAttachmentFailed:
				held[i].err = fmt.Errorf("capture persisted record: result %d dependency attachment failed", shared.id)
				continue
			}
			offers, err := shared.pendingOffersLocked()
			if err != nil {
				held[i].err = err
				continue
			}
			held[i].imported, held[i].offers = shared.imported, offers
			c.incrementIncomingOwnershipLocked(ctx, shared)
			owned = append(owned, shared)
		}
		c.egraphMu.Unlock()
	}
	release := func() error {
		cleanupCtx := context.WithoutCancel(ctx)
		var errs []error
		for start := 0; start < len(owned); start += piece {
			if c.testCaptureWriteLock != nil {
				c.testCaptureWriteLock()
			}
			c.lockGraphForCtx(cleanupCtx, workPart)
			var queue []*sharedResult
			for _, shared := range owned[start:min(start+piece, len(owned))] {
				var decErr error
				queue, decErr = c.decrementIncomingOwnershipLocked(cleanupCtx, shared, queue)
				errs = append(errs, decErr)
			}
			releases, collectErr := c.collectUnownedResultsLocked(cleanupCtx, queue)
			c.egraphMu.Unlock()
			errs = append(errs, collectErr, runOnReleaseFuncs(cleanupCtx, releases))
		}
		return errors.Join(errs...)
	}
	return held, release
}

// The operation and row ownership are already held by the caller. Only this
// row's lazy state's mu is acquired here, which keeps an evaluation from
// starting during the capture, never a dependency's mutex or a new
// admission.
func (c *Cache) captureHeldPersistedRecord(ctx context.Context, shared *sharedResult, imported bool, offers []PersistedPartOffer, version *capturedRowRevision) (PersistedRecord, error) {
	lz := shared.lazyState()
	lz.mu.Lock()
	defer lz.mu.Unlock()
	if err := lz.evaluationInFlightLocked(shared.id); err != nil {
		return PersistedRecord{}, err
	}
	return c.capturePartRecord(ctx, shared, imported, offers, version)
}

// evaluationInFlightLocked refuses a capture of the row numbered id while
// the whole row or any of its part groups has an attempt running or a sync
// pending. It requires mu.
func (lz *resultLazy) evaluationInFlightLocked(id sharedResultID) error {
	if lz.whole.attempt != nil || lz.whole.syncPending {
		return fmt.Errorf("%w: result %d whole evaluation", ErrPersistStateNotReady, id)
	}
	for key, group := range lz.partGroups {
		if group.attempt != nil || group.syncPending {
			return fmt.Errorf("%w: result %d group %q", ErrPersistStateNotReady, id, key)
		}
	}
	return nil
}

// describeHeldParts is capturePartRecord and then describePartRecord, for a
// row held for capture, without encoding objects that describe their own
// parts or those of a family that describes none. An undecoded row, which has
// only its stored envelope, is captured and its record described.
func (c *Cache) describeHeldParts(ctx context.Context, shared *sharedResult, imported bool, offers []PersistedPartOffer, version *capturedRowRevision) ([]PartDescriptor, error) {
	payload := shared.loadPayloadState()
	if payload.persistedEnvelope != nil {
		record, err := c.capturePartRecord(ctx, shared, imported, offers, version)
		if err != nil {
			return nil, err
		}
		probes, err := describePartRecord(record)
		if err != nil {
			return nil, err
		}
		return completePartDescriptors(probes), nil
	}
	version.payload = payload
	// Nothing is retained, so the recorded call isn't copied: encoders only
	// read it.
	frame := shared.loadResultCall()
	value := capturedRowValue(shared, payload, frame)
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, capturedOutputVersionsKey{}, &version.outputs)
	encodeCtx := ctx
	if frame != nil {
		encodeCtx = ContextWithCall(ctx, frame)
	}
	description := &partDescription{}
	if _, err := encodePersistedResult(encodeCtx, c, value, description); err != nil {
		return nil, fmt.Errorf("describe persisted record %d: %w", shared.id, err)
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return description.complete, nil
}

// capturedRowValue is the row's value as payload holds it, recorded under
// frame, apart from the row itself.
func capturedRowValue(shared *sharedResult, payload sharedResultPayloadState, frame *ResultCall) Result[Typed] {
	captured := &sharedResult{
		id:                    shared.id,
		self:                  payload.self,
		isObject:              payload.isObject,
		hasValue:              payload.hasValue,
		sessionResourceHandle: payload.sessionResourceHandle,
	}
	captured.storeResultCall(frame)
	return Result[Typed]{shared: captured}
}

// capturePartRecord relies on the core nonblocking output guard. Unlike a
// checkpoint capture it may run inside a synthetic coordination task.
func (c *Cache) capturePartRecord(ctx context.Context, shared *sharedResult, imported bool, offers []PersistedPartOffer, version *capturedRowRevision) (PersistedRecord, error) {
	// A record merged unprepared is prepared before it is read.
	if err := c.prepareMergedPayload(ctx, shared, workOther); err != nil {
		return PersistedRecord{}, err
	}
	var err error
	payload := shared.loadPayloadState()
	version.payload = payload
	if payload.snapshotLinkIntent != nil {
		payload.snapshotOwnerLinks = cloneSnapshotRefLinks(payload.snapshotLinkIntent.Links)
	}
	frame := shared.loadResultCall().clone()
	value := capturedRowValue(shared, payload, frame)
	if err := context.Cause(ctx); err != nil {
		return PersistedRecord{}, err
	}

	versions := &version.outputs
	ctx = context.WithValue(ctx, capturedOutputVersionsKey{}, versions)
	var encoding PersistedResultEncoding
	if payload.persistedEnvelope != nil {
		env, err := payload.wholeEnvelope(uint64(shared.id))
		if err != nil {
			return PersistedRecord{}, fmt.Errorf("capture persisted record %d: %w", shared.id, err)
		}
		encoding = PersistedResultEncoding{
			Envelope:      *env,
			SnapshotLinks: payload.snapshotOwnerLinks,
		}
	} else {
		encodeCtx := ctx
		if frame != nil {
			encodeCtx = ContextWithCall(ctx, frame)
		}
		encoding, err = DefaultPersistedSelfCodec.EncodeResult(encodeCtx, c, value)
		if err != nil {
			return PersistedRecord{}, fmt.Errorf("capture persisted record %d: %w", shared.id, err)
		}
	}
	if err := context.Cause(ctx); err != nil {
		return PersistedRecord{}, err
	}
	encoding.Envelope.Imported, encoding.Envelope.PendingOffers = imported, offers
	encoding.Envelope.PersistDeclined = false
	encoding.Envelope.BoundSession = payload.boundSession
	envelope, err := clonePersistedEnvelope(encoding.Envelope)
	if err != nil {
		return PersistedRecord{}, err
	}
	return PersistedRecord{
		ResultID:      uint64(shared.id),
		Envelope:      envelope,
		Call:          frame,
		SnapshotLinks: cloneSnapshotRefLinks(encoding.SnapshotLinks),
	}, nil
}

func clonePersistedEnvelope(env PersistedResultEnvelope) (PersistedResultEnvelope, error) {
	return copyPersistedEnvelope(env, true)
}

// copyPersistedEnvelope is clonePersistedEnvelope, which also copies the
// bytes of each payload (ObjectJSON and ScalarJSON) when payloads is true.
// Without it, the copy shares them with env: everything else, the offers and
// the items' slice, is still the copy's own, so a copy can be changed, and
// only a write into a payload's bytes reaches env. Nothing writes into them:
// each payload is replaced as a whole, never edited in place.
func copyPersistedEnvelope(env PersistedResultEnvelope, payloads bool) (PersistedResultEnvelope, error) {
	var err error
	env.PendingOffers, err = clonePartOffers(env.PendingOffers)
	if err != nil {
		return PersistedResultEnvelope{}, err
	}
	env.StoredParts, err = clonePartOffers(env.StoredParts)
	if err != nil {
		return PersistedResultEnvelope{}, err
	}
	if payloads {
		env.ObjectJSON = slices.Clone(env.ObjectJSON)
		env.ScalarJSON = slices.Clone(env.ScalarJSON)
	}
	env.Items = slices.Clone(env.Items)
	for i := range env.Items {
		env.Items[i], err = copyPersistedEnvelope(env.Items[i], payloads)
		if err != nil {
			return PersistedResultEnvelope{}, err
		}
	}
	return env, nil
}
