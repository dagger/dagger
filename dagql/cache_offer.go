package dagql

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/snapshots"
	"github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

type OfferOutcome uint8

const (
	OfferUnavailable OfferOutcome = iota
	OfferAccepted
	OfferAlreadyComplete
	OfferExecutionStarted
	OfferInvalid
)

type OfferDisposition struct {
	Address  PersistedPartAddress
	Outcome  OfferOutcome
	Replaced bool
	Err      error
	// Target is the row the offer's address resolved to, the receiver or a
	// descendant, and TargetAddress the address re-rooted at it. Target is 0
	// for an offer refused before its address resolved.
	Target        uint64
	TargetAddress PersistedPartAddress
	// Replacements and Deps are the receiver's replacement count and direct
	// dependencies, read under the lock that decided Outcome: the value state
	// the outcome describes.
	Replacements uint64
	Deps         []uint64
}

// noteReceiverLocked records the receiver's value state where the outcome is
// decided. Requires egraphMu.
func (out *OfferDisposition) noteReceiverLocked(root *sharedResult) {
	out.Replacements = root.replacements
	out.Deps = out.Deps[:0]
	for _, dep := range root.deps {
		out.Deps = append(out.Deps, uint64(dep))
	}
	slices.Sort(out.Deps)
}

// CloudPartOffer is one part the Cloud offers an engine: the offer, and the
// Cloud counterpart of the entry the offer's address resolves to, the
// receiver or one of its descendants. A part borrowed from another entry of
// the Cloud's class still names that counterpart, not the donor. The entry
// keeps the counterpart as its Cloud holding.
type CloudPartOffer struct {
	Offer protocol.PartOffer
	// CloudNumber is the counterpart's number in the Cloud cache.
	CloudNumber uint64
	// CloudStored is whether the counterpart stores a record. It may not:
	// the Cloud can offer a part it keeps for another entry of the class.
	CloudStored bool
	// CloudExpiresAtUnix is the stored record's expiry, 0 for none. It is
	// ignored when the counterpart stores no record.
	CloudExpiresAtUnix int64
}

func unavailableOffers(offers []CloudPartOffer, err error) []OfferDisposition {
	out := make([]OfferDisposition, len(offers))
	for i, offer := range offers {
		out[i] = OfferDisposition{Address: clonePartAddress(offer.Offer.Address), Outcome: OfferUnavailable, Err: err}
	}
	return out
}

// OfferParts is an engine control operation. It publishes descriptions without
// evaluating outputs or checking the control caller's session resources.
func (c *Cache) OfferParts(ctx context.Context, receiver AnyResult, offers []CloudPartOffer) (out []OfferDisposition, rerr error) {
	ctx = withCacheWork(ctx, workOffer)
	out = unavailableOffers(offers, nil)
	op, err := c.beginCacheOperation()
	if err != nil {
		return unavailableOffers(offers, err), err
	}
	defer op.finish(false)
	if receiver == nil || receiver.cacheSharedResult() == nil {
		err := errors.New("offer: detached receiver")
		return unavailableOffers(offers, err), err
	}
	root := receiver.cacheSharedResult()
	c.lockGraphFor(ctx, workOffer)
	if c.resultsByID[root.id] != root || root.attachmentState() != resultAttachmentClean {
		c.egraphMu.Unlock()
		err := errors.New("offer: receiver is unavailable")
		return unavailableOffers(offers, err), err
	}
	c.incrementIncomingOwnershipLocked(ctx, root)
	c.egraphMu.Unlock()
	defer func() { rerr = errors.Join(rerr, c.releasePartRow(context.WithoutCancel(ctx), root)) }()
	for i, offer := range offers {
		if err := context.Cause(ctx); err != nil {
			for j := i; j < len(out); j++ {
				out[j].Err = err
			}
			return out, errors.Join(rerr, err)
		}
		out[i] = c.offerPart(ctx, root, offer)
		rerr = errors.Join(rerr, out[i].Err)
	}
	return out, rerr
}

// E and G are held. Whole-result groups conservatively cover the entire inline
// scope, including outputs whose topology is not known until metadata exists.
func offerGateOutcomeLocked(gate *PartWriterGate, address PersistedPartAddress) OfferOutcome {
	key, _ := partAddressKey(address)
	switch gate.outputs.get(key).phase {
	case PartComplete:
		return OfferAlreadyComplete
	case PartOutputInstalled:
		// Installed but not settled: its owner synchronization or settlement
		// can still fail and be retained for a retry, and nothing reports the
		// part before it settles. It closes offer admission without being
		// complete yet, so the offer is retried.
		return OfferExecutionStarted
	}
	for _, entry := range gate.groups {
		key, group := entry.key, entry.state
		overlaps := containsPart(group.writeSet, address)
		if !overlaps {
			// LazyGroupAddress keys are canonical; this also covers empty write sets.
			overlaps = key == lazyGroupAddressKey(LazyGroupAddress{OutputPath: address.OutputPath, Group: LazyGroupWhole})
		}
		if overlaps && (group.phase == LazyEvaluationRunning || group.phase == LazyEvaluationEvaluated) {
			return OfferExecutionStarted
		}
	}
	return OfferAccepted
}

type offerRowCapture struct {
	row          *sharedResult
	record       PersistedRecord
	version      capturedRowRevision
	gateRevision uint64
}

//nolint:gocyclo // Offer admission validates and publishes under the graph and gate locks in one sequence; splitting it would cut across lock scopes.
func (c *Cache) offerPart(ctx context.Context, root *sharedResult, item CloudPartOffer) (out OfferDisposition) {
	out.Address = clonePartAddress(item.Offer.Address)
	if _, err := partAddressKey(item.Offer.Address); err != nil {
		out.Outcome, out.Err = OfferInvalid, err
		return out
	}
	if item.CloudNumber == 0 {
		out.Outcome, out.Err = OfferInvalid, errors.New("offer: no Cloud entry number")
		return out
	}
	captures := map[uint64]*offerRowCapture{}
	defer func() {
		for _, capture := range captures {
			out.Err = errors.Join(out.Err, c.releasePartRow(context.WithoutCancel(ctx), capture.row))
		}
	}()
	var captureErr error
	id, address, err := resolveSelectedRecord(uint64(root.id), item.Offer.Address, func(id uint64) (PersistedRecord, bool) {
		if capture := captures[id]; capture != nil {
			return capture.record, true
		}
		c.lockGraphFor(ctx, workOffer)
		row := c.resultsByID[sharedResultID(id)]
		if row == nil || row.attachmentState() != resultAttachmentClean {
			c.egraphMu.Unlock()
			captureErr = errors.New("offer: selected row is unavailable")
			return PersistedRecord{}, false
		}
		c.incrementIncomingOwnershipLocked(ctx, row)
		capture := &offerRowCapture{row: row}
		captures[id] = capture
		gate := row.partGateCell().loadOrCreate()
		gate.mu.Lock()
		capture.gateRevision = gate.revision
		if row == root {
			out.Outcome = offerGateOutcomeLocked(gate, item.Offer.Address)
			out.noteReceiverLocked(root)
			if out.Outcome == OfferAlreadyComplete {
				// The part is the root's own, and the offer still names the
				// root's Cloud counterpart.
				root.noteCloudCopyLocked(item.CloudNumber, item.CloudStored, item.CloudExpiresAtUnix)
				c.noteSavedEntryLocked(root.id)
			}
		}
		gate.mu.Unlock()
		c.egraphMu.Unlock()
		if out.Outcome == OfferAlreadyComplete || out.Outcome == OfferExecutionStarted {
			return PersistedRecord{}, false
		}
		capture.record, captureErr = c.capturePartRecord(ctx, row, row.imported, nil, &capture.version)
		return capture.record, captureErr == nil
	})
	if out.Outcome == OfferAlreadyComplete || out.Outcome == OfferExecutionStarted {
		return out
	}
	if captureErr != nil {
		out.Outcome, out.Err = OfferUnavailable, captureErr
		return out
	}
	if err != nil {
		out.Outcome, out.Err = OfferInvalid, err
		return out
	}
	// The address can still be the caller's.
	address = clonePartAddress(address)
	out.Target, out.TargetAddress = id, clonePartAddress(address)
	// The offer is read only here, so that the answer to one that can't be read says
	// how the receiver was, as the answer to any other refused offer does.
	offer, err := persistedPartOfferOf(item.Offer)
	if err == nil {
		offer, err = clonePartOffer(offer)
	}
	if err != nil {
		out.Outcome, out.Err = OfferInvalid, fmt.Errorf("offer: %w", err)
		return out
	}
	slices.Sort(offer.Owner.DependencyIDs)
	offer.Owner.DependencyIDs = slices.Compact(offer.Owner.DependencyIDs)
	offer.Address = address
	capture := captures[id]
	row := capture.row
	probes, err := describePartRecord(capture.record)
	if err != nil {
		out.Outcome, out.Err = OfferUnavailable, err
		return out
	}
	var probe *PartProbe
	for i := range probes {
		if containsPart([]PersistedPartAddress{probes[i].Descriptor.Address}, address) {
			probe = &probes[i]
			break
		}
	}
	if probe == nil {
		out.Outcome, out.Err = OfferInvalid, errors.New("offer: undeclared output")
		return out
	}
	outputs, err := mapTransferredOutputs(capture.record)
	if err != nil {
		out.Outcome, out.Err = OfferUnavailable, err
		return out
	}
	var described *CapturedCodecOutput
	for i := range outputs {
		if containsPart([]PersistedPartAddress{outputs[i].Address}, address) {
			described = &outputs[i]
			break
		}
	}
	if described == nil {
		out.Outcome, out.Err = OfferInvalid, errors.New("offer: output has no descriptor")
		return out
	}
	if err := validateTransferOffer(offer, *described); err != nil {
		out.Outcome, out.Err = OfferInvalid, err
		return out
	}
	key, _ := partAddressKey(address)
	// The offer as the cache would hold it, its layers the table's, taken
	// before the lock.
	held := c.storedLayers.hold(offer)
	// A preparation hold protects references across the two E sections.
	c.lockGraphFor(ctx, workOffer)
	var owner *offerOwner
	old := row.partOfferLocked(key)
	if old != nil && old.sameMeaning(held) {
		owner = old.owner
		c.retainOfferOwnerLocked(owner)
	} else {
		owner, err = c.newOfferOwnerLocked(ctx, offer.Owner)
	}
	c.egraphMu.Unlock()
	if err != nil {
		out.Outcome, out.Err = OfferInvalid, err
		return out
	}
	held.held.Owner.DependencyIDs = slices.Clone(owner.record.DependencyIDs)
	transferred := false
	defer func() {
		if transferred {
			return
		}
		cleanupCtx := context.WithoutCancel(ctx)
		c.lockGraphFor(ctx, workOffer)
		queue, err := c.releaseOfferOwnerLocked(cleanupCtx, owner)
		callbacks, collectErr := c.collectUnownedResultsLocked(cleanupCtx, queue)
		c.egraphMu.Unlock()
		out.Err = errors.Join(out.Err, err, collectErr, runOnReleaseFuncs(cleanupCtx, callbacks))
	}()
	for _, captured := range captures {
		if err := captured.version.check(captured.row); err != nil {
			out.Outcome, out.Err = OfferUnavailable, err
			return out
		}
	}
	if err := context.Cause(ctx); err != nil {
		out.Outcome, out.Err = OfferUnavailable, err
		return out
	}
	if c.testOfferBeforeDecision != nil {
		c.testOfferBeforeDecision(root)
	}
	c.lockGraphFor(ctx, workOffer)
	gate := row.partGateCell().loadOrCreate()
	gate.mu.Lock()
	out.Outcome = offerGateOutcomeLocked(gate, address)
	out.noteReceiverLocked(root)
	if out.Outcome == OfferAccepted {
		if c.resultsByID[row.id] != row || row.attachmentState() != resultAttachmentClean || gate.revision != capture.gateRevision {
			out.Outcome, out.Err = OfferUnavailable, ErrPersistStateNotReady
		} else {
			row.payloadMu.RLock()
			current := row.payloadRevision == capture.version.payload.payloadRevision && row.hasValue == capture.version.payload.hasValue && row.persistedEnvelope == capture.version.payload.persistedEnvelope
			row.payloadMu.RUnlock()
			if !current {
				out.Outcome, out.Err = OfferUnavailable, ErrPersistStateNotReady
			} else if probe.LocalComplete {
				out.Outcome = OfferAlreadyComplete
			}
		}
	}
	if out.Outcome == OfferAlreadyComplete {
		// The row's gate or its record has the part, and the offer still
		// names the row's Cloud counterpart.
		row.noteCloudCopyLocked(item.CloudNumber, item.CloudStored, item.CloudExpiresAtUnix)
		c.noteSavedEntryLocked(row.id)
	}
	var queue collectionQueue
	if out.Outcome == OfferAccepted {
		if row.imageSuppliesLocked() {
			// The engine image supplies the row's parts from the engine's
			// own disk: the row takes no Cloud part and no Cloud holding.
			// A record the image ships without a part has no content of
			// its own, and takes the Cloud's part as any row does.
			out.Outcome = OfferUnavailable
		}
	}
	if out.Outcome == OfferAccepted {
		current := row.partOfferLocked(key)
		if current != old {
			out.Outcome, out.Err = OfferUnavailable, ErrPersistStateNotReady
		} else {
			// The offer names the row's Cloud counterpart, which may be a new
			// entry, as after a service restart.
			row.noteCloudCopyLocked(item.CloudNumber, item.CloudStored, item.CloudExpiresAtUnix)
			c.noteSavedEntryLocked(row.id)
			if current == nil || !slices.Equal(current.layers, held.layers) || !reflect.DeepEqual(current.held, held.held) {
				// Both primitives validate the owner graph before any mutation.
				next := &partOffer{layeredOffer: held, owner: owner}
				if current == nil {
					queue, out.Err = c.attachPartOfferLocked(ctx, row, cloudCacheID, address, next)
				} else {
					queue, out.Err = c.replacePartOfferLocked(ctx, row, address, next)
				}
				transferred = row.partOfferLocked(key) == next
				out.Replaced = transferred && current != nil
				if !transferred {
					out.Outcome = OfferInvalid
				}
			}
		}
	}
	if out.Outcome == OfferAccepted {
		// A native caller that selected its callback before this publication must
		// return to the acquisition dispatcher before entering the body.
		gate.managed = true
		row.partGateCell().active.Store(true)
	}
	gate.mu.Unlock()
	callbacks, collectErr := c.collectUnownedResultsLocked(context.WithoutCancel(ctx), queue)
	c.egraphMu.Unlock()
	out.Err = errors.Join(out.Err, collectErr, runOnReleaseFuncs(context.WithoutCancel(ctx), callbacks))
	return out
}

// sameOfferMeaning reports whether two offers of a part mean the same: they
// are equal in everything but their chain's blob addresses, which renewal
// replaces. It is reflect.DeepEqual over the two offers less their
// addresses, written out field by field: a merge compares each kept row's
// offers with its entry's under the graph lock, and reflecting over them
// cost a landing about a third of its kept rows' time there. As with
// DeepEqual, a nil slice or map differs from an empty one.
func sameOfferMeaning(a, b PersistedPartOffer) bool {
	return equalSlices(a.Address.OutputPath, b.Address.OutputPath, func(x, y PersistedRefPathElem) bool { return x == y }) &&
		a.Address.Part == b.Address.Part &&
		sameSnapshotValue(a.Value, b.Value) &&
		equalSlices(a.Chain.Layers, b.Chain.Layers, sameExportLayer) &&
		a.Chain.RenewalKey == b.Chain.RenewalKey &&
		equalMaps(a.Chain.Packs, b.Chain.Packs, func(x, y digest.Digest) bool { return x == y }) &&
		equalSlices(a.Owner.DependencyIDs, b.Owner.DependencyIDs, func(x, y uint64) bool { return x == y })
}

func sameSnapshotValue(a, b SnapshotValue) bool {
	return a.Kind == b.Kind && a.Path == b.Path &&
		equalPointers(a.Platform, b.Platform, samePlatform) &&
		equalSlices(a.Services, b.Services, func(x, y TransferredServiceBinding) bool {
			return x.ServiceResultID == y.ServiceResultID && x.Hostname == y.Hostname &&
				equalSlices(x.Aliases, y.Aliases, func(p, q string) bool { return p == q })
		})
}

func sameExportLayer(a, b snapshots.ExportLayer) bool {
	return sameDescriptor(a.Descriptor, b.Descriptor) && a.Description == b.Description && a.Computed == b.Computed &&
		// Two times are DeepEqual when equal by ==, which also compares
		// their locations' pointers; only a time in a location of its own
		// needs DeepEqual's look into the location. Equal would answer
		// differently: it ignores the location.
		equalPointers(a.CreatedAt, b.CreatedAt, func(x, y time.Time) bool {
			return x == y || reflect.DeepEqual(x, y) //nolint:staticcheck // QF1009: DeepEqual's rule for times, not Equal's.
		})
}

func sameDescriptor(a, b ocispecs.Descriptor) bool {
	return a.MediaType == b.MediaType && a.Digest == b.Digest && a.Size == b.Size && a.ArtifactType == b.ArtifactType &&
		equalSlices(a.URLs, b.URLs, func(x, y string) bool { return x == y }) &&
		equalMaps(a.Annotations, b.Annotations, func(x, y string) bool { return x == y }) &&
		equalSlices(a.Data, b.Data, func(x, y byte) bool { return x == y }) &&
		equalPointers(a.Platform, b.Platform, samePlatform)
}

func samePlatform(a, b ocispecs.Platform) bool {
	return a.Architecture == b.Architecture && a.OS == b.OS && a.OSVersion == b.OSVersion && a.Variant == b.Variant &&
		equalSlices(a.OSFeatures, b.OSFeatures, func(x, y string) bool { return x == y })
}

// equalSlices is reflect.DeepEqual's rule for slices, with same comparing
// elements: both nil or both not, and equal element by element.
func equalSlices[T any](a, b []T, same func(T, T) bool) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if !same(a[i], b[i]) {
			return false
		}
	}
	return true
}

// equalMaps is reflect.DeepEqual's rule for maps, with same comparing
// values: both nil or both not, the same keys, and equal values.
func equalMaps[K comparable, V any](a, b map[K]V, same func(V, V) bool) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for k, x := range a {
		y, ok := b[k]
		if !ok || !same(x, y) {
			return false
		}
	}
	return true
}

// equalPointers is reflect.DeepEqual's rule for pointers, with same
// comparing what they point to: the same pointer, or both set to equal
// values.
func equalPointers[T any](a, b *T, same func(T, T) bool) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return same(*a, *b)
}
