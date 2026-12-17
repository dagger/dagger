package dagql

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"runtime"
	"slices"
	"strconv"
	"sync"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/persistdb"
	"github.com/dagger/dagger/engine/slog"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/wcprof"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sync/errgroup"
)

//nolint:gocyclo // intrinsically long state machine; refactoring would hurt clarity
func (c *Cache) importPersistedState(ctx context.Context) error {
	if c.pdb == nil {
		return nil
	}
	importRunID := c.nextImportRunID()
	var finalOffers []restoredFinalOffer

	var (
		resultRows              []importedResultRow
		eqClassRows             []persistdb.MirrorEqClass
		eqClassDigestRows       []persistdb.MirrorEqClassDigest
		termRows                []persistdb.MirrorTerm
		termInputRows           []persistdb.MirrorTermInput
		readPlanRows            []persistdb.MirrorReadPlan
		readPlanSlotRows        []persistdb.MirrorReadPlanSlot
		readTermRows            []persistdb.MirrorReadTerm
		readTermInputRows       []persistdb.MirrorReadTermInput
		resultOutputEqClassRows []persistdb.MirrorResultOutputEqClass
		persistedEdgeRows       []persistdb.MirrorPersistedEdge
		resultCallRows          []persistdb.MirrorResultCall
		resultReadRows          []persistdb.MirrorResultRead
		resultTaughtRows        []persistdb.MirrorResultTaught
		resultDepRows           []persistdb.MirrorResultDep
		resultSnapshotRows      []persistdb.MirrorResultSnapshotLink
		snapshotContentRows     []persistdb.MirrorSnapshotContentLink
		snapshotContentHashRows []persistdb.MirrorSnapshotContentHash
		importedLayerBlobRows   []persistdb.MirrorImportedLayerBlobIndex
		importedLayerDiffRows   []persistdb.MirrorImportedLayerDiffIndex
	)
	// The tables are independent reads of a store nothing else writes yet, so
	// they are listed concurrently, each on its own connection.
	lists, listCtx := errgroup.WithContext(ctx)
	var layers *storedLayers
	if c.blobBacked {
		layers = c.storedLayers
	}
	listImportedResultRows(lists, listCtx, &resultRows, layers, c.persistSeed, c.pdb.EachMirrorResult)
	listMirrorRows(lists, listCtx, "eq_classes", &eqClassRows, c.pdb.ListMirrorEqClasses)
	listMirrorRows(lists, listCtx, "eq_class_digests", &eqClassDigestRows, c.pdb.ListMirrorEqClassDigests)
	listMirrorRows(lists, listCtx, "terms", &termRows, c.pdb.ListMirrorTerms)
	listMirrorRows(lists, listCtx, "term_inputs", &termInputRows, c.pdb.ListMirrorTermInputs)
	listMirrorRows(lists, listCtx, "read_plans", &readPlanRows, c.pdb.ListMirrorReadPlans)
	listMirrorRows(lists, listCtx, "read_plan_slots", &readPlanSlotRows, c.pdb.ListMirrorReadPlanSlots)
	listMirrorRows(lists, listCtx, "read_terms", &readTermRows, c.pdb.ListMirrorReadTerms)
	listMirrorRows(lists, listCtx, "read_term_inputs", &readTermInputRows, c.pdb.ListMirrorReadTermInputs)
	listMirrorRows(lists, listCtx, "result_output_eq_classes", &resultOutputEqClassRows, c.pdb.ListMirrorResultOutputEqClasses)
	listMirrorRows(lists, listCtx, "persisted_edges", &persistedEdgeRows, c.pdb.ListMirrorPersistedEdges)
	listMirrorRows(lists, listCtx, "result_calls", &resultCallRows, c.pdb.ListMirrorResultCalls)
	listMirrorRows(lists, listCtx, "result_reads", &resultReadRows, c.pdb.ListMirrorResultReads)
	listMirrorRows(lists, listCtx, "result_taught", &resultTaughtRows, c.pdb.ListMirrorResultTaught)
	listMirrorRows(lists, listCtx, "result_deps", &resultDepRows, c.pdb.ListMirrorResultDeps)
	listMirrorRows(lists, listCtx, "result_snapshot_links", &resultSnapshotRows, c.pdb.ListMirrorResultSnapshotLinks)
	listMirrorRows(lists, listCtx, "snapshot_content_links", &snapshotContentRows, c.pdb.ListMirrorSnapshotContentLinks)
	listMirrorRows(lists, listCtx, "snapshot_content_hashes", &snapshotContentHashRows, c.pdb.ListMirrorSnapshotContentHashes)
	listMirrorRows(lists, listCtx, "imported_layer_blob_index", &importedLayerBlobRows, c.pdb.ListMirrorImportedLayerBlobIndex)
	listMirrorRows(lists, listCtx, "imported_layer_diff_index", &importedLayerDiffRows, c.pdb.ListMirrorImportedLayerDiffIndex)
	if err := lists.Wait(); err != nil {
		return err
	}

	if len(resultRows) == 0 && len(eqClassRows) == 0 && len(termRows) == 0 {
		return c.reconcileEmptyOwnerLeases(ctx)
	}
	// A plan is made again from its steps and must have the digest it was
	// saved under, which takes no lock of the cache's.
	readPlans := c.decodeReadPlans(readPlanRows)
	// A blob-backed cache counts its writes on from where its last save
	// read them, as each restored entry takes back its change stamp, so a
	// stored bundle's position taken before the restart compares after it
	// (ChangedSince, RestoredPosition). A count the store doesn't have, as
	// one saved before saves kept it doesn't, or that can't be read, isn't
	// taken: the cache counts on from its highest restored stamp, so that a
	// write after the open still counts above every one, and restores no
	// position, so that no bundle kept from before the open compares. That
	// loses only what kept those bundles current; the store is restored.
	var writes uint64
	trusted := false
	if c.blobBacked {
		val, found, err := c.pdb.SelectMetaValue(ctx, persistdb.MetaKeyBundleWrites)
		if err != nil {
			return fmt.Errorf("read the write count: %w", err)
		}
		if found {
			if writes, err = strconv.ParseUint(val, 10, 64); err != nil {
				slog.Warn("dagql persistence: the saved write count can't be read; no bundle from before the open compares after it", "value", val, "err", err)
			} else {
				trusted = true
			}
		}
	}

	var eagerDecodeResultIDs []sharedResultID
	indexed := make(map[sharedResultID]struct{})

	c.egraphMu.Lock()
	importErr := func() error {
		c.initEgraphLocked()
		var highestStamp uint64

		var maxEqClassID eqClassID
		for _, row := range eqClassRows {
			eqID := eqClassID(row.ID)
			if eqID == 0 {
				return fmt.Errorf("import eq_class: zero ID")
			}
			if eqID > maxEqClassID {
				maxEqClassID = eqID
			}
		}
		c.egraphParents = make([]eqClassID, maxEqClassID+1)
		c.egraphRanks = make([]uint8, maxEqClassID+1)
		// The imported terms and entries count their uses as they come.
		c.egraphUses = make([]uint32, maxEqClassID+1)
		c.liveEqClasses = 0
		for _, row := range eqClassRows {
			eqID := eqClassID(row.ID)
			c.egraphParents[eqID] = eqID
			if c.eqClassToDigests[eqID] == nil {
				c.eqClassToDigests[eqID] = newIDSet[string]()
			}
		}
		// Classes keep the numbers they were saved under; the numbers no saved
		// class holds are free for new classes, lowest first.
		c.freeEqClassIDs = nil
		for id := maxEqClassID; id >= 1; id-- {
			if c.egraphParents[id] == 0 {
				c.freeEqClassIDs = append(c.freeEqClassIDs, id)
			}
		}

		for _, row := range eqClassDigestRows {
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

		var maxResultID sharedResultID
		for i := range resultRows {
			row := &resultRows[i]
			resultID := sharedResultID(row.ID)
			if resultID == 0 {
				return fmt.Errorf("import result: zero ID")
			}
			if resultID > maxResultID {
				maxResultID = resultID
			}
			if row.Indexed {
				indexed[resultID] = struct{}{}
			}

			env := row.env
			if env == nil {
				return fmt.Errorf("import result %d: empty self payload", resultID)
			}
			if row.envErr != nil {
				return fmt.Errorf("import result %d self payload: %w", resultID, row.envErr)
			}
			if env.Kind == "" {
				return fmt.Errorf("import result %d: empty self payload kind", resultID)
			}
			if env.Version != persistedResultEnvelopeVersion {
				return fmt.Errorf("import result %d: unsupported self payload version %d", resultID, env.Version)
			}

			frame := row.frame
			if frame == nil {
				return fmt.Errorf("import result %d: empty call_frame_json", resultID)
			}
			if row.frameErr != nil {
				return fmt.Errorf("import result %d call_frame_json: %w", resultID, row.frameErr)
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
					return fmt.Errorf("import result %d stored parts: %w", resultID, err)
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
					return fmt.Errorf("import result %d null self payload: %w", resultID, err)
				}
				res.self = absent
				res.hasValue = true
				c.tracePersistedPayloadImportedEager(ctx, importRunID, resultID, "", "nil")
			} else {
				eagerDecodeResultIDs = append(eagerDecodeResultIDs, resultID)
			}
			c.putResultLocked(res)
			// What the database holds of the record is the record as it is
			// installed now: anything the restore changes of it from here
			// on moves the count, and the next save compares the record with
			// the saved bytes (keptFromImportedRows).
			row.recordWrites = res.payloadMu.writes.Load()
			c.traceImportResultLoaded(ctx, importRunID, resultID, frame)
			if stamp := uint64(row.ChangeStamp); stamp > highestStamp {
				highestStamp = stamp
			}
		}
		if trusted && writes < highestStamp {
			slog.Warn("dagql persistence: the saved write count is below a saved stamp; no bundle from before the open compares after it", "count", writes, "stamp", highestStamp)
			trusted = false
		}
		if trusted {
			c.writes, c.restoredWrites = writes, writes
		} else {
			c.writes, c.restoredWrites = highestStamp, 0
		}

		for _, row := range resultCallRows {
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
				continue
			}
			calls := res.callsStateLocked()
			if calls.byRequest == nil {
				calls.byRequest = make(map[digest.Digest]*keptCall)
			}
			calls.byRequest[kept.id.recipe] = kept
			c.indexKeptCallLocked(res, kept)
		}

		// The records kept for an entry's calls, and for the calls that returned
		// it, are as they were saved, to be read when a bundle is made of them.
		// A row whose plan or call is gone is left out, with a log: the entry
		// keeps what it has, and the next save writes it so.
		if restored, dropped := c.restoreKeptReadsLocked(resultReadRows, readPlanRows, readPlans); restored+dropped > 0 {
			slog.Debug("dagql persistence: restored read records of the Cloud", "restored", restored, "dropped", dropped)
		}

		// An entry's taught content digests come back in order, with how many
		// its saved frame had taken; the body worker gives it the rest once
		// it starts (queueRestoredTaughtContent).
		for _, row := range resultTaughtRows {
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
		}

		for _, row := range persistedEdgeRows {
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
		}

		type importTermInput struct {
			position       int
			inputEqClassID eqClassID
			provenanceKind egraphInputProvenanceKind
		}
		inputsByTermID := make(map[egraphTermID][]importTermInput, len(termRows))
		for _, row := range termInputRows {
			termID := egraphTermID(row.TermID)
			if termID == 0 {
				return fmt.Errorf("import term_input: zero term_id")
			}
			provenance, ok := parseEgraphInputProvenanceKind(row.ProvenanceKind)
			if !ok {
				return fmt.Errorf("import term_input %d/%d: unsupported provenance %q", row.TermID, row.Position, row.ProvenanceKind)
			}
			inputsByTermID[termID] = append(inputsByTermID[termID], importTermInput{
				position:       int(row.Position),
				inputEqClassID: eqClassID(row.InputEqClassID),
				provenanceKind: provenance,
			})
		}

		var maxTermID egraphTermID
		for _, row := range termRows {
			termID := egraphTermID(row.ID)
			if termID == 0 {
				return fmt.Errorf("import term: zero ID")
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
					return fmt.Errorf("import term %d inputs: missing position %d", termID, idx)
				}
				inputEqIDs = append(inputEqIDs, c.findEqClassLocked(input.inputEqClassID))
				inputProvenance = append(inputProvenance, input.provenanceKind)
			}

			selfDigest := normalizeImportedDigest(row.SelfDigest)
			outputEqID := c.findEqClassLocked(eqClassID(row.OutputEqClassID))
			termDigest := calcEgraphTermDigest(selfDigest, inputEqIDs)
			if row.TermDigest != "" && row.TermDigest != termDigest {
				return fmt.Errorf("import term %d digest mismatch: stored=%s rebuilt=%s", termID, row.TermDigest, termDigest)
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

		for _, row := range resultOutputEqClassRows {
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
		}

		// The classes and the entries are back, which the read index names.
		if restored, dropped := c.restoreReadIndexLocked(readPlans, readPlanSlotRows, readTermRows, readTermInputRows); restored+dropped > 0 {
			slog.Debug("dagql persistence: restored the read index", "records", restored, "left out", dropped)
		}

		for _, row := range resultDepRows {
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
		}

		for _, row := range resultSnapshotRows {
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
		}

		if err := c.validateStoredOwnershipLocked(); err != nil {
			return err
		}
		if err := c.restoreOfferOwnersLocked(ctx); err != nil {
			return err
		}
		var finalErr error
		finalOffers, finalErr = c.restoredFinalOffersLocked()
		if finalErr != nil {
			return finalErr
		}
		for _, res := range c.resultsByID {
			if res.hasValue {
				res.persistedEnvelope = nil
			} else if env := res.persistedEnvelope; env != nil && len(env.PendingOffers) > 0 {
				// The offers are the entry's now, which saves and captures
				// read (attachedOffersLocked): the envelope it keeps holds
				// none, as a merged record's doesn't
				// (installMergedRecordLocked).
				kept := *env
				kept.PendingOffers = nil
				res.persistedEnvelope = &kept
			}
			res.onRelease = joinOnRelease(c.resultSnapshotLeaseCleanup(res), res.onRelease)
		}

		// recomputeRequiredSessionResourcesLocked reads each dep's STORED
		// set, so a result must be recomputed after all of its deps or a
		// parent visited first inherits nothing from them.
		const (
			requiredRecomputePending = iota + 1
			requiredRecomputeDone
		)
		recomputeState := make(map[sharedResultID]int, len(c.resultsByID))
		var recomputeDepsFirst func(res *sharedResult) error
		recomputeDepsFirst = func(res *sharedResult) error {
			switch recomputeState[res.id] {
			case requiredRecomputeDone:
				return nil
			case requiredRecomputePending:
				return fmt.Errorf("recompute imported required session resources: dependency cycle through result %d", res.id)
			}
			recomputeState[res.id] = requiredRecomputePending
			for _, depID := range res.deps {
				dep := c.resultsByID[depID]
				if dep == nil {
					return fmt.Errorf("recompute imported required session resources: missing dep result %d of result %d", depID, res.id)
				}
				if err := recomputeDepsFirst(dep); err != nil {
					return err
				}
			}
			if _, err := c.recomputeRequiredSessionResourcesLocked(res); err != nil {
				return fmt.Errorf("recompute imported required session resources for result %d: %w", res.id, err)
			}
			recomputeState[res.id] = requiredRecomputeDone
			return nil
		}
		for _, res := range c.resultsByID {
			if err := recomputeDepsFirst(res); err != nil {
				return err
			}
		}

		c.restoreDigestPostingsLocked()

		// Only move the result-ID counter forward: numeric result IDs must be
		// engine-lifetime unique, so importing must never re-expose an ID the
		// running engine already allocated.
		c.raiseNextResultID(maxResultID + 1)
		c.nextEgraphTermID = maxTermID + 1
		if c.nextEgraphTermID == 0 {
			c.nextEgraphTermID = 1
		}
		// A class that nothing restored uses has ended, as one made and never
		// used has: the collector frees it. A save names only classes that
		// something it saves uses, so only a record or an entry the restore left
		// out leaves one.
		for _, row := range eqClassRows {
			if id := eqClassID(row.ID); c.egraphParents[id] == id && c.egraphUses[id] == 0 {
				c.endedEqClasses = append(c.endedEqClasses, id)
			}
		}
		// The restore wrote every entry at once, outside the pool's kept
		// measure: it is counted once, from the walk.
		c.poolRecountLocked()

		return nil
	}()
	c.egraphMu.Unlock()
	if importErr != nil {
		return importErr
	}
	// What the database holds, as its rows were read: the next save compares
	// with it, so what the restore's own work changes from here on, such as
	// an offer it settles, is written then.
	kept := keptFromImportedRows(c.persistSeed, resultRows, eqClassRows, eqClassDigestRows, termRows, termInputRows,
		resultOutputEqClassRows, persistedEdgeRows, resultCallRows, resultReadRows, resultTaughtRows, resultDepRows, resultSnapshotRows,
		readPlanRows, readPlanSlotRows, readTermRows, readTermInputRows, readPlans)
	if err := c.indexRestoredEntries(indexed); err != nil {
		return err
	}
	if c.blobBacked {
		if err := c.holdRestoredFramesCompressed(); err != nil {
			return err
		}
	}

	for _, resultID := range eagerDecodeResultIDs {
		res := c.resultsByID[resultID]
		state := res.loadPayloadState()
		if res == nil || state.hasValue || state.persistedEnvelope == nil {
			continue
		}
		call := res.loadResultCall()
		if call == nil {
			continue
		}
		decodeCtx := ContextWithCall(ctx, call)
		decodeCtx = context.WithValue(decodeCtx, copiedDecodeRolesKey{}, &copiedDecodeRoles{ResultID: uint64(res.id), Links: cloneSnapshotRefLinks(state.snapshotOwnerLinks), Imported: state.imported, ArmRecipe: c.decodeArmsRecipe(ctx, res, state.imported), Host: c.partHostFor(res)})
		if decoded, err := DefaultPersistedSelfCodec.DecodeResult(decodeCtx, nil, uint64(resultID), call, *state.persistedEnvelope); err == nil && decoded != nil {
			res.payloadMu.Lock()
			if res.hasValue || res.persistedEnvelope == nil || res.payloadRevision != state.payloadRevision {
				res.payloadMu.Unlock()
				if release := decoded.cacheSharedResult().onRelease; release != nil {
					if err := release(context.WithoutCancel(ctx)); err != nil {
						return err
					}
				}
				continue
			}
			if !res.hasValue && res.persistedEnvelope != nil && res.payloadRevision == state.payloadRevision {
				markRestoredPartDelegation(res, *state.persistedEnvelope, call, state.snapshotOwnerLinks)
				c.bindPartHost(res, decoded)
				if withSelf, ok := UnwrapAs[HasResultReference](decoded); ok {
					withSelf.InitializeResultReference(decodedResultReference(res, decoded))
				}
				res.self = decoded.Unwrap()
				res.hasValue = true
				if objDecoded, ok := decoded.(AnyObjectResult); ok {
					res.setObjClassLocked(objDecoded.ObjectType())
				}
				// The install must not touch the session-resource fields:
				// the decoded shell only knows the row's own handle (the
				// same envelope value the import row was built from), and
				// requiredSessionResources belongs to import/publication
				// and is read under egraphMu, not payloadMu.
				res.persistedEnvelope = nil
				res.payloadRevision++
				res.onRelease = joinOnRelease(res.onRelease, decoded.cacheSharedResult().onRelease)
			}
			installedRevision := res.payloadRevision
			res.payloadMu.Unlock()
			c.updateDecodedPayloadBytes(ctx, res, decoded.Unwrap(), installedRevision)
			if err := c.syncResultSnapshotLeases(ctx, res); err != nil {
				return err
			}
			c.tracePersistedPayloadImportedEager(ctx, importRunID, resultID, "", "materialized")
		}
	}

	for _, resultID := range eagerDecodeResultIDs {
		res := c.resultsByID[resultID]
		state := res.loadPayloadState()
		if res == nil || state.persistedEnvelope == nil || state.hasValue {
			continue
		}
		c.tracePersistedPayloadImportedLazy(ctx, importRunID, resultID, "", state.persistedEnvelope.Kind, state.persistedEnvelope.TypeName)
	}

	if c.snapshotManager != nil {
		rows := bkcache.PersistentMetadataRows{
			ContentHashes:   make([]bkcache.SnapshotContentHashRow, 0, len(snapshotContentHashRows)),
			SnapshotContent: make([]bkcache.SnapshotContentRow, 0, len(snapshotContentRows)),
			ImportedByBlob:  make([]bkcache.ImportedLayerBlobRow, 0, len(importedLayerBlobRows)),
			ImportedByDiff:  make([]bkcache.ImportedLayerDiffRow, 0, len(importedLayerDiffRows)),
		}
		for _, row := range snapshotContentHashRows {
			rows.ContentHashes = append(rows.ContentHashes, bkcache.SnapshotContentHashRow{
				SnapshotID: row.SnapshotID,
				Data:       row.Data,
			})
		}
		for _, row := range snapshotContentRows {
			rows.SnapshotContent = append(rows.SnapshotContent, bkcache.SnapshotContentRow{
				SnapshotID: row.SnapshotID,
				Digest:     normalizeImportedDigest(row.Digest),
			})
		}
		for _, row := range importedLayerBlobRows {
			rows.ImportedByBlob = append(rows.ImportedByBlob, bkcache.ImportedLayerBlobRow{
				ParentSnapshotID: row.ParentSnapshotID,
				BlobDigest:       normalizeImportedDigest(row.BlobDigest),
				SnapshotID:       row.SnapshotID,
			})
		}
		for _, row := range importedLayerDiffRows {
			rows.ImportedByDiff = append(rows.ImportedByDiff, bkcache.ImportedLayerDiffRow{
				ParentSnapshotID: row.ParentSnapshotID,
				DiffID:           normalizeImportedDigest(row.DiffID),
				SnapshotID:       row.SnapshotID,
			})
		}
		if err := c.snapshotManager.LoadPersistentMetadata(rows); err != nil {
			return fmt.Errorf("hydrate snapshot metadata: %w", err)
		}

		desiredLeaseIDs, err := c.desiredImportedOwnerLeaseIDs(ctx)
		if err != nil {
			return err
		}
		readHold := c.readGraphAs(workUpkeep)
		results := make([]*sharedResult, 0, len(c.resultsByID))
		for _, res := range c.resultsByID {
			if res != nil {
				results = append(results, res)
			}
		}
		readHold.Unlock()
		type ownerLeaseAttach struct {
			resultID sharedResultID
			key      snapshotOwnerKey
			refKey   string
		}
		var attaches []ownerLeaseAttach
		for _, res := range results {
			links, err := desiredSnapshotLinksForResult(ctx, res, false)
			if err != nil {
				return err
			}
			seen := make(map[snapshotOwnerKey]struct{}, len(links))
			for _, link := range links {
				key, err := snapshotLinkKey(link)
				if err != nil {
					return err
				}
				if _, alreadySeen := seen[key]; alreadySeen {
					continue
				}
				seen[key] = struct{}{}
				attaches = append(attaches, ownerLeaseAttach{resultID: res.id, key: key, refKey: link.RefKey})
			}
		}
		// Each owner lease is its own, so leases attach on all cores.
		if err := forEachIndexParallel(len(attaches), func(i int) error {
			attach := attaches[i]
			if err := c.snapshotManager.AttachLease(
				ctx,
				resultSnapshotLeaseIDForKey(attach.resultID, attach.key),
				attach.refKey,
			); err != nil {
				return fmt.Errorf("attach imported result %d owner lease %q: %w", attach.resultID, attach.key.Role, err)
			}
			return nil
		}); err != nil {
			return err
		}
		if err := c.snapshotManager.DeleteStaleDaggerOwnerLeases(ctx, desiredLeaseIDs); err != nil {
			return fmt.Errorf("%w: %w", errOwnerLeaseReconciliation, err)
		}
	}

	if err := c.settleRestoredOffers(ctx, finalOffers); err != nil {
		return err
	}
	c.persistKept = kept
	return nil
}

// listMirrorRows lists one table of the persistence store into dst.
func listMirrorRows[T any](lists *errgroup.Group, ctx context.Context, table string, dst *[]T, list func(context.Context) ([]T, error)) {
	lists.Go(func() error {
		rows, err := list(ctx)
		if err != nil {
			return fmt.Errorf("list mirror %s: %w", table, err)
		}
		*dst = rows
		return nil
	})
}

// importResultBatchRows is how many results rows are read before they are
// decoded together. Rows wait for their batch with their raw bytes, a few
// kilobytes each, so a batch is small enough that the batches read but not
// yet decoded, about two per core, stay far below what the restored cache
// holds, and big enough that handing one to a decoder costs nothing next to
// decoding it.
const importResultBatchRows = 64

// importedResultRow is a results row as the import keeps it: its columns,
// with its self payload and call frame decoded and their raw bytes dropped
// (SelfPayload and CallFrameJSON are empty), and the sizes those had. A nil
// env or frame means the row stored none.
type importedResultRow struct {
	persistdb.MirrorResult
	payloadBytes   int
	callFrameBytes int
	env            *PersistedResultEnvelope
	envErr         error
	frame          *ResultCall
	frameErr       error
	// body is, on a blob-backed cache, the row's stored record as it was
	// held, whose envelope env is without its value, and parts the record's
	// parts (decodeStoredRow).
	body  *storedBody
	parts *partFacts
	// storedParts are, on a blob-backed cache, the stored parts the row's
	// envelope saved, which decoding takes out of it, held as the cache
	// holds them (storedLayers.part); hasStoredParts says whether it saved
	// any. strippedBytes is the length of the envelope's JSON without them,
	// for a row that saved no stored record (body). partsErr is the first of
	// them that can't be held.
	storedParts    storedPartList
	hasStoredParts bool
	strippedBytes  int
	partsErr       error
	// recordBytes fingerprints the record row as the database holds it
	// (recordBytesPrint), and recordInputs the fields of the entry its
	// envelope there carries (recordInputsPrint), for what the cache keeps
	// of the database (persistKept). recordWrites is the installed entry's
	// count of writes to its record as the import installed it.
	recordBytes  uint64
	recordInputs uint64
	recordWrites uint32
}

// decode decodes the row's call frame and self payload, fingerprints them
// with seed, and drops their raw bytes. Decoding reads only the row, and on
// a blob-backed cache, whose stored layers are layers, that table. A
// blob-backed cache's stored record is taken back as it was held, its value
// not decoded, and its stored parts are held as the cache holds them, ready
// for the import to put on the entry.
func (row *importedResultRow) decode(layers *storedLayers, seed maphash.Seed) {
	row.payloadBytes = len(row.SelfPayload)
	row.callFrameBytes = len(row.CallFrameJSON)
	row.recordBytes = recordBytesPrint(seed, row.CallFrameJSON, row.SelfPayload)
	if row.CallFrameJSON != "" {
		row.frame = &ResultCall{}
		row.frameErr = json.Unmarshal([]byte(row.CallFrameJSON), row.frame)
		if row.frameErr == nil && layers == nil {
			// An engine's cache counts the frames it holds, and counts this
			// one here, outside the lock that registers it.
			row.frame.sealBytes()
		}
	}
	switch {
	case len(row.SelfPayload) == 0:
	case layers != nil && isStoredRow(row.SelfPayload):
		row.env, row.body, row.parts, row.envErr = decodeStoredRow(row.SelfPayload, row.frame)
	default:
		row.env = new(PersistedResultEnvelope)
		row.envErr = json.Unmarshal(row.SelfPayload, row.env)
	}
	if row.env != nil && row.envErr == nil {
		// The fields as the saved envelope carries them, before the import
		// moves any onto the entry. Offers that can't be fingerprinted keep
		// 0, so the save compares the record.
		row.recordInputs, _ = recordInputsPrint(seed, row.env.PersistDeclined, row.env.Run, runRanBy(row.env.RunRan), row.env.PendingOffers)
		if layers != nil {
			row.holdStoredParts(layers)
		}
	}
	row.SelfPayload = nil
	row.CallFrameJSON = ""
}

// holdStoredParts takes the stored parts out of the row's decoded envelope
// and holds them in layers, the cache's table, as the cache holds them,
// with the length of the envelope's JSON as the entry keeps it, without
// them, for a row with no stored record (restoreStoredPartsLocked).
func (row *importedResultRow) holdStoredParts(layers *storedLayers) {
	if len(row.env.StoredParts) == 0 {
		return
	}
	parts := row.env.StoredParts
	row.env.StoredParts = nil
	row.hasStoredParts = true
	for _, part := range parts {
		key, err := partAddressKey(part.Address)
		if err != nil {
			row.partsErr = err
			return
		}
		row.storedParts = row.storedParts.with(key, layers.part(part))
	}
	if row.body == nil {
		// Without what the import moves onto the entry too, as the
		// envelope it keeps has none of it.
		kept := *row.env
		kept.PersistDeclined, kept.Run, kept.RunRan = false, nil, 0
		stripped, err := json.Marshal(&kept)
		if err != nil {
			row.partsErr = err
			return
		}
		row.strippedBytes = len(stripped)
	}
}

// listImportedResultRows lists the results table into dst, in the table's
// order, decoding rows on all cores as they are read, a batch at a time
// (importResultBatchRows). A row keeps its raw bytes only until its batch is
// decoded, so a restore never holds the whole table's bytes beside their
// decoded form. The import loop checks the rows in order, so the error it
// reports is the one of the first invalid row.
func listImportedResultRows(lists *errgroup.Group, ctx context.Context, dst *[]importedResultRow, layers *storedLayers, seed maphash.Seed, each func(context.Context, func(persistdb.MirrorResult) error) error) {
	lists.Go(func() error {
		pending := make(chan []importedResultRow, runtime.GOMAXPROCS(0))
		var decoders sync.WaitGroup
		for range runtime.GOMAXPROCS(0) {
			decoders.Go(func() {
				for batch := range pending {
					for i := range batch {
						batch[i].decode(layers, seed)
					}
				}
			})
		}
		var batches [][]importedResultRow
		batch := make([]importedResultRow, 0, importResultBatchRows)
		err := each(ctx, func(row persistdb.MirrorResult) error {
			batch = append(batch, importedResultRow{MirrorResult: row})
			if len(batch) == importResultBatchRows {
				batches = append(batches, batch)
				pending <- batch
				batch = make([]importedResultRow, 0, importResultBatchRows)
			}
			return nil
		})
		if len(batch) > 0 {
			batches = append(batches, batch)
			pending <- batch
		}
		close(pending)
		decoders.Wait()
		if err != nil {
			return fmt.Errorf("list mirror results: %w", err)
		}
		*dst = slices.Concat(batches...)
		return nil
	})
}

func normalizeImportedDigest(raw string) digest.Digest {
	if raw == "" {
		return ""
	}
	return digest.Digest(raw)
}

func resolverServer(resolver TypeResolver) *Server {
	if resolver == nil {
		return nil
	}
	dag, ok := resolver.(*Server)
	if !ok {
		return nil
	}
	return dag
}

// persistedEnvelopeTypeName is one GraphQL type an envelope needs installed
// before it can decode: an object class or a scalar/enum definition.
type persistedEnvelopeTypeName struct {
	name   string
	object bool
}

// persistedEnvelopeTypeNames collects every object, scalar and enum type name
// an envelope decodes through, including inline list items. Items naming
// another row decode through that row's own envelope.
func persistedEnvelopeTypeNames(env PersistedResultEnvelope, names []persistedEnvelopeTypeName) []persistedEnvelopeTypeName {
	switch env.Kind {
	case persistedResultKindObject:
		if env.TypeName != "" {
			names = append(names, persistedEnvelopeTypeName{name: env.TypeName, object: true})
		}
	case persistedResultKindScalar:
		if env.TypeName != "" && !persistedBuiltinScalarName(env.TypeName) {
			names = append(names, persistedEnvelopeTypeName{name: env.TypeName})
		}
	case persistedResultKindList:
		for _, item := range env.Items {
			names = persistedEnvelopeTypeNames(item, names)
		}
	}
	return names
}

// retainDecodedDependencyResults records the explicit dependency edges from a
// row to the attached results its decoded payload captured from the decoding
// server (see HasDecodedDependencyResults), before that payload is installed
// on the row. The decoding session still holds those results here, so the
// edges land before that session can release them. A persisted list decodes
// its items inline under the list row, so their captured results are owned by
// the list row. Only edges are added: no attachment hook is rerun, so this
// cannot re-enter a decode.
// updateDecodedPayloadBytes replaces an imported row's envelope size with
// its decoded value's, unless the row's payload changed after revision.
// Callers hold no cache locks: sizing may take the value's own lock. A load
// that read the graph before decoding (graphReads) records the sizes it
// decodes together once it ends (recordDecodedSizes); otherwise the size is
// recorded here, holding the graph lock only for reading
// (setResultPayloadBytesLocked).
func (c *Cache) updateDecodedPayloadBytes(ctx context.Context, res *sharedResult, decoded Typed, revision uint64) {
	n := cachePayloadBytes(decoded)
	if graphReadsOf(ctx).addSize(res, n, revision) {
		return
	}
	read := c.readLockGraphGathered(ctx, workLookup)
	defer read.Unlock()
	res.payloadMu.RLock()
	current := res.payloadRevision == revision
	res.payloadMu.RUnlock()
	if current {
		c.setResultPayloadBytesLocked(res, n)
	}
}

func (c *Cache) retainDecodedDependencyResults(ctx context.Context, res *sharedResult, decoded AnyResult) error {
	var deps []AnyResult
	collectDecodedDependencyResults(decoded, &deps)
	if len(deps) == 0 {
		return nil
	}
	for _, dep := range deps {
		depShared := dep.cacheSharedResult()
		if depShared == nil || depShared.id == 0 {
			return fmt.Errorf("decoded payload of result %d declares a detached %T dependency", res.id, dep)
		}
	}
	// The load read res's dependencies before these: its lease sync reads
	// them again.
	graphReadsOf(ctx).changedDeps(res)
	return c.addExplicitDependencies(ctx, Result[Typed]{shared: res}, deps, "decoded_dependency_result")
}

func collectDecodedDependencyResults(decoded AnyResult, deps *[]AnyResult) {
	if decoded == nil {
		return
	}
	// A present optional is looked through to its value, at every depth of
	// lists: a list that was decoded as an optional hides what its items hold
	// behind the wrapper.
	decoded, present := decoded.DerefValue()
	if !present || decoded == nil {
		return
	}
	if list, ok := UnwrapAs[DynamicResultArrayOutput](decoded); ok {
		for _, item := range list.Values {
			collectDecodedDependencyResults(item, deps)
		}
		return
	}
	if withDeps, ok := UnwrapAs[HasDecodedDependencyResults](decoded); ok {
		for _, dep := range withDeps.DecodedDependencyResults() {
			if dep != nil {
				*deps = append(*deps, dep)
			}
		}
	}
}

// decodeArmsRecipe reports whether a row's value decodes with its recipe armed
// (copiedDecodeRoles.ArmRecipe): its record came from another engine, and the
// row holds no download address for any of its parts. Such a value then
// evaluates as a value restored from local persistence does. An address that
// arrives later moves the row to part acquisition at its next demand
// (usesPartAcquisition), for the parts it hasn't computed.
func (c *Cache) decodeArmsRecipe(ctx context.Context, res *sharedResult, imported bool) bool {
	if !imported {
		return false
	}
	if row := graphReadsOf(ctx).row(res.id); row != nil && row.res == res {
		return !row.offered
	}
	read := c.readLockGraphGathered(ctx, workLookup)
	defer read.Unlock()
	return !res.hasPartOffersLocked()
}

//nolint:gocyclo // intrinsically long state machine; refactoring would hurt clarity
func (c *Cache) ensurePersistedHitValueLoaded(ctx context.Context, resolver TypeResolver, hit AnyResult) (AnyResult, error) {
	if resolver == nil {
		return nil, fmt.Errorf("ensure persisted hit value loaded: type resolver is nil")
	}
	if hit == nil {
		return nil, nil
	}
	res := hit.cacheSharedResult()
	if res == nil {
		return hit, nil
	}
	// The first load to lead a decode reads the graph its decode reaches
	// before it decodes, and records the sizes its decodes sized as it
	// returns (graphReads).
	var reads *graphReads
	defer func() {
		if reads != nil {
			c.recordDecodedSizes(ctx, reads)
		}
	}()
	// A record merged unprepared is prepared before its payload is decoded.
	if err := c.prepareMergedPayload(ctx, res, workLookup); err != nil {
		return nil, err
	}
	if a := res.attachment.Load(); a != nil {
		if err := awaitHitLoad(ctx, a.waitCh, hitLoadAttach); err != nil {
			return nil, err
		}
		if a.err != nil {
			return nil, fmt.Errorf("wait for dependency attachment: %w", a.err)
		}
	}

	for {
		state := res.loadPayloadState()
		if state.isObject && state.hasValue && state.self == nil {
			return nil, fmt.Errorf("ensure persisted hit value loaded: invalid object payload state for result %d (hasValue=true, self=nil)", res.id)
		}
		if state.hasValue || state.persistedEnvelope == nil {
			leaseSyncPending := false
			if d := res.decode.Load(); d != nil {
				wcprof.Lock(ctx, &d.mu, resultDecodeLockIdent)
				leaseSyncPending = d.leaseSyncPending
				d.mu.Unlock()
			}
			if !leaseSyncPending {
				if !state.isObject {
					c.registerLazyEvaluation(res, hit)
					return hit, nil
				}
				objRes, err := wrapSharedResultWithResolver(ctx, res, hit.HitCache(), resolver)
				if err != nil {
					return nil, fmt.Errorf("reconstruct object result from cache hit payload: %w", err)
				}
				c.registerLazyEvaluation(res, objRes)
				return objRes, nil
			}
			// The payload is installed but its owner-lease sync has not
			// succeeded yet (a previous leader failed or was canceled
			// between the install and finishPersistDecode). Join or lead a
			// sync-only attempt below before serving the value.
		}

		if c.testPersistDecodePreLock != nil {
			c.testPersistDecodePreLock(uint64(res.id))
		}
		d := res.decodeState()
		wcprof.Lock(ctx, &d.mu, resultDecodeLockIdent)
		if d.waitCh != nil {
			waitCh := d.waitCh
			d.mu.Unlock()
			if c.testPersistDecodeJoined != nil {
				c.testPersistDecodeJoined(uint64(res.id))
			}

			if err := awaitHitLoad(ctx, waitCh, hitLoadDecode); err != nil {
				return nil, err
			}

			wcprof.Lock(ctx, &d.mu, resultDecodeLockIdent)
			decodeErr := d.err
			decodeRetry := d.retry
			d.mu.Unlock()
			if decodeErr != nil {
				if decodeRetry {
					// The attempt failed only because its leader's own
					// context was canceled or its session was removed; the
					// entry itself is healthy.
					// Mirror waitForLazyEvaluation: a canceled joiner
					// returns its own cause, a healthy one retries.
					if ownCause := context.Cause(ctx); ownCause != nil {
						return nil, ownCause
					}
					continue
				}
				return nil, decodeErr
			}
			continue
		}

		// Decide leadership on state read under the mutex: a caller that
		// paused between the loop-top read and this lock acquisition may
		// find another leader already installed the payload and finished
		// its lease sync. There is nothing left to lead then; loop back to
		// the fast path instead of publishing a redundant attempt whose
		// sync could fail or be canceled and re-latch an error.
		state = res.loadPayloadState()
		needDecode := !state.hasValue && state.persistedEnvelope != nil
		if !needDecode && !d.leaseSyncPending {
			d.mu.Unlock()
			continue
		}

		d.waitCh = make(chan struct{})
		d.err = nil
		d.retry = false
		d.mu.Unlock()
		if c.testPersistDecodeLeadPublished != nil {
			c.testPersistDecodeLeadPublished(uint64(res.id))
		}

		// finishPersistDecode latches the outcome, the retry
		// classification, and the pending-sync flag, and clears the
		// channel, all under the decode state's mu; the cleared channel is then
		// closed after unlocking. installed reports whether the decoded
		// payload is in place: a failure after the install means only the
		// lease sync is outstanding, and leaseSyncPending makes the
		// next demand retry just that instead of serving the value with
		// the owner-lease set unsynchronized.
		finishPersistDecode := func(err error, installed bool) {
			wcprof.Lock(ctx, &d.mu, resultDecodeLockIdent)
			d.err = err
			// A failure after the leader's session was removed is that
			// removal's, whatever the error, as for shared calls: the
			// decode can need the leader's client.
			d.retry = lazyEvalErrorCausedByContext(ctx, err) ||
				(err != nil && clientScopeSessionClosed(ctx))
			d.leaseSyncPending = installed && err != nil
			waitCh := d.waitCh
			d.waitCh = nil
			d.mu.Unlock()
			close(waitCh)
			logProducerRemovedOutcome(ctx, "persisted decode", fmt.Sprint(res.id), err)
		}

		// The decode reads the graph it reaches once, unless a load above
		// it has: its decodes read that copy.
		if needDecode && reads == nil && graphReadsOf(ctx) == nil {
			reads = c.readGraphForDecode(ctx, res)
			ctx = withGraphReads(ctx, reads)
		}

		// A leader with an installed payload (leaseSyncPending was
		// set) runs a sync-only attempt: it skips the decode below and
		// just reconciles the leases.
		if needDecode {
			call := res.loadResultCall()
			if call == nil {
				err := fmt.Errorf("decode persisted hit payload: missing authoritative call for object result %d", res.id)
				finishPersistDecode(err, false)
				return nil, err
			}
			decodeResolver := resolver
			seenTypeNames := map[persistedEnvelopeTypeName]struct{}{}
			for _, typeName := range persistedEnvelopeTypeNames(*state.persistedEnvelope, nil) {
				if _, seen := seenTypeNames[typeName]; seen {
					continue
				}
				seenTypeNames[typeName] = struct{}{}
				var err error
				decodeResolver, err = resolverForSharedResultType(ctx, decodeResolver, res, typeName)
				if err != nil {
					err = fmt.Errorf("decode persisted hit payload: %w", err)
					finishPersistDecode(err, false)
					return nil, err
				}
			}
			dag := resolverServer(decodeResolver)
			if dag == nil {
				err := fmt.Errorf("decode persisted hit payload: type resolver %T does not provide dagql server", decodeResolver)
				finishPersistDecode(err, false)
				return nil, err
			}
			decodeCtx := ContextWithCall(ctx, call)
			roles := state.snapshotOwnerLinks
			if state.snapshotLinkIntent != nil {
				roles = state.snapshotLinkIntent.Links
			}
			decodeCtx = context.WithValue(decodeCtx, copiedDecodeRolesKey{}, &copiedDecodeRoles{ResultID: uint64(res.id), Links: cloneSnapshotRefLinks(roles), Imported: state.imported, ArmRecipe: c.decodeArmsRecipe(ctx, res, state.imported), Host: c.partHostFor(res)})
			decoded, err := DefaultPersistedSelfCodec.DecodeResult(decodeCtx, dag, uint64(res.id), call, *state.persistedEnvelope)
			if err != nil {
				c.tracePersistedPayloadDecodeFailed(ctx, res, state.persistedEnvelope, err)
				err = fmt.Errorf("decode persisted hit payload: %w", err)
				finishPersistDecode(err, false)
				return nil, err
			}
			if decoded == nil || decoded.Unwrap() == nil {
				err := fmt.Errorf("decode persisted hit payload: decoded nil payload for object result %d", res.id)
				finishPersistDecode(err, false)
				return nil, err
			}

			// Ownership lands before the payload is published: once hasValue
			// is set, the fast path above serves the value to any caller, and
			// a failure here must fail the decode attempt as a whole (a later
			// demand re-decodes) rather than leave an installed payload whose
			// captured results only the decoding session holds.
			if err := c.retainDecodedDependencyResults(ctx, res, decoded); err != nil {
				err = fmt.Errorf("decode persisted hit payload: retain decoded dependencies: %w", err)
				finishPersistDecode(err, false)
				return nil, err
			}

			wcprof.WriteLock(ctx, &res.payloadMu, resultPayloadLockIdent)
			if res.hasValue || res.persistedEnvelope == nil || res.payloadRevision != state.payloadRevision {
				res.payloadMu.Unlock()
				if release := decoded.cacheSharedResult().onRelease; release != nil {
					if err := release(context.WithoutCancel(ctx)); err != nil {
						finishPersistDecode(err, false)
						return nil, err
					}
				}
				finishPersistDecode(nil, false)
				continue
			}
			if !res.hasValue && res.persistedEnvelope != nil && res.payloadRevision == state.payloadRevision {
				markRestoredPartDelegation(res, *state.persistedEnvelope, call, roles)
				c.bindPartHost(res, decoded)
				if withSelf, ok := UnwrapAs[HasResultReference](decoded); ok {
					withSelf.InitializeResultReference(decodedResultReference(res, decoded))
				}
				res.self = decoded.Unwrap()
				res.hasValue = true
				if objDecoded, ok := decoded.(AnyObjectResult); ok {
					res.setObjClassLocked(objDecoded.ObjectType())
				}
				// The install must not touch the session-resource fields:
				// the decoded shell only knows the row's own handle, so
				// copying its requiredSessionResources dropped a non-leaf's
				// dependency-derived requirements, and the write raced the
				// lookup filter, which reads the field under egraphMu.
				res.persistedEnvelope = nil
				res.payloadRevision++
				res.onRelease = joinOnRelease(res.onRelease, decoded.cacheSharedResult().onRelease)
				c.tracePersistedPayloadDecoded(ctx, res, state.persistedEnvelope)
				if load := hitLoadOf(ctx); load != nil {
					load.decoded.Add(1)
				}
			}
			installedRevision := res.payloadRevision
			res.payloadMu.Unlock()
			c.updateDecodedPayloadBytes(ctx, res, decoded.Unwrap(), installedRevision)

			resolver = decodeResolver
		}
		// The payload is installed. The sync must succeed before the value
		// is served without the pending flag; on failure the flag makes the
		// next demand retry just the sync (syncResultSnapshotLeases stores
		// the reconciled link set only on full success, so a retry re-diffs
		// from the previous stored state).
		if err := c.syncResultSnapshotLeases(ctx, res); err != nil {
			err = fmt.Errorf("sync persisted hit owner leases: %w", err)
			finishPersistDecode(err, true)
			return nil, err
		}
		finishPersistDecode(nil, true)
	}
}
