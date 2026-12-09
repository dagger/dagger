package dagql

import (
	"unsafe"

	"github.com/dagger/dagger/util/heapmodel"
)

// The memory of a row's part state, for the sizer of a value that has a part
// host (Container, Directory and File): the cell that the row makes when its host
// is bound, and the writer gate that the first group to run on the row makes,
// with what the gate keeps for each group and each part that it ran.
//
// The gate grows with each group that runs on the row: it keeps an entry for the
// group and one for each part the group wrote, and the task token of the group
// stays alive in them. A fixed allowance cannot follow that, because the gate of a
// container that has run all its groups is several times the size of one that has
// run none. So the size is read from the gate when the value is measured, under
// the gate's own lock, and a group that runs later is counted by the measurement
// that follows it (Cache.remeasurePayloadAfterLazy).

// The slots of the gate's maps: a key and an element laid out as a struct.
var (
	gateOutputsLayout = heapmodel.MapLayout{SlotBytes: int64(unsafe.Sizeof(struct {
		key   string
		state partOutputState
	}{}))}
	gateGroupsLayout = heapmodel.MapLayout{SlotBytes: int64(unsafe.Sizeof(struct {
		key   string
		state *partLazyEvaluationState
	}{}))}
	gateWritersLayout = heapmodel.MapLayout{SlotBytes: int64(unsafe.Sizeof(struct {
		key    *writerTicket
		permit *PartPermit
	}{}))}
	gateReusableLayout = heapmodel.MapLayout{SlotBytes: int64(unsafe.Sizeof(struct {
		key  string
		seen partReuse
	}{}))}
)

// chanHeaderBytes is what the runtime allocates for a channel that carries no
// elements, such as a writerTicket's or a task token's: its header (hchan).
const chanHeaderBytes = 96

// StateBytes is the memory of the part state that the host's row holds: the cell
// and, once a group has run on the row, its gate. It takes the gate's lock to read
// its maps, so a caller must hold no lock that a holder of the gate's lock waits
// for. The holders take the graph lock before it. Under it they take the row's
// payload lock for reading, and for writing when a part is installed
// (cache_part_install.go), and a part store's lock without waiting (TryLock). A
// sizer holds none of those when it calls, so it waits for the gate's holders and
// none of them waits for it. Under the gate's lock the read takes a task token's
// lock of the parts the task also filled, whose holders take no other lock. It
// reads each entry once, so the time it holds the gate is in proportion to the
// gate's entries. A host of a value inside the row's value (its path is not
// empty) counts its own struct and path, because the cell and the gate are the
// row's.
func (host *PartHost) StateBytes() int64 {
	if host == nil {
		return 0
	}
	if len(host.path) > 0 {
		return heapmodel.AllocBytes(int64(unsafe.Sizeof(PartHost{})), true) +
			heapmodel.AllocBytes(int64(cap(host.path))*int64(unsafe.Sizeof(PersistedRefPathElem{})), true)
	}
	cell := host.row.partGate.Load()
	if cell == nil {
		return 0
	}
	n := heapmodel.AllocBytes(int64(unsafe.Sizeof(PartGateCell{})), true)
	if gate := cell.gate.Load(); gate != nil {
		n += gate.stateBytes()
	}
	return n
}

// stateBytes is the memory of the gate: its struct, its maps, and what its
// entries keep alive.
func (gate *PartWriterGate) stateBytes() int64 {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	n := heapmodel.AllocBytes(int64(unsafe.Sizeof(PartWriterGate{})), true)

	// The tasks that the entries refer to, each counted once: a task that ran a
	// group installed several parts, and its token is in the entry of each.
	var tasks tokenSet
	note := func(token *PartTaskToken) {
		if tasks.add(token) {
			n += token.stateBytes()
		}
	}

	n += gateOutputsLayout.Bytes(len(gate.outputs))
	for key, state := range gate.outputs {
		n += heapmodel.AllocBytes(int64(len(key)), false)
		note(state.task)
	}
	n += gateGroupsLayout.Bytes(len(gate.groups))
	for key, state := range gate.groups {
		n += heapmodel.AllocBytes(int64(len(key)), false)
		if state == nil {
			continue
		}
		n += heapmodel.AllocBytes(int64(unsafe.Sizeof(partLazyEvaluationState{})), true)
		n += partAddressesBytes(state.writeSet)
		if drain := state.drain; drain != nil {
			// The ticket keeps the group's address and the channels of the
			// writers it waits for. Its write set is the state's.
			n += heapmodel.AllocBytes(int64(unsafe.Sizeof(DrainTicket{})), true)
			n += heapmodel.AllocBytes(int64(cap(drain.group.OutputPath))*int64(unsafe.Sizeof(PersistedRefPathElem{})), true)
			n += heapmodel.AllocBytes(int64(cap(drain.writers))*int64(unsafe.Sizeof((<-chan struct{})(nil))), true)
		}
		note(state.task)
	}
	// The map of writers is made with the gate, and is a header while no writer
	// holds a permit.
	if gate.writers != nil {
		n += gateWritersLayout.Bytes(len(gate.writers))
		for _, permit := range gate.writers {
			n += heapmodel.AllocBytes(int64(unsafe.Sizeof(writerTicket{})), true) + chanHeaderBytes
			if permit != nil {
				n += heapmodel.AllocBytes(int64(unsafe.Sizeof(PartPermit{})), true)
				n += heapmodel.AllocBytes(int64(cap(permit.address.OutputPath))*int64(unsafe.Sizeof(PersistedRefPathElem{})), true)
				note(permit.task)
			}
		}
	}
	if gate.reusable != nil {
		n += gateReusableLayout.Bytes(len(gate.reusable))
		for key, seen := range gate.reusable {
			n += heapmodel.AllocBytes(int64(len(key)), false)
			// The scope's part keys are strings made for it, one for each address.
			n += heapmodel.AllocBytes(int64(cap(seen.parts))*stringHeaderBytes, true)
			for _, part := range seen.parts {
				n += heapmodel.AllocBytes(int64(len(part)), false)
			}
		}
	}
	return n
}

// tokenSet is a set of task tokens that takes no allocation while it holds a few,
// which a gate usually does, and a map past that, so that counting the tokens of a
// gate takes time in proportion to its entries.
type tokenSet struct {
	few   [16]*PartTaskToken
	n     int
	extra map[*PartTaskToken]struct{}
}

// add puts token in the set and reports whether it was not in it already. A nil
// token is never added.
func (set *tokenSet) add(token *PartTaskToken) bool {
	if token == nil {
		return false
	}
	if set.extra != nil {
		if _, ok := set.extra[token]; ok {
			return false
		}
		set.extra[token] = struct{}{}
		return true
	}
	for _, seen := range set.few[:set.n] {
		if seen == token {
			return false
		}
	}
	if set.n < len(set.few) {
		set.few[set.n] = token
		set.n++
		return true
	}
	set.extra = make(map[*PartTaskToken]struct{}, 2*len(set.few))
	for _, seen := range set.few {
		set.extra[seen] = struct{}{}
	}
	set.extra[token] = struct{}{}
	return true
}

// partAddressesBytes is the memory of a slice of part addresses: its array and
// the arrays of their paths. The names of the parts are strings that their
// callers made once and share.
func partAddressesBytes(addresses []PersistedPartAddress) int64 {
	n := heapmodel.AllocBytes(int64(cap(addresses))*int64(unsafe.Sizeof(PersistedPartAddress{})), true)
	for i := range addresses {
		n += heapmodel.AllocBytes(int64(cap(addresses[i].OutputPath))*int64(unsafe.Sizeof(PersistedRefPathElem{})), true)
	}
	return n
}

// stateBytes is the memory of a task token that a gate entry keeps alive: its
// struct and channel, and the outputs it installed. The installed outputs are
// replaced as a whole by a new copy when they change, and never changed once
// stored, so they are read without a lock.
func (t *PartTaskToken) stateBytes() int64 {
	n := heapmodel.AllocBytes(int64(unsafe.Sizeof(PartTaskToken{})), true)
	if t.ownerSync != nil {
		n += chanHeaderBytes
	}
	if identity := t.contentIdentity.Load(); identity != nil {
		n += heapmodel.AllocBytes(int64(unsafe.Sizeof(lazyContentIdentity{})), true)
		n += heapmodel.AllocBytes(int64(cap(identity.labels))*stringHeaderBytes, true)
	}
	t.alsoFilledMu.Lock()
	n += heapmodel.AllocBytes(int64(cap(t.alsoFilled))*stringHeaderBytes, true)
	t.alsoFilledMu.Unlock()
	if installed := t.installed.Load(); installed != nil {
		n += heapmodel.AllocBytes(int64(unsafe.Sizeof(InstalledOutputs{})), true)
		n += heapmodel.AllocBytes(int64(cap(installed.outputs))*int64(unsafe.Sizeof(installedPartOutput{})), true)
		for i := range installed.outputs {
			n += heapmodel.AllocBytes(int64(cap(installed.outputs[i].address.OutputPath))*int64(unsafe.Sizeof(PersistedRefPathElem{})), true)
		}
		n += heapmodel.AllocBytes(int64(cap(installed.protections))*int64(unsafe.Sizeof((*partProtection)(nil))), true)
		n += int64(len(installed.protections)) * heapmodel.AllocBytes(int64(unsafe.Sizeof(partProtection{})), true)
		n += heapmodel.AllocBytes(int64(cap(installed.beforeSync))*int64(unsafe.Sizeof((*partCleanup)(nil))), true)
		n += int64(len(installed.beforeSync)) * heapmodel.AllocBytes(int64(unsafe.Sizeof(partCleanup{})), true)
	}
	return n
}
