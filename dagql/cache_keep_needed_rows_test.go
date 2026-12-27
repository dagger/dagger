package dagql

import "slices"

// A test decides the rows of a built bundle as an export's capture decides its
// own (keepRows), to check the one against the other.

// KeepNeededBundleRows leaves out of bundle the known rows nothing in it
// stands on, as an export's capture does of its rows (keepRows), linking past
// them and renumbering what it keeps and every ordinal bundle and chains
// name. It is for a producer of bundles other than a capture, such as a tool
// that rebuilds an engine's exports from a saved store, so that its bundles
// carry what an engine's would. It returns how many held rows it left out,
// and, when it sends the bundle as it is, why (ExportedValues.KeptEveryRow).
func KeepNeededBundleRows(bundle *ValueBundle, chains *SelectedChains) (leftOut int, keptEveryRow string) {
	order := make([]*capturedTransferRow, len(bundle.Values))
	for i, v := range bundle.Values {
		order[i] = &capturedTransferRow{ordinal: v.Ordinal}
	}
	_, leftOut, keptEveryRow = keepNeededRows(bundle, chains, order)
	return leftOut, keptEveryRow
}

// keepNeededRows leaves out of a built bundle the known rows nothing in it
// stands on, and returns the captured rows it keeps, in order, renumbered to
// their new ordinals, how many held rows it left out, and, when it sends the
// bundle as it is for a reason, the reason. An export's capture decides the
// same of its rows before it builds their values (keepRows), with the same
// code over a graph of its rows.
//
// A row is needed when it is a root, a row the bundle carries in full, a
// row an output sits on, or one named by an output's owner or services, or
// by a full row's dependencies or its offers' owners and services. The
// bundle carries the needed rows only. A held row that isn't needed goes,
// with nothing needed below it or as a link on the way down to a part or a
// new row: a needed held row above links past it to the needed rows below
// (heldRowLinks), so that the bundle stays a closure of its roots, each
// root reaching every needed row it reached. A held row with nothing needed
// below it goes with no links, standing for its closure, as a held row does
// in an export that selects no parts. A held row's links name no
// dependencies of the recipient's entry: the recipient keeps its own, and
// checks each held row the bundle carries against its own copy. The rows a
// held row stands for this way, and those a link went past, aren't checked
// there, so a copy of one that has expired on the recipient stays so until
// a bundle carries the row as needed or in full.
//
// Ordinals are dense, so the rows kept are renumbered, with every ordinal
// the bundle and chains name: dependencies, roots, outputs, their owners,
// services and prefixes, and offers. A row left out carries no output, so
// no chain names one.
//
// It sends the bundle as it is, with a reason, when the bundle's values
// aren't its captured rows, one each at its ordinal (keptAllRows,
// keptAllOrdinals), or when a needed row isn't reached through the kept
// links (keptAllUnreached). A capture can only come to the last: settle
// renumbers the kept roots' rows densely in its order, and a bundle the merge
// would accept reaches every row it carries from its roots, every needed row
// through links that keep it. A reason on an export is a bug.
func keepNeededRows(bundle *ValueBundle, chains *SelectedChains, order []*capturedTransferRow) ([]*capturedTransferRow, int, string) {
	n := len(bundle.Values)
	if n == 0 {
		return order, 0, ""
	}
	if len(order) != n {
		return order, 0, keptAllRows
	}
	for i, v := range bundle.Values {
		if uint64(v.Ordinal) != uint64(i+1) || order[i].ordinal != v.Ordinal {
			return order, 0, keptAllOrdinals
		}
	}
	needed, outputOwners := neededBundleRows(*bundle)
	graph := bundleRowGraph(*bundle, outputOwners)
	links := heldRowLinks(graph, needed)
	kept := reachedRows(graph, links)
	for i := range needed {
		if needed[i] && !kept[i] {
			return order, 0, keptAllUnreached
		}
	}
	rows, leftOut := renumberKeptRows(bundle, chains, order, kept, links)
	return rows, leftOut, ""
}

// Why keepNeededRows sent a bundle as it was, beside keptAllUnreached.
const (
	// keptAllRows: the bundle's values and its captured rows differ in
	// number.
	keptAllRows = "rows"
	// keptAllOrdinals: a value isn't at its ordinal, or isn't its captured
	// row's.
	keptAllOrdinals = "ordinals"
)

// bundleRowIndex is the index in a bundle of n values of the row of
// ordinal o, or -1 for none.
func bundleRowIndex(n int, o uint64) int {
	if o == 0 || o > uint64(n) {
		return -1
	}
	return int(o - 1)
}

// neededBundleRows marks, by index, the rows of bundle something in it
// stands on (keepNeededRows), and returns, by index, the rows each row's
// outputs' owners name, which the bundle's check walks with its
// dependencies.
func neededBundleRows(bundle ValueBundle) ([]bool, map[int][]uint64) {
	n := len(bundle.Values)
	needed := make([]bool, n)
	need := func(ordinals ...uint64) {
		for _, o := range ordinals {
			if i := bundleRowIndex(n, o); i >= 0 {
				needed[i] = true
			}
		}
	}
	for _, root := range bundle.Roots {
		need(uint64(root.Ordinal))
	}
	for _, v := range bundle.Values {
		if v.Held != "" {
			continue
		}
		need(uint64(v.Ordinal))
		need(v.DependencyIDs...)
		for _, offer := range v.Record.Envelope.PendingOffers {
			need(offer.Owner.DependencyIDs...)
			need(serviceOrdinals(offer.Value.Services)...)
		}
	}
	outputDeps := map[int][]uint64{}
	for _, out := range bundle.Outputs {
		need(uint64(out.Ordinal))
		if out.Prefix != nil {
			need(uint64(out.Prefix.Ordinal))
		}
		if out.Owner != nil {
			need(out.Owner.DependencyIDs...)
			if i := bundleRowIndex(n, uint64(out.Ordinal)); i >= 0 {
				outputDeps[i] = append(outputDeps[i], out.Owner.DependencyIDs...)
			}
		}
		if out.Value != nil {
			need(serviceOrdinals(out.Value.Services)...)
		}
	}
	return needed, outputDeps
}

// serviceOrdinals are the rows service bindings name.
func serviceOrdinals(services []TransferredServiceBinding) []uint64 {
	out := make([]uint64, 0, len(services))
	for _, service := range services {
		out = append(out, service.ServiceResultID)
	}
	return out
}

// bundleRowGraph is the graph of bundle's rows, given the rows its outputs'
// owners name, by the output's row (neededBundleRows).
func bundleRowGraph(bundle ValueBundle, outputOwners map[int][]uint64) rowGraph {
	n := len(bundle.Values)
	graph := rowGraph{held: make([]bool, n), deps: make([][]int, n), owners: make([][]int, n)}
	add := func(rows *[]int, ordinals []uint64) {
		for _, o := range ordinals {
			if j := bundleRowIndex(n, o); j >= 0 {
				*rows = append(*rows, j)
			}
		}
	}
	for i, v := range bundle.Values {
		graph.held[i] = v.Held != ""
		add(&graph.deps[i], v.DependencyIDs)
		for _, offer := range v.Record.Envelope.PendingOffers {
			add(&graph.owners[i], offer.Owner.DependencyIDs)
		}
	}
	for i, ordinals := range outputOwners {
		add(&graph.owners[i], ordinals)
	}
	for _, root := range bundle.Roots {
		add(&graph.roots, []uint64{uint64(root.Ordinal)})
	}
	return graph
}

// renumberKeptRows leaves out of bundle the rows not kept, gives each kept
// held row its links (heldRowLinks), and renumbers the kept rows, and every
// ordinal the bundle and chains name, densely in their order. It returns the
// captured rows kept, renumbered, and how many held rows it left out; with
// none left out, it changes nothing.
func renumberKeptRows(bundle *ValueBundle, chains *SelectedChains, order []*capturedTransferRow, kept []bool, links [][]int) ([]*capturedTransferRow, int) {
	n := len(bundle.Values)
	renumber := make([]uint64, n)
	keptRows := make([]*capturedTransferRow, 0, n)
	values := make([]TransferredValue, 0, n)
	leftOut := 0
	for i, v := range bundle.Values {
		if !kept[i] {
			if v.Held != "" {
				leftOut++
			}
			continue
		}
		renumber[i] = uint64(len(values) + 1)
		if v.Held != "" {
			v.DependencyIDs = linkOrdinals(links[i])
		}
		values = append(values, v)
		keptRows = append(keptRows, order[i])
	}
	if leftOut == 0 {
		return order, 0
	}
	to := func(o uint64) uint64 {
		if i := bundleRowIndex(n, o); i >= 0 {
			return renumber[i]
		}
		return o
	}
	for i := range values {
		renumberValue(&values[i], to)
	}
	for _, row := range keptRows {
		row.ordinal = TransferOrdinal(to(uint64(row.ordinal)))
	}
	bundle.Values = values
	for i := range bundle.Roots {
		bundle.Roots[i].Ordinal = TransferOrdinal(to(uint64(bundle.Roots[i].Ordinal)))
	}
	for i := range bundle.Outputs {
		renumberOutput(&bundle.Outputs[i], to)
	}
	for i := range bundle.Calls {
		bundle.Calls[i].Value = TransferOrdinal(to(uint64(bundle.Calls[i].Value)))
	}
	if chains != nil {
		for i := range chains.Entries {
			chains.Entries[i].Ordinal = TransferOrdinal(to(uint64(chains.Entries[i].Ordinal)))
		}
	}
	return keptRows, leftOut
}

// linkOrdinals are the ordinals of the rows at indexes, nil for none.
func linkOrdinals(indexes []int) []uint64 {
	if len(indexes) == 0 {
		return nil
	}
	ordinals := make([]uint64, len(indexes))
	for i, j := range indexes {
		ordinals[i] = uint64(j + 1)
	}
	return ordinals
}

// renumberValue renumbers a value's ordinal, dependencies, and its offers'
// owners and services by to, copying what it changes.
func renumberValue(v *TransferredValue, to func(uint64) uint64) {
	v.Ordinal = TransferOrdinal(to(uint64(v.Ordinal)))
	v.DependencyIDs = mapOrdinals(v.DependencyIDs, to)
	if len(v.Record.Envelope.PendingOffers) == 0 {
		return
	}
	offers := slices.Clone(v.Record.Envelope.PendingOffers)
	for j := range offers {
		offers[j].Owner.DependencyIDs = mapOrdinals(offers[j].Owner.DependencyIDs, to)
		offers[j].Value.Services = mapServices(offers[j].Value.Services, to)
	}
	v.Record.Envelope.PendingOffers = offers
}

// renumberOutput renumbers an output's row, its prefix's, its owner's
// dependencies and its services by to, copying what it changes.
func renumberOutput(out *TransferredOutput, to func(uint64) uint64) {
	out.Ordinal = TransferOrdinal(to(uint64(out.Ordinal)))
	if out.Prefix != nil {
		prefix := *out.Prefix
		prefix.Ordinal = TransferOrdinal(to(uint64(prefix.Ordinal)))
		out.Prefix = &prefix
	}
	if out.Owner != nil {
		owner := *out.Owner
		owner.DependencyIDs = mapOrdinals(owner.DependencyIDs, to)
		out.Owner = &owner
	}
	if out.Value != nil {
		value := *out.Value
		value.Services = mapServices(value.Services, to)
		out.Value = &value
	}
}

// mapOrdinals returns ordinals renumbered by to, in a new slice.
func mapOrdinals(ordinals []uint64, to func(uint64) uint64) []uint64 {
	if ordinals == nil {
		return nil
	}
	out := make([]uint64, len(ordinals))
	for i, o := range ordinals {
		out[i] = to(o)
	}
	return out
}

// mapServices returns service bindings whose rows are renumbered by to, in a
// new slice.
func mapServices(services []TransferredServiceBinding, to func(uint64) uint64) []TransferredServiceBinding {
	if services == nil {
		return nil
	}
	out := slices.Clone(services)
	for i := range out {
		out[i].ServiceResultID = to(out[i].ServiceResultID)
	}
	return out
}
