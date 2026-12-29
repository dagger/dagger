package dagql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/dagger/dagger/engine/wcprof"
)

// PartGateCell is a row's part state: its writer gate, made on first use,
// and what hosts and scans its parts. A row has none until one of them is
// first needed (sharedResult.partGateCell), and keeps it from then on: a
// pointer to its host or scan lock stays valid.
type PartGateCell struct {
	gate               atomic.Pointer[PartWriterGate]
	active             atomic.Bool
	restoredDelegation atomic.Bool
	hostOnce           sync.Once
	host               PartHost
	// scanMu admits one scan for the row's part sources at a time
	// (scanPartSources). A scan checks that nothing about its candidates
	// changed while it probed them, which any part's installation on the row
	// changes; concurrent scans of one row's parts would each be refused by
	// the others' installations and scan again, about n² scans for n parts.
	scanMu sync.Mutex
	// keeps is the rows the row takes parts from, which it keeps
	// (cache_row_holds.go), and kept is how many rows keep it. Guarded by
	// egraphMu.
	keeps []*sharedResult
	kept  int
}

// partGateCell returns res's part state, making it if res has none.
func (res *sharedResult) partGateCell() *PartGateCell {
	if cell := res.partGate.Load(); cell != nil {
		return cell
	}
	res.partGate.CompareAndSwap(nil, &PartGateCell{})
	return res.partGate.Load()
}

// writerGate returns res's part writer gate, or nil when it has none.
func (res *sharedResult) writerGate() *PartWriterGate {
	if cell := res.partGate.Load(); cell != nil {
		return cell.gate.Load()
	}
	return nil
}

// partGateActive reports whether res's parts are managed by its gate.
func (res *sharedResult) partGateActive() bool {
	cell := res.partGate.Load()
	return cell != nil && cell.active.Load()
}

// partDelegationRestored reports whether res's part delegation was restored.
func (res *sharedResult) partDelegationRestored() bool {
	cell := res.partGate.Load()
	return cell != nil && cell.restoredDelegation.Load()
}

func (cell *PartGateCell) loadOrCreate() *PartWriterGate {
	if gate := cell.gate.Load(); gate != nil {
		return gate
	}
	gate := &PartWriterGate{}
	if cell.gate.CompareAndSwap(nil, gate) {
		return gate
	}
	return cell.gate.Load()
}

// rowCompleteParts is a row's complete parts as read from the record of one
// revision of its value.
type rowCompleteParts struct {
	stamp completePartsStamp
	keys  []string
	// sizes are the raw sizes of keys, index-aligned (partRawSize), when the
	// engine with the remote cache read them; nil when no size was read.
	sizes []int64
}

// completePartsStamp is what rowCompleteParts keeps of the capture it was read
// from: enough to tell the capture still describes the row, without holding
// the captured representation. A cached capture of an undecoded row would
// otherwise keep its envelope alive after decoding drops it. Every change to
// a published row's envelope advances its payload revision, so the revision
// stands in for the envelope's identity.
type completePartsStamp struct {
	payloadRevision    uint64
	hasValue, isObject bool
	outputs            capturedOutputVersions
}

func newCompletePartsStamp(version *capturedRowRevision) completePartsStamp {
	return completePartsStamp{
		payloadRevision: version.payload.payloadRevision,
		hasValue:        version.payload.hasValue,
		isObject:        version.payload.isObject,
		outputs:         version.outputs,
	}
}

// current reports whether the stamped capture still describes row.
func (stamp *completePartsStamp) current(row *sharedResult) bool {
	if stamp.outputs.check() != nil {
		return false
	}
	row.payloadMu.RLock()
	defer row.payloadMu.RUnlock()
	return row.payloadRevision == stamp.payloadRevision &&
		row.hasValue == stamp.hasValue && row.isObject == stamp.isObject
}

// completePartKeys returns the address keys of the row's complete parts,
// sorted: the parts dagql's part probe reports locally complete in the row's
// current record, as part acquisition reads them, whether the row was
// computed, imported or restored. The record is described once per revision
// of the row's value, without encoding the objects that describe their own
// parts. When it cannot be captured now, because an evaluation or its
// bookkeeping is in flight, the parts the row's gate has settled, a subset,
// are returned instead. It never waits on another row.
func (c *Cache) completePartKeys(ctx context.Context, row *sharedResult) []string {
	keys, _ := c.completePartKeysAndSizes(ctx, row)
	return keys
}

// completePartKeysAndSizes returns completePartKeys and, on an engine with the
// remote cache, each part's raw size, index-aligned with the keys: the size
// the remote cache has for a part before an export measures it. Another engine
// reads no size, and gets nil sizes. Sizes are nil too when the record could
// not be captured, or a size could not be read.
func (c *Cache) completePartKeysAndSizes(ctx context.Context, row *sharedResult) ([]string, []int64) {
	keys, sizes, _ := c.completeParts(ctx, row, c.completePartSizeReader())
	return keys, sizes
}

// spanPartKeysAndSizes is completePartKeysAndSizes for a span, which reports
// the parts as the entry's complete parts. A read that could only return the
// settled subset leaves the entry owing a report of the parts it left out
// (owePartsReport), so the remote cache isn't left believing that subset is
// all the engine holds; one that read the record reports them all, and
// settles what the entry owed. The span's caller owns the entry, so a read
// of its record holds it through that ownership (holdOwnedRowForCapture),
// not with the graph lock: it runs on the call's own path.
func (c *Cache) spanPartKeysAndSizes(ctx context.Context, row *sharedResult) ([]string, []int64) {
	seq := c.owedPartsSeq()
	keys, sizes, err := c.completePartsHeld(ctx, row, c.completePartSizeReader(), func(capture captureFunc) (*capturedRowRevision, error) {
		return c.holdOwnedRowForCapture(ctx, row, capture)
	})
	if err != nil {
		c.owePartsReport(ctx, row, keys)
	} else {
		c.settleOwedPartsReport(row, seq)
	}
	return keys, sizes
}

// completePartSizeReader is what reads complete parts' raw sizes: on an
// engine with the remote cache, its snapshot manager; nil elsewhere.
func (c *Cache) completePartSizeReader() partSizeReader {
	var reader partSizeReader
	if c.partContentSource.attachedBridge() != nil {
		reader, _ = c.snapshotManager.(partSizeReader)
	}
	return reader
}

// completePartsCurrent reports whether the row's complete parts, read
// earlier, still describe its value, with sizes when reader reads them:
// completeParts would answer from them.
func completePartsCurrent(row *sharedResult, reader partSizeReader) bool {
	cached := row.completeParts.Load()
	return cached != nil && cached.stamp.current(row) && (reader == nil || cached.sizes != nil)
}

// completeParts reads the row's complete part keys and, with reader, their
// raw sizes, once per revision of the row's value. On an engine with the
// remote cache every read takes the sizes, so a read for the keys alone,
// such as a merge's warming, never leaves them unread. When it can't read
// the row's record, it returns the parts the row's gate has settled, a
// subset, and the error that stopped it (completePartsFellBack).
func (c *Cache) completeParts(ctx context.Context, row *sharedResult, reader partSizeReader) ([]string, []int64, error) {
	return c.completePartsHeld(ctx, row, reader, func(capture captureFunc) (*capturedRowRevision, error) {
		return c.holdRowForCapture(ctx, row, capture)
	})
}

// completePartsHeld is completeParts with the row held by hold, when it
// captures.
func (c *Cache) completePartsHeld(ctx context.Context, row *sharedResult, reader partSizeReader, hold captureHold) ([]string, []int64, error) {
	if cached := row.completeParts.Load(); cached != nil && cached.stamp.current(row) && (reader == nil || cached.sizes != nil) {
		if reader == nil {
			// Sizes read while the remote cache was attached are not
			// reported once it has detached.
			return cached.keys, nil, nil
		}
		return cached.keys, cached.sizes, nil
	}
	if reader == nil {
		// A record merged unprepared proves the parts its bundle carried.
		row.payloadMu.RLock()
		carried, unprepared := row.firstUseCompletePartsLocked()
		row.payloadMu.RUnlock()
		if unprepared {
			return carried, nil, nil
		}
	}
	// A size is read from its part's descriptor, which the description of the
	// row's record carries: the parts are listed as describeRowPartsHeld
	// describes them, without capturing the record unless the row has only
	// its stored envelope.
	described, version, err := c.describeRowPartsHeld(ctx, row, hold)
	if err == nil && version == nil {
		err = errors.New("no capture of the record")
	}
	if err != nil {
		return completePartsFellBack(ctx, row, err), nil, err
	}
	keys, parts := keyedCompleteParts(described)
	if reader == nil {
		row.completeParts.Store(&rowCompleteParts{stamp: newCompletePartsStamp(version), keys: keys})
		return keys, nil, nil
	}
	sizes := make([]int64, len(parts))
	for i, part := range parts {
		if sizes[i], err = partRawSize(ctx, reader, part); err != nil {
			sizes = nil
			break
		}
	}
	row.completeParts.Store(&rowCompleteParts{stamp: newCompletePartsStamp(version), keys: keys, sizes: sizes})
	return keys, sizes, nil
}

// completePartsFellBack returns the parts row's gate has settled, which
// completeParts returns when it cannot read the row's record: a subset of its
// complete parts. A span that reports them owes a full report later
// (spanPartKeysAndSizes). It logs each such read at Debug, with the row, the
// settled parts and why the record couldn't be read.
func completePartsFellBack(ctx context.Context, row *sharedResult, err error) []string {
	settled := row.settledPartKeys()
	slog.DebugContext(ctx, "complete parts fell back to settled", "row", uint64(row.id), "settled", settled, "cause", err)
	return settled
}

// partSizeStrings formats sizes, index-aligned with parts, as the decimal
// strings CachePartSizesAttr carries; nil when there is no size for each part.
func partSizeStrings(parts []string, sizes []int64) []string {
	if len(parts) == 0 || len(sizes) != len(parts) {
		return nil
	}
	out := make([]string, len(sizes))
	for i, size := range sizes {
		out[i] = strconv.FormatInt(size, 10)
	}
	return out
}

// partSizeReader is the snapshot manager's per-layer usage and parents, and
// the size of a file that travels as its own content, with which an engine
// with the remote cache reads its parts' raw sizes.
type partSizeReader interface {
	SnapshotUsage(ctx context.Context, snapshotID string) (int64, error)
	SnapshotParent(ctx context.Context, snapshotID string) (string, error)
	OwnFileSize(ctx context.Context, snapshotID, filePath string) (size int64, own bool, err error)
}

// partRawSize is a complete part's raw, uncompressed size: for a File that
// travels as its own content, the file's size; otherwise the sum of the usage
// each layer of the part's snapshot chain recorded when it was committed,
// which reads no files. The sum overcounts files a later layer replaced or
// deleted. A part with no snapshot owns no filesystem bytes.
func partRawSize(ctx context.Context, reader partSizeReader, desc PartDescriptor) (_ int64, rerr error) {
	if desc.Absent || desc.SnapshotID == "" {
		return 0, nil
	}
	if desc.Value != nil && desc.Value.Kind == "file" {
		fileCtx, op := wcprof.BeginOp(ctx, wcprof.OpKindRemoteCache, "remotecache.part.size", wcprof.OpOpts{Ident: "file"})
		size, own, err := reader.OwnFileSize(fileCtx, desc.SnapshotID, desc.Value.Path)
		op.EndErr(err)
		if err != nil {
			return 0, err
		}
		if own {
			return size, nil
		}
	}
	ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindRemoteCache, "remotecache.part.size", wcprof.OpOpts{Ident: "chain"})
	defer func() { op.EndErr(rerr) }()
	var total int64
	for id := desc.SnapshotID; id != ""; {
		usage, err := reader.SnapshotUsage(ctx, id)
		if err != nil {
			return 0, err
		}
		total += usage
		parent, err := reader.SnapshotParent(ctx, id)
		if err != nil {
			return 0, err
		}
		id = parent
	}
	return total, nil
}

// settledPartKeys returns the address keys of the outputs the row's gate has
// settled, sorted.
func (res *sharedResult) settledPartKeys() []string {
	gate := res.writerGate()
	if gate == nil {
		return nil
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	var keys []string
	for _, entry := range gate.outputs {
		if entry.state.phase == PartComplete {
			keys = append(keys, entry.key)
		}
	}
	slices.Sort(keys)
	return keys
}

type LazyGroupAddress struct {
	OutputPath PersistedRefPath
	Group      LazyGroupKey
}
type LazyEvaluationPhase uint8

const (
	LazyEvaluationOpen LazyEvaluationPhase = iota
	LazyEvaluationPreparing
	LazyEvaluationRunning
	LazyEvaluationEvaluated
)

type PartOutputPhase uint8

const (
	PartPending PartOutputPhase = iota
	PartOutputInstalled
	PartComplete
)

type GateOutcome uint8

const (
	GateGranted GateOutcome = iota
	GateBusy
	GateAlreadyInstalled
	GateExecutionStarted
	GateReselect
)

type PartWriterGate struct {
	mu sync.Mutex
	// outputs, groups and writers are slices because a row's gate holds a few of
	// each: a map takes a table of eight slots (200 to 350 bytes) for its first
	// entry, and a gate made for a row that has no writer holds none at rest.
	// They are searched in order, and a row holds the outputs of its parts (a
	// container's metadata, its snapshot and its mounts), the groups that ran on
	// it and the writers of the parts being installed.
	outputs  gateOutputs
	groups   gateGroups
	writers  gateWriters
	revision uint64
	managed  bool
	// reusable holds the parts and scopes a demand found complete and
	// opened, and the row's state then (cache_part_reuse.go).
	reusable map[string]partReuse
}
type partOutputState struct {
	phase        PartOutputPhase
	task         *PartTaskToken
	installation uint64
}

// gateOutputs are a gate's outputs by the key of their address. A key that has
// no output reads as the zero state, a pending part with no task.
type gateOutputs []gateOutputEntry
type gateOutputEntry struct {
	key   string
	state partOutputState
}

func (outputs gateOutputs) get(key string) partOutputState {
	for i := range outputs {
		if outputs[i].key == key {
			return outputs[i].state
		}
	}
	return partOutputState{}
}

func (outputs *gateOutputs) set(key string, state partOutputState) {
	for i := range *outputs {
		if (*outputs)[i].key == key {
			(*outputs)[i].state = state
			return
		}
	}
	*outputs = append(*outputs, gateOutputEntry{key: key, state: state})
}

// gateGroups are a gate's lazy evaluation groups by the key of their address.
// A state is a pointer, which callers keep while they hold the gate's lock, so
// that appending a group moves no state.
type gateGroups []gateGroupEntry
type gateGroupEntry struct {
	key   string
	state *partLazyEvaluationState
}

// get returns the state of the group at key, or nil.
func (groups gateGroups) get(key string) *partLazyEvaluationState {
	for i := range groups {
		if groups[i].key == key {
			return groups[i].state
		}
	}
	return nil
}

// set puts state at key, in place of the group there if it has one.
func (groups *gateGroups) set(key string, state *partLazyEvaluationState) {
	for i := range *groups {
		if (*groups)[i].key == key {
			(*groups)[i].state = state
			return
		}
	}
	*groups = append(*groups, gateGroupEntry{key: key, state: state})
}

// gateWriters are the permits that writers of a gate's parts hold now. A gate
// has none at rest, and a few while parts are installed.
type gateWriters []*PartPermit

func (writers gateWriters) has(permit *PartPermit) bool {
	return slices.Contains(writers, permit)
}

// remove takes permit out and reports whether it was in. A gate that has no
// writer left holds no array.
func (writers *gateWriters) remove(permit *PartPermit) bool {
	i := slices.Index(*writers, permit)
	if i < 0 {
		return false
	}
	if len(*writers) == 1 {
		*writers = nil
		return true
	}
	*writers = slices.Delete(*writers, i, i+1)
	return true
}

type partLazyEvaluationState struct {
	phase    LazyEvaluationPhase
	task     *PartTaskToken
	writeSet []PersistedPartAddress
	drain    *DrainTicket
	// copies marks a group that runs none of the value's step
	// (PartHost.RunCopy, LazyOperationRoute.Copies).
	copies bool
}
type writerTicket struct{ done chan struct{} }
type PartPermit struct {
	gate     *PartWriterGate
	task     *PartTaskToken
	address  PersistedPartAddress
	ticket   *writerTicket
	decision bool
}
type DrainTicket struct {
	task     *PartTaskToken
	group    LazyGroupAddress
	writeSet []PersistedPartAddress
	writers  []<-chan struct{}
	gate     *PartWriterGate
}
type OriginalPermit struct {
	task     *PartTaskToken
	group    LazyGroupAddress
	writeSet []PersistedPartAddress
	gate     *PartWriterGate
	// copies is LazyOperationRoute.Copies.
	copies bool
	// again marks an operation whose step the entry has run before
	// (rerunsStepLocked), as of when it began: publishing its outputs closes the
	// entry.
	again bool
}

// SourceCheck is private evidence; only a validated source scan can construct it.
type SourceCheck struct {
	drain          *DrainTicket
	gateRevision   uint64
	candidates     []partCandidate
	lookup         partLookup
	sessionID      string
	demand         *PartDemandState
	demandRevision uint64
	checked        bool
}

func lazyGroupAddressKey(address LazyGroupAddress) string {
	raw, _ := json.Marshal(address)
	return string(raw)
}
func clonePartAddress(address PersistedPartAddress) PersistedPartAddress {
	address.OutputPath = slices.Clone(address.OutputPath)
	return address
}
func containsPart(addresses []PersistedPartAddress, target PersistedPartAddress) bool {
	for _, address := range addresses {
		if address.Part == target.Part && slices.Equal(address.OutputPath, target.OutputPath) {
			return true
		}
	}
	return false
}
func overlapsParts(a, b []PersistedPartAddress) bool {
	for _, address := range a {
		if containsPart(b, address) {
			return true
		}
	}
	return false
}
func (c *Cache) validatePartTaskLocked(receiver AnyResult, task *PartTaskToken) (*sharedResult, error) {
	if receiver == nil || task == nil || task.generation == 0 || task.row == nil || receiver.cacheSharedResult() != task.row || c.resultsByID[task.row.id] != task.row || !task.active.Load() {
		return nil, fmt.Errorf("part writer: invalid receiver or task generation")
	}
	return task.row, nil
}
func (c *Cache) TryAcquire(ctx context.Context, receiver AnyResult, address PersistedPartAddress, task *PartTaskToken) (*PartPermit, GateOutcome, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, GateReselect, err
	}
	key, err := partAddressKey(address)
	if err != nil {
		return nil, GateReselect, err
	}
	c.lockGraphForCtx(ctx, workPart)
	defer c.egraphMu.Unlock()
	row, err := c.validatePartTaskLocked(receiver, task)
	if err != nil {
		return nil, GateReselect, err
	}
	gate := row.partGateCell().loadOrCreate()
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.outputs.get(key).phase != PartPending {
		return nil, GateAlreadyInstalled, nil
	}
	for _, entry := range gate.groups {
		group := entry.state
		if !containsPart(group.writeSet, address) {
			continue
		}
		switch group.phase {
		case LazyEvaluationRunning, LazyEvaluationEvaluated:
			return nil, GateExecutionStarted, nil
		case LazyEvaluationPreparing:
			return nil, GateBusy, nil
		}
	}
	for _, permit := range gate.writers {
		if containsPart([]PersistedPartAddress{permit.address}, address) {
			return nil, GateBusy, nil
		}
	}
	gate.managed = true
	row.partGateCell().active.Store(true)
	return gate.newPermit(task, address, false), GateGranted, nil
}

// runningCopyLocked returns the attempt and write set of a copy under way on
// the value at path (PartHost.RunCopy), or nil. A saved operation's copy runs
// on a value of its own (it has a drain), so it isn't one. The gate's mutex is
// held.
func (gate *PartWriterGate) runningCopyLocked(path PersistedRefPath) (*PartTaskToken, []PersistedPartAddress) {
	for _, entry := range gate.groups {
		group := entry.state
		if group.copies && group.drain == nil && group.phase == LazyEvaluationRunning && len(group.writeSet) > 0 && slices.Equal(group.writeSet[0].OutputPath, path) {
			return group.task, group.writeSet
		}
	}
	return nil, nil
}

func (gate *PartWriterGate) newPermit(task *PartTaskToken, address PersistedPartAddress, decision bool) *PartPermit {
	ticket := &writerTicket{done: make(chan struct{})}
	permit := &PartPermit{gate: gate, task: task, address: clonePartAddress(address), ticket: ticket, decision: decision}
	gate.writers = append(gate.writers, permit)
	gate.revision++
	return permit
}
func (permit *PartPermit) Release() {
	if permit == nil {
		return
	}
	permit.gate.mu.Lock()
	defer permit.gate.mu.Unlock()
	permit.releaseLocked()
}
func (permit *PartPermit) releaseLocked() {
	if !permit.gate.writers.remove(permit) {
		return
	}
	close(permit.ticket.done)
	permit.gate.revision++
}
func (c *Cache) PrepareOriginal(ctx context.Context, receiver AnyResult, route LazyOperationRoute, task *PartTaskToken) (*DrainTicket, GateOutcome, error) {
	group, writeSet := route.Group, route.WriteSet
	if err := context.Cause(ctx); err != nil {
		return nil, GateReselect, err
	}
	if len(writeSet) == 0 {
		return nil, GateReselect, fmt.Errorf("lazy: empty write set")
	}
	for _, address := range writeSet {
		if _, err := partAddressKey(address); err != nil {
			return nil, GateReselect, err
		}
	}
	c.lockGraphForCtx(ctx, workPart)
	defer c.egraphMu.Unlock()
	row, err := c.validatePartTaskLocked(receiver, task)
	if err != nil {
		return nil, GateReselect, err
	}
	gate := row.partGateCell().loadOrCreate()
	gate.mu.Lock()
	defer gate.mu.Unlock()
	for _, entry := range gate.groups {
		current := entry.state
		if current.phase != LazyEvaluationOpen && overlapsParts(current.writeSet, writeSet) {
			if current.task == task && current.phase == LazyEvaluationPreparing {
				return current.drain, GateGranted, nil
			}
			if current.phase == LazyEvaluationEvaluated {
				return nil, GateExecutionStarted, nil
			}
			return nil, GateBusy, nil
		}
	}
	drain := &DrainTicket{task: task, group: LazyGroupAddress{OutputPath: slices.Clone(group.OutputPath), Group: group.Group}, gate: gate}
	for _, address := range writeSet {
		drain.writeSet = append(drain.writeSet, clonePartAddress(address))
	}
	for _, writer := range gate.writers {
		if containsPart(writeSet, writer.address) {
			drain.writers = append(drain.writers, writer.ticket.done)
		}
	}
	gate.groups.set(lazyGroupAddressKey(group), &partLazyEvaluationState{phase: LazyEvaluationPreparing, task: task, writeSet: drain.writeSet, drain: drain, copies: route.Copies})
	gate.revision++
	return drain, GateGranted, nil
}
func (drain *DrainTicket) Wait(ctx context.Context) error {
	if drain == nil {
		return fmt.Errorf("lazy: missing drain")
	}
	for _, done := range drain.writers {
		select {
		case <-done:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	return context.Cause(ctx)
}
func (drain *DrainTicket) currentLocked() bool {
	current := drain.gate.groups.get(lazyGroupAddressKey(drain.group))
	return current != nil && current.drain == drain && current.task == drain.task && current.phase == LazyEvaluationPreparing && drain.task.active.Load()
}
func (drain *DrainTicket) drainedLocked() bool {
	for _, writer := range drain.gate.writers {
		if containsPart(drain.writeSet, writer.address) {
			return false
		}
	}
	return true
}
func (c *Cache) TryAcquireForDecision(ctx context.Context, receiver AnyResult, address PersistedPartAddress, drain *DrainTicket, task *PartTaskToken) (*PartPermit, GateOutcome, error) {
	if _, err := partAddressKey(address); err != nil {
		return nil, GateReselect, err
	}
	c.lockGraphForCtx(ctx, workPart)
	defer c.egraphMu.Unlock()
	row, err := c.validatePartTaskLocked(receiver, task)
	if err != nil {
		return nil, GateReselect, err
	}
	if drain == nil || drain.task != task || drain.gate != row.writerGate() || !containsPart(drain.writeSet, address) {
		return nil, GateReselect, fmt.Errorf("lazy: invalid decision permit")
	}
	gate := drain.gate
	gate.mu.Lock()
	defer gate.mu.Unlock()
	key, _ := partAddressKey(address)
	if gate.outputs.get(key).phase != PartPending {
		return nil, GateAlreadyInstalled, nil
	}
	if !drain.currentLocked() || !drain.drainedLocked() {
		return nil, GateReselect, nil
	}
	return gate.newPermit(task, address, true), GateGranted, nil
}
func (c *Cache) BeginOriginal(ctx context.Context, check *SourceCheck) (*OriginalPermit, GateOutcome, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, GateReselect, err
	}
	if check == nil || check.drain == nil {
		return nil, GateReselect, fmt.Errorf("lazy: missing source check")
	}
	drain := check.drain
	c.lockGraphForCtx(ctx, workPart)
	defer c.egraphMu.Unlock()
	if c.resultsByID[drain.task.row.id] != drain.task.row {
		return nil, GateReselect, fmt.Errorf("lazy: unregistered receiver")
	}
	if !c.sourceCheckCurrentLocked(check) {
		return nil, GateReselect, nil
	}
	gate := drain.gate
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if !drain.currentLocked() || !drain.drainedLocked() || gate.revision != check.gateRevision {
		return nil, GateReselect, nil
	}
	state := gate.groups.get(lazyGroupAddressKey(drain.group))
	state.phase = LazyEvaluationRunning
	gate.revision++
	again := !state.copies && len(drain.group.OutputPath) == 0 && rerunsStepLocked(drain.task.row)
	return &OriginalPermit{task: drain.task, group: drain.group, writeSet: drain.writeSet, gate: gate, copies: state.copies, again: again}, GateGranted, nil
}

// runningOwnStep reports whether the value of the gate's row is running some of
// its step, as opposed to copying a part.
func (gate *PartWriterGate) runningOwnStep() bool {
	if gate == nil {
		return false
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	for _, entry := range gate.groups {
		if state := entry.state; state.phase == LazyEvaluationRunning && !state.copies {
			return true
		}
	}
	return false
}

// EndBody runs only after the body and its preparations have stopped. A source
// installed by a decision reopens sibling admission even during bookkeeping.
func (c *Cache) endPartTaskBody(ctx context.Context, task *PartTaskToken, success bool) {
	if !task.active.Swap(false) {
		return
	}
	gate := task.row.writerGate()
	if gate == nil {
		return
	}
	c.lockGraphForCtx(ctx, workPart)
	gate.mu.Lock()
	for _, entry := range gate.groups {
		group := entry.state
		if group.task != task {
			continue
		}
		if success && (group.phase == LazyEvaluationRunning || group.phase == LazyEvaluationEvaluated) {
			group.phase = LazyEvaluationEvaluated
			// Only a group that is preparing reads its drain ticket
			// (currentLocked, PrepareOriginal, the decision's reacquire), and
			// this one has run. Its task and write set stay: TryAcquire,
			// PrepareOriginal, the offer outcome and joinLazyEvaluation read
			// them for a part the group declared and did not produce.
			group.drain = nil
		} else {
			group.phase = LazyEvaluationOpen
			group.writeSet = nil
			group.drain = nil
			if success {
				// The body returned while the group was preparing, after a
				// source installed the part (runLazyOperationDecision), so the
				// group never ran. An open group is skipped by TryAcquire,
				// PrepareOriginal and joinLazyEvaluation, and the installed
				// part names its own task. A failed body keeps its task, which
				// the refusal's text reads (ownGroupState).
				group.task = nil
			}
		}
		gate.revision++
	}
	gate.mu.Unlock()
	c.egraphMu.Unlock()
}

// retirePartTasks lets the row's gate go of the tokens of tasks whose attempt
// succeeded, bookkeeping included: the parts they installed are complete, so no
// settlement or joiner reads the token of one again. It clears the task of each
// group that ended evaluated and of each output that is complete, and nothing
// else, so a part that is installed and not yet settled still names the task
// that joinPartInstallation waits for. A token that nothing else holds is then
// collected, with the channel and the installed outputs it keeps.
func retirePartTasks(row *sharedResult, tasks ...*PartTaskToken) {
	gate := row.writerGate()
	if gate == nil {
		return
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	retired := func(task *PartTaskToken) bool {
		return task != nil && slices.Contains(tasks, task)
	}
	for _, entry := range gate.groups {
		if group := entry.state; group.phase == LazyEvaluationEvaluated && retired(group.task) {
			group.task = nil
		}
	}
	for i := range gate.outputs {
		if state := &gate.outputs[i].state; state.phase == PartComplete && retired(state.task) {
			state.task = nil
		}
	}
}
