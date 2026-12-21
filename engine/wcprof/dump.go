package wcprof

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// DumpSchemaVersion identifies the dump wire format.
const DumpSchemaVersion = 1

// DumpHeader is the first line of a dump. The remaining lines are one
// DumpEvent JSON object per line.
type DumpHeader struct {
	SchemaVersion  int      `json:"schema_version"`
	EpochUnixNano  int64    `json:"epoch_unix_nano"`
	DumpedUnixNano int64    `json:"dumped_unix_nano"`
	DroppedEvents  uint64   `json:"dropped_events"`
	EventCount     int      `json:"event_count"`
	Strings        []string `json:"strings"`
	// OpenOps are ops begun but not ended at dump time (e.g. in-flight or
	// hung work).
	OpenOps []DumpOpenOp `json:"open_ops,omitempty"`
	// Producers are the clients that reported their own work: per producer,
	// the spans received and, once it declared them, the count it reported
	// and how many it failed to export. A producer whose Received is below
	// its Declared, or that never declared, makes the dump's reported work
	// incomplete.
	Producers []DumpProducer `json:"producers,omitempty"`
	// Machine describes the machine the engine ran on.
	Machine *DumpMachine `json:"machine,omitempty"`
	// EBPF lists the eBPF programs recordings have asked for since the
	// engine started, and why each that couldn't be attached wasn't.
	EBPF []DumpEBPFProgram `json:"ebpf,omitempty"`
	// SchedLatencies is the Go runtime's histogram of how long goroutines
	// spent runnable before they ran, over the engine process's life up to
	// the dump, by its buckets that aren't empty. The runtime counts about
	// one in eight of the transitions.
	SchedLatencies []DumpBucket `json:"sched_latencies,omitempty"`
	// ReadHoldMinNS is how long, in nanoseconds, a hold of an RWMutex for
	// reading lasted for the engine to record it (DumpTypeReadHold): a shorter
	// one is in the dump only as the wait it kept a writer in.
	ReadHoldMinNS int64 `json:"read_hold_min_ns,omitempty"`
}

// DumpProducer is one producer's completeness accounting.
type DumpProducer struct {
	Producer string `json:"producer"`
	Received int64  `json:"received"`
	Declared int64  `json:"declared,omitempty"`
	Dropped  int64  `json:"dropped,omitempty"`
	Complete bool   `json:"complete,omitempty"`
}

// DumpOpenOp describes an in-progress op at dump time.
type DumpOpenOp struct {
	OpID     uint64 `json:"op_id"`
	ParentID uint64 `json:"parent_id,omitempty"`
	Kind     string `json:"kind"`
	WorkType string `json:"work_type,omitempty"`
	ClassID  uint32 `json:"class_id,omitempty"`
	IdentID  uint32 `json:"ident_id,omitempty"`
	ClientID uint32 `json:"client_id,omitempty"`
	MetaID   uint32 `json:"meta_id,omitempty"`
	StartNS  int64  `json:"start_ns"`
}

// DumpEvent is the JSON form of an Event. Short keys keep dumps compact.
type DumpEvent struct {
	Type     string `json:"e"`
	OpKind   string `json:"k,omitempty"`
	WorkType string `json:"w,omitempty"`
	Outcome  string `json:"o,omitempty"`
	Reason   string `json:"rs,omitempty"`
	LinkKind string `json:"lk,omitempty"`

	OpID     uint64 `json:"id,omitempty"`
	ParentID uint64 `json:"p,omitempty"`
	TargetID uint64 `json:"t,omitempty"`
	ResultID uint64 `json:"r,omitempty"`

	ClassID  uint32 `json:"c,omitempty"`
	IdentID  uint32 `json:"i,omitempty"`
	ClientID uint32 `json:"cl,omitempty"`
	MetaID   uint32 `json:"m,omitempty"`

	Bytes int64 `json:"b,omitempty"`
	// TraceID and SpanID are a span event's OTel span, in lower-case hex.
	TraceID string `json:"tr,omitempty"`
	SpanID  string `json:"sp,omitempty"`

	StartNS int64 `json:"s"`
	EndNS   int64 `json:"d"`

	// Reported ops (see reported.go) also carry their label and producer.
	LabelID    uint32 `json:"lb,omitempty"`
	ProducerID uint32 `json:"pr,omitempty"`
	// Resource events ("e":"resource") describe the resource op OpID; IdentID
	// is its display name.
	Capacity int64  `json:"cap,omitempty"`
	PolicyID uint32 `json:"pol,omitempty"`
	// Acquisition events ("e":"acquisition") describe the acquire op OpID:
	// TargetID is its resource op, Priority its priority, MetaID its
	// priority inputs (a JSON object), GrantedNS when it was granted (0 if
	// never), Outcome released, cancelled or held.
	Priority  int64 `json:"pri,omitempty"`
	GrantedNS int64 `json:"gr,omitempty"`

	// Usage events ("e":"usage") carry a resource reading for the op OpID:
	// ClassID names the scope (see the UsageScope constants), StartNS and
	// EndNS are when it was read.
	CPUUserUS    int64 `json:"cu,omitempty"`
	CPUSystemUS  int64 `json:"cs,omitempty"`
	MemPeakBytes int64 `json:"mp,omitempty"`
	CPUIowaitUS  int64 `json:"ciw,omitempty"`
	CPUStealUS   int64 `json:"cst,omitempty"`
	CPUIdleUS    int64 `json:"cid,omitempty"`
	MinorFaults  int64 `json:"fmin,omitempty"`
	MajorFaults  int64 `json:"fmaj,omitempty"`
	HugeFaults   int64 `json:"fhuge,omitempty"`
	CPUStallUS   int64 `json:"stcpu,omitempty"`
	MemStallUS   int64 `json:"stmem,omitempty"`
	GoAllocBytes int64 `json:"ga,omitempty"`
	GoGCCycles   int64 `json:"gcn,omitempty"`
	GoGCCPUUS    int64 `json:"gcc,omitempty"`
	IOReadBytes  int64 `json:"iorb,omitempty"`
	IOWriteBytes int64 `json:"iowb,omitempty"`
	MemAnonBytes int64 `json:"manon,omitempty"`
	MemFileBytes int64 `json:"mfile,omitempty"`
	MemHugeBytes int64 `json:"mhuge,omitempty"`

	GCAssistUS       int64 `json:"gca,omitempty"`
	GCDedicatedUS    int64 `json:"gcd,omitempty"`
	GCIdleUS         int64 `json:"gci,omitempty"`
	GCPauseUS        int64 `json:"gcp,omitempty"`
	HeapLiveBytes    int64 `json:"hlive,omitempty"`
	HeapGoalBytes    int64 `json:"hgoal,omitempty"`
	ScanHeapBytes    int64 `json:"sheap,omitempty"`
	ScanStackBytes   int64 `json:"sstack,omitempty"`
	ScanGlobalsBytes int64 `json:"sglob,omitempty"`

	RunqWaitUS int64 `json:"rqw,omitempty"`
	RunqWaits  int64 `json:"rqn,omitempty"`
	OnCPUUS    int64 `json:"oncpu,omitempty"`

	// A wait on an RWMutex carries the lock's holder when the wait began:
	// HolderID the hold that took it for writing (a DumpTypeHold event's
	// OpID, which names the op and the code that took it),
	// HolderUnknown when it was released or changed hands as the wait read
	// it, or its take wasn't recorded, or HolderReaders when it was held
	// for reading; and HolderSinceNS
	// when the holder took it, 0 for readers or when not known. Only locks
	// of type RWMutex have a holder: a wait on another lock has none. A
	// lock caught between a release and the next taker's making itself the
	// holder reads as HolderUnknown, never as an earlier holder; readers
	// aren't named one by one. The holder is the one the lock had when the
	// wait began: holds that took the lock while the wait lasted are the
	// hold events that overlap it. Such a wait's ClassID names, in the
	// strings table, the kind of work of the writer whose release let it in
	// (LockWait): a kind its writer named with WriteLockAs, "other" for a
	// writer that named none, or "readers" when no writer did.
	HolderID      uint64 `json:"h,omitempty"`
	HolderSinceNS int64  `json:"hs,omitempty"`

	// A hold for writing (DumpTypeHold) that waited carries how long it took
	// to get the lock once it was free, in nanoseconds: from the release of
	// the writer that kept it out, or the last reader leaving, to the take.
	// 0 when it didn't wait, or no release was stamped in its wait.
	HandoffNS int64 `json:"ho,omitempty"`

	// Tally events (DumpTypeTally) count the calls of one class (OpKind,
	// ClassID) made under the op ParentID, from its start to its end, or to
	// the dump for an op still open (StartNS, EndNS): how many, how many
	// failed, and their summed duration. A later dump of the same recorder
	// can have the same op's tally again, grown.
	Count   int64 `json:"n,omitempty"`
	Errors  int64 `json:"er,omitempty"`
	TotalNS int64 `json:"tn,omitempty"`
}

// DumpTypeTally is the DumpEvent.Type of an op's tallied calls (Tally).
const DumpTypeTally = "tally"

// DumpTypeHold is the DumpEvent.Type of a hold of an RWMutex for writing: its
// OpID is the hold's own ID, the HolderID a wait on the lock names while the
// hold keeps it out. ParentID is the op of the context that took the lock
// (0 when it had none), ClassID names the kind of work the taker named
// (WriteLockAs; "other" for none), IdentID the lock (empty when the take
// named none, as Lock does), and MetaID the code that took it: the names of
// the functions of its stack, innermost first, separated by " < ", at most
// 8 program counters deep. StartNS and EndNS are when it took and released
// the lock. A hold still held when the dump is taken isn't in it.
const DumpTypeHold = "hold"

// DumpTypeReadHold is the DumpEvent.Type of a hold of an RWMutex for reading
// that lasted at least ReadHoldRecordMin: its ClassID names the kind of work
// it read for, its IdentID the lock (RWMutex.Name; empty when it has none),
// and its MetaID the code that released it, as a hold's does. StartNS and
// EndNS are when it took and released the lock. A hold taken with RLock,
// TryRLock or ReadLock names no kind and isn't recorded.
const DumpTypeReadHold = "rhold"

// DumpTypeUsage is the DumpEvent.Type of a resource reading (RecordUsage).
const DumpTypeUsage = "usage"

func usageDumpEvent(u usageRecord) DumpEvent {
	return DumpEvent{
		Type:         DumpTypeUsage,
		OpID:         u.opID,
		ClassID:      u.scopeID,
		StartNS:      u.atNS,
		EndNS:        u.atNS,
		CPUUserUS:    u.usage.CPUUserUS,
		CPUSystemUS:  u.usage.CPUSystemUS,
		MemPeakBytes: u.usage.MemPeakBytes,
		CPUIowaitUS:  u.usage.CPUIowaitUS,
		CPUStealUS:   u.usage.CPUStealUS,
		CPUIdleUS:    u.usage.CPUIdleUS,
		MinorFaults:  u.usage.MinorFaults,
		MajorFaults:  u.usage.MajorFaults,
		HugeFaults:   u.usage.HugeFaults,
		CPUStallUS:   u.usage.CPUStallUS,
		MemStallUS:   u.usage.MemStallUS,
		GoAllocBytes: u.usage.GoAllocBytes,
		GoGCCycles:   u.usage.GoGCCycles,
		GoGCCPUUS:    u.usage.GoGCCPUUS,
		IOReadBytes:  u.usage.IOReadBytes,
		IOWriteBytes: u.usage.IOWriteBytes,
		MemAnonBytes: u.usage.MemAnonBytes,
		MemFileBytes: u.usage.MemFileBytes,
		MemHugeBytes: u.usage.MemHugeBytes,

		GCAssistUS:       u.usage.GCAssistUS,
		GCDedicatedUS:    u.usage.GCDedicatedUS,
		GCIdleUS:         u.usage.GCIdleUS,
		GCPauseUS:        u.usage.GCPauseUS,
		HeapLiveBytes:    u.usage.HeapLiveBytes,
		HeapGoalBytes:    u.usage.HeapGoalBytes,
		ScanHeapBytes:    u.usage.ScanHeapBytes,
		ScanStackBytes:   u.usage.ScanStackBytes,
		ScanGlobalsBytes: u.usage.ScanGlobalsBytes,

		RunqWaitUS: u.usage.RunqWaitUS,
		RunqWaits:  u.usage.RunqWaits,
		OnCPUUS:    u.usage.OnCPUUS,
	}
}

// Dump event types for reported resources and acquisitions.
const (
	DumpTypeResource    = "resource"
	DumpTypeAcquisition = "acquisition"
)

func eventTypeName(t EventType) string {
	switch t {
	case EventTypeOp:
		return "op"
	case EventTypeWait:
		return "wait"
	case EventTypeLink:
		return "link"
	case EventTypeSpan:
		return "span"
	case EventTypeTally:
		return DumpTypeTally
	case EventTypeHold:
		return DumpTypeHold
	case EventTypeReadHold:
		return DumpTypeReadHold
	default:
		return "invalid"
	}
}

func toDumpEvent(ev Event) DumpEvent {
	out := DumpEvent{
		Type:     eventTypeName(ev.Type),
		OpID:     ev.OpID,
		ParentID: ev.ParentID,
		TargetID: ev.TargetID,
		ResultID: ev.ResultID,
		ClassID:  ev.ClassID,
		IdentID:  ev.IdentID,
		ClientID: ev.ClientID,
		MetaID:   ev.MetaID,
		Bytes:    ev.Bytes,
		StartNS:  ev.StartNS,
		EndNS:    ev.EndNS,
	}
	switch ev.Type {
	case EventTypeOp:
		out.OpKind = ev.OpKind.String()
		out.WorkType = ev.WorkType.String()
		out.Outcome = ev.Outcome.String()
	case EventTypeWait:
		out.Reason = ev.Reason.String()
		out.HolderID, out.HolderSinceNS = ev.ResultID, ev.Bytes
		out.ResultID, out.Bytes = 0, 0
	case EventTypeHold:
		out.HandoffNS, out.Bytes = ev.Bytes, 0
	case EventTypeLink:
		out.LinkKind = ev.LinkKind.String()
	case EventTypeTally:
		out.OpKind = ev.OpKind.String()
		out.Count, out.Errors, out.TotalNS = int64(ev.TargetID), int64(ev.ResultID), ev.Bytes
		out.TargetID, out.ResultID, out.Bytes = 0, 0, 0
	case EventTypeSpan:
		var trace [16]byte
		var span [8]byte
		binary.BigEndian.PutUint64(trace[:8], ev.TargetID)
		binary.BigEndian.PutUint64(trace[8:], ev.ResultID)
		binary.BigEndian.PutUint64(span[:], ev.ParentID)
		out.TraceID, out.SpanID = hex.EncodeToString(trace[:]), hex.EncodeToString(span[:])
		out.ParentID, out.TargetID, out.ResultID = 0, 0, 0
	}
	return out
}

// WriteDump streams the recorder state to w: one DumpHeader JSON line, then
// one DumpEvent JSON line per event. When flush is true, recorded events are
// removed from the buffer (the string table, open ops, and op ID counter are
// retained so later dumps remain consistent).
func (r *Recorder) WriteDump(w io.Writer, flush bool) error {
	if r == nil {
		return fmt.Errorf("wcprof: recorder not enabled")
	}

	// Snapshot (and optionally flush) each shard.
	var (
		batches [numShards][]Event
		usages  [numShards][]usageRecord
		open    []DumpOpenOp
		tallies []Event
		total   int
	)
	nowNS := r.Now()
	for i := range r.shards {
		sh := &r.shards[i]
		sh.mu.Lock()
		batches[i] = sh.events
		usages[i] = sh.usage
		if flush {
			sh.events = nil
			sh.usage = nil
		} else {
			batches[i] = append([]Event(nil), sh.events...)
			usages[i] = append([]usageRecord(nil), sh.usage...)
		}
		for id, oo := range sh.openOps {
			open = append(open, DumpOpenOp{
				OpID:     id,
				ParentID: oo.parentID,
				Kind:     oo.op.String(),
				WorkType: oo.work.String(),
				ClassID:  oo.classID,
				IdentID:  oo.identID,
				ClientID: oo.clientID,
				MetaID:   oo.metaID,
				StartNS:  oo.startNS,
			})
			if oo.handle != nil {
				tallies = append(tallies, oo.handle.tallyEvents(nowNS, false)...)
			}
		}
		sh.mu.Unlock()
		total += len(batches[i]) + len(usages[i])
	}
	if flush {
		r.total.Add(int64(-total))
	}

	total += len(tallies)
	reportedEvents, producers := r.dumpReported(flush)
	total += len(reportedEvents)

	header := DumpHeader{
		SchemaVersion:  DumpSchemaVersion,
		EpochUnixNano:  r.wallEpoch,
		DumpedUnixNano: time.Now().UnixNano(),
		DroppedEvents:  r.dropped.Load(),
		EventCount:     total,
		Strings:        r.strings.snapshot(),
		OpenOps:        open,
		Producers:      producers,
		Machine:        readMachine(),
		EBPF:           dumpEBPFPrograms(),
		SchedLatencies: readSchedLatencies(),
		ReadHoldMinNS:  int64(readHoldMin),
	}

	bw := bufio.NewWriterSize(w, 1<<20)
	enc := json.NewEncoder(bw)
	if err := enc.Encode(header); err != nil {
		return fmt.Errorf("wcprof: encode dump header: %w", err)
	}
	for _, batch := range batches {
		for _, ev := range batch {
			if err := enc.Encode(toDumpEvent(ev)); err != nil {
				return fmt.Errorf("wcprof: encode dump event: %w", err)
			}
		}
	}
	for _, ev := range tallies {
		if err := enc.Encode(toDumpEvent(ev)); err != nil {
			return fmt.Errorf("wcprof: encode dump tally: %w", err)
		}
	}
	for _, batch := range usages {
		for _, u := range batch {
			if err := enc.Encode(usageDumpEvent(u)); err != nil {
				return fmt.Errorf("wcprof: encode dump usage: %w", err)
			}
		}
	}
	for _, ev := range reportedEvents {
		if err := enc.Encode(ev); err != nil {
			return fmt.Errorf("wcprof: encode reported event: %w", err)
		}
	}
	return bw.Flush()
}

// ReadDump parses a dump produced by WriteDump.
func ReadDump(rd io.Reader) (*DumpHeader, []DumpEvent, error) {
	dec := json.NewDecoder(rd)
	var header DumpHeader
	if err := dec.Decode(&header); err != nil {
		return nil, nil, fmt.Errorf("wcprof: decode dump header: %w", err)
	}
	if header.SchemaVersion != DumpSchemaVersion {
		return nil, nil, fmt.Errorf("wcprof: unsupported dump schema version %d (want %d)", header.SchemaVersion, DumpSchemaVersion)
	}
	events := make([]DumpEvent, 0, header.EventCount)
	for {
		var ev DumpEvent
		if err := dec.Decode(&ev); err != nil {
			if err == io.EOF {
				break
			}
			return nil, nil, fmt.Errorf("wcprof: decode dump event: %w", err)
		}
		events = append(events, ev)
	}
	return &header, events, nil
}
