package dagql

import (
	"context"
	"errors"
	"fmt"
)

type restoredFinalOffer struct {
	row     *sharedResult
	address PersistedPartAddress
}

// restoredFinalOffersLocked returns the offers that a completed or absent
// output has made obsolete. Their holds end only after link restore
// (settleRestoredOffers). Only a record with an offer is mapped here: the
// reference check has already checked the output shapes of every record
// (validateStoredOwnershipLocked, through ValidateSnapshotScope). Rows map
// their outputs on all cores: mapping decodes one row's payload and reads only
// that row.
func (c *Cache) restoredFinalOffersLocked(only map[sharedResultID]struct{}) ([]restoredFinalOffer, error) {
	rows := make([]*sharedResult, 0, len(c.resultsByID))
	for row := range c.restoredResultsLocked(only) {
		// A record a blob-backed cache holds compressed has no offers: the
		// Cloud drops every offer a merge carries.
		if row.persistedEnvelope != nil && row.hasPartOffersLocked() {
			rows = append(rows, row)
		}
	}
	outputs := make([][]CapturedCodecOutput, len(rows))
	if err := forEachIndexParallel(len(rows), func(i int) error {
		row := rows[i]
		rec := PersistedRecord{ResultID: uint64(row.id), Envelope: *row.persistedEnvelope, Call: row.loadResultCall(), SnapshotLinks: row.loadSnapshotOwnerLinks()}
		var err error
		outputs[i], err = mapTransferredOutputs(rec)
		if err != nil {
			return fmt.Errorf("restore outputs of result %d: %w", row.id, err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var final []restoredFinalOffer
	for i, row := range rows {
		parts := map[string]CapturedCodecOutput{}
		for _, part := range outputs[i] {
			key, _ := partAddressKey(part.Address)
			parts[key] = part
		}
		for key, offer := range row.partOffersLocked() {
			part, ok := parts[key]
			if !ok {
				return nil, fmt.Errorf("restore offer on result %d: unknown part %s", row.id, key)
			}
			if err := validateTransferOffer(offer.record(), part); err != nil {
				return nil, err
			}
			switch part.State {
			case "completed", "absent":
				final = append(final, restoredFinalOffer{row, part.Address})
			case "pending":
			default:
				return nil, fmt.Errorf("restore offer on result %d: invalid state %s", row.id, part.State)
			}
		}
	}
	return final, nil
}

func (c *Cache) settleRestoredOffers(ctx context.Context, final []restoredFinalOffer) error {
	ctx = context.WithoutCancel(ctx)
	c.egraphMu.Lock()
	var queue collectionQueue
	var rerr error
	for _, part := range final {
		q, err := c.retirePartOfferLocked(ctx, part.row, part.address)
		queue = append(queue, q...)
		rerr = errors.Join(rerr, err)
	}
	releases, err := c.collectUnownedResultsLocked(ctx, queue)
	c.egraphMu.Unlock()
	return errors.Join(rerr, err, runOnReleaseFuncs(ctx, releases))
}
