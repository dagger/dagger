package dagql

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"

	persistdb "github.com/dagger/dagger/dagql/persistdb"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
)

// What the Cloud keeps of the read index (cache_reads.go).
//
// The Cloud runs no module function and answers no call, so it keeps no index
// of what calls read. It keeps each record as an engine sent it, compressed, on
// the entry: apart, those of the calls that made it (Cache.keptReads) and those
// of the calls that returned it (entryCalls.reads). StoredBundle sends both on
// the entry's row to an engine, which indexes them as the engine that made them
// would have.
//
// A record names the plan it read by, which is the same plan for every call of
// a function that reads the same way, at every commit it is called at. The
// Cloud keeps each plan once, by its digest, for as long as a record reads by
// it (internedReadPlan): a record is a few kilobytes and a plan up to the
// same, and a function called at a hundred commits would otherwise hold a
// hundred copies.
//
// A record is kept under its key, a digest of what it holds, so that two
// engines that sent the same record keep it once. The records of the calls that
// made an entry are no more than an engine keeps plans of a function for one
// set of inputs (maxKeptReadsPerEntry): a call reads one way, and the second is
// the call run again, reading otherwise.
//
// The records of the calls that returned an entry are the entry's and not each
// call's: a call is dropped when it joins another of its term, or when it is
// the one reported longest ago of too many, and what it read still answers. An
// entry keeps of them, of one function for one set of the inputs it doesn't
// read (keptReadInputs), as many as an engine keeps plans, and in all
// maxKeptReturnedReadsPerEntry. One past either takes the place of the one
// reported longest ago.

// maxKeptReadsPerEntry is the most records the Cloud keeps for the calls that
// made an entry. A record past it is left out.
const maxKeptReadsPerEntry = maxReadPlansPerInputs

// maxKeptReturnedReadsPerEntry is the most records the Cloud keeps on an entry
// for the calls that returned it. It is far below maxKeptCallsPerEntry because
// a record takes a few kilobytes where a call takes some 150 bytes, and every
// record of an entry travels with it.
const maxKeptReturnedReadsPerEntry = 256

// keptReadOverhead is the bytes a keptRead takes beyond its record: the
// struct, its key and its place in the slice that holds it. It is counted so
// that what the Cloud reports of what it holds (ReadIndexBytes) is not far
// below what it holds.
const keptReadOverhead = 160

// internedReadPlan is a plan the Cloud keeps once for the records that read by
// it. steps are the plan's steps as an engine writes them (encodeReadPlan),
// compressed. refs are the records that read by the plan; it is dropped when
// there are none. Guarded by egraphMu.
type internedReadPlan struct {
	digest digest.Digest
	steps  []byte
	bytes  int64
	refs   int
}

// keptReadRecord is what a keptRead holds, as the JSON it is compressed from.
// It is what an engine sent but for the plan's steps, which are the plan's.
type keptReadRecord struct {
	Base    digest.Digest   `json:"base"`
	Plan    digest.Digest   `json:"plan"`
	Return  json.RawMessage `json:"return,omitempty"`
	NonRev  [][]string      `json:"nonRev,omitempty"`
	Answers [][]string      `json:"answers,omitempty"`
}

// keptRead is one record the Cloud keeps (keptReadRecord, compressed). It is
// immutable once made, so a save and a bundle read it with no lock.
type keptRead struct {
	// key is a digest of the record's JSON, which tells whether the call has
	// the record already.
	key    digest.Digest
	plan   *internedReadPlan
	record []byte
	bytes  int64
}

// preparedKeptRead is a record of a bundle made as the Cloud keeps it, which
// takes no lock to make: a merge compresses the records and the plans it
// brings before it takes the graph lock.
type preparedKeptRead struct {
	key    digest.Digest
	plan   digest.Digest
	steps  []byte
	record []byte
	// inputs is what the record reads for (keptReadInputs).
	inputs digest.Digest
}

// returnedRead is a record of what a call that returned an entry read, as the
// entry keeps it (entryCalls.reads). Guarded by egraphMu.
type returnedRead struct {
	read *keptRead
	// inputs is what the record reads for (keptReadInputs).
	inputs digest.Digest
	// reported is when a span last reported the record, in Unix nanoseconds.
	reported int64
}

// keptReadInputs names what a record reads for, by which an entry limits the
// records it keeps: its function and the inputs the function doesn't read, each
// by the first of the digests the record names it by.
func keptReadInputs(read TransferredRead) digest.Digest {
	parts := []string{read.Base.String()}
	for _, input := range read.NonRev {
		first := ""
		if len(input) > 0 {
			first = input[0]
		}
		parts = append(parts, first)
	}
	return hashutil.HashStrings(parts...)
}

// compressKeptRead compresses what the Cloud keeps of the read index: the
// length of raw, as a uvarint, and raw compressed with zstd. The length is how
// much of a bundle's JSON raw is, which a price of the bundle
// (keptRead.wireBytes) takes without decompressing anything: zstd leaves the
// length of an input of less than 256 bytes out of its frame.
func compressKeptRead(raw []byte) ([]byte, error) {
	enc, _, err := storedBodyCodec()
	if err != nil {
		return nil, err
	}
	out := binary.AppendUvarint(make([]byte, 0, len(raw)/2+16), uint64(len(raw)))
	return enc.EncodeAll(raw, out), nil
}

// keptReadRawBytes returns the length compressKeptRead put before what it
// compressed, and where the compressed bytes begin.
func keptReadRawBytes(packed []byte) (int64, int, error) {
	length, n := binary.Uvarint(packed)
	if n <= 0 || length > math.MaxInt64 {
		return 0, 0, errors.New("it has no length")
	}
	return int64(length), n, nil
}

// decompressKeptRead is compressKeptRead's inverse.
func decompressKeptRead(packed []byte) ([]byte, error) {
	_, n, err := keptReadRawBytes(packed)
	if err != nil {
		return nil, err
	}
	_, dec, err := storedBodyCodec()
	if err != nil {
		return nil, err
	}
	return dec.DecodeAll(packed[n:], nil)
}

// prepareKeptRead makes a record as the Cloud keeps it: as an engine sent it.
// packed holds the plans the records read by, compressed, by digest: a plan
// that many records read by is compressed once.
func prepareKeptRead(read TransferredRead, packed map[digest.Digest][]byte) (*preparedKeptRead, error) {
	raw, err := json.Marshal(keptReadRecord{Base: read.Base, Plan: read.Plan, Return: read.Return, NonRev: read.NonRev, Answers: read.Answers})
	if err != nil {
		return nil, err
	}
	steps, ok := packed[read.Plan]
	if !ok {
		if steps, err = compressKeptRead(read.Steps); err != nil {
			return nil, err
		}
		packed[read.Plan] = steps
	}
	record, err := compressKeptRead(raw)
	if err != nil {
		return nil, err
	}
	return &preparedKeptRead{key: digest.FromBytes(raw), plan: read.Plan, steps: steps, record: record, inputs: keptReadInputs(read)}, nil
}

// keepReadLocked keeps p on entry for the calls that made it, and reports
// whether it changed what the entry keeps: a record it has, and one past the
// most it may have, change nothing. A record that changes it stamps the entry,
// since a stored bundle of the entry carries its records. Requires egraphMu for
// writing.
func (c *Cache) keepReadLocked(entry *sharedResult, p *preparedKeptRead) bool {
	reads := c.keptReads[entry.id]
	if slices.ContainsFunc(reads, func(r *keptRead) bool { return r.key == p.key }) {
		return false
	}
	if len(reads) >= maxKeptReadsPerEntry {
		slog.Debug("the Cloud keeps no more records of an entry's calls", "entry", entry.id, "plan", p.plan)
		return false
	}
	if c.keptReads == nil {
		c.keptReads = make(map[sharedResultID][]*keptRead)
	}
	c.keptReads[entry.id] = append(reads, c.newKeptReadLocked(p))
	c.noteSavedEntryLocked(entry.id)
	c.stampEntryLocked(entry, StampKeptReads)
	return true
}

// keepReturnedReadLocked keeps p on entry for a call that returned it, in the
// place of the record reported longest ago where the entry is at a limit, and
// reports whether it changed what the entry keeps: a record it has is only
// reported again. A change stamps the entry. Requires egraphMu for writing.
func (c *Cache) keepReturnedReadLocked(entry *sharedResult, p *preparedKeptRead) bool {
	calls := entry.callsStateLocked()
	same, oldestSame, oldest := 0, -1, -1
	for i := range calls.reads {
		r := &calls.reads[i]
		if r.read.key == p.key {
			c.reportedLocked(entry, &r.reported)
			return false
		}
		if oldest < 0 || r.reported < calls.reads[oldest].reported {
			oldest = i
		}
		if r.inputs != p.inputs {
			continue
		}
		same++
		if oldestSame < 0 || r.reported < calls.reads[oldestSame].reported {
			oldestSame = i
		}
	}
	drop := -1
	switch {
	case same >= maxReadPlansPerInputs:
		drop = oldestSame
	case len(calls.reads) >= maxKeptReturnedReadsPerEntry:
		drop = oldest
	}
	if drop >= 0 {
		c.releaseKeptReadsLocked([]*keptRead{calls.reads[drop].read})
		calls.reads = slices.Delete(calls.reads, drop, drop+1)
	}
	added := returnedRead{read: c.newKeptReadLocked(p), inputs: p.inputs}
	c.reportedLocked(entry, &added.reported)
	calls.reads = append(calls.reads, added)
	c.noteSavedEntryLocked(entry.id)
	c.stampEntryLocked(entry, StampKeptReads)
	return true
}

// newKeptReadLocked is p as the Cloud keeps it, reading by the one copy of its
// plan. Requires egraphMu for writing.
func (c *Cache) newKeptReadLocked(p *preparedKeptRead) *keptRead {
	plan := c.keptReadPlans[p.plan]
	if plan == nil {
		plan = &internedReadPlan{digest: p.plan, steps: p.steps, bytes: int64(len(p.steps)) + keptReadOverhead}
		if c.keptReadPlans == nil {
			c.keptReadPlans = make(map[digest.Digest]*internedReadPlan)
		}
		c.keptReadPlans[p.plan] = plan
		c.keptReadBytes += plan.bytes
	}
	plan.refs++
	read := &keptRead{key: p.key, plan: plan, record: p.record, bytes: int64(len(p.record)) + keptReadOverhead}
	c.keptReadBytes += read.bytes
	return read
}

// keepMergedReadsLocked keeps the records a merge brought for the calls that
// made entry. Requires egraphMu for writing.
func (c *Cache) keepMergedReadsLocked(entry *sharedResult, reads []*decodedRead) {
	for _, read := range reads {
		if read.kept != nil {
			c.keepReadLocked(entry, read.kept)
		}
	}
}

// releaseKeptReadsLocked forgets reads, which no entry keeps now, and
// the plans no record reads by any more. Requires egraphMu for writing.
func (c *Cache) releaseKeptReadsLocked(reads []*keptRead) {
	for _, r := range reads {
		c.keptReadBytes -= r.bytes
		if r.plan.refs--; r.plan.refs <= 0 {
			delete(c.keptReadPlans, r.plan.digest)
			c.keptReadBytes -= r.plan.bytes
		}
	}
}

// dropKeptReadsLocked forgets every record kept on entry, for the calls that
// made it and for the calls that returned it, and reports whether there were
// any. Requires egraphMu for writing.
func (c *Cache) dropKeptReadsLocked(entry *sharedResult) bool {
	dropped := false
	if reads := c.keptReads[entry.id]; len(reads) > 0 {
		c.releaseKeptReadsLocked(reads)
		delete(c.keptReads, entry.id)
		dropped = true
	}
	if entry.calls != nil && len(entry.calls.reads) > 0 {
		for _, r := range entry.calls.reads {
			c.releaseKeptReadsLocked([]*keptRead{r.read})
		}
		entry.calls.reads = nil
		dropped = true
	}
	return dropped
}

// replaceKeptReadsLocked is dropKeptReadsLocked for an entry that stays: its
// value is replaced, and what its calls read of the value it had does not
// describe the new one. It stamps the entry if there were records. Requires
// egraphMu for writing.
//
// A record that a call reported while the entry's value was expired, before the
// new value arrived, goes with the old value: nothing tells it from a record of
// the old value, and the cache has no order of such events. The call stays, and
// reports the record at its next run (a limit, and one that repairs itself).
func (c *Cache) replaceKeptReadsLocked(entry *sharedResult) {
	if c.dropKeptReadsLocked(entry) {
		c.noteSavedEntryLocked(entry.id)
		c.stampEntryLocked(entry, StampKeptReads)
	}
}

// transferred makes the record a bundle carries of a kept one: what an engine
// sent, which is what a bundle of the Cloud sends it. A record that can't be
// read is an error of that record alone. plans holds the steps of the plans
// already read, by digest, which the records of a bundle share: a plan that
// many records read by is decompressed once.
func (r *keptRead) transferred(plans map[digest.Digest]json.RawMessage) (TransferredRead, error) {
	raw, err := decompressKeptRead(r.record)
	if err != nil {
		return TransferredRead{}, fmt.Errorf("read record %s: %w", r.key, err)
	}
	var rec keptReadRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return TransferredRead{}, fmt.Errorf("read record %s: %w", r.key, err)
	}
	if rec.Plan != r.plan.digest {
		return TransferredRead{}, fmt.Errorf("read record %s: reads by plan %s, kept with %s", r.key, rec.Plan, r.plan.digest)
	}
	steps, ok := plans[r.plan.digest]
	if !ok {
		if steps, err = decompressKeptRead(r.plan.steps); err != nil {
			return TransferredRead{}, fmt.Errorf("read plan %s: %w", r.plan.digest, err)
		}
		plans[r.plan.digest] = steps
	}
	return TransferredRead{Base: rec.Base, Plan: rec.Plan, Steps: steps, Return: rec.Return, NonRev: rec.NonRev, Answers: rec.Answers}, nil
}

// transferredKeptReads makes the records a bundle carries of those the Cloud
// keeps for an entry or a call, in the order every bundle of them has. A
// record that can't be read is left out with a log: what a function read is a
// cache of what it does, and one record is no reason to fail a bundle.
func (build *storedBundleBuild) transferredKeptReads(reads []*keptRead) []TransferredRead {
	if len(reads) == 0 {
		return nil
	}
	if build.readPlans == nil {
		build.readPlans = make(map[digest.Digest]json.RawMessage)
	}
	var out []TransferredRead
	for _, r := range reads {
		sent, err := r.transferred(build.readPlans)
		if err != nil {
			slog.Warn("a read record is left out of a bundle: it can't be read", "record", r.key, "err", err)
			continue
		}
		out = append(out, sent)
	}
	sortTransferredReads(out)
	return out
}

// transferredReturnedReads is what a bundle carries of the records the Cloud
// keeps of the calls that returned res (TransferredValue.ReturnedReads): where
// the walk hashed them, what it chose for the row then (rowReads). Requires
// egraphMu.
func (build *storedBundleBuild) transferredReturnedReads(res *sharedResult) []TransferredRead {
	chosen, ok := build.rowReads[res.id]
	if !ok {
		chosen.reads = res.returnedReadsLocked()
	}
	return build.transferredKeptReads(chosen.reads)
}

// returnedReadsLocked are the records kept of the calls that returned res.
// Requires egraphMu.
func (res *sharedResult) returnedReadsLocked() []*keptRead {
	if res.calls == nil || len(res.calls.reads) == 0 {
		return nil
	}
	reads := make([]*keptRead, len(res.calls.reads))
	for i, r := range res.calls.reads {
		reads[i] = r.read
	}
	return reads
}

// keptReadStepsField is what a record adds to a bundle beside what it keeps
// (keptReadRecord) and the plan's steps: the field they are in, and its comma.
const keptReadStepsField = int64(len(`"steps":,`))

// wireBytes is the length of the record's JSON in a bundle (transferred): what
// it keeps and its plan's steps, which are the lengths compressKeptRead put
// before them. A record that can't be read has none, and a bundle leaves it
// out.
func (r *keptRead) wireBytes() int64 {
	record, _, err := keptReadRawBytes(r.record)
	if err != nil {
		return 0
	}
	steps, _, err := keptReadRawBytes(r.plan.steps)
	if err != nil {
		return 0
	}
	return record + steps + keptReadStepsField
}

// keptReadForRow makes the record a saved row holds, to be kept with plan, the
// plan it reads by. The record is not read: a row that can't be read is found
// when a bundle is made of it (transferred).
func keptReadForRow(key digest.Digest, plan *internedReadPlan, record []byte) *keptRead {
	return &keptRead{key: key, plan: plan, record: record, bytes: int64(len(record)) + keptReadOverhead}
}

// keptReadRow is what of a saved record fingerprints it: its key is a digest of
// what it holds, so the record needs no more, and a report of it changes the
// fingerprint once an hour.
type keptReadRow struct {
	ResultID   int64
	Inputs     string
	ReadKey    string
	PlanDigest string
	// Hour is the hour a returned read was last reported (reportedHour).
	Hour int64
}

func keptReadRowOf(row persistdb.MirrorResultRead) keptReadRow {
	return keptReadRow{ResultID: row.ResultID, Inputs: row.Inputs, ReadKey: row.ReadKey, PlanDigest: row.PlanDigest, Hour: reportedHour(row.Reported)}
}

// captureKeptReadPlansLocked notes the plans the Cloud's records read by,
// which the save that reads rd writes. An engine has none. Requires egraphMu
// for reading.
func (c *Cache) captureKeptReadPlansLocked(rd *persistRead) {
	rd.keptPlans = rd.keptPlans[:0]
	for _, plan := range c.keptReadPlans {
		rd.keptPlans = append(rd.keptPlans, plan)
	}
}

// restoreKeptReadsLocked keeps the records the database held, on the entries
// that hold them, and interns the plans they read by from the plan rows that
// were made again (plans). A row whose entry is gone, or whose plan could not be
// made, is left out with a log, and the restore goes on: the records are a cache
// of what functions read. Requires egraphMu for writing.
func (c *Cache) restoreKeptReadsLocked(rows []persistdb.MirrorResultRead, planRows []persistdb.MirrorReadPlan, plans map[string]*ReadPlan) (restored, dropped int) {
	if len(rows) == 0 {
		return 0, 0
	}
	steps := make(map[string][]byte, len(planRows))
	for _, row := range planRows {
		steps[row.Digest] = row.PlanJSON
	}
	for _, row := range rows {
		res := c.resultsByID[sharedResultID(row.ResultID)]
		if res == nil || plans[row.PlanDigest] == nil {
			if dropped == 0 {
				slog.Warn("dagql persistence: a read record of the Cloud is left out: its entry or its plan is gone", "result", row.ResultID, "plan", row.PlanDigest)
			}
			dropped++
			continue
		}
		plan := c.keptReadPlans[digest.Digest(row.PlanDigest)]
		if plan == nil {
			packed, err := compressKeptRead(steps[row.PlanDigest])
			if err != nil {
				dropped++
				continue
			}
			plan = &internedReadPlan{digest: digest.Digest(row.PlanDigest), steps: packed, bytes: int64(len(packed)) + keptReadOverhead}
			if c.keptReadPlans == nil {
				c.keptReadPlans = make(map[digest.Digest]*internedReadPlan)
			}
			c.keptReadPlans[plan.digest] = plan
			c.keptReadBytes += plan.bytes
		}
		plan.refs++
		read := keptReadForRow(digest.Digest(row.ReadKey), plan, row.Reads)
		c.keptReadBytes += read.bytes
		if row.Inputs != "" {
			calls := res.callsStateLocked()
			calls.reads = append(calls.reads, returnedRead{read: read, inputs: digest.Digest(row.Inputs), reported: row.Reported})
		} else {
			if c.keptReads == nil {
				c.keptReads = make(map[sharedResultID][]*keptRead)
			}
			c.keptReads[res.id] = append(c.keptReads[res.id], read)
		}
		restored++
	}
	return restored, dropped
}
