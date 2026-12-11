package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/persistdb"
	"github.com/dagger/dagger/engine/slog"
	"github.com/opencontainers/go-digest"
)

// The installers put the units of a saved store into the graph: the restore
// of a store calls each with every row of its table (importPersistedState),
// and each takes the rows of the units it installs, so that a process that
// holds the graph of a store and learns of changes to it can install the
// units that changed. Each requires egraphMu for writing.

// installEqClassesLocked installs saved classes with their digests, each as
// a root of its own that keeps the number it was saved under, growing the
// class tables to hold the highest number. A class the graph holds already
// keeps its uses; the digests it had are the caller's to have taken away.
// The numbers no class holds are free for new classes
// (rebuildFreeEqClassesLocked).
func (c *Cache) installEqClassesLocked(classRows []persistdb.MirrorEqClass, digestRows []persistdb.MirrorEqClassDigest) error {
	var maxEqClassID eqClassID
	for _, row := range classRows {
		eqID := eqClassID(row.ID)
		if eqID == 0 {
			return fmt.Errorf("import eq_class: zero ID")
		}
		if eqID > maxEqClassID {
			maxEqClassID = eqID
		}
	}
	if need := int(maxEqClassID) + 1; need > len(c.egraphParents) {
		// The imported terms and entries count their uses as they come.
		c.egraphParents = append(c.egraphParents, make([]eqClassID, need-len(c.egraphParents))...)
		c.egraphRanks = append(c.egraphRanks, make([]uint8, need-len(c.egraphRanks))...)
		c.egraphUses = append(c.egraphUses, make([]uint32, need-len(c.egraphUses))...)
	}
	for _, row := range classRows {
		eqID := eqClassID(row.ID)
		c.egraphParents[eqID] = eqID
		if c.eqClassToDigests[eqID] == nil {
			c.eqClassToDigests[eqID] = newIDSet[string]()
		}
	}

	for _, row := range digestRows {
		eqID := eqClassID(row.EqClassID)
		if eqID == 0 {
			return fmt.Errorf("import eq_class_digest %q: zero eq_class_id", row.Digest)
		}
		if c.egraphParents[eqID] == 0 {
			return fmt.Errorf("import eq_class_digest %q: missing eq_class %d", row.Digest, eqID)
		}
		if row.Digest == "" {
			return fmt.Errorf("import eq_class_digest: empty digest for eq_class %d", eqID)
		}
		c.noteSavedClassLocked(eqID)
		c.egraphDigestToClass[row.Digest] = eqID
		digests := c.eqClassToDigests[eqID]
		if digests == nil {
			digests = newIDSet[string]()
			c.eqClassToDigests[eqID] = digests
		}
		digests.Insert(row.Digest)
		if row.Label != "" {
			c.eqClassExtraDigests[eqID] = withExtraDigests(c.eqClassExtraDigests[eqID], call.ExtraDigest{
				Digest: digest.Digest(row.Digest),
				Label:  row.Label,
			})
		}
	}
	return nil
}

// installResultLocked installs a saved entry's own row and record, and
// registers it. It reports whether the entry needs its value decoded, which
// only an engine's entry does: a blob-backed cache never decodes a value.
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

	// The decline mark goes back onto the entry, not into the
	// envelope a record of it is captured from. The session binding
	// goes onto the entry and stays in the envelope, which a record
	// sent from the restored entry carries.
	persistDeclined := env.PersistDeclined
	env.PersistDeclined = false
	// The Cloud's stored record's run goes onto the entry like the
	// decline mark. An engine's saves name none.
	run, runRan := env.Run, runRanBy(env.RunRan)
	env.Run, env.RunRan = nil, 0
	res := &sharedResult{
		id:                    resultID,
		imported:              env.Imported,
		persistDeclined:       persistDeclined,
		boundSession:          env.BoundSession,
		run:                   run,
		runRan:                runRan,
		isObject:              env.Kind == persistedResultKindObject,
		sessionResourceHandle: env.SessionResourceHandle,
		expiresAtUnix:         row.ExpiresAtUnix,
		replacements:          uint64(row.Replacements),
		createdAtUnixNano:     row.CreatedAtUnixNano,
		lastUsedAtUnixNano:    row.LastUsedAtUnixNano,
		description:           internString(row.Description),
		recordType:            internString(row.RecordType),
		persistedEnvelope:     env,
		changedAt:             uint64(row.ChangeStamp),
	}
	res.payloadBytes.Store(persistedEnvelopePayloadBytes(env))
	res.storeResultCall(frame)
	c.traceResultCallFrameUpdated(ctx, res, "import_persisted_result", nil, frame)
	if row.CloudHoldingNumber != 0 {
		// The Cloud holding comes back before the saved offers attach
		// to it.
		res.noteCloudCopyLocked(uint64(row.CloudHoldingNumber), row.CloudHoldingStored, row.CloudHoldingExpiresAtUnix)
	}

	if c.blobBacked {
		// A blob-backed cache never decodes a value: it keeps every
		// record as it was saved, which placement copies into
		// bundles, and takes back its stored parts.
		if err := c.restoreStoredPartsLocked(res, row); err != nil {
			return false, fmt.Errorf("import result %d stored parts: %w", resultID, err)
		}
		if body := row.body; body != nil {
			// As merge measured it: the call and the envelope
			// encoded.
			c.setStoredRecordBytesLocked(res, int64(row.callFrameBytes)+int64(body.envelopeBytes))
			c.setStoredBodyLocked(res, env, body)
			res.partFacts = row.parts
		}
	} else if env.Kind == persistedResultKindNull {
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
	// What the database holds of the record is the record as it is
	// installed now: anything the restore changes of it from here
	// on moves the count, and the next save compares the record with
	// the saved bytes (keptFromImportedRows).
	row.recordWrites = res.payloadMu.writes.Load()
	c.traceImportResultLoaded(ctx, importRunID, resultID, frame)
	return decode, nil
}

// installResultCallLocked installs one of an entry's kept calls.
func (c *Cache) installResultCallLocked(row persistdb.MirrorResultCall) error {
	res := c.resultsByID[sharedResultID(row.ResultID)]
	if res == nil {
		return fmt.Errorf("import result_call %d: missing result", row.ResultID)
	}
	kept, err := decodeKeptCall(row.Call, digest.Digest(row.RequestDigest))
	if err != nil {
		return fmt.Errorf("import result_call %d: %w", row.ResultID, err)
	}
	if kept == nil {
		// A call the Cloud doesn't keep, saved before it stopped
		// keeping them: a save writes the calls kept in memory.
		return nil
	}
	calls := res.callsStateLocked()
	if calls.byRequest == nil {
		calls.byRequest = make(map[digest.Digest]*keptCall)
	}
	calls.byRequest[kept.id.recipe] = kept
	c.indexKeptCallLocked(res, kept)
	return nil
}

// installResultTaughtLocked installs one of an entry's taught content
// digests: they come back in order, with how many its saved frame had taken;
// the body worker gives it the rest once it starts (queueRestoredTaughtContent).
func (c *Cache) installResultTaughtLocked(row persistdb.MirrorResultTaught) error {
	res := c.resultsByID[sharedResultID(row.ResultID)]
	if res == nil {
		return fmt.Errorf("import result_taught %d: missing result", row.ResultID)
	}
	t := res.taughtStateLocked()
	if row.Position != int64(len(t.digests)) {
		return fmt.Errorf("import result_taught %d: position %d after %d", row.ResultID, row.Position, len(t.digests))
	}
	t.digests = append(t.digests, digest.Digest(row.Digest))
	if row.Given && t.given == len(t.digests)-1 {
		t.given++
	}
	if t.given < len(t.digests) && (len(c.restoredTaught) == 0 || c.restoredTaught[len(c.restoredTaught)-1] != res) {
		c.restoredTaught = append(c.restoredTaught, res)
	}
	return nil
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
// classes that are installed, and returns the highest term number.
func (c *Cache) installTermsLocked(ctx context.Context, importRunID string, termRows []persistdb.MirrorTerm, termInputRows []persistdb.MirrorTermInput) (maxTermID egraphTermID, _ error) {
	type importTermInput struct {
		position       int
		inputEqClassID eqClassID
		provenanceKind egraphInputProvenanceKind
	}
	inputsByTermID := make(map[egraphTermID][]importTermInput, len(termRows))
	for _, row := range termInputRows {
		termID := egraphTermID(row.TermID)
		if termID == 0 {
			return 0, fmt.Errorf("import term_input: zero term_id")
		}
		provenance, ok := parseEgraphInputProvenanceKind(row.ProvenanceKind)
		if !ok {
			return 0, fmt.Errorf("import term_input %d/%d: unsupported provenance %q", row.TermID, row.Position, row.ProvenanceKind)
		}
		inputsByTermID[termID] = append(inputsByTermID[termID], importTermInput{
			position:       int(row.Position),
			inputEqClassID: eqClassID(row.InputEqClassID),
			provenanceKind: provenance,
		})
	}

	for _, row := range termRows {
		termID := egraphTermID(row.ID)
		if termID == 0 {
			return 0, fmt.Errorf("import term: zero ID")
		}
		if termID > maxTermID {
			maxTermID = termID
		}

		inputs := inputsByTermID[termID]
		slices.SortFunc(inputs, func(a, b importTermInput) int {
			switch {
			case a.position < b.position:
				return -1
			case a.position > b.position:
				return 1
			default:
				return 0
			}
		})
		inputEqIDs := make([]eqClassID, 0, len(inputs))
		inputProvenance := make([]egraphInputProvenanceKind, 0, len(inputs))
		for idx, input := range inputs {
			if input.position != idx {
				return 0, fmt.Errorf("import term %d inputs: missing position %d", termID, idx)
			}
			inputEqIDs = append(inputEqIDs, c.findEqClassLocked(input.inputEqClassID))
			inputProvenance = append(inputProvenance, input.provenanceKind)
		}

		selfDigest := normalizeImportedDigest(row.SelfDigest)
		outputEqID := c.findEqClassLocked(eqClassID(row.OutputEqClassID))
		termDigest := calcEgraphTermDigest(selfDigest, inputEqIDs)
		if row.TermDigest != "" && row.TermDigest != termDigest {
			return 0, fmt.Errorf("import term %d digest mismatch: stored=%s rebuilt=%s", termID, row.TermDigest, termDigest)
		}

		term := newEgraphTerm(termID, selfDigest, inputEqIDs, outputEqID)
		c.egraphTerms[termID] = term
		c.useTermLocked(term)
		c.termInputProvenance[termID] = inputProvenance
		c.egraphTermsByTermDigest.Insert(term.termDigest, termID)
		for _, inputEqID := range inputEqIDs {
			if inputEqID == 0 {
				continue
			}
			c.inputEqClassToTerms.Insert(inputEqID, termID)
		}
		c.outputEqClassToTerms.Insert(outputEqID, termID)
		c.traceTermCreated(ctx, "import", importRunID, term)
	}
	return maxTermID, nil
}

// installResultOutputEqClassLocked puts an entry in a class that its output
// belongs to.
func (c *Cache) installResultOutputEqClassLocked(row persistdb.MirrorResultOutputEqClass) error {
	resultID := sharedResultID(row.ResultID)
	res := c.resultsByID[resultID]
	if res == nil {
		return fmt.Errorf("import result_output_eq_class: missing result %d", row.ResultID)
	}
	outputEqID := c.findEqClassLocked(eqClassID(row.EqClassID))
	if outputEqID == 0 {
		return fmt.Errorf("import result_output_eq_class: missing eq_class %d", row.EqClassID)
	}
	c.addResultOutputEqClassLocked(resultID, outputEqID)
	return nil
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

// rebuildFreeEqClassesLocked makes the free class numbers the numbers below the
// highest class that no class holds, lowest first for the next class to take.
func (c *Cache) rebuildFreeEqClassesLocked() {
	c.freeEqClassIDs = nil
	for id := eqClassID(len(c.egraphParents) - 1); id >= 1; id-- {
		if c.egraphParents[id] == 0 {
			c.freeEqClassIDs = append(c.freeEqClassIDs, id)
		}
	}
}
