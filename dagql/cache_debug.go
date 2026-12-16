package dagql

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/slog"
	"github.com/opencontainers/go-digest"
)

const (
	debugEGraphTrace       = false
	egraphTraceFormatV1    = 1
	egraphTraceMessageName = "dagql_egraph_trace"
)

type EGraphDebugSnapshot struct {
	OfferOwners        []CacheDebugOfferOwner     `json:"offer_owners,omitempty"`
	TraceFormatVersion int                        `json:"trace_format_version"`
	BootID             string                     `json:"boot_id"`
	CapturedAtSeq      uint64                     `json:"captured_at_seq"`
	CapturedAtTime     string                     `json:"captured_at_time"`
	Results            []EGraphDebugResult        `json:"results"`
	Terms              []EGraphDebugTerm          `json:"terms"`
	ResultTerms        []EGraphDebugResultTerm    `json:"result_terms"`
	Digests            []EGraphDebugDigestMapping `json:"digests"`
	EqClasses          []EGraphDebugEqClass       `json:"eq_classes"`
}

// CacheDebugSnapshot is the streamed /debug/dagql/cache snapshot.
//
// EngineInstance names the engine instance that owns the cache, when the
// cache was given one: the service.instance.id of its telemetry.
type CacheDebugSnapshot struct {
	OfferOwners             []CacheDebugOfferOwner        `json:"offer_owners,omitempty"`
	TraceFormatVersion      int                           `json:"trace_format_version"`
	BootID                  string                        `json:"boot_id"`
	EngineInstance          string                        `json:"engine_instance,omitempty"`
	CapturedAtSeq           uint64                        `json:"captured_at_seq"`
	CapturedAtTime          string                        `json:"captured_at_time"`
	SessionResults          []CacheDebugSessionResults    `json:"session_results,omitempty"`
	Results                 []CacheDebugResult            `json:"results"`
	ResultDigestIndexes     []CacheDebugResultDigestIndex `json:"result_digest_indexes"`
	Terms                   []EGraphDebugTerm             `json:"terms"`
	ResultTerms             []EGraphDebugResultTerm       `json:"result_terms"`
	Digests                 []EGraphDebugDigestMapping    `json:"digests"`
	EqClasses               []EGraphDebugEqClass          `json:"eq_classes"`
	OngoingCalls            []CacheDebugOngoingCall       `json:"ongoing_calls,omitempty"`
	OngoingArbitraryCalls   []CacheDebugArbitraryCall     `json:"ongoing_arbitrary_calls,omitempty"`
	CompletedArbitraryCalls []CacheDebugArbitraryCall     `json:"completed_arbitrary_calls,omitempty"`
}

// EGraphDebugResult describes one result. PersistedEdgeExpiresAtUnix is the
// retention edge's own expiry (0: none), distinct from the result's expiry.
type EGraphDebugResult struct {
	SharedResultID             uint64                     `json:"shared_result_id"`
	OutputEqClassIDs           []uint64                   `json:"output_eq_class_ids,omitempty"`
	RecordType                 string                     `json:"record_type,omitempty"`
	Description                string                     `json:"description,omitempty"`
	TypeName                   string                     `json:"type_name,omitempty"`
	IncomingOwnershipCount     int64                      `json:"incoming_ownership_count"`
	HasValue                   bool                       `json:"has_value"`
	PayloadState               string                     `json:"payload_state"`
	HasPersistedEdge           bool                       `json:"has_persisted_edge"`
	PersistedEdgeUnpruneable   bool                       `json:"persisted_edge_unpruneable"`
	PersistedEdgeExpiresAtUnix int64                      `json:"persisted_edge_expires_at_unix,omitempty"`
	Replacements               uint64                     `json:"replacements,omitempty"`
	Indexed                    bool                       `json:"indexed,omitempty"`
	ExplicitDeps               []uint64                   `json:"explicit_dep_ids,omitempty"`
	HeldDependencyResults      int                        `json:"held_dependency_results_count"`
	SnapshotLinks              []PersistedSnapshotRefLink `json:"snapshot_links,omitempty"`
	// FromImage reports that the engine image ships the entry: its merge at
	// start gave it an image holding (FromImage), so every engine of the
	// image has it, and the engine never exports it.
	FromImage bool `json:"from_image,omitempty"`
}

type CacheDebugResult struct {
	EGraphDebugResult
	ValueState                            any              `json:"value_state,omitempty"`
	ResultCall                            *ResultCall      `json:"result_call,omitempty"`
	ResultCallTooLarge                    bool             `json:"result_call_too_large,omitempty"`
	ResultCallRecipeDigest                string           `json:"result_call_recipe_digest,omitempty"`
	ResultCallRecipeDigestError           string           `json:"result_call_recipe_digest_error,omitempty"`
	ResultCallContentPreferredDigest      string           `json:"result_call_content_preferred_digest,omitempty"`
	ResultCallContentPreferredDigestError string           `json:"result_call_content_preferred_digest_error,omitempty"`
	ResultCallInputDigests                []string         `json:"result_call_input_digests,omitempty"`
	ResultCallInputDigestsError           string           `json:"result_call_input_digests_error,omitempty"`
	AssociatedTermIDs                     []uint64         `json:"associated_term_ids,omitempty"`
	IndexedDigests                        []string         `json:"indexed_digests,omitempty"`
	ExpiresAtUnix                         int64            `json:"expires_at_unix,omitempty"`
	CreatedAtUnixNano                     int64            `json:"created_at_unix_nano,omitempty"`
	LastUsedAtUnixNano                    int64            `json:"last_used_at_unix_nano,omitempty"`
	CacheUsageSizeByIdentity              map[string]int64 `json:"cache_usage_size_by_identity,omitempty"`
	PersistedEnvelopeKind                 string           `json:"persisted_envelope_kind,omitempty"`
	PersistedEnvelopeTypeName             string           `json:"persisted_envelope_type_name,omitempty"`
	// CompleteParts are the address keys of the entry's complete parts, as
	// dagger.io/cache.parts names them: those its current record reports
	// locally complete. When the snapshot could not read the current record,
	// because an evaluation was in flight or the value changed while the
	// snapshot prepared, they are only the parts the entry's gate has settled,
	// a subset, and CompletePartsPartial says so.
	CompleteParts        []string `json:"complete_parts,omitempty"`
	CompletePartsPartial bool     `json:"complete_parts_partial,omitempty"`
	// OfferedParts are the address keys of the parts the Cloud offers the
	// entry, and CloudHolding what the entry knows of its Cloud counterpart.
	OfferedParts []string                `json:"offered_parts,omitempty"`
	CloudHolding *CacheDebugCloudHolding `json:"cloud_holding,omitempty"`
}

// CacheDebugCloudHolding is an engine entry's Cloud holding: the Cloud entry
// the latest message named, whether it stores a record, and the record's
// expiry.
type CacheDebugCloudHolding struct {
	Number        uint64 `json:"number"`
	Stored        bool   `json:"stored"`
	ExpiresAtUnix int64  `json:"expires_at_unix,omitempty"`
}

type CacheDebugResultDigestIndex struct {
	Digest          string   `json:"digest"`
	SharedResultIDs []uint64 `json:"shared_result_ids"`
}

type EGraphDebugTerm struct {
	TermID     uint64   `json:"term_id"`
	SelfDigest string   `json:"self_digest"`
	InputEqIDs []uint64 `json:"input_eq_ids"`
	TermDigest string   `json:"term_digest"`
	OutputEqID uint64   `json:"output_eq_id"`
}

type EGraphDebugInputProvenance struct {
	Kind string `json:"kind"`
}

type EGraphDebugResultTerm struct {
	SharedResultID  uint64                       `json:"shared_result_id"`
	TermID          uint64                       `json:"term_id"`
	InputProvenance []EGraphDebugInputProvenance `json:"input_provenance,omitempty"`
}

type EGraphDebugDigestMapping struct {
	Digest    string `json:"digest"`
	EqClassID uint64 `json:"eq_class_id"`
}

type EGraphDebugEqClass struct {
	EqClassID uint64   `json:"eq_class_id"`
	Digests   []string `json:"digests"`
}

type CacheDebugOngoingCall struct {
	CallKey        string `json:"call_key"`
	ConcurrencyKey string `json:"concurrency_key,omitempty"`
	Waiters        int    `json:"waiters"`
	IsPersistable  bool   `json:"is_persistable"`
	TTLSeconds     int64  `json:"ttl_seconds,omitempty"`
	Completed      bool   `json:"completed"`
	Error          string `json:"error,omitempty"`
}

type CacheDebugArbitraryCall struct {
	CallKey           string `json:"call_key"`
	Waiters           int    `json:"waiters"`
	OwnerSessionCount int    `json:"owner_session_count"`
	Completed         bool   `json:"completed"`
	HasValue          bool   `json:"has_value"`
	ValueType         string `json:"value_type,omitempty"`
	Error             string `json:"error,omitempty"`
}

type CacheDebugSessionResults struct {
	SessionID       string   `json:"session_id"`
	SharedResultIDs []uint64 `json:"shared_result_ids"`
}

type metadataPruneContextKey struct{}

func withMetadataPruneContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, metadataPruneContextKey{}, struct{}{})
}

func isMetadataPruneContext(ctx context.Context) bool {
	_, ok := ctx.Value(metadataPruneContextKey{}).(struct{})
	return ok
}

func newTraceBootID() string {
	if bootID := os.Getenv("_DAGGER_EGRAPH_BOOT_ID"); bootID != "" {
		return bootID
	}
	return fmt.Sprintf("boot-%d", time.Now().UnixNano())
}

func debugInputProvenance(inputs []egraphInputProvenanceKind) []map[string]any {
	out := make([]map[string]any, 0, len(inputs))
	for _, input := range inputs {
		out = append(out, map[string]any{
			"kind": input.String(),
		})
	}
	return out
}

func debugResultCallSummary(frame *ResultCall) (field string, kind string, typeName string) {
	if frame == nil {
		return "", "", ""
	}
	kind = string(frame.Kind)
	if resolvedField, err := resultCallIdentityField(frame); err == nil {
		field = resolvedField
	}
	if frame.Type != nil {
		typeName = frame.Type.NamedType
	}
	return field, kind, typeName
}

func (c *Cache) debugSessionResultsSnapshot() []CacheDebugSessionResults {
	if c == nil {
		return nil
	}
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	// A session holds what any of its owner scopes does.
	bySession := map[string]map[sharedResultID]struct{}{}
	c.eachSessionResultEdgesLocked(func(sessionID, _ string, resultIDs map[sharedResultID]struct{}) bool {
		if len(resultIDs) == 0 {
			return true
		}
		held := bySession[sessionID]
		if held == nil {
			held = make(map[sharedResultID]struct{}, len(resultIDs))
			bySession[sessionID] = held
		}
		for resultID := range resultIDs {
			held[resultID] = struct{}{}
		}
		return true
	})
	if len(bySession) == 0 {
		return nil
	}
	sessionIDs := slices.Sorted(maps.Keys(bySession))
	out := make([]CacheDebugSessionResults, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		resultIDs := bySession[sessionID]
		sharedResultIDs := make([]uint64, 0, len(resultIDs))
		for resultID := range resultIDs {
			sharedResultIDs = append(sharedResultIDs, uint64(resultID))
		}
		slices.Sort(sharedResultIDs)
		out = append(out, CacheDebugSessionResults{
			SessionID:       sessionID,
			SharedResultIDs: sharedResultIDs,
		})
	}
	return out
}

// CacheDebugSessionOwnership counts what one session holds in the cache: a
// cheap summary of the tables that grow with a session's work.
type CacheDebugSessionOwnership struct {
	SessionID string `json:"session_id"`
	// StartedAt is when the cache first saw the session: its first
	// operation on the cache.
	StartedAt time.Time `json:"started_at"`
	// Results is how many distinct results the session holds, through its
	// own scope or any owner scope.
	Results int `json:"results"`
	// SessionEdges is how many of them the session's own scope holds, and
	// ScopedEdges how many edges its OwnerScopes other scopes hold.
	SessionEdges int `json:"session_edges"`
	OwnerScopes  int `json:"owner_scopes"`
	ScopedEdges  int `json:"scoped_edges"`
	// InstallSpanResults is how many (scope, result) pairs have recorded
	// install spans, and InstallSpans how many spans they record in all.
	InstallSpanResults int `json:"install_span_results"`
	InstallSpans       int `json:"install_spans"`
	LazySpans          int `json:"lazy_spans"`
	LazyAnchors        int `json:"lazy_anchors"`
	// InlineCallEntries is how many of the results the session holds have
	// a frame that names a call inline, and InlineFrames and
	// InlineFrameBytes what those hold for such calls
	// (CacheDebugInlineCalls.Frames, FrameBytes). They count the results
	// the session holds itself, and not what those depend on.
	InlineCallEntries int   `json:"inline_call_entries"`
	InlineFrames      int   `json:"inline_frames"`
	InlineFrameBytes  int64 `json:"inline_frame_bytes"`
	// HeldEstimatedBytes is the cache's estimate of what the Results hold,
	// in the units of CacheDebugFreedCount (estimate). It counts the
	// results the session holds itself, not what those depend on.
	HeldEstimatedBytes int64 `json:"held_estimated_bytes"`
	// PeakEdges is the most edges (SessionEdges + ScopedEdges) the session
	// held at once (exact). A result two of its scopes hold is two edges,
	// so its Results peaked at no more than this.
	PeakEdges int `json:"peak_edges"`
	// OwnerScopesReleased is how many of its owner scopes were released
	// and OwnerScopeEdgesReleased how many edges they dropped (exact);
	// FreedByScopeRelease is what left the cache for those releases, the
	// dependencies they left unowned included.
	OwnerScopesReleased     int                  `json:"owner_scopes_released"`
	OwnerScopeEdgesReleased int                  `json:"owner_scope_edges_released"`
	FreedByScopeRelease     CacheDebugFreedCount `json:"freed_by_scope_release"`
	// OwnerScopeList lists the OwnerScopes holding the most edges, at most
	// maxListedOwnerScopes of them, and OwnerScopesNotListed counts the
	// rest.
	OwnerScopeList       []CacheDebugOwnerScope `json:"owner_scope_list,omitempty"`
	OwnerScopesNotListed int                    `json:"owner_scopes_not_listed,omitempty"`
}

// CacheDebugOwnership is the /debug/dagql/ownership snapshot.
type CacheDebugOwnership struct {
	// Results is how many results the cache holds in all, whoever holds
	// them.
	Results int `json:"results"`
	// InlineCalls counts the frames the cache's entries hold for the calls
	// their frames name inline, whoever holds the entries.
	InlineCalls CacheDebugInlineCalls        `json:"inline_calls"`
	Sessions    []CacheDebugSessionOwnership `json:"sessions"`
	// Freed is what left the cache since the engine started, by what
	// removed it. A session that ended is in it, and no longer in
	// Sessions.
	Freed CacheDebugFreed `json:"freed"`
	// MetadataEstimate is the cache's estimate of its memory now, and
	// MetadataPrunes what the prunes of that estimate did.
	MetadataEstimate CacheDebugMetadataEstimate `json:"metadata_estimate"`
	MetadataPrunes   CacheDebugMetadataPrunes   `json:"metadata_prunes"`
	// RetainedSaves is what the retained store's saves did, absent for a
	// cache without one (WithCrashRecovery).
	RetainedSaves *CacheDebugRetainedSaves `json:"retained_saves,omitempty"`
	// ClaimSites is where sessions claimed under their own scope while
	// counting is on (SetClaimSites), and absent while it is off.
	ClaimSites *CacheDebugClaimSites `json:"session_claim_sites,omitempty"`
}

// CacheDebugInlineCalls counts the frames the cache's entries hold for the
// calls their frames name inline (ResultCallRef.Call): the calls of inputs
// that have no result, such as an argument its field takes by lazy reference,
// given as a recipe. An entry's frame holds the frames of such a call itself,
// and the cache's estimate of its metadata (CacheMetadataEstimate) counts no
// frame. This is a measure of its own, taken when it is asked for: nothing
// keeps it, and nothing prunes by it.
//
// It counts the frames entries hold decoded. A blob-backed cache's entry
// that holds its frame in its stored body is not counted.
type CacheDebugInlineCalls struct {
	// Entries is how many entries have a frame that names a call inline.
	Entries int `json:"entries"`
	// Frames is how many frames those entries hold for the calls they
	// name inline, and the calls those name inline in turn. A frame counts
	// once for an entry, however many paths lead to it from the entry's
	// frame, and once for each entry that holds it.
	Frames int `json:"frames"`
	// DistinctFrames is how many frames those are, each counted once: as
	// many as Frames when no two entries hold the same frame.
	DistinctFrames int `json:"distinct_frames"`
	// DistinctRecipes is how many recipe digests the distinct frames
	// have: how many frames entries would hold if they shared the frames
	// of a call. FramesWithoutRecipe is how many of the distinct frames
	// are not among them, as their recipe digest could not be derived.
	DistinctRecipes     int `json:"distinct_recipes"`
	FramesWithoutRecipe int `json:"frames_without_recipe"`
	// FrameBytes approximates the memory the Frames take
	// (ResultCall.heldBytes), a frame two entries hold counted for each.
	FrameBytes int64 `json:"frame_bytes"`
}

// debugEntryInlineCalls is what one entry holds for the calls its frame
// names inline (CacheDebugInlineCalls.Frames, FrameBytes).
type debugEntryInlineCalls struct {
	frames int
	bytes  int64
}

// debugInlineCallWalk counts the frames of the calls that entries' frames
// name inline. It only reads the frames, and reads the cache where it
// derives the recipe digest of a frame that names a result: it is used with
// no lock held.
type debugInlineCallWalk struct {
	c      *Cache
	counts CacheDebugInlineCalls
	// bytes is what each distinct frame takes (ResultCall.heldBytes).
	bytes   map[*ResultCall]int64
	recipes map[digest.Digest]struct{}
	// inEntry is the frames counted for the entry being walked.
	inEntry map[*ResultCall]struct{}
}

// entry counts what the entry whose frame is frame holds for the calls the
// frame names inline, and whether it names any. An entry that names none
// costs a walk of its arguments.
func (walk *debugInlineCallWalk) entry(frame *ResultCall) (debugEntryInlineCalls, bool) {
	if frame == nil || frame.inlineCalls(func(*ResultCall, *ResultCallLiteral) bool { return false }) {
		return debugEntryInlineCalls{}, false
	}
	if walk.bytes == nil {
		walk.bytes = map[*ResultCall]int64{}
		walk.recipes = map[digest.Digest]struct{}{}
		walk.inEntry = map[*ResultCall]struct{}{}
	}
	clear(walk.inEntry)
	var held debugEntryInlineCalls
	walk.inputs(frame, &held)
	walk.counts.Entries++
	walk.counts.Frames += held.frames
	walk.counts.FrameBytes += held.bytes
	return held, true
}

// inputs adds to held the frames of the calls frame names inline that the
// entry being walked has not counted yet, and not frame.
func (walk *debugInlineCallWalk) inputs(frame *ResultCall, held *debugEntryInlineCalls) {
	frame.inlineCalls(func(named *ResultCall, _ *ResultCallLiteral) bool {
		if _, counted := walk.inEntry[named]; counted {
			return true
		}
		walk.inEntry[named] = struct{}{}
		size, known := walk.bytes[named]
		if !known {
			size = named.heldBytes()
			walk.bytes[named] = size
			walk.counts.DistinctFrames++
			// The frame memoizes the digest, as it does for any that asks:
			// a frame that names no result derives it from its own frames,
			// and reads nothing of the cache.
			if recipe, err := named.deriveRecipeDigest(walk.c); err == nil {
				walk.recipes[recipe] = struct{}{}
			} else {
				walk.counts.FramesWithoutRecipe++
			}
		}
		held.frames++
		held.bytes += size
		walk.inputs(named, held)
		return true
	})
}

// heldBytes approximates the memory frame takes without the calls it names
// inline: the sizes of its own struct and of those of its type, module,
// references, arguments and literals, and the lengths of their strings and
// bytes. It is approximate: it counts a slice by its length and a string for
// every frame that holds it, and leaves out what the allocator rounds up and
// the digests the frame memoizes.
func (frame *ResultCall) heldBytes() int64 {
	const (
		pointer = unsafe.Sizeof(uintptr(0))
		ref     = unsafe.Sizeof(ResultCallRef{})
	)
	n := unsafe.Sizeof(ResultCall{}) + uintptr(len(frame.Kind)+len(frame.Field)+len(frame.SyntheticOp)+len(frame.View)+len(frame.Recipe))
	for typ := frame.Type; typ != nil; typ = typ.Elem {
		n += unsafe.Sizeof(*typ) + uintptr(len(typ.NamedType))
	}
	for _, effect := range frame.EffectIDs {
		n += unsafe.Sizeof(effect) + uintptr(len(effect))
	}
	for _, extra := range frame.ExtraDigests {
		n += unsafe.Sizeof(extra) + uintptr(len(extra.Digest)+len(extra.Label))
	}
	if frame.Receiver != nil {
		n += ref
	}
	if mod := frame.Module; mod != nil {
		n += unsafe.Sizeof(*mod) + uintptr(len(mod.Name)+len(mod.Ref)+len(mod.Pin))
		if mod.ResultRef != nil {
			n += ref
		}
	}
	if carried := frame.ContentPreferred; carried != nil {
		n += unsafe.Sizeof(*carried) + uintptr(len(carried.Recipe)+len(carried.Digest))
	}
	var literal func(lit *ResultCallLiteral)
	args := func(args []*ResultCallArg) {
		for _, arg := range args {
			n += pointer
			if arg != nil {
				n += unsafe.Sizeof(*arg) + uintptr(len(arg.Name))
				literal(arg.Value)
			}
		}
	}
	literal = func(lit *ResultCallLiteral) {
		if lit == nil {
			return
		}
		n += unsafe.Sizeof(*lit) + uintptr(len(lit.StringValue)+len(lit.BytesValue)+len(lit.EnumValue)+
			len(lit.DigestedStringValue)+len(lit.DigestedStringDigest))
		if lit.ResultRef != nil {
			n += ref
		}
		for _, item := range lit.ListItems {
			n += pointer
			literal(item)
		}
		args(lit.ObjectFields)
	}
	args(frame.Args)
	args(frame.ImplicitInputs)
	return int64(n)
}

// DebugOwnership counts what each live session holds, and the frames the
// cache's entries hold for the calls their frames name inline.
func (c *Cache) DebugOwnership() CacheDebugOwnership {
	if c == nil {
		return CacheDebugOwnership{}
	}
	external := c.readExternalBytes()
	read := c.readGraphAs(workOther)
	total := len(c.resultsByID)
	estimate := c.cacheMetadataEstimateLocked(external)
	// Each entry's frame is read here and walked once the lock is let go:
	// a frame is replaced, never changed in place (entryFrame).
	type decodedFrame struct {
		id    sharedResultID
		frame *ResultCall
	}
	frames := make([]decodedFrame, 0, total)
	// payloads holds the entries' payload sizes, for the sessions'
	// HeldEstimatedBytes: those of the few that have one.
	payloads := map[sharedResultID]int64{}
	for id, res := range c.resultsByID {
		if frame := res.loadResultCall(); frame != nil {
			frames = append(frames, decodedFrame{id: id, frame: frame})
		}
		if payload := res.payloadBytes.Load(); payload != 0 {
			payloads[id] = payload
		}
	}
	read.Unlock()
	walk := debugInlineCallWalk{c: c}
	inlineByEntry := map[sharedResultID]debugEntryInlineCalls{}
	for _, entry := range frames {
		if held, names := walk.entry(entry.frame); names {
			inlineByEntry[entry.id] = held
		}
	}
	walk.counts.DistinctRecipes = len(walk.recipes)

	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	bySession := map[string]*CacheDebugSessionOwnership{}
	session := func(sessionID string) *CacheDebugSessionOwnership {
		s := bySession[sessionID]
		if s == nil {
			s = &CacheDebugSessionOwnership{SessionID: sessionID}
			bySession[sessionID] = s
		}
		return s
	}
	distinct := map[string]map[sharedResultID]struct{}{}
	c.eachSessionResultEdgesLocked(func(sessionID, scope string, resultIDs map[sharedResultID]struct{}) bool {
		s := session(sessionID)
		if scope == "" {
			s.SessionEdges += len(resultIDs)
		} else {
			s.OwnerScopes++
			s.ScopedEdges += len(resultIDs)
		}
		held := distinct[sessionID]
		if held == nil {
			held = make(map[sharedResultID]struct{}, len(resultIDs))
			distinct[sessionID] = held
		}
		for resultID := range resultIDs {
			held[resultID] = struct{}{}
		}
		return true
	})
	for sessionID, held := range distinct {
		s := session(sessionID)
		s.Results = len(held)
		s.HeldEstimatedBytes = cacheMetadataResultEstimatedBytes * int64(len(held))
		for resultID := range held {
			s.HeldEstimatedBytes += payloads[resultID]
		}
		if len(inlineByEntry) == 0 {
			continue
		}
		for resultID := range held {
			if inline, names := inlineByEntry[resultID]; names {
				s.InlineCallEntries++
				s.InlineFrames += inline.frames
				s.InlineFrameBytes += inline.bytes
			}
		}
	}
	for sessionID, byScope := range c.sessionResultInstallSpans {
		s := session(sessionID)
		for _, byResult := range byScope {
			s.InstallSpanResults += len(byResult)
			for _, installs := range byResult {
				for range installs.all {
					s.InstallSpans++
				}
			}
		}
	}
	for sessionID, spans := range c.sessionLazySpansBySession {
		session(sessionID).LazySpans = len(spans)
	}
	for sessionID, anchors := range c.sessionLazyAnchors {
		session(sessionID).LazyAnchors = len(anchors)
	}
	for sessionID, s := range bySession {
		s.OwnerScopeList, s.OwnerScopesNotListed = c.debugOwnerScopesLocked(sessionID)
		if state, ok := c.sessionLifecycles.Load(sessionID); ok {
			stats := &state.(*cacheSessionLifecycle).stats
			s.StartedAt = stats.startedAt
			s.PeakEdges = stats.peakEdges
			s.OwnerScopesReleased = stats.scopesReleased
			s.OwnerScopeEdgesReleased = stats.scopeEdgesReleased
			s.FreedByScopeRelease = stats.freedByScopeRelease.load()
		}
	}
	out := CacheDebugOwnership{
		Results:          total,
		InlineCalls:      walk.counts,
		Sessions:         make([]CacheDebugSessionOwnership, 0, len(bySession)),
		Freed:            c.debugFreed(),
		MetadataEstimate: debugMetadataEstimate(estimate),
		MetadataPrunes:   c.debugMetadataPrunes(),
		RetainedSaves:    c.debugRetainedSaves(),
		ClaimSites:       c.debugClaimSites(),
	}
	for _, sessionID := range slices.Sorted(maps.Keys(bySession)) {
		out.Sessions = append(out.Sessions, *bySession[sessionID])
	}
	return out
}

func (c *Cache) nextTraceSeq() uint64 {
	return atomic.AddUint64(&c.traceSeq, 1)
}

func (c *Cache) nextImportRunID() string {
	return fmt.Sprintf("import-run-%d", atomic.AddUint64(&c.traceImportRuns, 1))
}

func (c *Cache) traceEnabled() bool {
	return debugEGraphTrace && c != nil
}

func TraceEGraphDebug(ctx context.Context, event string, args ...any) {
	if !debugEGraphTrace {
		return
	}
	cache, err := EngineCache(ctx)
	if err != nil || cache == nil {
		return
	}
	cache.trace(ctx, event, args...)
}

func (c *Cache) trace(ctx context.Context, event string, args ...any) {
	if !c.traceEnabled() {
		return
	}
	base := []any{
		"trace_format_version", egraphTraceFormatV1,
		"boot_id", c.traceBootID,
		"seq", c.nextTraceSeq(),
		"event", event,
	}
	if md, err := engine.ClientMetadataFromContext(ctx); err == nil {
		base = append(base,
			"client_id", md.ClientID,
			"session_id", md.SessionID,
		)
	}
	if call := CurrentCall(ctx); call != nil {
		base = append(base, "call_kind", call.Kind)
		if field, err := resultCallIdentityField(call); err == nil {
			base = append(base, "call_field", field)
		}
	}
	base = append(base, args...)
	slog.InfoContext(ctx, egraphTraceMessageName, base...)
}

func (c *Cache) traceLazy(ctx context.Context, event string, build func() []any) {
	if !c.traceEnabled() || isMetadataPruneContext(ctx) {
		return
	}
	c.trace(ctx, event, build()...)
}

func (c *Cache) traceMetadataPruneStarted(ctx context.Context, maximumBytes, targetBytes int64) {
	if !c.traceEnabled() {
		return
	}
	c.trace(ctx, "metadata_prune_started",
		"phase", "metadata_prune",
		"maximum_estimated_bytes", maximumBytes,
		"target_estimated_bytes", targetBytes,
	)
}

func (c *Cache) traceMetadataPruneFinished(ctx context.Context, report CacheMetadataPruneReport, err error) {
	if !c.traceEnabled() {
		return
	}
	args := []any{
		"phase", "metadata_prune",
		"triggered", report.Triggered,
		"maximum_estimated_bytes", report.MaximumEstimatedBytes,
		"target_estimated_bytes", report.TargetEstimatedBytes,
		"before_estimated_bytes", report.Before.EstimatedBytes,
		"before_external_bytes", report.Before.ExternalBytes,
		"after_prune_estimated_bytes", report.AfterPrune.EstimatedBytes,
		"after_prune_external_bytes", report.AfterPrune.ExternalBytes,
		"candidate_count", report.CandidateCount,
		"removable_bytes", report.RemovableBytes,
		"planned_root_count", report.PlannedRootCount,
		"simulated_collected_result_count", report.SimulatedCollectedResultCount,
		"simulated_structural_bytes", report.SimulatedStructuralBytes,
		"removed_persisted_root_count", report.RemovedPersistedRootCount,
		"graph_rebuild_maps", report.GraphRebuild.Maps,
		"graph_rebuild_entries", report.GraphRebuild.Entries,
		"graph_rebuild_duration", report.GraphRebuild.Duration,
		"graph_rebuild_longest_hold", report.GraphRebuild.LongestHold,
		"snapshot_gc_attempted", report.SnapshotGCAttempted,
		"snapshot_gc_succeeded", report.SnapshotGCSucceeded,
		"duration", report.Duration,
	}
	if err != nil {
		args = append(args, "error", err.Error())
	}
	c.trace(ctx, "metadata_prune_finished", args...)
}

// traceGraphMapsRebuilt records a prune's rebuild of the graph's maps: the
// totals, and for each map it replaced, its entries and how long the graph
// lock was held to do it.
func (c *Cache) traceGraphMapsRebuilt(ctx context.Context, report GraphMapRebuild, rebuilt []string) {
	if !c.traceEnabled() {
		return
	}
	c.trace(ctx, "graph_maps_rebuilt",
		"phase", "prune",
		"maps", report.Maps,
		"entries", report.Entries,
		"duration", report.Duration,
		"longest_hold", report.LongestHold,
		"rebuilt", rebuilt)
}

func (c *Cache) tracePersistStoreWipedSchemaMismatch(ctx context.Context, expected, actual string) {
	c.traceLazy(ctx, "persist_store_wiped_schema_mismatch", func() []any {
		return []any{"phase", "startup", "expected_schema_version", expected, "actual_schema_version", actual}
	})
}

func (c *Cache) tracePersistStoreWipedUncleanShutdown(ctx context.Context, cleanShutdown string) {
	c.traceLazy(ctx, "persist_store_wiped_unclean_shutdown", func() []any {
		return []any{"phase", "startup", "clean_shutdown", cleanShutdown}
	})
}

func (c *Cache) tracePersistStoreWipedImportFailure(ctx context.Context, err error) {
	c.traceLazy(ctx, "persist_store_wiped_import_failure", func() []any {
		return []any{"phase", "startup", "error", err.Error()}
	})
}

func (c *Cache) tracePruneCandidateSkipped(ctx context.Context, policyIndex int, reason string, res pruneSnapshotResult) {
	c.traceLazy(ctx, "prune_candidate_skipped", func() []any {
		return []any{
			"phase", "prune",
			"policy_index", policyIndex,
			"reason", reason,
			"shared_result_id", res.resultID,
			"record_type", res.entry.RecordType,
			"description", res.entry.Description,
			"usage_identities", res.usageIdentities,
			"incoming_ownership_count", res.incomingCount,
			"has_persisted_edge", res.hasPersistedEdge,
			"persisted_edge_unpruneable", res.persistedEdgeUnpruneable,
			"expires_at_unix", res.expiresAtUnix,
			"created_time_unix_nano", res.entry.CreatedTimeUnixNano,
			"most_recent_use_time_unix_nano", res.entry.MostRecentUseTimeUnixNano,
			"size_bytes", res.entry.SizeBytes,
			"dep_count", len(res.deps),
			"actively_used", res.entry.ActivelyUsed,
		}
	})
}

func (c *Cache) tracePruneCandidateSelected(ctx context.Context, policyIndex int, candidate pruneCandidate, res pruneSnapshotResult, reclaimBytes int64) {
	c.traceLazy(ctx, "prune_candidate_selected", func() []any {
		return []any{
			"phase", "prune",
			"policy_index", policyIndex,
			"shared_result_id", candidate.resultID,
			"record_type", res.entry.RecordType,
			"description", res.entry.Description,
			"usage_identities", res.usageIdentities,
			"incoming_ownership_count", res.incomingCount,
			"has_persisted_edge", res.hasPersistedEdge,
			"persisted_edge_unpruneable", res.persistedEdgeUnpruneable,
			"expires_at_unix", candidate.expiresAtUnix,
			"created_time_unix_nano", res.entry.CreatedTimeUnixNano,
			"most_recent_use_time_unix_nano", res.entry.MostRecentUseTimeUnixNano,
			"size_bytes", res.entry.SizeBytes,
			"dep_count", len(res.deps),
			"reclaim_bytes", reclaimBytes,
			"actively_used", res.entry.ActivelyUsed,
		}
	})
}

func (c *Cache) tracePrunePersistedEdgeRemoved(ctx context.Context, policyIndex int, candidate pruneCandidate, res pruneSnapshotResult, reclaimBytes int64) {
	c.traceLazy(ctx, "prune_persisted_edge_removed", func() []any {
		return []any{
			"phase", "prune",
			"policy_index", policyIndex,
			"shared_result_id", candidate.resultID,
			"record_type", res.entry.RecordType,
			"description", res.entry.Description,
			"usage_identities", res.usageIdentities,
			"incoming_ownership_count", res.incomingCount,
			"has_persisted_edge", res.hasPersistedEdge,
			"persisted_edge_unpruneable", res.persistedEdgeUnpruneable,
			"expires_at_unix", candidate.expiresAtUnix,
			"created_time_unix_nano", res.entry.CreatedTimeUnixNano,
			"most_recent_use_time_unix_nano", res.entry.MostRecentUseTimeUnixNano,
			"size_bytes", res.entry.SizeBytes,
			"dep_count", len(res.deps),
			"reclaim_bytes", reclaimBytes,
			"actively_used", res.entry.ActivelyUsed,
		}
	})
}

func (c *Cache) traceRefReleased(ctx context.Context, res *sharedResult, ownershipCount int64) {
	c.traceLazy(ctx, "ref_released", func() []any {
		return []any{"phase", "runtime", "shared_result_id", res.id, "incoming_ownership_count", ownershipCount}
	})
}

func (c *Cache) traceRefUnderflow(ctx context.Context, res *sharedResult, ownershipCount int64) {
	c.traceLazy(ctx, "ref_underflow", func() []any {
		state := res.loadPayloadState()
		payloadState := "uninitialized"
		switch {
		case res == nil:
			payloadState = "unknown"
		case state.persistedEnvelope != nil && !state.hasValue:
			payloadState = "imported_lazy_envelope"
		case state.hasValue && state.self == nil:
			payloadState = "nil"
		case state.hasValue:
			payloadState = "materialized"
		}
		args := []any{
			"phase", "runtime",
			"shared_result_id", res.id,
			"incoming_ownership_count", ownershipCount,
			"record_type", handleString(res.recordType),
			"description", handleString(res.description),
			"payload_state", payloadState,
		}
		if state.self != nil {
			args = append(args, "type_name", fmt.Sprintf("%T", state.self))
		}
		args = append(args, "stack", string(debug.Stack()))
		return args
	})
}

func (c *Cache) traceRefAcquired(ctx context.Context, res *sharedResult, ownershipCount int64) {
	c.traceLazy(ctx, "ref_acquired", func() []any {
		return []any{"phase", "runtime", "shared_result_id", res.id, "incoming_ownership_count", ownershipCount}
	})
}

func (c *Cache) traceSessionResultTracked(ctx context.Context, sessionID string, res AnyResult, hitCache bool, trackedCount int) {
	c.traceLazy(ctx, "session_result_tracked", func() []any {
		shared := res.cacheSharedResult()
		args := []any{
			"phase", "runtime",
			"session_id", sessionID,
			"hit_cache", hitCache,
			"tracked_count", trackedCount,
		}
		if shared != nil {
			args = append(args,
				"shared_result_id", shared.id,
				"incoming_ownership_count", shared.incomingOwnershipCount.Load(),
				"record_type", handleString(shared.recordType),
				"description", handleString(shared.description),
				"dep_count", len(shared.deps),
			)
			if frame := shared.loadResultCall(); frame != nil {
				field, kind, typeName := debugResultCallSummary(frame)
				args = append(args,
					"has_result_call", true,
					"result_call_field", field,
					"result_call_kind", kind,
					"result_call_type", typeName,
				)
			} else {
				args = append(args, "has_result_call", false)
			}
		}
		return args
	})
}

func (c *Cache) traceSessionResultReleasing(ctx context.Context, sessionID string, res AnyResult, reason string, releaseIndex, totalTracked int) {
	c.traceLazy(ctx, "session_result_releasing", func() []any {
		shared := res.cacheSharedResult()
		args := []any{
			"phase", "runtime",
			"reason", reason,
			"session_id", sessionID,
			"release_index", releaseIndex,
			"total_tracked", totalTracked,
		}
		if shared != nil {
			args = append(args,
				"shared_result_id", shared.id,
				"incoming_ownership_count", shared.incomingOwnershipCount.Load(),
				"record_type", handleString(shared.recordType),
				"description", handleString(shared.description),
				"dep_count", len(shared.deps),
			)
			if frame := shared.loadResultCall(); frame != nil {
				field, kind, typeName := debugResultCallSummary(frame)
				args = append(args,
					"has_result_call", true,
					"result_call_field", field,
					"result_call_kind", kind,
					"result_call_type", typeName,
				)
			} else {
				args = append(args, "has_result_call", false)
			}
		}
		return args
	})
}

func (c *Cache) traceExplicitDepAdded(ctx context.Context, resID, depID sharedResultID, reason string) {
	c.traceLazy(ctx, "explicit_dep_added", func() []any {
		return []any{"phase", "runtime", "shared_result_id", resID, "dep_shared_result_id", depID, "reason", reason}
	})
}

func (c *Cache) traceResultCallDepAdded(ctx context.Context, resID, depID sharedResultID, path string) {
	c.traceLazy(ctx, "result_call_dep_added", func() []any {
		return []any{"phase", "runtime", "shared_result_id", resID, "dep_shared_result_id", depID, "path", path}
	})
}

func (c *Cache) traceDependencyRemoved(ctx context.Context, resID, depID sharedResultID, reason string) {
	c.traceLazy(ctx, "dependency_removed", func() []any {
		return []any{"phase", "runtime", "shared_result_id", resID, "dep_shared_result_id", depID, "reason", reason}
	})
}

func (c *Cache) traceEqClassCreated(ctx context.Context, classID eqClassID, dig string) {
	c.traceLazy(ctx, "eq_class_created", func() []any {
		return []any{"phase", "runtime", "eq_class_id", classID, "digest", dig}
	})
}

func (c *Cache) traceEqClassMerged(ctx context.Context, ids []eqClassID, root eqClassID) {
	c.traceLazy(ctx, "eq_class_merged", func() []any {
		return []any{
			"phase", "runtime",
			"merge_ids", ids,
			"root_eq_class_id", root,
			"merge_eq_class_details", c.debugEqClassMergeDetails(ids),
		}
	})
}

func debugExtraDigestsForTrace(extras []call.ExtraDigest) []string {
	if len(extras) == 0 {
		return nil
	}
	out := make([]string, 0, len(extras))
	for _, extra := range extras {
		label := extra.Label
		if label == "" {
			label = "unlabeled"
		}
		out = append(out, fmt.Sprintf("%s=%s", label, extra.Digest))
	}
	slices.Sort(out)
	return out
}

func (c *Cache) debugEqClassMergeDetails(ids []eqClassID) []map[string]any {
	if c == nil || len(ids) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		root := c.findEqClassLocked(id)
		if root == 0 {
			continue
		}
		digests := make([]string, 0, c.eqClassToDigests[root].Size())
		for dig := range c.eqClassToDigests[root].All() {
			digests = append(digests, dig)
		}
		slices.Sort(digests)
		out = append(out, map[string]any{
			"eq_class_id":     root,
			"digests":         digests,
			"extra_digests":   debugExtraDigestsForTrace(c.eqClassExtraDigests[root]),
			"input_term_ids":  c.debugEqClassTermIDs(c.inputEqClassToTerms.Members(root)),
			"output_term_ids": c.debugEqClassTermIDs(c.outputEqClassToTerms.Members(root)),
		})
	}
	return out
}

func (c *Cache) debugEqClassTermIDs(terms idMembers[egraphTermID]) []uint64 {
	if terms.Size() == 0 {
		return nil
	}
	out := make([]uint64, 0, terms.Size())
	for termID := range terms.Items() {
		out = append(out, uint64(termID))
	}
	return out
}

func (c *Cache) traceTeachContentDigest(ctx context.Context, res *sharedResult, oldContentDigest, newContentDigest, requestDigest, requestSelf string, requestInputs []digest.Digest, frame *ResultCall) {
	c.traceLazy(ctx, "teach_content_digest", func() []any {
		args := []any{
			"phase", "runtime",
			"shared_result_id", res.id,
			"record_type", handleString(res.recordType),
			"description", handleString(res.description),
			"old_content_digest", oldContentDigest,
			"new_content_digest", newContentDigest,
			"request_digest", requestDigest,
			"request_self_digest", requestSelf,
			"request_input_digests", requestInputs,
		}
		if frame != nil {
			field, kind, typeName := debugResultCallSummary(frame)
			args = append(args,
				"result_call_field", field,
				"result_call_kind", kind,
				"result_call_type", typeName,
			)
			if len(frame.ExtraDigests) > 0 {
				extras := make([]string, 0, len(frame.ExtraDigests))
				for _, extra := range frame.ExtraDigests {
					label := extra.Label
					if label == "" {
						label = "unlabeled"
					}
					extras = append(extras, fmt.Sprintf("%s=%s", label, extra.Digest))
				}
				slices.Sort(extras)
				args = append(args, "request_extra_digests", extras)
			}
		}
		return args
	})
}

func (c *Cache) traceTeachResultIdentityRootSet(ctx context.Context, res *sharedResult, requestDigest, requestSelf string, requestInputs []digest.Digest, requestFrame *ResultCall, mergeIDs []eqClassID) {
	c.traceLazy(ctx, "teach_result_identity_root_set", func() []any {
		args := []any{
			"phase", "runtime",
			"shared_result_id", res.id,
			"record_type", handleString(res.recordType),
			"description", handleString(res.description),
			"request_digest", requestDigest,
			"request_self_digest", requestSelf,
			"request_input_digests", requestInputs,
			"merge_eq_class_ids", mergeIDs,
			"merge_eq_class_details", c.debugEqClassMergeDetails(mergeIDs),
		}
		if requestFrame != nil {
			field, kind, typeName := debugResultCallSummary(requestFrame)
			args = append(args,
				"result_call_field", field,
				"result_call_kind", kind,
				"result_call_type", typeName,
			)
		}
		return args
	})
}

func (c *Cache) traceTermInputsRepaired(ctx context.Context, termID egraphTermID, oldInputs, newInputs []eqClassID) {
	c.traceLazy(ctx, "term_inputs_repaired", func() []any {
		return []any{"phase", "runtime", "term_id", termID, "old_input_eq_ids", oldInputs, "new_input_eq_ids", newInputs}
	})
}

func (c *Cache) traceTermRehomedUnderEqClasses(ctx context.Context, termID egraphTermID, inputEqIDs []eqClassID) {
	c.traceLazy(ctx, "term_rehomed_under_eq_classes", func() []any {
		return []any{"phase", "runtime", "term_id", termID, "input_eq_ids", inputEqIDs}
	})
}

func (c *Cache) traceTermDigestRecomputed(ctx context.Context, termID egraphTermID, oldTermDigest, newTermDigest string) {
	c.traceLazy(ctx, "term_digest_recomputed", func() []any {
		return []any{"phase", "runtime", "term_id", termID, "old_term_digest", oldTermDigest, "new_term_digest", newTermDigest}
	})
}

func (c *Cache) traceTermOutputsMerged(ctx context.Context, termID, otherTermID egraphTermID, lhs, rhs eqClassID) {
	c.traceLazy(ctx, "term_outputs_merged", func() []any {
		return []any{"phase", "runtime", "term_id", termID, "other_term_id", otherTermID, "lhs_output_eq_id", lhs, "rhs_output_eq_id", rhs}
	})
}

func (c *Cache) traceLookupAttempt(ctx context.Context, requestDigest, selfDigest string, inputDigests []digest.Digest, persistable bool) {
	c.traceLazy(ctx, "lookup_attempt", func() []any {
		return []any{"phase", "runtime", "request_digest", requestDigest, "self_digest", selfDigest, "input_digests", inputDigests, "persistable", persistable}
	})
}

func (c *Cache) traceLookupMissNoMatch(ctx context.Context, requestDigest string, primaryLookupPossible bool, missingInputIndex int, termDigest string, termSetSize int) {
	c.traceLazy(ctx, "lookup_miss_reason", func() []any {
		return []any{"phase", "runtime", "request_digest", requestDigest, "reason", "no_matching_result", "primary_lookup_possible", primaryLookupPossible, "missing_input_index", missingInputIndex, "term_digest", termDigest, "term_set_size", termSetSize}
	})
}

func (c *Cache) traceLookupHit(ctx context.Context, requestDigest string, res *sharedResult, termDigest string) {
	c.traceLazy(ctx, "lookup_hit", func() []any {
		return []any{"phase", "runtime", "request_digest", requestDigest, "shared_result_id", res.id, "term_digest", termDigest}
	})
}

func (c *Cache) traceResultCreated(ctx context.Context, res *sharedResult) {
	c.traceLazy(ctx, "result_created", func() []any {
		return []any{"phase", "runtime", "shared_result_id", res.id, "record_type", handleString(res.recordType), "description", handleString(res.description)}
	})
}

func (c *Cache) traceResultTermAssocUpdated(ctx context.Context, resID sharedResultID, termID egraphTermID, inputProvenance []egraphInputProvenanceKind) {
	c.traceLazy(ctx, "result_term_assoc_updated", func() []any {
		return []any{"phase", "runtime", "shared_result_id", resID, "term_id", termID, "input_provenance", debugInputProvenance(inputProvenance)}
	})
}

func (c *Cache) traceResultTermAssocAdded(ctx context.Context, resID sharedResultID, termID egraphTermID, inputProvenance []egraphInputProvenanceKind) {
	c.traceLazy(ctx, "result_term_assoc_added", func() []any {
		return []any{"phase", "runtime", "shared_result_id", resID, "term_id", termID, "input_provenance", debugInputProvenance(inputProvenance)}
	})
}

func (c *Cache) traceResultTermAssocRemoved(ctx context.Context, resID sharedResultID, termID egraphTermID) {
	c.traceLazy(ctx, "result_term_assoc_removed", func() []any {
		return []any{"phase", "runtime", "shared_result_id", resID, "term_id", termID}
	})
}

func (c *Cache) traceTermCreated(ctx context.Context, phase string, importRunID string, term *egraphTerm) {
	c.traceLazy(ctx, "term_created", func() []any {
		args := []any{"phase", phase, "term_id", term.id, "self_digest", term.selfDigest.String(), "term_digest", term.termDigest, "output_eq_id", term.outputEqID}
		if importRunID != "" {
			args = append(args, "import_run_id", importRunID)
		}
		return args
	})
}

func (c *Cache) traceTermRemoved(ctx context.Context, termID egraphTermID) {
	c.traceLazy(ctx, "term_removed", func() []any {
		return []any{"phase", "runtime", "term_id", termID}
	})
}

func (c *Cache) tracePersistedPayloadImportedEager(ctx context.Context, importRunID string, resID sharedResultID, resultKey, payloadState string) {
	c.traceLazy(ctx, "persisted_payload_imported_eager", func() []any {
		return []any{"phase", "import", "import_run_id", importRunID, "shared_result_id", resID, "result_key", resultKey, "payload_state", payloadState}
	})
}

func (c *Cache) tracePersistedPayloadImportedLazy(ctx context.Context, importRunID string, resID sharedResultID, resultKey, payloadKind, typeName string) {
	c.traceLazy(ctx, "persisted_payload_imported_lazy", func() []any {
		return []any{"phase", "import", "import_run_id", importRunID, "shared_result_id", resID, "result_key", resultKey, "payload_kind", payloadKind, "type_name", typeName}
	})
}

func (c *Cache) traceImportResultLoaded(ctx context.Context, importRunID string, resID sharedResultID, frame *ResultCall) {
	c.traceLazy(ctx, "import_result_loaded", func() []any {
		callFrameJSON, _ := json.Marshal(frame)
		return []any{"phase", "import", "import_run_id", importRunID, "shared_result_id", resID, "call_frame_json", string(callFrameJSON)}
	})
}

func (c *Cache) traceImportResultSnapshotLinkLoaded(ctx context.Context, importRunID string, resID sharedResultID, refKey, role, outputPath string) {
	c.traceLazy(ctx, "import_result_snapshot_link_loaded", func() []any {
		return []any{"phase", "import", "import_run_id", importRunID, "shared_result_id", resID, "ref_key", refKey, "role", role, "output_path", outputPath}
	})
}

func (c *Cache) traceImportResultDepLoaded(ctx context.Context, importRunID string, parentID sharedResultID, depID sharedResultID) {
	c.traceLazy(ctx, "import_result_dep_loaded", func() []any {
		return []any{"phase", "import", "import_run_id", importRunID, "shared_result_id", parentID, "dep_shared_result_id", depID}
	})
}

func (c *Cache) traceResultCallFrameUpdated(ctx context.Context, res *sharedResult, reason string, oldFrame, newFrame *ResultCall) {
	c.traceLazy(ctx, "result_call_frame_updated", func() []any {
		oldField, oldKind, oldType := debugResultCallSummary(oldFrame)
		newField, newKind, newType := debugResultCallSummary(newFrame)
		return []any{
			"phase", "runtime",
			"reason", reason,
			"shared_result_id", res.id,
			"record_type", handleString(res.recordType),
			"description", handleString(res.description),
			"incoming_ownership_count", res.incomingOwnershipCount.Load(),
			"dep_count", len(res.deps),
			"old_frame_present", oldFrame != nil,
			"old_frame_field", oldField,
			"old_frame_kind", oldKind,
			"old_frame_type", oldType,
			"new_frame_present", newFrame != nil,
			"new_frame_field", newField,
			"new_frame_kind", newKind,
			"new_frame_type", newType,
		}
	})
}

func (c *Cache) traceResultRemoved(ctx context.Context, res *sharedResult, oldFrame *ResultCall, depCount int) {
	c.traceLazy(ctx, "result_removed", func() []any {
		field, kind, typeName := debugResultCallSummary(oldFrame)
		return []any{
			"phase", "runtime",
			"shared_result_id", res.id,
			"record_type", handleString(res.recordType),
			"description", handleString(res.description),
			"incoming_ownership_count", res.incomingOwnershipCount.Load(),
			"dep_count", depCount,
			"had_result_call", oldFrame != nil,
			"result_call_field", field,
			"result_call_kind", kind,
			"result_call_type", typeName,
		}
	})
}

func (c *Cache) traceAttachResultReusedCacheBacked(ctx context.Context, sessionID string, shared *sharedResult) {
	c.traceLazy(ctx, "attach_result_reused_cache_backed", func() []any {
		frame := shared.loadResultCall()
		field, kind, typeName := debugResultCallSummary(frame)
		return []any{
			"phase", "runtime",
			"session_id", sessionID,
			"shared_result_id", shared.id,
			"record_type", handleString(shared.recordType),
			"description", handleString(shared.description),
			"incoming_ownership_count", shared.incomingOwnershipCount.Load(),
			"dep_count", len(shared.deps),
			"has_result_call", frame != nil,
			"result_call_field", field,
			"result_call_kind", kind,
			"result_call_type", typeName,
		}
	})
}

func (c *Cache) traceRecipeIDRebuildFailed(ctx context.Context, rootFrame *ResultCall, ref *ResultCallRef, reason string) {
	c.traceLazy(ctx, "recipe_id_rebuild_failed", func() []any {
		rootField, rootKind, rootType := debugResultCallSummary(rootFrame)
		args := []any{
			"phase", "runtime",
			"reason", reason,
			"root_call_field", rootField,
			"root_call_kind", rootKind,
			"root_call_type", rootType,
		}
		if ref == nil {
			return args
		}
		args = append(args, "failing_result_id", ref.ResultID)
		if ref.shared != nil {
			args = append(args,
				"ref_shared_present", true,
				"ref_shared_has_frame", ref.shared.loadResultCall() != nil,
			)
		} else {
			args = append(args, "ref_shared_present", false)
		}
		if c == nil {
			args = append(args, "cache_present", false)
			return args
		}
		read := c.readGraphAs(workOther)
		res := c.resultsByID[sharedResultID(ref.ResultID)]
		if res != nil {
			frame := res.loadResultCall()
			field, kind, typeName := debugResultCallSummary(frame)
			args = append(args,
				"cache_result_present", true,
				"cache_result_has_frame", frame != nil,
				"cache_result_record_type", handleString(res.recordType),
				"cache_result_description", handleString(res.description),
				"cache_result_incoming_ownership_count", res.incomingOwnershipCount.Load(),
				"cache_result_dep_count", len(res.deps),
				"cache_result_call_field", field,
				"cache_result_call_kind", kind,
				"cache_result_call_type", typeName,
			)
		} else {
			args = append(args, "cache_result_present", false)
		}
		read.Unlock()
		return args
	})
}

func (c *Cache) traceResultCallRefFromResultFailed(ctx context.Context, res AnyResult, reason string) {
	c.traceLazy(ctx, "result_call_ref_from_result_failed", func() []any {
		args := []any{
			"phase", "runtime",
			"reason", reason,
			"result_concrete_type", fmt.Sprintf("%T", res),
		}
		if res == nil {
			return args
		}
		if typ := res.Type(); typ != nil {
			args = append(args, "result_type_name", typ.NamedType)
		}
		shared := res.cacheSharedResult()
		if shared == nil {
			args = append(args, "shared_present", false)
			return args
		}
		args = append(args,
			"shared_present", true,
			"shared_result_id", shared.id,
			"shared_attached", shared.id != 0,
			"shared_has_frame", shared.loadResultCall() != nil,
		)
		if c == nil || shared.id == 0 {
			return args
		}
		read := c.readGraphAs(workOther)
		cacheRes := c.resultsByID[shared.id]
		if cacheRes != nil {
			frame := cacheRes.loadResultCall()
			field, kind, typeName := debugResultCallSummary(frame)
			args = append(args,
				"cache_result_present", true,
				"cache_result_has_frame", frame != nil,
				"cache_result_record_type", handleString(cacheRes.recordType),
				"cache_result_description", handleString(cacheRes.description),
				"cache_result_incoming_ownership_count", cacheRes.incomingOwnershipCount.Load(),
				"cache_result_dep_count", len(cacheRes.deps),
				"cache_result_call_field", field,
				"cache_result_call_kind", kind,
				"cache_result_call_type", typeName,
			)
		} else {
			args = append(args, "cache_result_present", false)
		}
		read.Unlock()
		return args
	})
}

func (c *Cache) tracePersistedPayloadDecodeFailed(ctx context.Context, res *sharedResult, env *PersistedResultEnvelope, err error) {
	c.traceLazy(ctx, "persisted_payload_decode_failed", func() []any {
		return []any{"phase", "runtime", "shared_result_id", res.id, "payload_kind", env.Kind, "type_name", env.TypeName, "error", err.Error()}
	})
}

func (c *Cache) tracePersistedPayloadDecoded(ctx context.Context, res *sharedResult, env *PersistedResultEnvelope) {
	c.traceLazy(ctx, "persisted_payload_decoded", func() []any {
		return []any{"phase", "runtime", "shared_result_id", res.id, "payload_kind", env.Kind, "type_name", env.TypeName}
	})
}

//nolint:gocyclo // intrinsically long state machine; refactoring would hurt clarity
func (c *Cache) DebugEGraphSnapshot() *EGraphDebugSnapshot {
	read := c.readGraphAs(workOther)
	defer read.Unlock()

	snap := &EGraphDebugSnapshot{
		OfferOwners:        c.debugOfferOwnersLocked(),
		TraceFormatVersion: egraphTraceFormatV1,
		BootID:             c.traceBootID,
		CapturedAtSeq:      atomic.LoadUint64(&c.traceSeq),
		CapturedAtTime:     time.Now().UTC().Format(time.RFC3339Nano),
	}

	resultIDs := make([]sharedResultID, 0, len(c.resultsByID))
	for resultID := range c.resultsByID {
		resultIDs = append(resultIDs, resultID)
	}
	slices.Sort(resultIDs)
	for _, resultID := range resultIDs {
		res := c.resultsByID[resultID]
		if res == nil {
			continue
		}
		depIDs := make([]uint64, 0, len(res.deps))
		for _, depID := range res.deps {
			depIDs = append(depIDs, uint64(depID))
		}
		slices.Sort(depIDs)
		outputEqIDs := make([]uint64, 0, c.resultOutputEqClasses.Size(resultID))
		for outputEqID := range c.outputEqClassesForResultLocked(resultID) {
			outputEqIDs = append(outputEqIDs, uint64(outputEqID))
		}
		slices.Sort(outputEqIDs)
		links := res.loadSnapshotOwnerLinks()
		slices.SortFunc(links, func(a, b PersistedSnapshotRefLink) int {
			switch {
			case a.RefKey < b.RefKey:
				return -1
			case a.RefKey > b.RefKey:
				return 1
			case a.Role < b.Role:
				return -1
			case a.Role > b.Role:
				return 1
			default:
				return 0
			}
		})
		state := res.loadPayloadState()
		typeName := sharedResultObjectTypeName(res, state)
		if typeName == "" && state.self != nil && state.self.Type() != nil {
			typeName = state.self.Type().Name()
		}

		payloadState := "uninitialized"
		switch {
		case state.persistedEnvelope != nil && !state.hasValue:
			payloadState = "imported_lazy_envelope"
		case state.hasValue && state.self == nil:
			payloadState = "nil"
		case state.hasValue:
			payloadState = "materialized"
		}

		snap.Results = append(snap.Results, EGraphDebugResult{
			SharedResultID:             uint64(res.id),
			OutputEqClassIDs:           outputEqIDs,
			RecordType:                 handleString(res.recordType),
			Description:                handleString(res.description),
			TypeName:                   typeName,
			IncomingOwnershipCount:     res.incomingOwnershipCount.Load(),
			HasValue:                   state.hasValue,
			PayloadState:               payloadState,
			HasPersistedEdge:           c.persistedEdgesByResult[res.id].resultID != 0,
			PersistedEdgeUnpruneable:   c.persistedEdgesByResult[res.id].unpruneable,
			PersistedEdgeExpiresAtUnix: c.persistedEdgesByResult[res.id].expiresAtUnix,
			Replacements:               res.replacements,
			Indexed:                    len(res.recipeKeys) > 0,
			ExplicitDeps:               depIDs,
			HeldDependencyResults:      len(res.deps),
			SnapshotLinks:              links,
			FromImage:                  fromImageLocked(res),
		})
	}

	termIDs := make([]egraphTermID, 0, len(c.egraphTerms))
	for termID := range c.egraphTerms {
		termIDs = append(termIDs, termID)
	}
	slices.Sort(termIDs)
	for _, termID := range termIDs {
		term := c.egraphTerms[termID]
		if term == nil {
			continue
		}
		inputEqIDs := make([]uint64, 0, len(term.inputEqIDs))
		for _, in := range term.inputEqIDs {
			inputEqIDs = append(inputEqIDs, uint64(in))
		}
		snap.Terms = append(snap.Terms, EGraphDebugTerm{
			TermID:     uint64(term.id),
			SelfDigest: term.selfDigest.String(),
			InputEqIDs: inputEqIDs,
			TermDigest: term.termDigest,
			OutputEqID: uint64(term.outputEqID),
		})
	}

	for _, resultID := range resultIDs {
		assocTermIDs := make([]egraphTermID, 0, len(c.termIDsForResultLocked(resultID)))
		for termID := range c.termIDsForResultLocked(resultID) {
			assocTermIDs = append(assocTermIDs, termID)
		}
		if len(assocTermIDs) == 0 {
			continue
		}
		slices.Sort(assocTermIDs)
		for _, termID := range assocTermIDs {
			inputProvenance := make([]EGraphDebugInputProvenance, 0, len(c.termInputProvenance[termID]))
			for _, input := range c.termInputProvenance[termID] {
				inputProvenance = append(inputProvenance, EGraphDebugInputProvenance{
					Kind: input.String(),
				})
			}
			snap.ResultTerms = append(snap.ResultTerms, EGraphDebugResultTerm{
				SharedResultID:  uint64(resultID),
				TermID:          uint64(termID),
				InputProvenance: inputProvenance,
			})
		}
	}

	digests := make([]string, 0, len(c.egraphDigestToClass))
	for dig := range c.egraphDigestToClass {
		digests = append(digests, dig)
	}
	slices.Sort(digests)
	classMembers := make(map[eqClassID][]string)
	for _, dig := range digests {
		root := c.findEqClassLocked(c.egraphDigestToClass[dig])
		snap.Digests = append(snap.Digests, EGraphDebugDigestMapping{
			Digest:    dig,
			EqClassID: uint64(root),
		})
		classMembers[root] = append(classMembers[root], dig)
	}
	classIDs := make([]eqClassID, 0, len(classMembers))
	for classID := range classMembers {
		classIDs = append(classIDs, classID)
	}
	slices.Sort(classIDs)
	for _, classID := range classIDs {
		members := append([]string(nil), classMembers[classID]...)
		slices.Sort(members)
		snap.EqClasses = append(snap.EqClasses, EGraphDebugEqClass{
			EqClassID: uint64(classID),
			Digests:   members,
		})
	}

	return snap
}

type cacheDebugCallDigests struct {
	recipeDigest              string
	recipeDigestErr           string
	contentPreferredDigest    string
	contentPreferredDigestErr string
	inputDigests              []string
	inputDigestsErr           string
}

func (c *Cache) debugResultCallDigests() map[*ResultCall]cacheDebugCallDigests {
	read := c.readGraphAs(workOther)
	frames := make(map[*ResultCall]cacheDebugCallDigests, len(c.resultsByID))
	for _, res := range c.resultsByID {
		if frame := res.loadResultCall(); frame != nil {
			frames[frame] = cacheDebugCallDigests{}
		}
	}
	read.Unlock()

	// Digest reconstruction can acquire egraphMu, so it must finish before
	// the streamed snapshot holds that lock. These diagnostic observations
	// precede the graph capture; the map is keyed by the exact immutable frame.
	for frame := range frames {
		var observed cacheDebugCallDigests
		if dig, err := frame.deriveRecipeDigest(c); err == nil {
			observed.recipeDigest = dig.String()
		} else {
			observed.recipeDigestErr = err.Error()
		}
		if dig, err := frame.deriveContentPreferredDigest(c); err == nil {
			observed.contentPreferredDigest = dig.String()
		} else {
			observed.contentPreferredDigestErr = err.Error()
		}
		if digs, err := frame.inputs(c); err == nil {
			observed.inputDigests = make([]string, 0, len(digs))
			for _, dig := range digs {
				observed.inputDigests = append(observed.inputDigests, dig.String())
			}
		} else {
			observed.inputDigestsErr = err.Error()
		}
		frames[frame] = observed
	}
	return frames
}

// debugWarmCompleteParts reads every entry's complete parts from its current
// record. Reading them captures the record, which needs the graph lock free,
// so it runs before the streamed snapshot holds that lock; the snapshot reads
// them back only while that capture still describes the entry's value.
//
// A debug read never makes an entry collectible: it captures only owned
// rows, and adds no lasting ownership. If a concurrent release drops the last
// owner during its capture, the capture's normal cleanup may collect the
// entry, as any capture would. An entry nothing owns is not read: the
// snapshot reports its settled parts as partial.
func (c *Cache) debugWarmCompleteParts(ctx context.Context) {
	read := c.readGraphAs(workOther)
	rows := make([]*sharedResult, 0, len(c.resultsByID))
	for _, res := range c.resultsByID {
		if res.incomingOwnershipCount.Load() > 0 && !res.noValueLocked() {
			rows = append(rows, res)
		}
	}
	read.Unlock()
	for _, res := range rows {
		c.completePartKeys(ctx, res)
	}
}

// debugPartsLocked is what the snapshot reports of res's parts and its Cloud
// holding. Requires egraphMu.
func debugPartsLocked(res *sharedResult) (complete []string, partial bool, offered []string, holding *CacheDebugCloudHolding) {
	complete, current := completePartKeysCoverageLocked(res)
	partial = !current && !res.noValueLocked()
	for key := range res.partOffersLocked() {
		offered = append(offered, key)
	}
	slices.Sort(offered)
	if key, h := res.cloudHoldingLocked(); h != nil {
		holding = &CacheDebugCloudHolding{Number: key.Number, Stored: !h.is(heldUnstored), ExpiresAtUnix: h.expiresAtUnix}
	}
	return complete, partial, offered, holding
}

//nolint:gocyclo // intrinsically long state machine; refactoring would hurt clarity
func (c *Cache) WriteDebugCacheSnapshot(w io.Writer) error {
	callDigests := c.debugResultCallDigests()
	c.debugWarmCompleteParts(context.Background())
	sessionResults := c.debugSessionResultsSnapshot()
	c.callsMu.Lock()
	readHold := c.readGraphAs(workOther)
	defer readHold.Unlock()
	defer c.callsMu.Unlock()

	bw := bufio.NewWriterSize(w, 128<<10)

	writeValue := func(v any) error {
		bs, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = bw.Write(bs)
		return err
	}

	topFieldCount := 0
	writeField := func(name string) error {
		if topFieldCount > 0 {
			if _, err := bw.WriteString(","); err != nil {
				return err
			}
		}
		topFieldCount++
		if err := writeValue(name); err != nil {
			return err
		}
		_, err := bw.WriteString(":")
		return err
	}

	writeArrayField := func(name string, writeElems func(func(any) error) error) error {
		if err := writeField(name); err != nil {
			return err
		}
		if _, err := bw.WriteString("["); err != nil {
			return err
		}
		elemCount := 0
		if err := writeElems(func(v any) error {
			if elemCount > 0 {
				if _, err := bw.WriteString(","); err != nil {
					return err
				}
			}
			elemCount++
			return writeValue(v)
		}); err != nil {
			return err
		}
		_, err := bw.WriteString("]")
		return err
	}

	if _, err := bw.WriteString("{"); err != nil {
		return err
	}
	if err := writeField("offer_owners"); err != nil {
		return err
	}
	if err := writeValue(c.debugOfferOwnersLocked()); err != nil {
		return err
	}
	if err := writeField("trace_format_version"); err != nil {
		return err
	}
	if err := writeValue(egraphTraceFormatV1); err != nil {
		return err
	}
	if err := writeField("boot_id"); err != nil {
		return err
	}
	if err := writeValue(c.traceBootID); err != nil {
		return err
	}
	if err := writeField("engine_instance"); err != nil {
		return err
	}
	if err := writeValue(c.engineInstanceID); err != nil {
		return err
	}
	if err := writeField("captured_at_seq"); err != nil {
		return err
	}
	if err := writeValue(atomic.LoadUint64(&c.traceSeq)); err != nil {
		return err
	}
	if err := writeField("captured_at_time"); err != nil {
		return err
	}
	if err := writeValue(time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if err := writeArrayField("session_results", func(writeElem func(any) error) error {
		for _, sessionResult := range sessionResults {
			if err := writeElem(sessionResult); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	resultIDs := make([]sharedResultID, 0, len(c.resultsByID))
	for resultID := range c.resultsByID {
		resultIDs = append(resultIDs, resultID)
	}
	slices.Sort(resultIDs)

	resultIndexDigests := slices.Sorted(c.egraphResultsByDigest.Digests())
	indexedDigestsByResult := make(map[sharedResultID][]string, len(resultIDs))
	for _, dig := range resultIndexDigests {
		for resultID := range c.egraphResultsByDigest.Items(dig) {
			indexedDigestsByResult[resultID] = append(indexedDigestsByResult[resultID], dig)
		}
	}

	if err := writeArrayField("results", func(writeElem func(any) error) error {
		for _, resultID := range resultIDs {
			res := c.resultsByID[resultID]
			if res == nil {
				continue
			}

			depIDs := make([]uint64, 0, len(res.deps))
			for _, depID := range res.deps {
				depIDs = append(depIDs, uint64(depID))
			}
			slices.Sort(depIDs)

			outputEqIDs := make([]uint64, 0, c.resultOutputEqClasses.Size(resultID))
			for outputEqID := range c.outputEqClassesForResultLocked(resultID) {
				outputEqIDs = append(outputEqIDs, uint64(outputEqID))
			}
			slices.Sort(outputEqIDs)

			links := res.loadSnapshotOwnerLinks()
			slices.SortFunc(links, func(a, b PersistedSnapshotRefLink) int {
				switch {
				case a.RefKey < b.RefKey:
					return -1
				case a.RefKey > b.RefKey:
					return 1
				case a.Role < b.Role:
					return -1
				case a.Role > b.Role:
					return 1
				default:
					return 0
				}
			})
			state := res.loadPayloadState()
			typeName := sharedResultObjectTypeName(res, state)
			if typeName == "" && state.self != nil && state.self.Type() != nil {
				typeName = state.self.Type().Name()
			}

			payloadState := "uninitialized"
			switch {
			case state.persistedEnvelope != nil && !state.hasValue:
				payloadState = "imported_lazy_envelope"
			case state.hasValue && state.self == nil:
				payloadState = "nil"
			case state.hasValue:
				payloadState = "materialized"
			}

			frame := res.loadResultCall()
			observed, found := callDigests[frame]
			// Written as JSON, a call the frame names inline is written
			// once for every path to it (ResultCall.inlineCallBytes): a
			// frame a save would leave out for that is left out here too
			// (ResultCallTooLarge), and its digests still say what it is.
			writtenFrame := frame
			frameTooLarge := frame.inlineCallBytes(maxSavedInlineCallBytes) > maxSavedInlineCallBytes
			if frameTooLarge {
				writtenFrame = nil
			}
			if frame != nil && !found {
				// Do not reconstruct a new frame while holding egraphMu.
				const unavailable = "result call added or replaced during debug snapshot preparation"
				observed.recipeDigestErr = unavailable
				observed.contentPreferredDigestErr = unavailable
				observed.inputDigestsErr = unavailable
			}

			assocTermIDs := make([]uint64, 0, len(c.termIDsForResultLocked(resultID)))
			for termID := range c.termIDsForResultLocked(resultID) {
				assocTermIDs = append(assocTermIDs, uint64(termID))
			}
			slices.Sort(assocTermIDs)

			persistedEnvelopeKind := ""
			persistedEnvelopeTypeName := ""
			if state.persistedEnvelope != nil {
				persistedEnvelopeKind = state.persistedEnvelope.Kind
				persistedEnvelopeTypeName = state.persistedEnvelope.TypeName
			}
			completeParts, completePartsPartial, offeredParts, cloudHolding := debugPartsLocked(res)

			if err := writeElem(CacheDebugResult{
				ValueState: func() any {
					if value, ok := UnwrapAs[interface{ CacheDebugValue() any }](state.self); ok {
						return value.CacheDebugValue()
					}
					return nil
				}(),
				EGraphDebugResult: EGraphDebugResult{
					SharedResultID:             uint64(res.id),
					OutputEqClassIDs:           outputEqIDs,
					RecordType:                 handleString(res.recordType),
					Description:                handleString(res.description),
					TypeName:                   typeName,
					IncomingOwnershipCount:     res.incomingOwnershipCount.Load(),
					HasValue:                   state.hasValue,
					PayloadState:               payloadState,
					HasPersistedEdge:           c.persistedEdgesByResult[res.id].resultID != 0,
					PersistedEdgeUnpruneable:   c.persistedEdgesByResult[res.id].unpruneable,
					PersistedEdgeExpiresAtUnix: c.persistedEdgesByResult[res.id].expiresAtUnix,
					Replacements:               res.replacements,
					Indexed:                    len(res.recipeKeys) > 0,
					ExplicitDeps:               depIDs,
					HeldDependencyResults:      len(res.deps),
					SnapshotLinks:              links,
					FromImage:                  fromImageLocked(res),
				},
				ResultCall:                            writtenFrame,
				ResultCallTooLarge:                    frameTooLarge,
				ResultCallRecipeDigest:                observed.recipeDigest,
				ResultCallRecipeDigestError:           observed.recipeDigestErr,
				ResultCallContentPreferredDigest:      observed.contentPreferredDigest,
				ResultCallContentPreferredDigestError: observed.contentPreferredDigestErr,
				ResultCallInputDigests:                observed.inputDigests,
				ResultCallInputDigestsError:           observed.inputDigestsErr,
				AssociatedTermIDs:                     assocTermIDs,
				IndexedDigests:                        append([]string(nil), indexedDigestsByResult[resultID]...),
				ExpiresAtUnix:                         res.expiresAtUnix,
				CreatedAtUnixNano:                     state.createdAtUnixNano,
				LastUsedAtUnixNano:                    state.lastUsedAtUnixNano,
				CacheUsageSizeByIdentity: func() map[string]int64 {
					if len(res.cacheUsageSizeByIdentity) == 0 {
						return nil
					}
					cp := make(map[string]int64, len(res.cacheUsageSizeByIdentity))
					for identity, sizeBytes := range res.cacheUsageSizeByIdentity {
						cp[identity] = sizeBytes
					}
					return cp
				}(),
				PersistedEnvelopeKind:     persistedEnvelopeKind,
				PersistedEnvelopeTypeName: persistedEnvelopeTypeName,
				CompleteParts:             completeParts,
				CompletePartsPartial:      completePartsPartial,
				OfferedParts:              offeredParts,
				CloudHolding:              cloudHolding,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if err := writeArrayField("result_digest_indexes", func(writeElem func(any) error) error {
		for _, dig := range resultIndexDigests {
			if !c.egraphResultsByDigest.Has(dig) {
				continue
			}
			indexedResultIDs := make([]uint64, 0, c.egraphResultsByDigest.Size(dig))
			for resultID := range c.egraphResultsByDigest.Items(dig) {
				indexedResultIDs = append(indexedResultIDs, uint64(resultID))
			}
			slices.Sort(indexedResultIDs)
			if err := writeElem(CacheDebugResultDigestIndex{
				Digest:          dig,
				SharedResultIDs: indexedResultIDs,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	termIDs := make([]egraphTermID, 0, len(c.egraphTerms))
	for termID := range c.egraphTerms {
		termIDs = append(termIDs, termID)
	}
	slices.Sort(termIDs)
	if err := writeArrayField("terms", func(writeElem func(any) error) error {
		for _, termID := range termIDs {
			term := c.egraphTerms[termID]
			if term == nil {
				continue
			}
			inputEqIDs := make([]uint64, 0, len(term.inputEqIDs))
			for _, in := range term.inputEqIDs {
				inputEqIDs = append(inputEqIDs, uint64(in))
			}
			if err := writeElem(EGraphDebugTerm{
				TermID:     uint64(term.id),
				SelfDigest: term.selfDigest.String(),
				InputEqIDs: inputEqIDs,
				TermDigest: term.termDigest,
				OutputEqID: uint64(term.outputEqID),
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if err := writeArrayField("result_terms", func(writeElem func(any) error) error {
		for _, resultID := range resultIDs {
			assocTermIDs := make([]egraphTermID, 0, len(c.termIDsForResultLocked(resultID)))
			for termID := range c.termIDsForResultLocked(resultID) {
				assocTermIDs = append(assocTermIDs, termID)
			}
			if len(assocTermIDs) == 0 {
				continue
			}
			slices.Sort(assocTermIDs)
			for _, termID := range assocTermIDs {
				inputProvenance := make([]EGraphDebugInputProvenance, 0, len(c.termInputProvenance[termID]))
				for _, input := range c.termInputProvenance[termID] {
					inputProvenance = append(inputProvenance, EGraphDebugInputProvenance{Kind: input.String()})
				}
				if err := writeElem(EGraphDebugResultTerm{
					SharedResultID:  uint64(resultID),
					TermID:          uint64(termID),
					InputProvenance: inputProvenance,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}

	digests := make([]string, 0, len(c.egraphDigestToClass))
	for dig := range c.egraphDigestToClass {
		digests = append(digests, dig)
	}
	slices.Sort(digests)
	classMembers := make(map[eqClassID][]string)
	if err := writeArrayField("digests", func(writeElem func(any) error) error {
		for _, dig := range digests {
			root := c.findEqClassLocked(c.egraphDigestToClass[dig])
			classMembers[root] = append(classMembers[root], dig)
			if err := writeElem(EGraphDebugDigestMapping{
				Digest:    dig,
				EqClassID: uint64(root),
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	classIDs := make([]eqClassID, 0, len(classMembers))
	for classID := range classMembers {
		classIDs = append(classIDs, classID)
	}
	slices.Sort(classIDs)
	if err := writeArrayField("eq_classes", func(writeElem func(any) error) error {
		for _, classID := range classIDs {
			members := append([]string(nil), classMembers[classID]...)
			slices.Sort(members)
			if err := writeElem(EGraphDebugEqClass{
				EqClassID: uint64(classID),
				Digests:   members,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if len(c.ongoingCalls) > 0 {
		if err := writeArrayField("ongoing_calls", func(writeElem func(any) error) error {
			keys := make([]callConcurrencyKeys, 0, len(c.ongoingCalls))
			for key := range c.ongoingCalls {
				keys = append(keys, key)
			}
			slices.SortFunc(keys, func(a, b callConcurrencyKeys) int {
				switch {
				case a.callKey < b.callKey:
					return -1
				case a.callKey > b.callKey:
					return 1
				case a.concurrencyKey < b.concurrencyKey:
					return -1
				case a.concurrencyKey > b.concurrencyKey:
					return 1
				default:
					return 0
				}
			})
			for _, key := range keys {
				call := c.ongoingCalls[key]
				if call == nil {
					continue
				}
				// The callback records its error before closing waitCh, without
				// callsMu, so read it only after receiving from waitCh. Its
				// result is published without callsMu too, while the call is
				// still listed here; a published result is in "results".
				completed := false
				var callErr error
				select {
				case <-call.waitCh:
					completed = true
					callErr = call.err
				default:
				}
				entry := CacheDebugOngoingCall{
					CallKey:        key.callKey,
					ConcurrencyKey: key.concurrencyKey,
					Waiters:        call.waiters,
					IsPersistable:  call.isPersistable.Load(),
					TTLSeconds:     call.ttlSeconds,
					Completed:      completed,
				}
				if callErr != nil {
					entry.Error = callErr.Error()
				}
				if err := writeElem(entry); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	if len(c.ongoingArbitraryCalls) > 0 {
		if err := writeArrayField("ongoing_arbitrary_calls", func(writeElem func(any) error) error {
			keys := make([]string, 0, len(c.ongoingArbitraryCalls))
			for key := range c.ongoingArbitraryCalls {
				keys = append(keys, key)
			}
			slices.Sort(keys)
			for _, key := range keys {
				call := c.ongoingArbitraryCalls[key]
				if call == nil {
					continue
				}
				completed := false
				select {
				case <-call.waitCh:
					completed = true
				default:
				}
				entry := CacheDebugArbitraryCall{
					CallKey:           key,
					Waiters:           call.waiters,
					OwnerSessionCount: call.ownerSessionCount,
					Completed:         completed,
					HasValue:          call.value != nil,
				}
				if call.value != nil {
					entry.ValueType = fmt.Sprintf("%T", call.value)
				}
				if call.err != nil {
					entry.Error = call.err.Error()
				}
				if err := writeElem(entry); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	if len(c.completedArbitraryCalls) > 0 {
		if err := writeArrayField("completed_arbitrary_calls", func(writeElem func(any) error) error {
			keys := make([]string, 0, len(c.completedArbitraryCalls))
			for key := range c.completedArbitraryCalls {
				keys = append(keys, key)
			}
			slices.Sort(keys)
			for _, key := range keys {
				call := c.completedArbitraryCalls[key]
				if call == nil {
					continue
				}
				entry := CacheDebugArbitraryCall{
					CallKey:           key,
					Waiters:           call.waiters,
					OwnerSessionCount: call.ownerSessionCount,
					Completed:         true,
					HasValue:          call.value != nil,
				}
				if call.value != nil {
					entry.ValueType = fmt.Sprintf("%T", call.value)
				}
				if call.err != nil {
					entry.Error = call.err.Error()
				}
				if err := writeElem(entry); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	if _, err := bw.WriteString("}"); err != nil {
		return err
	}
	return bw.Flush()
}
