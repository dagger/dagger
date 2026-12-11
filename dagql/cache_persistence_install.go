package dagql

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/dagger/dagger/dagql/egraph"
	"github.com/dagger/dagger/dagql/persistdb"
	"github.com/dagger/dagger/engine/slog"
	"github.com/opencontainers/go-digest"
)

// The installers put the units of a saved store into the graph: the restore
// of a store calls each with every row of its table (importPersistedState).
// Each requires egraphMu for writing.

// installEqClassesLocked installs saved classes with their digests, each under
// the number it was saved under.
func (c *Cache) installEqClassesLocked(classRows []persistdb.MirrorEqClass, digestRows []persistdb.MirrorEqClassDigest) error {
	digests := digestsByClass(digestRows)
	nowUnix := c.clockNow().Unix()
	for _, row := range classRows {
		if err := c.graphLoad.Class(eqClassID(storedNumber(row.ID)), digests[row.ID], nowUnix); err != nil {
			return fmt.Errorf("import eq_class %d: %w", row.ID, err)
		}
		delete(digests, row.ID)
	}
	for id := range digests {
		return fmt.Errorf("import eq_class_digest: missing eq_class %d", id)
	}
	return nil
}

// digestsByClass are the digests that rows give each class, by its number.
func digestsByClass(rows []persistdb.MirrorEqClassDigest) map[int64][]egraph.Labeled {
	digests := make(map[int64][]egraph.Labeled)
	for _, row := range rows {
		digests[row.EqClassID] = append(digests[row.EqClassID], egraph.Labeled{Digest: digest.Digest(row.Digest), Label: row.Label})
	}
	return digests
}

// installResultLocked installs a saved entry's own row and record, and
// registers it. It reports whether the entry needs its value decoded.
func (c *Cache) installResultLocked(ctx context.Context, importRunID string, row *importedResultRow) (decode bool, _ error) {
	resultID := sharedResultID(row.ID)
	env := row.env
	if env == nil {
		return false, fmt.Errorf("import result %d: empty self payload", resultID)
	}
	if row.envErr != nil {
		return false, fmt.Errorf("import result %d self payload: %w", resultID, row.envErr)
	}
	if env.Kind == "" {
		return false, fmt.Errorf("import result %d: empty self payload kind", resultID)
	}
	if env.Version != persistedResultEnvelopeVersion {
		return false, fmt.Errorf("import result %d: unsupported self payload version %d", resultID, env.Version)
	}

	frame := row.frame
	if frame == nil {
		return false, fmt.Errorf("import result %d: empty call_frame_json", resultID)
	}
	if row.frameErr != nil {
		return false, fmt.Errorf("import result %d call_frame_json: %w", resultID, row.frameErr)
	}

	// The marks of a call that declined to persist and of an operation that
	// completed elsewhere go back onto the entry, not into the envelope a
	// record of it is captured from. The session binding goes onto the entry
	// and stays in the envelope, which a record sent from the restored entry
	// carries.
	persistDeclined, completedElsewhere := env.PersistDeclined, env.CompletedElsewhere
	env.PersistDeclined, env.CompletedElsewhere = false, false
	// The run the entry names goes onto it like the marks.
	run, runOfImage := env.Run, env.RunOfImage
	env.Run, env.RunOfImage = nil, false
	res := &sharedResult{
		id:                    resultID,
		imported:              env.Imported,
		completedElsewhere:    completedElsewhere,
		persistDeclined:       persistDeclined,
		boundSession:          env.BoundSession,
		isObject:              env.Kind == persistedResultKindObject,
		sessionResourceHandle: env.SessionResourceHandle,
		expiresAtUnix:         row.ExpiresAtUnix,
		replacements:          uint64(row.Replacements),
		createdAtUnixNano:     row.CreatedAtUnixNano,
		lastUsedAtUnixNano:    row.LastUsedAtUnixNano,
		description:           internString(row.Description),
		recordType:            internString(row.RecordType),
		persistedEnvelope:     env,
		run:                   run,
		runOfImage:            runOfImage,
		runState:              entryRun(row.RunState),
	}
	res.setValue(digest.Digest(row.Value))
	res.payloadBytes.Store(persistedEnvelopePayloadBytes(env))
	res.storeResultCall(frame)
	c.traceResultCallFrameUpdated(ctx, res, "import_persisted_result", nil, frame)
	if row.CloudHoldingNumber != 0 {
		// The Cloud holding comes back before the saved offers attach
		// to it.
		res.noteCloudCopyLocked(uint64(row.CloudHoldingNumber), row.CloudHoldingStored, row.CloudHoldingExpiresAtUnix)
	}

	if env.Kind == persistedResultKindNull {
		// An attached absent value keeps its row identity, recorded
		// call, requirements and list position: its self is the
		// invalid nullable wrapper of the declared type, never a
		// missing value.
		absent, err := persistedAbsentValue(frame)
		if err != nil {
			return false, fmt.Errorf("import result %d null self payload: %w", resultID, err)
		}
		res.self = absent
		res.hasValue = true
		c.tracePersistedPayloadImportedEager(ctx, importRunID, resultID, "", "nil")
	} else {
		decode = true
	}
	c.putResultLocked(res)
	if err := c.restorePostingsLocked(res, row.Postings); err != nil {
		return false, fmt.Errorf("import result %d postings: %w", resultID, err)
	}
	// What the database holds of the record is the record as it is
	// installed now: anything the restore changes of it from here
	// on moves the count, and the next save compares the record with
	// the saved bytes (keptFromImportedRows).
	row.recordWrites = res.payloadMu.writes.Load()
	c.traceImportResultLoaded(ctx, importRunID, resultID, frame)
	return decode, nil
}

// installObservedLocked installs the observed records of entries that are
// installed, each with its entry, and the lists of paths they name, as the
// store holds them. A record or a list that can't be read costs the lookups
// that would have found it, no more: its entry counts as having read all it
// could.
func (c *Cache) installObservedLocked(listRows []persistdb.MirrorObservedList, rows []persistdb.MirrorResultObserved) {
	lists := make(map[digest.Digest]*observedList, len(listRows))
	for _, row := range listRows {
		list := &observedList{saved: row.Paths}
		if err := json.Unmarshal(row.Paths, &list.paths); err != nil {
			slog.Warn("skipping unreadable observed list", "digest", row.Digest, "error", err)
			continue
		}
		lists[digest.Digest(row.Digest)] = list
	}
	for _, row := range rows {
		res := c.resultsByID[sharedResultID(row.ResultID)]
		if res == nil {
			slog.Warn("skipping observed record of a missing result", "resultID", row.ResultID)
			continue
		}
		entry, err := decodeObservedEntry(row.Record, lists)
		if err != nil {
			slog.Warn("skipping unreadable observed record", "resultID", row.ResultID, "error", err)
			continue
		}
		c.holdObservedLocked(res, entry)
	}
	// The store holds every list read. One no record names goes with the next
	// save.
	for _, row := range listRows {
		name := digest.Digest(row.Digest)
		if list := c.observedLists[name]; list != nil {
			list.captured.Store(true)
		} else {
			c.dropObservedListLocked(name)
		}
	}
}

// installPersistedEdgeLocked installs an entry's retention edge, which owns
// the entry.
func (c *Cache) installPersistedEdgeLocked(ctx context.Context, row persistdb.MirrorPersistedEdge) error {
	resultID := sharedResultID(row.ResultID)
	if resultID == 0 {
		return fmt.Errorf("import persisted_edge: zero result ID")
	}
	res := c.resultsByID[resultID]
	if res == nil {
		return fmt.Errorf("import persisted_edge %d: missing result", resultID)
	}
	if c.persistedEdgesByResult == nil {
		c.persistedEdgesByResult = make(map[sharedResultID]persistedEdge)
	}
	edge := persistedEdge{
		resultID:          resultID,
		createdAtUnixNano: row.CreatedAtUnixNano,
		expiresAtUnix:     row.ExpiresAtUnix,
		unpruneable:       row.Unpruneable,
	}
	if edge.unpruneable {
		edge.expiresAtUnix = 0
		res.expiresAtUnix = 0
	}
	c.persistedEdgesByResult[resultID] = edge
	c.incrementIncomingOwnershipLocked(ctx, res)
	return nil
}

// installTermsLocked installs saved terms with their inputs, which name
// classes that are installed.
func (c *Cache) installTermsLocked(termRows []persistdb.MirrorTerm, termInputRows []persistdb.MirrorTermInput) error {
	inputsByTermID := make(map[int64][]persistdb.MirrorTermInput, len(termRows))
	for _, row := range termInputRows {
		inputsByTermID[row.TermID] = append(inputsByTermID[row.TermID], row)
	}
	nowUnix := c.clockNow().Unix()
	for _, row := range termRows {
		term := egraph.TermInfo{
			Self:    normalizeImportedDigest(row.SelfDigest),
			Output:  eqClassID(storedNumber(row.OutputEqClassID)),
			Differs: row.CanDiffer,
		}
		inputs := inputsByTermID[row.ID]
		slices.SortFunc(inputs, func(a, b persistdb.MirrorTermInput) int { return cmp.Compare(a.Position, b.Position) })
		for i, input := range inputs {
			if input.Position != int64(i) {
				return fmt.Errorf("import term %d inputs: missing position %d", row.ID, i)
			}
			provenance, ok := parseEgraphInputProvenanceKind(input.ProvenanceKind)
			if !ok {
				return fmt.Errorf("import term_input %d/%d: unsupported provenance %q", row.ID, i, input.ProvenanceKind)
			}
			term.Inputs = append(term.Inputs, egraph.TermInput{
				Class:  eqClassID(storedNumber(input.InputEqClassID)),
				Result: provenance == egraphInputProvenanceKindResult,
			})
		}
		if rebuilt := termDigest(term); row.TermDigest != "" && row.TermDigest != rebuilt {
			return fmt.Errorf("import term %d digest mismatch: stored=%s rebuilt=%s", row.ID, row.TermDigest, rebuilt)
		}
		if err := c.graphLoad.Term(egraphTermID(storedNumber(row.ID)), &term, nowUnix); err != nil {
			return fmt.Errorf("import term %d: %w", row.ID, err)
		}
	}
	return nil
}

// installResultOutputEqClassLocked puts an entry in the class of its output.
func (c *Cache) installResultOutputEqClassLocked(row persistdb.MirrorResultOutputEqClass) error {
	res := c.resultsByID[sharedResultID(row.ResultID)]
	if res == nil {
		return fmt.Errorf("import result_output_eq_class: missing result %d", row.ResultID)
	}
	class := eqClassID(storedNumber(row.EqClassID))
	// Its edge can have changed when it expires.
	c.graph.PutEntry(graphEntryLocked(res, c.clockNow().Unix()))
	if err := c.graphLoad.Enter(egraph.EntryID(res.id), class, res.storedValue()); err != nil {
		return fmt.Errorf("import result_output_eq_class: %w", err)
	}
	return nil
}

// installRunTermLocked says which term is of the call that made an entry's
// value, once both are installed.
func (c *Cache) installRunTermLocked(row *persistdb.MirrorResult) error {
	if row.RunTerm == 0 {
		return nil
	}
	if err := c.graphLoad.Made(egraph.EntryID(row.ID), egraphTermID(storedNumber(row.RunTerm))); err != nil {
		return fmt.Errorf("import result %d run_term: %w", row.ID, err)
	}
	return nil
}

// loadGraphLocked begins to put a store's classes and terms into the e-graph,
// and endGraphLoadLocked ends it, once they, the entries and the read index are
// installed. What is asked of the e-graph has no answer between the two.
func (c *Cache) loadGraphLocked() {
	c.initEgraphLocked()
	c.graphLoad = c.graph.Load()
}

func (c *Cache) endGraphLoadLocked() error {
	load := c.graphLoad
	c.graphLoad = nil
	return load.End()
}

// installResultDepLocked installs one dependency of an entry on another,
// which owns the other.
func (c *Cache) installResultDepLocked(ctx context.Context, importRunID string, row persistdb.MirrorResultDep) error {
	parentID := sharedResultID(row.ParentResultID)
	parent := c.resultsByID[parentID]
	if parent == nil {
		return fmt.Errorf("import result_dep: missing parent result %d", row.ParentResultID)
	}
	depID := sharedResultID(row.DepResultID)
	if c.resultsByID[depID] == nil {
		return fmt.Errorf("import result_dep: missing dep result %d", row.DepResultID)
	}
	dep := c.resultsByID[depID]
	parent.deps.add(depID)
	c.rememberDependencyEdgeLocked(parent, dep)
	c.incrementIncomingOwnershipLocked(ctx, dep)
	c.traceImportResultDepLoaded(ctx, importRunID, parentID, depID)
	c.traceExplicitDepAdded(ctx, parentID, depID, "import")
	return nil
}

// installResultSnapshotLinkLocked installs one of an entry's links to the
// snapshots it owns.
func (c *Cache) installResultSnapshotLinkLocked(ctx context.Context, importRunID string, row persistdb.MirrorResultSnapshotLink) error {
	resultID := sharedResultID(row.ResultID)
	res := c.resultsByID[resultID]
	if res == nil {
		return fmt.Errorf("import result_snapshot_link: missing result %d", row.ResultID)
	}
	var outputPath PersistedRefPath
	if err := json.Unmarshal([]byte(row.OutputPath), &outputPath); err != nil {
		return fmt.Errorf("snapshot output path: %w", err)
	}
	pathKey, err := canonicalPath(outputPath)
	if err != nil {
		return err
	}
	res.payloadMu.Lock()
	snapshots := res.snapshotState()
	snapshots.ownerLinks = append(snapshots.ownerLinks, PersistedSnapshotRefLink{
		OutputPath: outputPath,
		RefKey:     row.RefKey,
		Role:       row.Role,
	})
	res.payloadMu.Unlock()
	c.traceImportResultSnapshotLinkLoaded(ctx, importRunID, resultID, row.RefKey, row.Role, pathKey)
	return nil
}
