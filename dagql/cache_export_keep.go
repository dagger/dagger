package dagql

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// ownerRows names the rows the owner of an offer names, for the offers an
// export's capture makes: the services the offer's value binds, and the
// session resources the offer's row needs, those of the rows below it.
type ownerRows struct {
	capture *HeldCapturedClosure
	// sessions are the rows below each row, itself included, that carry a
	// session resource handle, sorted: each row's once, from its
	// dependencies'.
	sessions map[sharedResultID][]uint64
}

func newOwnerRows(capture *HeldCapturedClosure) *ownerRows {
	return &ownerRows{capture: capture, sessions: map[sharedResultID][]uint64{}}
}

// of returns, sorted, the rows by number that the owner of an offer of value
// on row names.
func (owners *ownerRows) of(row *capturedTransferRow, value *SnapshotValue) ([]uint64, error) {
	var ids []uint64
	if value != nil {
		for _, service := range value.Services {
			ids = append(ids, service.ServiceResultID)
		}
	}
	sessions, err := owners.sessionRows(row)
	if err != nil {
		return nil, err
	}
	ids = append(ids, sessions...)
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

// sessionRows returns the rows below row, itself included, that carry a
// session resource handle, sorted, walking each row once. A row that was left
// out of the capture before its sessions were walked is an error: what is
// below it is no longer there to walk.
func (owners *ownerRows) sessionRows(row *capturedTransferRow) ([]uint64, error) {
	if ids, ok := owners.sessions[row.shared.id]; ok {
		return ids, nil
	}
	if hook := owners.capture.cache.testOwnerWalked; hook != nil {
		hook(uint64(row.shared.id))
	}
	var ids []uint64
	if row.shared.sessionResourceHandle != "" {
		ids = append(ids, uint64(row.shared.id))
	}
	for _, dep := range row.deps {
		below := owners.capture.rows[sharedResultID(dep)]
		if below == nil {
			return nil, fmt.Errorf("row %d below row %d is outside the captured closure", dep, row.shared.id)
		}
		belowIDs, err := owners.sessionRows(below)
		if err != nil {
			return nil, err
		}
		ids = append(ids, belowIDs...)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	owners.sessions[row.shared.id] = ids
	return ids, nil
}

// forgetLeftOut drops what it knows of the rows the capture left out.
func (owners *ownerRows) forgetLeftOut() {
	for id := range owners.sessions {
		if owners.capture.rows[id] == nil {
			delete(owners.sessions, id)
		}
	}
}

// partRoutes are the routes of the parts of an export's rows, each found
// once: the capture reads them when it decides which rows it keeps, and again
// when it makes the outputs.
type partRoutes map[partRouteKey]partRoute

type partRouteKey struct {
	row  sharedResultID
	part string
}

type partRoute struct {
	route LazyOperationRoute
	err   error
}

func (routes partRoutes) of(c *Cache, row *capturedTransferRow, address PersistedPartAddress, part string) partRoute {
	key := partRouteKey{row: row.shared.id, part: part}
	if found, ok := routes[key]; ok {
		return found
	}
	if hook := c.testPartRouted; hook != nil {
		hook(uint64(row.shared.id))
	}
	route, err := routePartRecord(row.record, address)
	routes[key] = partRoute{route: route, err: err}
	return routes[key]
}

// outputKey names the output at a row's ordinal and part's key.
func outputKey(ordinal TransferOrdinal, part string) string {
	return fmt.Sprintf("%d:%s", ordinal, part)
}

// chainEntryOf is the first of the chains' entries for each selected output,
// by its row's ordinal and its part.
func chainEntryOf(entries []SelectedChain) map[string]int {
	entryOf := map[string]int{}
	for i, entry := range entries {
		part, _ := partAddressKey(entry.Address)
		if _, ok := entryOf[outputKey(entry.Ordinal, part)]; !ok {
			entryOf[outputKey(entry.Ordinal, part)] = i
		}
	}
	return entryOf
}

// resolvedOutput is a selected output at the row and part it names, found
// through the rows on its way down from the row it was selected on.
type resolvedOutput struct {
	row *capturedTransferRow
	out CapturedCodecOutput
}

// resolveOutputs finds the row and part of each of the capture's selected
// outputs. It does so before the capture leaves any row out, which may be a
// row on an output's way down: only the row an output ends at is in the
// bundle.
func (capture *HeldCapturedClosure) resolveOutputs() ([]resolvedOutput, error) {
	resolved := make([]resolvedOutput, 0, len(capture.outputs))
	for _, sel := range capture.outputs {
		row, out, err := selectedCapturedOutput(capture, sel)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, resolvedOutput{row: row, out: out})
	}
	return resolved, nil
}

// prefixParts calls visit, in the capture's order, for each complete part of
// a row that a selected chain's snapshot walk passed (walkedBy names the
// chains whose walk did), unless it is a selected output or a part the bundle
// offers serves by delegation (prefixServedByDelegation): each is a prefix
// of the chain, an output of its own. visit adds the part to offered, if it
// offers it.
func (capture *HeldCapturedClosure) prefixParts(walkedBy func(snapshotID string) []int, selected, offered map[string]bool, routes partRoutes, visit func(row *capturedTransferRow, out CapturedCodecOutput, walked []int) error) error {
	for _, row := range capture.order {
		for _, out := range row.outputs {
			// Only a snapshot a selected chain walked is a prefix: most of
			// the closure's parts are no chain's.
			walked := walkedBy(out.SnapshotID)
			if out.State != "completed" || out.SnapshotID == "" || out.Value == nil || len(walked) == 0 {
				continue
			}
			part, _ := partAddressKey(out.Address)
			if selected[outputKey(row.ordinal, part)] {
				continue
			}
			if found := routes.of(capture.cache, row, out.Address, part); found.err == nil && prefixServedByDelegation(found.route, capture.rows, offered) {
				continue
			}
			if err := visit(row, out, walked); err != nil {
				return err
			}
		}
	}
	return nil
}

// neededRows marks, by index in the capture's order, the rows its bundle
// stands on, whatever else it carries, and returns by row the rows its
// outputs' owners name. It does so
// before the chains are built, so before it knows which parts become
// prefixes of them: of the parts on a snapshot a chain walked (walkedBy, the
// snapshots it names), it takes every one a prefix may stand for, and no part
// served by delegation to a part only a prefix offers. A held row it keeps
// for a part that then isn't a prefix, because the chain has no layer at that
// snapshot, stays in the bundle with nothing standing on it. The rows it
// marks are those of the bundle's outputs and what they name, and every row
// in full with its dependencies.
func (capture *HeldCapturedClosure) neededRows(outputs []resolvedOutput, entries []SelectedChain, walkedBy func(snapshotID string) []int, owners *ownerRows, routes partRoutes) ([]bool, map[sharedResultID][]uint64, error) {
	needed := make([]bool, len(capture.order))
	need := func(id uint64) {
		if row := capture.rows[sharedResultID(id)]; row != nil {
			needed[row.ordinal-1] = true
		}
	}
	for _, root := range capture.roots {
		needed[root.Ordinal-1] = true
	}
	for i, row := range capture.order {
		if row.held {
			// A row last sent over an unrun step, and bound now, goes once
			// more: a later export's walk ends at it again once nothing
			// below it is unrun (holdTransferClosure).
			needed[i] = needed[i] || row.sentOverUnrun && !row.unbound
			continue
		}
		needed[i] = true
		for _, dep := range row.deps {
			need(dep)
		}
	}
	outputOwners := map[sharedResultID][]uint64{}
	name := func(row *capturedTransferRow, value *SnapshotValue) error {
		ids, err := owners.of(row, value)
		if err != nil {
			return err
		}
		outputOwners[row.shared.id] = append(outputOwners[row.shared.id], ids...)
		for _, id := range ids {
			need(id)
		}
		return nil
	}
	entryOf := chainEntryOf(entries)
	selected, offered := map[string]bool{}, map[string]bool{}
	for _, resolved := range outputs {
		row, out := resolved.row, resolved.out
		needed[row.ordinal-1] = true
		part, _ := partAddressKey(out.Address)
		key := outputKey(row.ordinal, part)
		selected[key] = true
		if _, ok := entryOf[key]; ok {
			offered[key] = true
			if err := name(row, out.Value); err != nil {
				return nil, nil, err
			}
		} else if out.Value != nil {
			for _, service := range out.Value.Services {
				need(service.ServiceResultID)
			}
		}
	}
	// A prefix output names the row of the chain it is a prefix of, which is
	// a selected output's, and owns what its part's owner does.
	err := capture.prefixParts(walkedBy, selected, offered, routes, func(row *capturedTransferRow, out CapturedCodecOutput, _ []int) error {
		needed[row.ordinal-1] = true
		return name(row, out.Value)
	})
	if err != nil {
		return nil, nil, err
	}
	return needed, outputOwners, nil
}

// rowGraph is the graph of the capture's rows, by index in its order, an
// index being the row's ordinal less one (settle), given the rows each row's
// outputs' owners name by row.
func (capture *HeldCapturedClosure) rowGraph(outputOwners map[sharedResultID][]uint64) rowGraph {
	n := len(capture.order)
	graph := rowGraph{held: make([]bool, n), deps: make([][]int, n), owners: make([][]int, n), roots: make([]int, 0, len(capture.roots))}
	total := 0
	for _, row := range capture.order {
		total += len(row.deps)
	}
	below := make([]int, 0, total)
	for i, row := range capture.order {
		graph.held[i] = row.held
		start := len(below)
		for _, id := range row.deps {
			if dep := capture.rows[sharedResultID(id)]; dep != nil {
				below = append(below, int(dep.ordinal)-1)
			}
		}
		graph.deps[i] = below[start:len(below):len(below)]
	}
	for id, ids := range outputOwners {
		row := capture.rows[id]
		for _, owner := range ids {
			if dep := capture.rows[sharedResultID(owner)]; dep != nil {
				graph.owners[row.ordinal-1] = append(graph.owners[row.ordinal-1], int(dep.ordinal)-1)
			}
		}
	}
	for _, root := range capture.roots {
		graph.roots = append(graph.roots, int(root.Ordinal)-1)
	}
	return graph
}

// keptAllUnreached is why an export left out none of the known rows though it
// could have (ExportedValues.KeptEveryRow): a needed row isn't reached through
// the kept links.
const keptAllUnreached = "unreached"

// keepRows leaves out of the capture the known rows nothing in its bundle
// stands on, renumbers the rest, and releases the ownership it held of the rows
// it left out. It returns how many it left out and, when it leaves out none
// though it could have, why (keptAllUnreached). A reason is a bug: a bundle
// the merge would accept reaches every row it carries from its roots, every
// needed row through links that keep it. A test decides the same of a built
// bundle, with the same code over the bundle's graph, and compares the two.
//
// A row is needed when it is a root, a row the bundle carries in full, a
// row an output sits on, or one named by an output's owner or services, or
// by a full row's dependencies or its offers' owners and services
// (neededRows). The bundle carries the needed rows only. A held row that isn't
// needed goes, with nothing needed below it or as a link on the way down to a
// part or a new row: a needed held row above links past it to the needed rows
// below (heldRowLinks), so that the bundle stays a closure of its roots, each
// root reaching every needed row it reached. A held row with nothing needed
// below it goes with no links, standing for its closure, as a held row does
// in an export that selects no parts. A held row's links name no
// dependencies of the recipient's entry: the recipient keeps its own, and
// checks each held row the bundle carries against its own copy. The rows a
// held row stands for this way, and those a link went past, aren't checked
// there, so a copy of one that has expired on the recipient stays so until
// a bundle carries the row as needed or in full.
func (capture *HeldCapturedClosure) keepRows(ctx context.Context, needed []bool, outputOwners map[sharedResultID][]uint64) (int, string) {
	graph := capture.rowGraph(outputOwners)
	links := heldRowLinks(graph, needed)
	kept := reachedRows(graph, links)
	count := 0
	for i, reached := range kept {
		if needed[i] && !reached {
			return 0, keptAllUnreached
		}
		if reached {
			count++
		}
	}
	if count == len(kept) {
		return 0, ""
	}
	order := make([]*capturedTransferRow, 0, count)
	rows := make(map[sharedResultID]*capturedTransferRow, count)
	ordinals := make([]TransferOrdinal, len(kept))
	var left []*sharedResult
	for i, row := range capture.order {
		if !kept[i] {
			left = append(left, row.shared)
			continue
		}
		if row.held {
			row.links = make([]uint64, len(links[i]))
			for k, j := range links[i] {
				row.links[k] = uint64(capture.order[j].shared.id)
			}
		}
		ordinals[i] = TransferOrdinal(len(order) + 1)
		order = append(order, row)
		rows[row.shared.id] = row
	}
	for i := range capture.roots {
		capture.roots[i].Ordinal = ordinals[capture.roots[i].Ordinal-1]
	}
	for i, row := range capture.order {
		if kept[i] {
			row.ordinal = ordinals[i]
		}
	}
	capture.order, capture.rows, capture.linked = order, rows, true
	capture.releaseErr = errors.Join(capture.releaseErr, capture.releaseResults(ctx, left))
	return len(left), ""
}
