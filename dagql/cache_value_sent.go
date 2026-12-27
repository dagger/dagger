package dagql

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/slog"
	"github.com/opencontainers/go-digest"
)

// A store that keeps engines' values and isn't a Cache, as the remote cache
// service's is, reads only a few facts of a value: who it is, what it depends on,
// and which parts it has. Everything else of its record is bytes, which the store
// keeps and sends on. This file is what such a store needs of a record's codecs:
// SentValues reads a bundle that an engine sent, and StoredRecord is what the store
// keeps of one of its records, and puts in the bundles that it sends
// (TransferredValue.SetStored).
//
// The store numbers its entries itself. It learns the recipes of a bundle's rows
// first, gives each an entry, and then has each record that it keeps written at
// those numbers, with one decode of its payload.

// SentValues is a bundle that an engine sent, checked as a merge checks it
// (checkValueBundle), but for the payloads of its records, which Record checks.
type SentValues struct {
	// Bundle is the bundle. An output that named the first layers of another's
	// chain has a chain of its own, and a record has no offers.
	Bundle ValueBundle
	// Order has the places in Bundle.Values of all rows, each after those that it
	// depends on.
	Order []int
	// Identities are the rows' identities, by place in Bundle.Values.
	Identities []SentIdentity

	// places are the rows' places in Bundle.Values by ordinal, and ordinals their
	// ordinals by sender number.
	places   map[TransferOrdinal]int
	ordinals map[uint64]TransferOrdinal
}

// SentIdentity is which call a row of a bundle is the value of, as a cache that
// merges the row learns it. Of a held row only Recipe is known.
type SentIdentity struct {
	Recipe digest.Digest
	// Self and Inputs are the call's term.
	Self   digest.Digest
	Inputs []SentInput
	// Extras are other digests of the value.
	Extras []call.ExtraDigest
	// FollowsFromInputs is ResultCall.FollowsFromInputs.
	FollowsFromInputs bool
	// Kind, Field and TypeName name the call, as a report of the store does.
	Kind, Field, TypeName string
	// Receiver is the row of the call's receiver, or 0 if it has none.
	Receiver TransferOrdinal
}

// SentInput is an input of a call: its digest, and whether it is a result, not only
// a digest.
type SentInput struct {
	Digest digest.Digest
	Result bool
}

// ReadSentValues checks a bundle that an engine sent and derives its rows'
// identities. It keeps the bundle, which nobody may change from then on.
func ReadSentValues(bundle ValueBundle) (*SentValues, error) {
	// What it changes of the bundle is its own copy.
	bundle.Outputs = slices.Clone(bundle.Outputs)
	bundle.Values = slices.Clone(bundle.Values)
	if len(bundle.Calls) > 0 {
		return nil, errors.New("the bundle carries calls, which only an engine merges")
	}
	if err := ResolveChainPrefixes(&bundle); err != nil {
		return nil, err
	}
	if _, err := checkValueBundle(bundle, true, nil); err != nil {
		return nil, err
	}
	s := &SentValues{
		Identities: make([]SentIdentity, len(bundle.Values)),
		places:     make(map[TransferOrdinal]int, len(bundle.Values)),
		ordinals:   make(map[uint64]TransferOrdinal, len(bundle.Values)),
	}
	rows := make(bundleRows, len(bundle.Values)+1)
	for i := range bundle.Values {
		row := &bundle.Values[i]
		// The store decides from what is uploaded which parts it has.
		row.Record.Envelope.PendingOffers = nil
		rows[row.Ordinal] = row
		s.places[row.Ordinal] = i
		s.ordinals[row.SenderNumber] = row.Ordinal
	}
	// Without the parts, each row has to be below a root all the same.
	order, err := bundleClosure(bundle, rows, nil)
	if err != nil {
		return nil, err
	}
	s.Bundle, s.Order = bundle, make([]int, len(order))
	for i, ordinal := range order {
		s.Order[i] = s.places[TransferOrdinal(ordinal)]
	}
	if err := s.identify(); err != nil {
		return nil, err
	}
	return s, s.checkHeld()
}

// identify derives the rows' identities. A call's digests are over those of the
// calls that it refers to, so each row stands for its number in the frames of the
// others: with its own frame, or, as a held row, with one that has its recipe.
func (s *SentValues) identify() error {
	rows := make([]sharedResult, len(s.Bundle.Values))
	for _, place := range s.Order {
		row, res, id := &s.Bundle.Values[place], &rows[place], &s.Identities[place]
		if row.Held != "" {
			frame := &ResultCall{}
			frame.knowRecipeDigest(row.Held)
			res.resultCall = frame
			id.Recipe = row.Held
			continue
		}
		frame := row.Record.Call.clone()
		if err := walkTransferCalls(frame, func(*ResultCall) error { return nil }, func(ref *ResultCallRef) error {
			if ref.ResultID == 0 {
				return nil
			}
			ordinal, err := s.ordinalOf(ref.ResultID)
			if err != nil {
				return err
			}
			ref.shared = &rows[s.places[ordinal]]
			return nil
		}); err != nil {
			return fmt.Errorf("row %d: %w", row.Ordinal, err)
		}
		res.resultCall = frame
		// Nothing of a plan is read from a cache, as each reference has its frame.
		plan, err := (*Cache)(nil).transferIdentityPlanOf(res)
		if err != nil {
			return fmt.Errorf("row %d: %w", row.Ordinal, err)
		}
		*id = SentIdentity{
			Recipe: plan.recipe, Self: plan.self,
			Inputs:            make([]SentInput, len(plan.inputs)),
			Extras:            transferExtras(frame.ExtraDigests),
			FollowsFromInputs: frame.FollowsFromInputs,
		}
		for i, input := range plan.inputs {
			id.Inputs[i] = SentInput{Digest: input, Result: plan.provenance[i] == egraphInputProvenanceKindResult}
		}
		id.Field, id.Kind, id.TypeName = debugResultCallSummary(frame)
		if frame.Receiver != nil {
			id.Receiver = s.ordinals[frame.Receiver.ResultID]
		}
	}
	return nil
}

// checkHeld refuses a bundle with a held row and a record of one recipe: the held
// row says that the store has a value, which the record could replace.
func (s *SentValues) checkHeld() error {
	records := map[digest.Digest]TransferOrdinal{}
	for _, place := range s.Order {
		if row := &s.Bundle.Values[place]; row.Held == "" {
			records[s.Identities[place].Recipe] = row.Ordinal
		}
	}
	for _, place := range s.Order {
		if row := &s.Bundle.Values[place]; row.Held != "" {
			if other, ok := records[row.Held]; ok {
				return fmt.Errorf("held row %d and row %d have the same recipe", row.Ordinal, other)
			}
		}
	}
	return nil
}

func (s *SentValues) ordinalOf(sender uint64) (TransferOrdinal, error) {
	ordinal, ok := s.ordinals[sender]
	if !ok {
		return 0, fmt.Errorf("transfer reference %d names no row", sender)
	}
	return ordinal, nil
}

// Place returns the place in Bundle.Values of the row of an ordinal that the bundle
// has.
func (s *SentValues) Place(ordinal TransferOrdinal) int { return s.places[ordinal] }

// StoredRecord is what a store keeps of a value's record that only a cache reads.
type StoredRecord struct {
	// Envelope and Call are the JSON of the record's envelope and of its call, in the
	// form in which a bundle carries them, each compressed with zstd. EnvelopeBytes
	// and CallBytes are the lengths of the JSON.
	Envelope, Call           []byte
	EnvelopeBytes, CallBytes uint32
}

// Size is the size of the record: the lengths of its JSON.
func (r *StoredRecord) Size() int64 { return int64(r.EnvelopeBytes) + int64(r.CallBytes) }

// SentRecord is a record of a bundle as a store keeps it, with what the store itself
// reads of it.
type SentRecord struct {
	StoredRecord
	// Parts are the parts that the record proves complete, and those that it says are
	// absent or pending.
	Parts TransferredRecordParts
	// Handle is of the secret or the socket that the value stands for, if it stands
	// for one.
	Handle SessionResourceHandle
	// Imported says that the engine didn't compute the value: it got the record.
	Imported bool
}

// Record returns the record of the row at a place in Bundle.Values, which isn't a held
// one. It checks the record's payload, and has the record name each row by the number
// that number gives for its ordinal: itself, and those that it depends on. It is safe to
// call for several rows at once, if number is.
func (s *SentValues) Record(place int, number func(TransferOrdinal) uint64) (*SentRecord, error) {
	row := &s.Bundle.Values[place]
	rec, err := s.record(row, number)
	if err != nil {
		return nil, fmt.Errorf("row %d: %w", row.Ordinal, err)
	}
	return rec, nil
}

func (s *SentValues) record(row *TransferredValue, number func(TransferOrdinal) uint64) (*SentRecord, error) {
	if row.Held != "" {
		return nil, errors.New("a held row has no record")
	}
	senders := make([]uint64, len(row.DependencyIDs))
	for i, dep := range row.DependencyIDs {
		senders[i] = s.Bundle.Values[s.places[TransferOrdinal(dep)]].SenderNumber
	}
	// Each payload is decoded once, for its check, its parts and its references. The
	// last of these takes the decode.
	memos := payloadMemos{}
	direct, err := validateMemoTransferRecordContent(row.Record, senders, memos)
	if err != nil {
		return nil, err
	}
	outputs, err := mapMemoTransferredOutputs(row.Record, memos)
	if err != nil {
		return nil, err
	}
	// A record with an output at an address that has no key declares none.
	declared, _ := declaredPartsOf(outputs)
	complete := memoRecordCompletePartKeys(row.Record, memos)
	checkDirect := directTransferReferences(direct)
	rec, err := visitMemoEncodedReferences(row.Record, memos, func(ref *PersistedRef) error {
		if err := checkDirect(ref); err != nil {
			return err
		}
		if ref.RecipeID != nil || ref.ResultID == 0 {
			return nil
		}
		ordinal, err := s.ordinalOf(ref.ResultID)
		if err != nil {
			return err
		}
		ref.ResultID = number(ordinal)
		return nil
	})
	if err != nil {
		return nil, err
	}
	imported := rec.Envelope.Imported
	rec.Envelope.Imported = true
	envelope, err := json.Marshal(rec.Envelope)
	if err != nil {
		return nil, err
	}
	out := &SentRecord{Parts: transferredRecordParts(declared, complete), Handle: rec.Envelope.SessionResourceHandle, Imported: imported}
	if out.Envelope, out.EnvelopeBytes, err = compressRecordJSON(envelope); err != nil {
		return nil, err
	}
	if out.Call, out.CallBytes, err = compressCall(rec.Call); err != nil {
		return nil, err
	}
	return out, nil
}

// compressCall compresses the JSON of a call in the form that a bundle carries.
func compressCall(frame *ResultCall) ([]byte, uint32, error) {
	if !transferFormIsTheFrame(frame) {
		var err error
		if frame, err = normalizeTransferCall(frame); err != nil {
			return nil, 0, err
		}
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		return nil, 0, err
	}
	return compressRecordJSON(raw)
}

// transferFormIsTheFrame reports whether normalizeTransferCall leaves call
// as it is: whether no frame it walks has an extra digest without a digest,
// which the transfer form drops. A call frame's references name entries by
// number, which normalizing keeps: visitResultCallReferences reports no
// recipe ID for them, so the extra digests are all it can change.
func transferFormIsTheFrame(call *ResultCall) bool {
	same := true
	if err := walkTransferCalls(call, func(frame *ResultCall) error {
		for _, extra := range frame.ExtraDigests {
			if extra.Digest == "" {
				same = false
			}
		}
		return nil
	}, nil); err != nil {
		return false
	}
	return same
}

// WithContentDigest returns the record of the same value once content is known to be
// its content digest, and the digests that its call has then. The content digest that
// the call had before stays among them, as TeachContentDigest leaves it.
func (r StoredRecord) WithContentDigest(content digest.Digest) (StoredRecord, []call.ExtraDigest, error) {
	frame, err := decodeStoredFrame(r.Call, int64(r.CallBytes))
	if err != nil {
		return StoredRecord{}, nil, err
	}
	frame = frameWithContentDigest(frame, content, nil)
	if r.Call, r.CallBytes, err = compressCall(frame); err != nil {
		return StoredRecord{}, nil, err
	}
	return r, transferExtras(frame.ExtraDigests), nil
}

// SetStored gives a value of a bundle its record, as the store keeps it: the store's
// entry number names the value, as the record does. The bundle's JSON has the record's
// JSON in it. A record that has the lengths of its JSON, and no bytes, counts in
// EncodedSize as it would with them.
func (v *TransferredValue) SetStored(number uint64, rec StoredRecord) {
	v.SenderNumber, v.Record = number, PersistedRecord{ResultID: number}
	v.storedEnvelope, v.storedEnvelopeBytes = rec.Envelope, int64(rec.EnvelopeBytes)
	v.storedCall, v.storedCallBytes = rec.Call, int64(rec.CallBytes)
}

// CheckHeldOutputs says why a store's value doesn't have what an engine's bundle says
// of its parts, in outputs on a held row that stands for the value, or "" if it has it
// all (checkHeldPart). parts are the parts of the value's record (SentRecord.Parts).
func CheckHeldOutputs(outputs []TransferredOutput, parts TransferredRecordParts) string {
	for _, output := range outputs {
		key, err := partAddressKey(output.Address)
		if err != nil {
			return fmt.Sprintf("part address: %v", err)
		}
		part, ok := parts.at(key, output.Address)
		if !ok {
			return fmt.Sprintf("part %s missing", key)
		}
		if err := checkHeldPart(output, part); err != nil {
			return fmt.Sprintf("part %s: %v", key, err)
		}
	}
	return ""
}

// at returns the part at an address, whose key is key: a declared one, the last
// declared at the key, or one only proven complete, whose state is completed, or
// metadata for the metadata part, the one part whose complete state that is.
func (p TransferredRecordParts) at(key string, address PersistedPartAddress) (CapturedCodecOutput, bool) {
	for i := len(p.Declared) - 1; i >= 0; i-- {
		if other, err := partAddressKey(p.Declared[i].Address); err == nil && other == key {
			return CapturedCodecOutput{Address: p.Declared[i].Address, State: p.Declared[i].State, ValueKind: p.Declared[i].Kind}, true
		}
	}
	for _, complete := range p.Complete {
		if other, err := partAddressKey(complete); err == nil && other == key {
			state := "completed"
			if address.Part == "metadata" {
				state = "metadata"
			}
			return CapturedCodecOutput{Address: address, State: state}, true
		}
	}
	return CapturedCodecOutput{}, false
}

// PartAddressKey returns the key of a part's address: its JSON. An address that has
// none, as it names no part or its path isn't one, is an error.
func PartAddressKey(address PersistedPartAddress) (string, error) { return partAddressKey(address) }

// Ran reports whether the record proves a part complete that only a run of the
// value's step makes, any but its metadata.
func (p TransferredRecordParts) Ran() bool {
	return slices.ContainsFunc(p.Complete, func(a PersistedPartAddress) bool { return a.Part != "metadata" })
}

// SentCall is a call of an engine's that gave a value which isn't of the call's own
// making, as a store keeps it on the value (cache_call_records.go).
type SentCall struct {
	Recipe digest.Digest
	// Self and Inputs are the call's term.
	Self   digest.Digest
	Inputs []digest.Digest
	Extras []call.ExtraDigest
	Field  string
}

// ReadSentCall returns what a row of an engine's telemetry has for a store to keep on a
// value: the row's call, or nil if the row has none that any other session can match,
// and what that call read, or nil if the row doesn't say. If Request is Recipe, the call
// made an entry of its own, and is to be kept only once it runs again (rerunCallToKeep).
// A call or a record that can't be read is logged, and left out.
func ReadSentCall(obs Observation) (*SentCall, *TransferredRead) {
	kept, err := callToKeep(obs)
	if err != nil {
		slog.Warn("remote call left out", "cache", obs.From.Cache, "number", obs.From.Number, "error", err)
	}
	var sent *SentCall
	switch {
	case err == nil && kept != nil:
		sent = &SentCall{Recipe: kept.recipe, Self: kept.self, Inputs: kept.inputs, Extras: kept.extras, Field: kept.field}
	case obs.Call != "":
		// Without its call, a record is of no use to anyone.
		return nil, nil
	}
	return sent, checkedCallReads(obs.From, obs.Reads)
}

// CheckTransferredReads returns those of a value's read records that can be made again,
// and an error that says what is wrong with the others. A store keeps the first, as an
// engine that merges them does (prepareMergedReads). plans has the digests of the plans
// that were found good, for the records of one bundle to share.
func CheckTransferredReads(reads []TransferredRead, plans map[digest.Digest]*ReadPlan) ([]TransferredRead, error) {
	var good []TransferredRead
	var errs []error
	for _, read := range reads {
		if _, err := (*Cache)(nil).decodeTransferredRead(read, plans); err != nil {
			errs = append(errs, err)
			continue
		}
		good = append(good, read)
	}
	return good, errors.Join(errs...)
}
