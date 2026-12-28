package dagql

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unique"

	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/opencontainers/go-digest"
)

// validateValueBundle checks a bundle and every record's payload.
func validateValueBundle(bundle ValueBundle) error {
	_, err := checkValueBundle("", bundle, false, nil)
	return err
}

// validateValueBundleShape checks a bundle as validateValueBundle does, except
// each record's payload: records are checked by validateTransferRecordShape,
// and a payload is decoded only to find the parts the record's offers and
// outputs name. The caller checks the payloads it uses.
func validateValueBundleShape(bundle ValueBundle) ([]uint64, error) {
	checked, err := checkValueBundle("", bundle, true, nil)
	if err != nil {
		return nil, err
	}
	return checked.order, nil
}

// checkedBundle is what the check of a bundle found: its ordinals in dependency
// order, and the values of its outputs, each at its output's place, the zero value
// for an output that has none.
type checkedBundle struct {
	order  []uint64
	values []SnapshotValue
}

// checkValueBundle checks a bundle as validateValueBundle does, or, with
// shapeOnly, as validateValueBundleShape does. from is the cache that sent it,
// which decides the numbers its records have (recordDependencies). declared has,
// for each row whose record carries its parts (TransferredValue.Parts), the
// parts it declares: its outputs are checked against those parts, without
// mapping them from its payload. Only an engine has a declared, and with
// shapeOnly and a declared, a row whose record carries its parts is checked
// without its payloads' JSON (validateUnpreparedRecordShape).
//
//nolint:gocyclo // one check per bundle field and record kind; splitting hides the order of the checks
func checkValueBundle(from CacheID, bundle ValueBundle, shapeOnly bool, declared map[uint64][]declaredPart) (*checkedBundle, error) {
	// An output that names its chain's layers by place in the bundle's list,
	// as an output of a bundle the Cloud builds does, is checked by
	// its places, each layer they name once (checkListedLayers). A prefix
	// output is checked as the chain it names: with one, every output gets
	// its chain resolved, on a copy of the outputs, leaving the caller's
	// bundle as it was.
	if slices.ContainsFunc(bundle.Outputs, func(output TransferredOutput) bool { return output.Prefix != nil }) {
		bundle.Outputs = slices.Clone(bundle.Outputs)
		if err := protocol.ResolveChainPrefixes(&bundle); err != nil {
			return nil, err
		}
	} else if err := checkListedLayers(bundle); err != nil {
		return nil, err
	}
	if len(bundle.Roots) == 0 {
		return nil, fmt.Errorf("bundle has no roots")
	}
	rows := make(bundleRows, len(bundle.Rows)+1)
	senders := transferSenders(bundle)
	sent := make(map[uint64]bool, len(bundle.Rows))
	for i := range bundle.Rows {
		row := &bundle.Rows[i]
		id := uint64(row.Ordinal)
		if id == 0 || id > uint64(len(bundle.Rows)) {
			return nil, fmt.Errorf("invalid ordinal %d", id)
		}
		if rows[id] != nil {
			return nil, fmt.Errorf("duplicate ordinal %d", id)
		}
		if row.Number == 0 {
			return nil, fmt.Errorf("row %d: no sender number", id)
		}
		if sent[row.Number] {
			return nil, fmt.Errorf("row %d: duplicate sender number %d", id, row.Number)
		}
		sent[row.Number] = true
		if row.Held != nil {
			if err := validateHeldRow(*row); err != nil {
				return nil, fmt.Errorf("row %d: %w", id, err)
			}
			rows[id] = row
			continue
		}
		validate := validateTransferRecord
		if shapeOnly {
			validate = validateTransferRecordShape
			// An engine merges a record that carries its parts with its
			// payload unprepared (valueMergePrep.markUnprepared), and its
			// first use checks the payload.
			if declared != nil && row.Parts != nil {
				validate = validateUnpreparedRecordShape
			}
		}
		if slices.Contains(row.Contents, "") {
			return nil, fmt.Errorf("row %d: empty content digest", id)
		}
		deps, err := recordDependencies(from, row, senders)
		if err == nil {
			err = validate(row.Record, deps)
		}
		if err != nil {
			return nil, fmt.Errorf("row %d: %w", id, err)
		}
		rows[id] = row
	}
	for i, transferred := range bundle.Calls {
		if transferred.Self == "" {
			return nil, fmt.Errorf("call %d: no self digest", i)
		}
		// Each input is named by one of the bundle's lists.
		for j, place := range transferred.Inputs {
			if place <= 0 || place > len(bundle.InputDigests) {
				return nil, fmt.Errorf("call %d: input %d's list %d is no list", i, j, place)
			}
		}
		if transferred.Key == "" {
			return nil, fmt.Errorf("call %d: no key", i)
		}
		if _, ok := rows.get(uint64(transferred.Value)); !ok {
			return nil, fmt.Errorf("call %d: value %d is no row", i, transferred.Value)
		}
	}
	for i, list := range bundle.InputDigests {
		if err := protocol.CheckClass(list); err != nil {
			return nil, fmt.Errorf("input list %d: %w", i+1, err)
		}
	}
	named := map[uint64]bool{}
	for _, output := range bundle.Outputs {
		named[uint64(output.Ordinal)] = true
	}
	// Validate complete addresses against the encoded output mapping. A pending
	// slot may replace the descriptor, but cannot change the part's existence.
	// Checking the shape only, a payload is mapped only for a row an offer or
	// an output names.
	// A row that carries its parts is checked against its declared ones in
	// place.
	addresses := map[uint64]map[string]CapturedCodecOutput{}
	for i, row := range rows {
		id := uint64(i)
		if row == nil || row.Held != nil || shapeOnly && !named[id] && len(row.Record.Envelope.PendingOffers) == 0 {
			continue
		}
		if _, ok := declared[id]; ok {
			continue
		}
		outputs, err := mapTransferredOutputs(row.Record)
		if err != nil {
			return nil, err
		}
		addresses[id] = map[string]CapturedCodecOutput{}
		for _, output := range outputs {
			key, err := partAddressKey(output.Address)
			if err != nil {
				return nil, err
			}
			addresses[id][key] = output
		}
	}
	// partAt returns the part a row's record has at an address key, as
	// mapped above: the last of its declared parts at the key, for a row
	// carrying its parts.
	partAt := func(id uint64, key string) (CapturedCodecOutput, bool) {
		if parts, ok := declared[id]; ok {
			for i := len(parts) - 1; i >= 0; i-- {
				if parts[i].key == key {
					return parts[i].output(), true
				}
			}
			return CapturedCodecOutput{}, false
		}
		part, ok := addresses[id][key]
		return part, ok
	}
	slots := map[string]bool{}
	validateSlot := func(id uint64, address PersistedPartAddress) error {
		key, err := partAddressKey(address)
		if err != nil {
			return err
		}
		part, ok := partAt(id, key)
		if !ok {
			return fmt.Errorf("row %d has no output at %s", id, key)
		}
		if part.State != "pending" {
			return fmt.Errorf("offer at final output %d:%s", id, key)
		}
		key = fmt.Sprintf("%d:%s", id, key)
		if slots[key] {
			return fmt.Errorf("duplicate offered address %s", key)
		}
		slots[key] = true
		return nil
	}
	for i, row := range rows {
		if row == nil {
			continue
		}
		id := uint64(i)
		for _, offer := range row.Record.Envelope.PendingOffers {
			if err := validateSlot(id, offer.Address); err != nil {
				return nil, err
			}
			key, _ := partAddressKey(offer.Address)
			part, _ := partAt(id, key)
			if err := validateTransferOffer(offer, part); err != nil {
				return nil, err
			}
		}
	}
	outputDeps := map[uint64][]uint64{}
	described := map[string]bool{}
	values, records := make([]SnapshotValue, len(bundle.Outputs)), partValueRecords{}
	for i, output := range bundle.Outputs {
		id := uint64(output.Ordinal)
		row, ok := rows.get(id)
		if !ok {
			return nil, fmt.Errorf("output names missing ordinal %d", id)
		}
		// An output on a held row is checked against the recipient's own
		// copy of the row, which the bundle doesn't carry
		// (checkOutputPart).
		held := row.Held != nil
		key, err := partAddressKey(output.Address)
		if err != nil {
			return nil, err
		}
		composite := fmt.Sprintf("%d:%s", id, key)
		if described[composite] {
			return nil, fmt.Errorf("duplicate output %s", composite)
		}
		described[composite] = true
		part, ok := partAt(id, key)
		if !ok && !held {
			return nil, fmt.Errorf("unknown output address %s", composite)
		}
		switch output.State {
		case "pending", "completed", "absent", "metadata":
		default:
			return nil, fmt.Errorf("invalid output state %q", output.State)
		}
		if slots[composite] {
			return nil, fmt.Errorf("duplicate offer description %s", composite)
		}
		if output.Value != nil {
			if values[i], err = records.snapshotValue(*output.Value); err != nil {
				return nil, fmt.Errorf("%s: %w", composite, err)
			}
		}
		if !held {
			if err := checkOutputPart(output, values[i], part, bundle.Layers); err != nil {
				return nil, fmt.Errorf("%s: %w", composite, err)
			}
		}
		if output.Value != nil {
			if err := validateSnapshotValue(values[i]); err != nil {
				return nil, err
			}
			for _, service := range output.Value.Services {
				if _, ok := rows.get(service); !ok {
					return nil, fmt.Errorf("output refers to missing service %d", service)
				}
			}
		}
		if output.State == "completed" && output.Chain == nil {
			return nil, fmt.Errorf("completed selection requires chain")
		}
		if output.Chain == nil {
			// A pending output with no chain says its producer knows the part
			// has no source: a merge attaches no offer to its row
			// (embedMergedParts), and the part is made. It may keep its owner,
			// which holds the rows it names in the closure below, as the owner
			// of an offer does.
			if output.Owner != nil {
				if output.State != "pending" {
					return nil, fmt.Errorf("output owner without chain")
				}
				outputDeps[id] = append(outputDeps[id], output.Owner.DependencyIDs...)
			}
			continue
		}
		if output.Value == nil || output.Owner == nil || output.State != "completed" {
			return nil, fmt.Errorf("chain requires completed descriptor and owner")
		}
		if held {
			slots[composite] = true
		} else if err := validateSlot(id, output.Address); err != nil {
			return nil, err
		}
		outputDeps[id] = append(outputDeps[id], output.Owner.DependencyIDs...)
	}
	order, err := bundleClosure(bundle, rows, func(id uint64, row *TransferredValue) []uint64 {
		var deps []uint64
		for _, offer := range row.Record.Envelope.PendingOffers {
			deps = append(deps, offer.Owner.DependencyIDs...)
		}
		return append(deps, outputDeps[id]...)
	})
	if err != nil {
		return nil, err
	}
	return &checkedBundle{order: order, values: values}, nil
}

// bundleClosure returns the ordinals of the roots' closure in dependency
// order, walking from each root through each row's dependencies and, with
// edges, the rows edges gives it besides. It refuses a cycle, a dependency on
// a row the bundle doesn't carry, a duplicate root, and a row outside the
// closure. rows has each of the bundle's rows at its ordinal.
func bundleClosure(bundle ValueBundle, rows bundleRows, edges func(id uint64, row *TransferredValue) []uint64) ([]uint64, error) {
	seen := map[uint64]uint8{}
	var order []uint64
	var walk func(uint64) error
	walk = func(id uint64) error {
		row, ok := rows.get(id)
		if !ok {
			return fmt.Errorf("missing dependency ordinal %d", id)
		}
		if seen[id] == 1 {
			return fmt.Errorf("ownership cycle through ordinal %d", id)
		}
		if seen[id] == 2 {
			return nil
		}
		seen[id] = 1
		for _, dep := range row.Deps {
			if err := walk(uint64(dep)); err != nil {
				return err
			}
		}
		if edges != nil {
			for _, dep := range edges(id, row) {
				if err := walk(dep); err != nil {
					return err
				}
			}
		}
		seen[id] = 2
		order = append(order, id)
		return nil
	}
	roots := map[uint64]bool{}
	for _, root := range bundle.Roots {
		id := uint64(root.Ordinal)
		if roots[id] {
			return nil, fmt.Errorf("duplicate root %d", id)
		}
		roots[id] = true
		if err := walk(id); err != nil {
			return nil, err
		}
	}
	if len(seen) != len(bundle.Rows) {
		return nil, fmt.Errorf("bundle contains rows outside its root closure")
	}
	return order, nil
}

// validateHeldRow checks a held row: that it names its entry one way, a V in
// its algorithm:encoded form (Vs are xxh3, which go-digest doesn't validate)
// or a number, and carries neither a record nor anything that says more of one.
// Its dependencies are checked as any row's are.
func validateHeldRow(row TransferredValue) error {
	switch held := row.Held; {
	case held.Number != 0 && held.V != "":
		return fmt.Errorf("held row names its entry twice")
	case held.Number == 0:
		if algorithm, encoded, ok := strings.Cut(string(held.V), ":"); !ok || algorithm == "" || encoded == "" {
			return fmt.Errorf("held value %q is not a digest", held.V)
		}
	}
	if !reflect.ValueOf(row.Record).IsZero() {
		return fmt.Errorf("held row carries a record")
	}
	if len(row.DepNumbers) > 0 {
		return fmt.Errorf("held row carries a record's numbers")
	}
	if len(row.Contents) > 0 {
		return fmt.Errorf("held row carries content digests")
	}
	if len(row.Reads) > 0 {
		return fmt.Errorf("held row carries reads")
	}
	if row.Run != nil {
		return fmt.Errorf("held row names a run")
	}
	return nil
}

// checkOutputPart checks an output, whose value is value, against the part its
// row's record has at the output's address: the same state, or a completed output
// of a part the record has pending; and an output with a chain, which becomes an
// offer, only of a pending part, and as an offer the part takes. An output that
// names its chain's layers by place in its bundle's list, which is listed, is
// checked by those places (validateListedOffer), whose layers checkListedLayers
// checked.
func checkOutputPart(output TransferredOutput, value SnapshotValue, part CapturedCodecOutput, listed []BundleLayer) error {
	if output.State != part.State && (part.State != "pending" || output.State != "completed") {
		return fmt.Errorf("output state differs from recorded part: %s against %s", output.State, part.State)
	}
	if output.Chain == nil || output.Value == nil || output.Owner == nil {
		return nil
	}
	if part.State != "pending" {
		return fmt.Errorf("offer at final output")
	}
	offer := PersistedPartOffer{Address: output.Address, Value: value, Chain: *output.Chain, Owner: *output.Owner}
	if output.Layers != nil {
		return validateListedOffer(offer, part, output.Layers, listed)
	}
	return validateTransferOffer(offer, part)
}

// checkListedLayers checks the layers a bundle's outputs name by place, as
// resolving them into the outputs' chains and checking those would
// (resolveSharedLayers, validateTransferOffer): every place an output names
// is in the bundle's list, and every layer named is checked once, with its
// pack.
func checkListedLayers(bundle ValueBundle) error {
	var named []bool
	for _, output := range bundle.Outputs {
		if output.Layers == nil {
			continue
		}
		if output.Chain == nil {
			return fmt.Errorf("output %d names layers without a chain", output.Ordinal)
		}
		if named == nil {
			named = make([]bool, len(bundle.Layers))
		}
		for _, place := range output.Layers {
			if place < 0 || place >= len(bundle.Layers) {
				return fmt.Errorf("output %d names layer %d of %d", output.Ordinal, place, len(bundle.Layers))
			}
			named[place] = true
		}
	}
	for place, listed := range bundle.Layers {
		if named == nil || !named[place] {
			continue
		}
		if err := protocol.ValidateExportLayer(listed.Layer); err != nil {
			return err
		}
		if listed.Pack != "" {
			if err := listed.Pack.Validate(); err != nil {
				return fmt.Errorf("invalid pack of layer %s: %w", listed.Layer.Descriptor.Digest, err)
			}
		}
	}
	return nil
}

// transferIdentityPlan is a merged row's identity, as its merge's private
// cache derived it (transferIdentityPlanOf), and what the commit reads of
// the row's private entry: its call frame, description and record type. A
// held row's is its recipe alone. It holds no private entry, so the private
// cache goes with the preparation (dropRecordCopies). The commit names a
// record's K and term inputs anew over the entries the rows below it land on
// (cache_merge_landing.go), by inputRefs, over and codes.
type transferIdentityPlan struct {
	frame                   *ResultCall
	description, recordType unique.Handle[string]
	recipe, self            digest.Digest
	inputs                  []digest.Digest
	provenance              []egraphInputProvenanceKind
	// inputRefs are what the term's inputs are of.
	inputRefs []ResultCallStructuralInputRef
	// over are the rows the frame refers to, inline calls included, by
	// ordinal.
	over []uint64
	// codes are the content digests of the rows the frame names as modules,
	// by ordinal, where they have one, and codeApart is whether any module
	// the frame names has one, a call written inline included: a call takes
	// its module by it (keyDerivation.codeOfRef).
	codes     map[uint64]digest.Digest
	codeApart bool
	// runValue is the V of the run that the row, of a step that can differ,
	// names, and empty for any other row. It is hashed here, outside the graph
	// lock.
	runValue digest.Digest
}

// transferSenderNumbers maps a bundle's ordinals to its rows' sender numbers.
// A record that its own cache sends names itself and every row it references by
// that cache's entry numbers, as the cache stores it: everything else in the
// bundle, the rows' dependencies, roots, outputs and calls, names rows by
// ordinal.
type transferSenderNumbers map[uint64]uint64

// transferSenders returns the bundle's ordinals' sender numbers.
func transferSenders(bundle ValueBundle) transferSenderNumbers {
	senders := make(transferSenderNumbers, len(bundle.Rows))
	for _, row := range bundle.Rows {
		senders[uint64(row.Ordinal)] = row.Number
	}
	return senders
}

// dependencies returns a row's dependencies, ordinals, as the sender numbers
// its record's references name them by; one no row has becomes 0, which
// validation refuses.
func (s transferSenderNumbers) dependencies(deps []TransferOrdinal) []uint64 {
	out := make([]uint64, len(deps))
	for i, dep := range deps {
		out[i] = s[uint64(dep)]
	}
	return out
}

// recordDependencies returns the numbers that a row's record has for the rows
// it can refer to, all of which are dependencies of the row. An engine's records
// have the engine's own numbers, its rows'. The Cloud doesn't read a record: it
// sends it as it got it, under a number of its own, and says in DepNumbers what
// the record calls each of the row's dependencies, or 0 for one that the record
// doesn't refer to.
func recordDependencies(from CacheID, row *TransferredValue, senders transferSenderNumbers) ([]uint64, error) {
	if from != cloudCacheID {
		if row.Record.ResultID != row.Number {
			return nil, fmt.Errorf("record %d is not its sender number %d", row.Record.ResultID, row.Number)
		}
		if len(row.DepNumbers) > 0 {
			return nil, fmt.Errorf("numbers of dependencies, which only the Cloud sends")
		}
		if len(row.Contents) > 0 {
			return nil, fmt.Errorf("content digests beside the record, which only the Cloud sends")
		}
		return senders.dependencies(row.Deps), nil
	}
	if len(row.DepNumbers) != len(row.Deps) {
		return nil, fmt.Errorf("%d numbers for %d dependencies", len(row.DepNumbers), len(row.Deps))
	}
	if slices.Contains(row.DepNumbers, row.Record.ResultID) {
		return nil, fmt.Errorf("a dependency has the record's own number %d", row.Record.ResultID)
	}
	return namedDependencies(row.DepNumbers), nil
}

// namedDependencies returns those of a row's DepNumbers that are numbers: the
// others are of dependencies that the record doesn't refer to.
func namedDependencies(numbers []uint64) []uint64 {
	if !slices.Contains(numbers, 0) {
		return numbers
	}
	return slices.DeleteFunc(slices.Clone(numbers), func(number uint64) bool { return number == 0 })
}

// recordReferencesScan is up to how many dependencies recordReferences looks a
// number up among without a map.
const recordReferencesScan = 32

// recordReferences returns a visitor of the references of a row's record, which
// has each name its row by ordinal, not by the number that the record has for it,
// and passes it to visit. Each of the row's DepNumbers is set.
func recordReferences(row *TransferredValue, visit PersistedRefVisitor) PersistedRefVisitor {
	place := func(number uint64) (int, bool) {
		i := slices.Index(row.DepNumbers, number)
		return i, i >= 0
	}
	if len(row.DepNumbers) > recordReferencesScan {
		places := make(map[uint64]int, len(row.DepNumbers))
		for i, number := range row.DepNumbers {
			places[number] = i
		}
		place = func(number uint64) (int, bool) {
			i, ok := places[number]
			return i, ok
		}
	}
	self, ordinal := row.Record.ResultID, uint64(row.Ordinal)
	return func(ref *PersistedRef) error {
		if ref.RecipeID != nil || ref.ResultID == 0 {
			return nil
		}
		if ref.ResultID == self {
			ref.ResultID = ordinal
			return visit(ref)
		}
		i, ok := place(ref.ResultID)
		if !ok {
			return fmt.Errorf("transfer reference %d names no row", ref.ResultID)
		}
		ref.ResultID = uint64(row.Deps[i])
		return visit(ref)
	}
}

// bundleRows are a bundle's rows by ordinal, as checkValueBundle checks
// them: the row of each ordinal it has checked so far, at that index.
type bundleRows []*TransferredValue

// get returns the row of ordinal id, if checked.
func (rows bundleRows) get(id uint64) (*TransferredValue, bool) {
	if id >= uint64(len(rows)) || rows[id] == nil {
		return nil, false
	}
	return rows[id], true
}
