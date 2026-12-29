package dagui

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"sort"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/engine/agentcontrol"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
)

// LLMTokenMetricNames are the metrics LLMTokenMetrics sums: all a cost or
// token total needs, e.g. for a history that skips the rest of its metrics.
var LLMTokenMetricNames = []string{
	telemetry.LLMInputTokens, telemetry.LLMOutputTokens,
	telemetry.LLMInputTokensCacheReads, telemetry.LLMInputTokensCacheWrites,
}

// LLMTokenMetrics tracks token usage across all LLM calls.
//
// Aggregate runs on the UI goroutine (metric export is dispatched there), while
// Snapshot is read from other goroutines (e.g. the CLI's LLM session driving
// the status line), so access to ByModel is guarded by mu.
type LLMTokenMetrics struct {
	mu sync.Mutex
	// ByModel maps a model name to its accumulated token metrics.
	ByModel map[string]*LLMModelMetrics
	// gaugeValues stores the last value seen for each metric series. LLM token
	// instruments are gauges that providers record with cumulative per-request
	// values while streaming; keeping deltas between last values prevents repeat
	// metric exports from being counted as new spend. Each request is a series
	// of its own (telemetryattrs.LLMRequestIDAttr), so the values are kept for
	// the most recently updated series only; see llmGaugeValues.
	gaugeValues llmGaugeValues
}

// llmGaugeSeriesLimit bounds how many series llmGaugeValues remembers per
// generation. A request's series is exported only while the request streams
// (every metric pipeline uses delta temporality), so only the series of the
// requests in flight need remembering; the bound is far above any count of
// concurrent requests.
const llmGaugeSeriesLimit = 4096

// llmGaugeValues remembers the last value of each recently updated gauge
// series, in two generations: when the current one fills up, it becomes the
// previous one and the oldest is forgotten. A series updated in either
// generation moves to the current one, so only series left untouched for a
// whole generation are forgotten, and memory stays bounded however long a
// session runs and however many requests it makes.
type llmGaugeValues struct {
	current, previous map[string]int64
}

func (g *llmGaugeValues) swap(key string, value int64) (prev int64, seen bool) {
	if prev, seen = g.current[key]; !seen {
		if prev, seen = g.previous[key]; seen {
			delete(g.previous, key)
		}
		if len(g.current) >= llmGaugeSeriesLimit {
			g.previous, g.current = g.current, nil
		}
		if g.current == nil {
			g.current = make(map[string]int64)
		}
	}
	g.current[key] = value
	return prev, seen
}

// Snapshot returns a copy of the per-model metrics safe to read from any
// goroutine.
func (m *LLMTokenMetrics) Snapshot() []LLMModelMetrics {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]LLMModelMetrics, 0, len(m.ByModel))
	for _, v := range m.ByModel {
		out = append(out, *v)
	}
	return out
}

// LLMModelMetrics tracks token usage for a specific model.
type LLMModelMetrics struct {
	Model             string
	Provider          string
	InputTokens       int64
	OutputTokens      int64
	CachedTokenReads  int64
	CachedTokenWrites int64
}

// Aggregate adds the metrics from a data point to the running totals, keyed by
// the point's "model" attribute. Points without a model attribute are ignored.
func (m *LLMTokenMetrics) Aggregate(metricName string, point metricdata.DataPoint[int64]) {
	var model, provider string
	modelAttr, hasModel := point.Attributes.Value(attribute.Key("model"))
	providerAttr, hasProvider := point.Attributes.Value(attribute.Key("provider"))

	if !hasModel {
		return // Skip if no model attribute.
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	model = modelAttr.AsString()
	if hasProvider {
		provider = providerAttr.AsString()
	}

	if m.ByModel == nil {
		m.ByModel = make(map[string]*LLMModelMetrics)
	}
	// The series is the metric and all the point's attributes, the request ID
	// included: one request's cumulative values, however many exports carry
	// them.
	seriesKey := metricName + "|" + point.Attributes.Encoded(attribute.DefaultEncoder())
	prev, seen := m.gaugeValues.swap(seriesKey, point.Value)

	delta := point.Value
	if seen {
		if point.Value >= prev {
			delta = point.Value - prev
		} else {
			// Treat a lower value for the same series as a fresh baseline rather
			// than subtracting from already-reported spend. Before points carried
			// a request ID, every request of a span shared one series, and a
			// lower value meant a new request; an engine that old still sends
			// them.
			delta = point.Value
		}
	}
	if delta == 0 {
		return
	}

	metrics, ok := m.ByModel[model]
	if !ok {
		metrics = &LLMModelMetrics{
			Model:    model,
			Provider: provider,
		}
		m.ByModel[model] = metrics
	} else if metrics.Provider == "" && provider != "" {
		metrics.Provider = provider
	}

	switch metricName {
	case telemetry.LLMInputTokens:
		metrics.InputTokens += delta
	case telemetry.LLMOutputTokens:
		metrics.OutputTokens += delta
	case telemetry.LLMInputTokensCacheReads:
		metrics.CachedTokenReads += delta
	case telemetry.LLMInputTokensCacheWrites:
		metrics.CachedTokenWrites += delta
	}
}

type DB struct {
	PrimarySpan SpanID
	PrimaryLogs map[SpanID][]sdklog.Record
	// PrimaryLogsOnDemand stops PrimaryLogs from buffering the primary
	// span's output as it streams in: a frontend reading display text on
	// demand fetches the primary output once, at exit, instead.
	PrimaryLogsOnDemand bool
	// PrimaryLogsOnly makes the DB keep the text of the primary span's logs
	// alone, for a frontend that prints nothing else (--silent): text routed
	// to any other span is dropped as it arrives, and text naming a digest
	// whose creator has not arrived is not parked for it. That is exact when
	// the primary span is one the CLI started itself, which is never the
	// creator of a digest (see routeLog), as in a live session; not in a
	// trace replayed from its store, whose primary span may be one. Semantic
	// records are still ingested.
	PrimaryLogsOnly bool

	// PartialTrace marks a DB holding only part of a trace, loaded in parts
	// by span. A row's waiting is then computed only once its whole subtree
	// is loaded, as the trace's stream reported it (see UpdateRowWaits). A
	// span imported from a stream that marks it partial
	// (telemetryattrs.UIPartialAttr) sets it.
	PartialTrace bool

	// KeepRunningSpans disables the root-end cancellation sweep for readers
	// that manage completion themselves. A scoped inspection can combine
	// several traces and receive updates long after one of their roots ends.
	KeepRunningSpans bool

	Epoch, End time.Time

	Spans    *OrderedSet[SpanID, *Span]
	RootSpan *Span

	Resources map[attribute.Distinct]*resource.Resource

	Calls map[string]*callpbv1.Call

	// Intervals holds the spans seen for each call digest, one per distinct
	// start time (a later span with the same start time replaces the
	// earlier), in no particular order. Usually there's just the one, so
	// it's a slice rather than a map keyed on start time.
	Intervals map[string][]*Span

	CreatorSpans map[string]*SpanSet

	// Map of call digest -> metric name -> data points. Only the latest
	// point of each metric is kept (see exportDataPoints).
	// NOTE: this is hard coded for Gauge int64 metricdata essentially right now,
	// needs generalization as more metric types get added
	MetricsByCall map[string]map[string][]metricdata.DataPoint[int64]
	MetricsBySpan map[SpanID]map[string][]metricdata.DataPoint[int64]

	// LLMTokenMetrics aggregates LLM token usage across all spans/models, used
	// to drive the status line's cost/context display.
	LLMTokenMetrics *LLMTokenMetrics

	// updatedSpans lists the spans that have been updated since the last
	// sync, which includes any parent spans whose overall active time intervals
	// or status were modified via a child or linked span, in the order they
	// were first updated. Span.updateQueued marks membership.
	//
	// Only a DB serving a remote frontend (WithUpdateTracking) keeps it, since
	// only UpdatedSnapshots drains it; anywhere else it would end up holding
	// every span.
	updatedSpans []*Span

	// seenSpans keeps track of which spans have been observed via
	// UpdatedSnapshots so that we can know whether we need to send them when we
	// finally see them. Nil unless tracked.
	seenSpans map[SpanID]struct{}

	// namesFromLog holds span names updated by span.name log records. A
	// span name can change while the span is live. The OTel SDK's start
	// snapshot cannot carry that later mutation, so a semantic log record
	// keeps the latest name authoritative over repeated frozen live
	// snapshots, until the completed span arrives with its final name.
	namesFromLog map[SpanID]string

	// toolArgsJSON holds the JSON arguments streamed by the display spans of
	// tool calls that render from their arguments (see ingestToolArgs).
	toolArgsJSON map[SpanID]*toolArgsJSON

	// spanCalls caches Span.Call and Span.Base for the spans that have been
	// asked (mostly rendered ones), rather than every span carrying room for
	// them. addCall invalidates provisional entries.
	spanCalls map[*Span]spanCalls

	// names interns span names, which repeat heavily: a dagql call span is
	// named for its Type.field.
	names map[string]string
	// digests interns call digests (see intern.go).
	digests digestTable
	// attrPairs shares low-cardinality span attributes (see shareAttrPairs).
	attrPairs map[[2]string]*spanAttribute

	// unsentAncestors holds ancestors of surfaced spans (see
	// Span.IsSurfacedKind) that UpdatedSnapshots needed to send but couldn't,
	// because they hadn't been received yet; they're sent once they arrive.
	unsentAncestors map[SpanID]struct{}

	pendingResumeOutputs map[resumeOutputKey]*SpanSet
	pendingLogsByOutput  map[resumeOutputKey][]sdklog.Record
	resolvedLogsBySpan   map[SpanID][]sdklog.Record

	// pendingHasLogs holds the spans that logs arrived for before they did
	// (see noteHasLogs).
	pendingHasLogs map[SpanID]struct{}

	// mutations counts span adds and updates. Derived-view memos (e.g. the
	// per-span test views and surfaced checks) key on it so a cached result is
	// reused across the many reads of a single render frame but never survives
	// new span data.
	mutations uint64

	// breakdowns memoizes Span.TimeBreakdown for the rows rendered since
	// the DB last changed, at mutation count breakdownsAt, and
	// blockerLabels the labels they name their blockers by.
	breakdowns    map[*Span]breakdownMemo
	blockerLabels map[*Span]string
	breakdownsAt  uint64

	// The surfacing memos below key on BOTH db.mutations and the root the walk
	// was relative to (see surfaceRoot): a zoom change doesn't bump mutations,
	// so without the root in the key a render zoomed to one span would be
	// served the tree built for another. Checks, generators and services keep
	// a memo per root (surfacedTreeMemo), since tool-call rows ask about their
	// own subtrees in the same frame; the rest are single-entry.
	surfacedChecks surfacedTreeMemo[CheckNode]

	surfacedConversation     []*MessageNode
	surfacedConversationAt   uint64
	surfacedConversationRoot SpanID
	surfacedConversationInit bool

	// The agent-scoped conversation gets a memo slot of its own rather than
	// sharing the one above: both are consulted on the same render (the
	// roster scopes the live tree while the report stays zoom-scoped), and a
	// single slot keyed by root would make them evict each other every frame.
	agentConversation     []*MessageNode
	agentConversationAt   uint64
	agentConversationID   string
	agentConversationInit bool

	surfacedGenerators surfacedTreeMemo[GeneratorNode]

	surfacedServices surfacedTreeMemo[ServiceNode]

	serviceDisplays     []*Span
	serviceDisplaysAt   uint64
	serviceDisplaysRoot SpanID
	serviceDisplaysInit bool

	// The agent roster is session-wide rather than zoom-relative (see
	// DB.Agents: an agent born inside a module call is precisely what the
	// roster exists to surface). Unlike the surfacing memos above it does
	// not key on db.mutations: it keys on agentsGen, which only bumps when
	// something the roster is built from changes, plus the live trace ID.
	agents          []*AgentNode
	agentsAt        uint64
	agentsLive      TraceID
	agentsInit      bool
	agentsGen       uint64
	agentSpans      agentSpanIndex
	agentControl    agentcontrol.Index
	agentControlErr error
	// agentAncestryGaps are the not-yet-received spans the last roster
	// build's ancestry walks ended at (see DB.agentParent).
	agentAncestryGaps map[SpanID]struct{}

	// kindSpans indexes the spans the whole-trace surfacing scans look for
	// (see isIndexedKind), so they don't read every span on every rebuild.
	kindSpans *SpanSet

	// runningSpans holds every span that's running or has running effects
	// (Span.IsRunningOrEffectsRunning), and maybe some that no longer are:
	// a lazy RowsView works out which collapsed rows hold running work from
	// these (see spanWalker.runningEdges).
	runningSpans map[*Span]struct{}

	// revealers maps each revealed span to the spans that reveal it, the
	// reverse of Span.RevealedSpans.
	revealers map[*Span]*SpanSet

	// Rewinds are session-wide for the same reason as the roster, and their
	// memo doubles as the superseded-message index (see DB.Rewinds).
	rewinds     []*Rewind
	superseded  map[SpanID]*Rewind
	rewindsAt   uint64
	rewindsInit bool

	testIndex *TestIndex

	// rowWaits is what UpdateRowWaits keeps between updates; nil until the
	// first.
	rowWaits *rowWaitsState

	// tracked marks a DB that serves a remote frontend (see
	// WithUpdateTracking): only it keeps updatedSpans and seenSpans.
	tracked bool

	// fold is the stub table of a DB that folds the spans it doesn't
	// render (WithFold); nil for a DB that keeps every span.
	fold *Fold
}

// DBOption configures a DB built by NewDB.
type DBOption func(*DB)

// WithUpdateTracking builds a DB that serves a remote frontend through
// UpdatedSnapshots and RemainingSnapshots, such as dagger.io's per-viewer
// DBs: it remembers which spans changed since the last UpdatedSnapshots
// (updatedSpans) and which spans the frontend has seen (seenSpans).
//
// By default a DB serves only local frontends and keeps neither, as nothing
// would drain them and they'd end up holding every span of the trace;
// UpdatedSnapshots and RemainingSnapshots panic on such a DB, and
// SpanSnapshots treats every span as unsent. A folding DB (WithFold) can't
// serve a remote frontend, so the two don't combine.
func WithUpdateTracking() DBOption {
	return func(db *DB) {
		db.tracked = true
	}
}

// mustTrack panics unless the DB was built WithUpdateTracking: without it,
// what a remote frontend is sent would be silently wrong.
func (db *DB) mustTrack(method string) {
	if !db.tracked {
		panic("dagui: " + method + " needs a DB built WithUpdateTracking")
	}
}

// MutationCount reports how many span adds/updates the DB has seen, for
// callers memoizing views derived from span data (see the mutations field).
func (db *DB) MutationCount() uint64 {
	return db.mutations
}

type resumeOutputKey struct {
	TraceID TraceID
	Output  string
}

func NewDB(opts ...DBOption) *DB {
	db := &DB{
		PrimaryLogs: make(map[SpanID][]sdklog.Record),

		Spans:     newSpanIndex(),
		Resources: make(map[attribute.Distinct]*resource.Resource),

		Calls: make(map[string]*callpbv1.Call),

		Intervals: make(map[string][]*Span),

		CreatorSpans: make(map[string]*SpanSet),

		unsentAncestors: make(map[SpanID]struct{}),

		pendingResumeOutputs: make(map[resumeOutputKey]*SpanSet),
		pendingLogsByOutput:  make(map[resumeOutputKey][]sdklog.Record),
		resolvedLogsBySpan:   make(map[SpanID][]sdklog.Record),

		LLMTokenMetrics: &LLMTokenMetrics{},
	}
	for _, opt := range opts {
		opt(db)
	}
	if db.tracked {
		if db.fold != nil {
			panic("dagui: a folding DB can't serve a remote frontend (WithFold with WithUpdateTracking)")
		}
		db.seenSpans = make(map[SpanID]struct{})
	}
	return db
}

func (db *DB) seen(spanID SpanID) {
	if !db.tracked {
		return
	}
	db.seenSpans[spanID] = struct{}{}
}

// maxInternedNames bounds db.names, so a trace of uniquely named spans
// can't grow it without limit; past it, names are kept as they came.
const maxInternedNames = 1 << 14

// maxInternedNameLen skips interning long names, which are rarely repeated.
const maxInternedNameLen = 64

// internName returns a shared copy of a span name, so spans with the same
// name don't each keep their own.
func (db *DB) internName(name string) string {
	if len(name) > maxInternedNameLen {
		return name
	}
	if interned, ok := db.names[name]; ok {
		return interned
	}
	if len(db.names) >= maxInternedNames {
		return name
	}
	if db.names == nil {
		db.names = map[string]string{}
	}
	db.names[name] = name
	return name
}

func (db *DB) hasSeen(spanID SpanID) bool {
	_, seen := db.seenSpans[spanID]
	return seen
}

// UpdatedSnapshots returns the spans a remote frontend subscribed to filter
// (nil: everything) needs since the last call, and marks them seen. It
// panics unless the DB was built WithUpdateTracking.
func (db *DB) UpdatedSnapshots(filter map[SpanID]bool) []SpanSnapshot {
	db.mustTrack("UpdatedSnapshots")
	// updatedSpans is kept in insertion order, since every span update lands
	// in it; sort it by start time only here, when it's read
	updated := slices.Clone(db.updatedSpans)
	slices.SortStableFunc(updated, func(a, b *Span) int {
		return a.StartTime.Compare(b.StartTime)
	})
	notable := func(span *Span) bool {
		if !span.Received {
			// don't send along any stubs; let the client-side create its own stubs
			return false
		}
		if filter == nil || filter[span.ParentID] || filter[span.ID] {
			// include subscribed (or all) spans, and updates to spans that
			// were explicitly subscribed themselves (e.g. time-breakdown support
			// spans whose parents aren't subscribed)
			return true
		}
		if span.IsFailedOrCausedFailure() {
			// include failed spans so we can summarize them without having to
			// deep-dive.
			return true
		}
		if span.Reveal || span.RevealedSpans.Len() > 0 {
			// always include revealed spans and their parents
			return true
		}
		if span.HasProgress() || span.ProgressSpans.Len() > 0 {
			// always include progress-carrying spans and their ancestor
			// chain, so remote frontends can place them in the tree even
			// when they're deep inside unsubscribed subtrees
			return true
		}
		if span.Passthrough {
			// include any passthrough spans to ensure failures are collected.
			// the POST /query span for example never fails on its own.
			for _, child := range span.ChildSpans.Spans() {
				if child.IsFailedOrCausedFailure() {
					return true
				}
			}
		}
		return false
	}
	var snapshots []SpanSnapshot
	for _, span := range updated {
		// Always include spans that dagui surfaces regardless of where they
		// sit (see Span.IsSurfacedKind), along with their ancestor chain
		// (see below), which reveal bubbling used to take care of. Unlike
		// the rules above, this one doesn't match through Passthrough
		// parents: a surfaced span (e.g. a service instance) doesn't bring
		// its children along.
		if (span.Received && db.needsAncestors(span)) || span.Matches(notable) {
			snapshots = append(snapshots, span.Snapshot())
		}
	}
	// A surfaced span is only useful to a remote frontend if it can be placed
	// in the tree: dagui's containment and roll-up rules walk its ancestors.
	included := make(map[SpanID]bool, len(snapshots))
	for _, snapshot := range snapshots {
		included[snapshot.ID] = true
	}
	snapshots = db.appendSurfacedAncestors(snapshots, included)
	for spanID := range filter {
		span := db.Spans.Map[spanID]
		if span == nil {
			continue
		}
		if !db.hasSeen(spanID) && !included[spanID] {
			included[spanID] = true
			snapshots = append(snapshots, span.Snapshot())
		}
		for p := range span.Parents {
			if !db.hasSeen(p.ID) && !included[p.ID] {
				included[p.ID] = true
				snapshots = append(snapshots, p.Snapshot())
			}
		}
	}
	for _, snapshot := range snapshots {
		db.seen(snapshot.ID)
		if span := db.Spans.Map[snapshot.ID]; span != nil && span.Received {
			delete(db.unsentAncestors, snapshot.ID)
		}
	}
	for _, span := range db.updatedSpans {
		span.updateQueued = false
	}
	db.updatedSpans = nil
	return snapshots
}

// needsAncestors reports whether UpdatedSnapshots must forward the span along
// with any of its ancestors the frontend hasn't seen: a surfaced span, or an
// ancestor of one that couldn't be sent before it was received.
func (db *DB) needsAncestors(span *Span) bool {
	if span.IsSurfacedKind() {
		return true
	}
	_, unsent := db.unsentAncestors[span.ID]
	return unsent
}

// appendSurfacedAncestors appends, for each snapshot that needsAncestors, its
// ancestors the frontend hasn't seen and that aren't already included. An
// ancestor that hasn't been received yet is remembered instead, and sent
// (with its own ancestors) once it arrives.
func (db *DB) appendSurfacedAncestors(snapshots []SpanSnapshot, included map[SpanID]bool) []SpanSnapshot {
	for _, snapshot := range snapshots {
		span := db.Spans.Map[snapshot.ID]
		if span == nil || !db.needsAncestors(span) {
			continue
		}
		for p := range span.Parents {
			if !p.Received {
				db.unsentAncestors[p.ID] = struct{}{}
				continue
			}
			if included[p.ID] || db.hasSeen(p.ID) {
				continue
			}
			included[p.ID] = true
			snapshots = append(snapshots, p.Snapshot())
		}
	}
	return snapshots
}

func (db *DB) ImportSnapshots(snapshots []SpanSnapshot) {
	db.ImportSnapshotsContext(context.Background(), snapshots)
}

// ImportSnapshotsContext is ImportSnapshots, with a context that may mark
// the snapshots as the answer to a fold's read (FoldFill).
func (db *DB) ImportSnapshotsContext(ctx context.Context, snapshots []SpanSnapshot) {
	if db.fold != nil {
		db.fold.importSnapshots(ctx, snapshots)
		return
	}
	db.importSnapshots(snapshots)
}

func (db *DB) importSnapshots(snapshots []SpanSnapshot) {
	settle := db.deferSpanOrder()
	defer settle()
	spans := make([]*Span, len(snapshots))
	for i, snapshot := range snapshots {
		span := db.findOrAllocSpan(snapshot.ID)
		if snapshot.EndTime.Before(snapshot.StartTime) && span.hasOwnEnd() {
			spans[i] = span
			continue
		}
		if !span.Received && span.HasLogs {
			// logs arrived before the span did (see noteHasLogs)
			snapshot.HasLogs = true
		}
		span.Received = true
		snapshot.Version += span.Version // don't reset the version
		snapshot.Name = db.internName(snapshot.Name)
		if snapshot.Progress == nil {
			// don't lose locally ingested progress to a snapshot that
			// predates it
			snapshot.Progress = span.Progress
		}
		if snapshot.RowWaits == nil {
			// a raw snapshot carries none: keep what was computed
			snapshot.RowWaits = span.RowWaits
		}
		if snapshot.childrenReported == 0 {
			// a stream reading a span by ID may not count its children
			snapshot.childrenReported = span.childrenReported
		}
		if snapshot.Activity.isZero() && !isLazyEvaluationName(snapshot.Name) {
			// A raw snapshot, decoded from the span alone, carries no
			// activity. Keep what this DB credited the span with from its
			// deferred evaluations, received earlier: nothing would credit
			// it again, as they are integrated already. A snapshot from a
			// DB that derived the span's activity itself carries it. A lazy
			// evaluation takes no time from the evaluations it links on to
			// (see attributedCauses), so whatever it was credited while it
			// was a nameless placeholder was never its own.
			snapshot.Activity = span.Activity
		}
		if name, ok := db.namesFromLog[span.ID]; ok && snapshot.EndTime.Before(snapshot.StartTime) {
			// Live name updates arrive on logs because repeated in-flight span
			// exports retain their start-time name. Do not let one roll the newer
			// name back.
			snapshot.Name = name
		} else if !snapshot.EndTime.Before(snapshot.StartTime) {
			// A completed snapshot carries the span's actual ending name and
			// becomes authoritative over the live-log bridge.
			delete(db.namesFromLog, span.ID)
		}
		span.SpanSnapshot = snapshot
		db.integrateSpan(span)
		spans[i] = span
	}
	propagateStatus(spans)
}

// propagateStatus propagates the status of a batch of spans just integrated.
// A lazy evaluation in the batch may link continuations received before it,
// whose status reached only it while it was unknown; propagate theirs again,
// now that it links on to the call that returned the result.
func propagateStatus(spans []*Span) {
	for _, span := range spans {
		span.PropagateStatusToParentsAndLinks()
	}
	for _, span := range spans {
		if !span.isLazyEvaluation() {
			continue
		}
		for effect := range span.continuations {
			effect.PropagateStatusToParentsAndLinks()
		}
	}
}

// deferSpanOrder defers keeping db.Spans sorted by start time until the
// returned func is called, so that ingesting a batch of spans costs one sort
// and merge rather than an O(n) insertion for each span that doesn't belong at
// the end -- which made importing a large trace quadratic, since an import
// doesn't deliver spans in start-time order, and a span seen before its
// parent creates a placeholder for the parent with no start time at all.
//
// Every span is still in db.Spans.Order in the meantime, just not in order,
// so nothing that needs the order may read it until the batch is settled.
// Batches don't nest: the outermost one settles.
func (db *DB) deferSpanOrder() (settle func()) {
	if db.Spans.deferring {
		return func() {}
	}
	db.Spans.deferSort()
	return db.Spans.settle
}

func (db *DB) update(span *Span) {
	db.mutations++
	db.noteTestSpanUpdated(span)
	db.noteRunning(span)
	db.noteRowWaitsChange(span)
	if db.fold != nil && db.fold.opts.Updated != nil {
		db.fold.opts.Updated(span)
	}
	if span.Final {
		// don't bump versions for final spans; leave the remote as the
		// source of truth, lest we stray forward and miss an actual version bump
		return
	}
	span.Version++
	if !span.updateQueued && db.tracked {
		span.updateQueued = true
		db.updatedSpans = append(db.updatedSpans, span)
	}
}

// Matches returns true if the span matches the filter, looking through
// Passthrough span parents until a match is found or a non-Passthrough span
// is reached.
func (span *Span) Matches(match func(*Span) bool) bool {
	if match(span) {
		return true
	}
	if span.ParentSpan != nil && span.ParentSpan.Passthrough {
		return span.ParentSpan.Matches(match)
	}
	return false
}

func snapshotSpans(spans []*Span, filter func(*Span) bool) []SpanSnapshot {
	var filtered []SpanSnapshot
	for _, span := range spans {
		if span.Matches(filter) {
			filtered = append(filtered, span.Snapshot())
		}
	}
	return filtered
}

func (db *DB) SpanSnapshots(id SpanID) []SpanSnapshot {
	snaps := snapshotSpans(db.Spans.Order, func(span *Span) bool {
		return span.ParentID == id || span.ID == id
	})
	if span := db.Spans.Map[id]; span != nil {
		for p := range span.Parents {
			if !db.hasSeen(p.ID) {
				snaps = append(snaps, p.Snapshot())
			}
		}
	}
	for _, snapshot := range snaps {
		db.seen(snapshot.ID)
	}
	return snaps
}

// RemainingSnapshots returns the received spans UpdatedSnapshots hasn't sent.
// It panics unless the DB was built WithUpdateTracking.
func (db *DB) RemainingSnapshots() []SpanSnapshot {
	db.mustTrack("RemainingSnapshots")
	return snapshotSpans(db.Spans.Order, func(span *Span) bool {
		return span.Received && !db.hasSeen(span.ID)
	})
}

var _ sdktrace.SpanExporter = (*DB)(nil)

func (db *DB) ExportSpans(ctx context.Context, otelSpans []sdktrace.ReadOnlySpan) error {
	if db.fold != nil {
		return db.fold.exportSpans(ctx, otelSpans)
	}
	db.exportSpans(otelSpans)
	return nil
}

func (db *DB) exportSpans(otelSpans []sdktrace.ReadOnlySpan) {
	settle := db.deferSpanOrder()
	defer settle()
	spans := make([]*Span, len(otelSpans))
	for i, otelSpan := range otelSpans {
		spans[i] = db.recordOTelSpan(otelSpan)
	}
	propagateStatus(spans)
}

func (db *DB) LogExporter() sdklog.Exporter {
	return DBLogExporter{db}
}

// LogValueString returns value as a string only when its OpenTelemetry type
// is string. Callers must not use AsString without first establishing this
// invariant: AsString returns a byte slice's bytes too.
func LogValueString(value attribute.Value) (string, bool) {
	if value.Type() != attribute.STRING {
		return "", false
	}
	return value.AsString(), true
}

// LogValueBool returns value as a bool only when its OpenTelemetry kind is
// bool.
func LogValueBool(value attribute.Value) (bool, bool) {
	if value.Type() != attribute.BOOL {
		return false, false
	}
	return value.AsBool(), true
}

// LogValueInt64 returns value as an int64 only when its OpenTelemetry kind is
// int64.
func LogValueInt64(value attribute.Value) (int64, bool) {
	if value.Type() != attribute.INT64 {
		return 0, false
	}
	return value.AsInt64(), true
}

// LogBodyString returns record's body only when it is text.
func LogBodyString(record sdklog.Record) (string, bool) {
	return LogValueString(record.Body())
}

// IsSpanNameRecord reports whether record's semantic role says its body is an
// updated display name for the span it is attributed to. These records are
// metadata and must not also be rendered as ordinary log output.
func IsSpanNameRecord(record sdklog.Record) bool {
	_, isSpanName := spanNameRecordReservation(record)
	return isSpanName
}

// spanNameRecordReservation reports whether the semantic-role attribute
// reserves a record as metadata and whether it contains the supported span-name
// role. Unknown and malformed roles remain reserved so they cannot render as
// ordinary output.
func spanNameRecordReservation(record sdklog.Record) (reserved, isSpanName bool) {
	record.WalkAttributes(func(kv attribute.KeyValue) bool {
		if kv.Key == telemetryattrs.LogRoleAttr {
			reserved = true
			role, valid := LogValueString(kv.Value)
			isSpanName = valid && role == telemetryattrs.LogRoleSpanName
			return false
		}
		return true
	})
	return reserved, isSpanName
}

// ingestSpanName folds a span.name role record into the attributed span. A
// name record may arrive before the span's first snapshot, so the override is
// retained on the stub and reapplied when frozen live snapshots arrive later.
func (db *DB) ingestSpanName(record sdklog.Record) bool {
	reserved, isSpanName := spanNameRecordReservation(record)
	if !reserved {
		return false
	}
	if !isSpanName {
		// An unknown or malformed role is still reserved semantic data.
		return true
	}
	name, valid := LogBodyString(record)
	if !valid {
		// It is still a reserved metadata record; consume a malformed body rather
		// than leaking it into command output.
		return true
	}

	spanID := SpanID{SpanID: record.SpanID()}
	if !spanID.IsValid() {
		return true
	}
	if db.fold != nil && db.fold.noteName(spanID, name) {
		// folded, or not received yet: the override applies if it arrives
		// and is retained (forgotten once it ends, see Fold.ingest)
		if db.namesFromLog == nil {
			db.namesFromLog = map[SpanID]string{}
		}
		db.namesFromLog[spanID] = name
		return true
	}
	span := db.initSpan(spanID)
	if db.namesFromLog == nil {
		db.namesFromLog = map[SpanID]string{}
	}
	db.namesFromLog[span.ID] = name
	if span.Name != name {
		span.Name = name
		db.update(span)
	}
	return true
}

type DBLogExporter struct {
	*DB
}

func (db DBLogExporter) Export(ctx context.Context, logs []sdklog.Record) error {
	db.ingestLogs(logs, false)
	return nil
}

// IngestLogs classifies and ingests one SDK log batch, returning only ordinary
// text records for frontend rendering. Semantic/control records are consumed
// here even when malformed, and non-string bodies are not log text. Empty
// string records remain renderable so frontends can observe stdio EOF markers.
func (db *DB) IngestLogs(logs []sdklog.Record) []sdklog.Record {
	return db.ingestLogs(logs, true)
}

func (db *DB) ingestLogs(logs []sdklog.Record, collectRenderable bool) []sdklog.Record {
	// logs for spans we haven't seen yet create placeholders for them
	settle := db.deferSpanOrder()
	defer settle()
	var renderable []sdklog.Record
	if collectRenderable {
		renderable = make([]sdklog.Record, 0, len(logs))
	}
	for _, log := range logs {
		if IsLogPresence(log) {
			// a span has display text the frontend reads on demand
			db.ingestLogPresence(log)
			continue
		}
		if db.ingestSpanName(log) {
			// live span metadata, not log text
			continue
		}
		if db.ingestProgress(log) {
			// streaming progress data, not log text
			continue
		}
		if db.ingestAgentControl(log) {
			// agent lifecycle state, not log text
			continue
		}
		if db.ingestCallPayload(log) {
			// dagql call payload, not log text
			continue
		}
		if log.Body().Type() != attribute.STRING {
			// Never log text, whatever produced it; checking the type first
			// also keeps AsString from reading a byte slice as text.
			continue
		}
		body, isText := LogBodyString(log)
		if !isText {
			continue
		}
		if collectRenderable {
			renderable = append(renderable, log)
		}
		if body == "" {
			// Preserve explicit empty strings for frontend EOF handling, but do not
			// route them or mark their spans as having logs.
			continue
		}
		spanID, pendingKey := db.routeLog(log)
		if db.PrimaryLogsOnly && (pendingKey != nil || spanID != db.PrimarySpan) {
			continue
		}
		if pendingKey != nil {
			db.pendingLogsByOutput[*pendingKey] = append(db.pendingLogsByOutput[*pendingKey], log)
			continue
		}
		if spanID == db.PrimarySpan && !db.PrimaryLogsOnDemand {
			// buffer raw logs so we can write them later
			db.PrimaryLogs[spanID] = append(db.PrimaryLogs[spanID], log)
		}
		// flag that the span has received logs
		db.noteHasLogs(spanID)
		db.ingestToolArgs(log, spanID, body)
	}
	return renderable
}

// IsLogPresence reports whether record is a body-less presence record
// (telemetryattrs.LogRolePresence): the engine's stand-in for display text a
// frontend reads on demand, saying only that the span it routes to has logs.
func IsLogPresence(record sdklog.Record) bool {
	var presence bool
	record.WalkAttributes(func(kv attribute.KeyValue) bool {
		if kv.Key == telemetryattrs.LogRoleAttr {
			role, _ := LogValueString(kv.Value)
			presence = role == telemetryattrs.LogRolePresence
			return false
		}
		return true
	})
	return presence
}

// ingestLogPresence flags the span a presence record routes to (like the
// display text it stands for, see routeLog) as having logs. One whose digest
// has no creator yet is parked with the display text awaiting it, and flags
// the creator when it arrives.
func (db *DB) ingestLogPresence(record sdklog.Record) {
	spanID, pendingKey := db.routeLog(record)
	if pendingKey != nil {
		db.pendingLogsByOutput[*pendingKey] = append(db.pendingLogsByOutput[*pendingKey], record)
		return
	}
	if spanID.IsValid() {
		db.noteHasLogs(spanID)
	}
}

// noteHasLogs flags a span as having logs. A span that hasn't arrived yet is
// remembered by ID rather than given a placeholder Span (which costs ~1 KiB,
// for a span that may never arrive: one the frontend doesn't keep), and
// flagged when it arrives (see takeHasLogs). One that has arrived is updated,
// so remote frontends learn it has logs.
func (db *DB) noteHasLogs(spanID SpanID) {
	if db.fold != nil && db.fold.noteHasLogs(spanID) {
		return
	}
	if span, ok := db.Spans.Map[spanID]; ok {
		if !span.HasLogs {
			span.HasLogs = true
			db.update(span)
		}
		return
	}
	if db.pendingHasLogs == nil {
		db.pendingHasLogs = map[SpanID]struct{}{}
	}
	db.pendingHasLogs[spanID] = struct{}{}
}

// SpanHasLogs reports whether logs arrived for a span, whether or not it has.
func (db *DB) SpanHasLogs(spanID SpanID) bool {
	if span, ok := db.Spans.Map[spanID]; ok {
		return span.HasLogs
	}
	if db.fold != nil {
		if i, ok := db.fold.lookup(spanID); ok {
			return db.fold.state[i]&foldHasLogs != 0
		}
	}
	_, ok := db.pendingHasLogs[spanID]
	return ok
}

// takeHasLogs reports whether logs arrived for a span before it did,
// forgetting it.
func (db *DB) takeHasLogs(spanID SpanID) bool {
	if _, ok := db.pendingHasLogs[spanID]; !ok {
		return false
	}
	delete(db.pendingHasLogs, spanID)
	if len(db.pendingHasLogs) == 0 {
		// Go maps never shrink
		db.pendingHasLogs = nil
	}
	return true
}

func (db *DB) Shutdown(ctx context.Context) error {
	return nil // noop
}

func (db *DB) ForceFlush(ctx context.Context) error {
	return nil // noop
}

func (db *DB) MetricExporter() sdkmetric.Exporter {
	return DBMetricExporter{db}
}

func (db *DB) Temporality(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.DeltaTemporality
}

func (db *DB) Aggregation(sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.AggregationDefault{}
}

type DBMetricExporter struct {
	*DB
}

func (db DBMetricExporter) Export(ctx context.Context, resourceMetrics *metricdata.ResourceMetrics) error {
	for _, scopeMetric := range resourceMetrics.ScopeMetrics {
		for _, metric := range scopeMetric.Metrics {
			// TODO: don't lose track of whether it's a Sum or a Gauge - it matters!
			if metricData, ok := metric.Data.(metricdata.Sum[int64]); ok {
				db.exportDataPoints(metric, metricData.DataPoints)
			}
			if metricData, ok := metric.Data.(metricdata.Gauge[int64]); ok {
				db.exportDataPoints(metric, metricData.DataPoints)
			}
		}
	}

	return nil
}

func (db DBMetricExporter) exportDataPoints(metric metricdata.Metrics, dataPoints []metricdata.DataPoint[int64]) {
	llmTokens := db.LLMTokenMetrics != nil && slices.Contains(LLMTokenMetricNames, metric.Name)
	for _, point := range dataPoints {
		// Aggregate LLM token metrics across all spans/models for the status
		// line's cost/context display: every point of a call or span, whether
		// or not the DB keeps the span (a folded span's tokens still count).
		if llmTokens && db.hasMetricsTarget(point) {
			db.LLMTokenMetrics.Aggregate(metric.Name, point)
		}

		var metricsByName map[string][]metricdata.DataPoint[int64]
		if callDigest, ok := point.Attributes.Value(telemetry.DagDigestAttr); ok {
			if db.MetricsByCall == nil {
				db.MetricsByCall = make(map[string]map[string][]metricdata.DataPoint[int64])
			}
			var ok bool
			metricsByName, ok = db.MetricsByCall[callDigest.AsString()]
			if !ok {
				metricsByName = make(map[string][]metricdata.DataPoint[int64])
				db.MetricsByCall[callDigest.AsString()] = metricsByName
			}
		} else if spanIDHex, ok := point.Attributes.Value(telemetry.MetricsSpanIDAttr); ok {
			var spanID SpanID
			var err error
			if spanID.SpanID, err = trace.SpanIDFromHex(spanIDHex.AsString()); err != nil {
				continue
			}
			if db.fold != nil && db.fold.IsFolded(spanID) {
				// shown nowhere: kept for retained spans only
				continue
			}
			if db.MetricsBySpan == nil {
				db.MetricsBySpan = make(map[SpanID]map[string][]metricdata.DataPoint[int64])
			}
			var ok bool
			metricsByName, ok = db.MetricsBySpan[spanID]
			if !ok {
				metricsByName = make(map[string][]metricdata.DataPoint[int64])
				db.MetricsBySpan[spanID] = metricsByName
			}
		} else {
			continue
		}

		// Keep only the latest point of each metric: every reader shows the
		// last one, and a long session exports a point per series every few
		// seconds, so a history here grows without bound. Exemplars are
		// dropped too; nothing displays them, and they cost more than the
		// point itself. (Exporters to Cloud and collectors convert their own
		// copy of the data, so they keep them.)
		point.Exemplars = nil
		if points := metricsByName[metric.Name]; len(points) > 0 {
			if earlierLLMRequest(point, points[len(points)-1]) {
				continue
			}
			points[len(points)-1] = point
		} else {
			metricsByName[metric.Name] = []metricdata.DataPoint[int64]{point}
		}
	}
}

// earlierLLMRequest reports whether point belongs to an LLM request started
// before last's. Requests sharing a span are series of their own, exported
// together in no particular order, and a span shows its latest request's
// value; request IDs sort by start (telemetryattrs.LLMRequestIDAttr).
func earlierLLMRequest(point, last metricdata.DataPoint[int64]) bool {
	id, ok := point.Attributes.Value(telemetryattrs.LLMRequestIDAttr)
	if !ok {
		return false
	}
	lastID, ok := last.Attributes.Value(telemetryattrs.LLMRequestIDAttr)
	if !ok {
		return false
	}
	return id.AsString() < lastID.AsString()
}

// hasMetricsTarget reports whether a point is recorded on a call or a valid
// span: the points exportDataPoints files.
func (db DBMetricExporter) hasMetricsTarget(point metricdata.DataPoint[int64]) bool {
	if _, ok := point.Attributes.Value(telemetry.DagDigestAttr); ok {
		return true
	}
	spanIDHex, ok := point.Attributes.Value(telemetry.MetricsSpanIDAttr)
	if !ok {
		return false
	}
	_, err := trace.SpanIDFromHex(spanIDHex.AsString())
	return err == nil
}

// SetPrimarySpan allows the primary span to be explicitly set to a particular
// span. normally we assume the root span is the primary span, but in a nested
// scenario we never actually see the root span, so the CLI explicitly sets it
// to the span it created.
func (db *DB) SetPrimarySpan(span SpanID) {
	db.PrimarySpan = span
	if db.fold != nil && !db.fold.idle() && span.IsValid() {
		// its children are the top-level rows, as a root's are, though it
		// may have a parent: the exec a nested CLI runs in
		db.fold.Expand(span)
	}
}

// surfaceRoot resolves the root a surfacing walk (SurfacedChecks and family)
// is relative to: the span the caller gave, or the trace root when nil.
//
// Surfacing is a question about a subtree, not about the process: "what checks
// / messages / services ran beneath THIS span". Every frontend asks it about
// whatever it is zoomed to, and the whole-trace answer is just the zoom-to-the-
// root case. Flags (Boundary/Encapsulate) on or above the root are outside the
// question and never contain; flags strictly below it contain exactly as they
// always have, so a fixture check wrapped in its own boundary stays hidden.
//
// The CONVERSATION deliberately does not use this. A resuming client holds a
// second, imported trace in the same DB (hack/designs/resume-from-trace.md
// §5.1.3), whose messages hang off a second parentless span and would be
// dropped by resolving nil to db.RootSpan — so there, nil means every message
// span in the DB. The fixture-containment rule this exists for is unchanged
// for checks, generators and services, which have no second trace to miss.
func (db *DB) surfaceRoot(root *Span) *Span {
	if root != nil {
		return root
	}
	return db.RootSpan
}

// surfaceRootID keys a surfacing memo on the root it was built for.
func surfaceRootID(root *Span) SpanID {
	if root == nil {
		return SpanID{}
	}
	return root.ID
}

// spanMayRollUp walks span's real parent chain and reports whether span may
// roll up to root. Boundary and Encapsulate are unilateral containment flags:
// either one on an ancestor strictly below root stops the roll-up, while flags
// on root itself are outside the question. An explicit root must be reached;
// nil asks about all traces and accepts parentless or severed chains as long as
// no loaded ancestor contains them.
//
// visit is called for each ancestor encountered, including a containing
// boundary and root itself. Surfaced views use it to retain their nearest
// semantic parent without reimplementing containment. The starting span is not
// visited: a span's flags contain its descendants, not the span itself.
func spanMayRollUp(span, root *Span, visit func(*Span)) bool {
	if span == nil {
		return false
	}
	if span == root {
		return true
	}
	for parent := span.ParentSpan; parent != nil; parent = parent.ParentSpan {
		if visit != nil {
			visit(parent)
		}
		if parent == root {
			return true
		}
		if parent.Boundary || parent.Encapsulate {
			return false
		}
	}
	return root == nil
}

// registerWaitTarget registers the operation span waited on, so that a view
// holding only part of the trace knows to fetch it (see TimeBreakdownSpans),
// and that until it does, the span's time breakdown knows the wait is
// unresolved rather than on something outside the trace.
func (db *DB) registerWaitTarget(span *Span, wait SpanLink) {
	target := wait.SpanContext
	if target.TraceID == span.TraceID && target.SpanID != span.ID &&
		!db.fold.ignoresWaits() &&
		// nor one on a span a folding DB holds as a stub for it
		!db.fold.holdsWaitTarget(span.ID, target.SpanID, wait.WaitReason) {
		db.initSpan(target.SpanID)
	}
}

// RegisterWaitTargets registers the targets of the waits of every span the DB
// holds, which ingesting them skipped while a fold dropped waits
// (FoldOptions.NoWaits). A frontend does it once nothing folds any more.
func (db *DB) RegisterWaitTargets() {
	// Registering one adds a span, which sorts ahead of those received: order
	// them once, after. Until then they are appended, past what this ranges
	// over.
	settle := db.deferSpanOrder()
	defer settle()
	for _, span := range db.Spans.Order {
		for _, link := range span.Links {
			if link.Purpose == telemetryattrs.LinkPurposeWait {
				db.registerWaitTarget(span, link)
			}
		}
	}
}

func (db *DB) initSpan(spanID SpanID) *Span {
	spanData, found := db.Spans.Map[spanID]
	if !found {
		spanData = db.newSpan(spanID)
		db.Spans.Add(spanData)
	}
	return spanData
}

func (db *DB) findOrAllocSpan(spanID SpanID) *Span {
	spanData, found := db.Spans.Map[spanID]
	if found {
		return spanData
	}
	return db.newSpan(spanID)
}

func (db *DB) newSpan(spanID SpanID) *Span {
	// TODO: this fools things into thinking they're a root span...?
	return &Span{
		SpanSnapshot: SpanSnapshot{
			ID:      spanID,
			HasLogs: db.takeHasLogs(spanID),
		},
		// The relation sets (ChildSpans and so on) stay nil until the
		// first span is added: most of them stay empty.
		db: db,
	}
}

func (db *DB) recordOTelSpan(span sdktrace.ReadOnlySpan) *Span {
	spanID := SpanID{span.SpanContext().SpanID()}

	// mark the span as updated so we sync it to the frontend,
	// if this database is running on a backend
	//
	// NOTE: any updates to *other* spans should also be marked! for example, if
	// we update the status or active time of any linked/parent spans, those
	// should go in here too.

	// create or update the span itself
	spanData := db.findOrAllocSpan(spanID)
	if span.EndTime().Before(span.StartTime()) && spanData.hasOwnEnd() {
		return spanData
	}
	spanData.Received = true
	spanData.TraceID = TraceID{span.SpanContext().TraceID()}
	spanData.ParentID.SpanID = span.Parent().SpanID()
	spanData.Name = db.internName(span.Name())
	if name, ok := db.namesFromLog[spanID]; ok && span.StartTime().After(span.EndTime()) {
		spanData.Name = name
	} else if !span.StartTime().After(span.EndTime()) {
		// The completed span's final export carries its actual ending name.
		delete(db.namesFromLog, spanID)
	}
	spanData.StartTime = span.StartTime()
	spanData.EndTime = span.EndTime()
	spanData.Status = span.Status()
	if !span.StartTime().After(span.EndTime()) {
		// The span's final export supersedes the cancellation assumed when the
		// trace ended without it. Its attributes restore an explicit one.
		spanData.Canceled, spanData.LeftRunning = false, false
	}
	spanData.Links = make([]SpanLink, len(span.Links()))
	for i, link := range span.Links() {
		spanData.Links[i].SpanContext = SpanContext{
			TraceID: TraceID{link.SpanContext.TraceID()},
			SpanID:  SpanID{link.SpanContext.SpanID()},
		}
		for _, linkAttr := range link.Attributes {
			spanData.Links[i].ProcessAttribute(string(linkAttr.Key), linkAttr.Value.AsString())
		}
	}

	if resource := span.Resource(); resource != nil {
		db.Resources[resource.Equivalent()] = resource
	}

	// populate snapshot from otel attributes
	for _, attr := range span.Attributes() {
		if string(attr.Key) == telemetryattrs.UIPartialAttr && attr.Value.AsBool() {
			// the stream carrying the span holds only part of the trace
			db.PartialTrace = true
		}
		spanData.ProcessAttribute(
			string(attr.Key),
			attr.Value.AsInterface(),
		)
	}
	db.internSnapshotStrings(&spanData.SpanSnapshot)

	// integrate the span's data into the DB's live objects
	db.integrateSpan(spanData)
	return spanData
}

type Activity struct {
	CompletedIntervals []Interval
	EarliestRunning    time.Time

	// Keep track of the full set of running spans so we can update
	// EarliestRunning as they complete.
	//
	// This needs to be synced to the frontend so it doesn't lose track of the
	// running status in Activity.Add. We exclude from JSON marshalling since
	// the map key is incompatible. Syncing to the frontend uses encoding/gob,
	// which accepts the map key type.
	AllRunning map[SpanID]time.Time `json:"-"`
}

func (activity *Activity) Intervals(now time.Time) iter.Seq[Interval] {
	return func(yield func(Interval) bool) {
		var latestEnd time.Time
		yieldRunning := func() {
			runningStart := activity.EarliestRunning
			if latestEnd.After(runningStart) {
				runningStart = latestEnd
			}
			if runningStart.Before(now) {
				yield(Interval{Start: runningStart, End: now})
			}
		}
		for _, ival := range activity.CompletedIntervals {
			if !activity.EarliestRunning.IsZero() &&
				activity.EarliestRunning.Before(ival.Start) {
				yieldRunning()
				return
			}
			if !yield(ival) {
				return
			}
			if ival.End.After(latestEnd) {
				latestEnd = ival.End
			}
		}
		if !activity.EarliestRunning.IsZero() {
			yieldRunning()
		}
	}
}

func (activity *Activity) Duration(now time.Time) time.Duration {
	var dur time.Duration
	for ival := range activity.Intervals(now) {
		dur += ival.End.Sub(ival.Start)
	}
	return dur
}

type Interval struct {
	Start time.Time
	End   time.Time
}

func (activity *Activity) Add(span *Span) bool {
	var changed bool

	if span.IsRunning() {
		if activity.AllRunning == nil {
			activity.AllRunning = map[SpanID]time.Time{}
		}
		if _, found := activity.AllRunning[span.ID]; !found {
			activity.AllRunning[span.ID] = span.StartTime
			changed = true
		}
		// O(1): just check if this span is earlier than current earliest.
		if activity.EarliestRunning.IsZero() || span.StartTime.Before(activity.EarliestRunning) {
			activity.EarliestRunning = span.StartTime
			changed = true
		}
		return changed
	}

	wasEarliest := span.StartTime.Equal(activity.EarliestRunning)
	delete(activity.AllRunning, span.ID)
	if len(activity.AllRunning) == 0 {
		// Go maps never shrink: drop it rather than pin storage sized for
		// every span that ever ran beneath this one.
		activity.AllRunning = nil
		if !activity.EarliestRunning.IsZero() {
			activity.EarliestRunning = time.Time{}
			changed = true
		}
	} else if wasEarliest {
		// Only rescan if we removed the earliest — O(R) but rare.
		activity.EarliestRunning = time.Time{}
		for _, t := range activity.AllRunning {
			if activity.EarliestRunning.IsZero() || t.Before(activity.EarliestRunning) {
				activity.EarliestRunning = t
			}
		}
		changed = true
	}

	ival := Interval{
		Start: span.StartTime,
		End:   span.EndTime,
	}

	if len(activity.CompletedIntervals) == 0 {
		activity.CompletedIntervals = append(activity.CompletedIntervals, ival)
		changed = true
		return changed
	}

	idx, found := slices.BinarySearchFunc(activity.CompletedIntervals, ival, func(a, b Interval) int {
		if a.Start.Before(b.Start) {
			return -1
		} else if a.Start.After(b.Start) {
			return 1
		} else {
			return 0
		}
	})

	// optimization: if the new interval is wholly subsumed by an existing
	// interval we can skip adding it. this is also handled by mergeIntervals,
	// but it's harder to return false after the fact.
	//
	// The intervals are sorted and merged, so only the one starting with
	// ival, or else the last one starting before it, can hold it: any
	// earlier one ends before that one starts.
	//
	// Containment is inclusive: a span's own interval is added again every
	// time its status propagates (integrateSpan, then
	// PropagateStatusToParentsAndLinks), and inserting the duplicate would
	// grow the slice to twice the room it keeps holding after the merge.
	contains := func(existing Interval) bool {
		return !ival.Start.Before(existing.Start) && !ival.End.After(existing.End)
	}
	if found && contains(activity.CompletedIntervals[idx]) {
		return changed
	}
	if idx > 0 && contains(activity.CompletedIntervals[idx-1]) {
		return changed
	}

	activity.CompletedIntervals = slices.Insert(activity.CompletedIntervals, idx, ival)
	// Everything before the interval preceding ival was merged already and
	// doesn't overlap ival, so merging can start there.
	activity.mergeIntervalsFrom(max(idx-1, 0))
	changed = true
	return changed
}

// isZero reports whether the activity records nothing at all.
func (activity *Activity) isZero() bool {
	return len(activity.CompletedIntervals) == 0 && activity.EarliestRunning.IsZero()
}

func (activity *Activity) IsRunning() bool {
	return !activity.EarliestRunning.IsZero()
}

func (activity *Activity) EndTimeOrFallback(now time.Time) time.Time {
	if !activity.EarliestRunning.IsZero() {
		return now
	}
	if len(activity.CompletedIntervals) == 0 {
		return time.Time{}
	}
	return activity.CompletedIntervals[len(activity.CompletedIntervals)-1].End
}

// mergeIntervalsFrom merges overlapping intervals in the activity, given that
// the intervals before index from are already merged: none overlaps the next
// one. A merge from 0 would only copy them over themselves.
func (activity *Activity) mergeIntervalsFrom(from int) {
	// If there are no intervals, there's nothing to merge.
	if len(activity.CompletedIntervals) == 0 {
		return
	}

	// Keep track of the index of the last merged interval.
	lastIndex := from
	for i := from + 1; i < len(activity.CompletedIntervals); i++ {
		ival := activity.CompletedIntervals[i]
		// If the current interval overlaps with the last one, merge them.
		if ival.Start.Before(activity.CompletedIntervals[lastIndex].End) {
			if ival.End.After(activity.CompletedIntervals[lastIndex].End) {
				// Extend the last interval.
				activity.CompletedIntervals[lastIndex].End = ival.End
			}
			// If ival is wholly subsumed, do nothing (continue).
		} else {
			// No overlap, move the lastIndex forward.
			lastIndex++
			activity.CompletedIntervals[lastIndex] = ival
		}
	}

	// Resize the slice to only include the merged intervals.
	activity.CompletedIntervals = activity.CompletedIntervals[:lastIndex+1]
	if merged := len(activity.CompletedIntervals); cap(activity.CompletedIntervals) > 2*merged+4 {
		// A span whose causes ran one after another holds an interval
		// apiece until its own interval merges them into one; don't keep
		// room for all of them once it has.
		activity.CompletedIntervals = slices.Clone(activity.CompletedIntervals)
	}
}

// integrateSpan takes a possibly newly created span and updates
// database relationships and state
func (db *DB) integrateSpan(span *Span) { //nolint: gocyclo
	// track the span's own interval
	span.Activity.Add(span)
	db.update(span)
	db.pruneToolArgs(span)

	// keep track of the time boundary: a copy of what a run of another
	// session did keeps the time it did it, which may be before this trace
	// began, and does not move where the trace begins
	if !span.Copy && (db.Epoch.IsZero() ||
		(!span.StartTime.IsZero() &&
			span.StartTime.Before(db.Epoch))) {
		db.Epoch = span.StartTime
	}
	if span.EndTime.After(db.End) {
		db.End = span.EndTime
	}

	// associate the span to its parent
	var joined, lateLinked bool
	if span.ParentID.IsValid() {
		span.ParentSpan = db.initSpan(span.ParentID)
		if addToSpanSet(&span.ParentSpan.ChildSpans, span) {
			// if we're a new child, take a new snapshot for ChildCount
			db.update(span.ParentSpan)
			// and, once its links are known too, pass on to the new
			// ancestors what arrived beneath it before it did (see below)
			joined = true
		}
		// progress may have been ingested before the parent linkage was
		// known (records can arrive ahead of their span, and spans ahead
		// of their ancestors); re-establish the ancestor registration
		db.propagateProgressSpans(span)
	}

	// associate the span to its links
	for _, linked := range span.Links {
		linkedCtx := linked.SpanContext
		switch linked.Purpose {
		case telemetry.LinkPurposeCause,
			// By default, links imply a causal relationship.
			//
			// Two reasons:
			// 1. Backward compatibility - this is how links are already interpreted.
			// 2. Span links are almost always representing a causal relationship
			// where the target of the link completed before the linking span.
			// (Otherwise the linking span could just be a child span.)
			"":
			installSite := linked.Purpose == telemetry.LinkPurposeCause && span.isLazyEvaluation()
			linked := db.initSpan(linkedCtx.SpanID)
			addToSpanSet(&linked.ChildSpans, span)
			addToSpanSet(&linked.effectsViaLinks, span)
			if addToSpanSet(&span.causesViaLinks, linked) && !span.ParentID.IsValid() {
				// a span without a parent reaches its ancestors through
				// its causes alone
				lateLinked = true
			}
			markCausalBeneath(span)
			markCausalBeneath(linked)
			if installSite {
				addToSpanSet(&span.installSites, linked)
			}
		case telemetryattrs.LinkPurposeWait:
			db.registerWaitTarget(span, linked)
		case telemetry.LinkPurposeErrorOrigin:
			if linkedCtx.SpanID == span.ID {
				// defense in depth; it's technically possible to link to yourself, and
				// we don't want to double-init the span since that'll leave a zombie
				// span
				continue
			}
			linked := db.initSpan(linkedCtx.SpanID)
			span.AddErrorOrigin(linked)
		}
	}

	// Extract error origins from span error descriptions
	if span.Status.Code == codes.Error {
		for _, origin := range telemetry.ParseErrorOrigins(span.Status.Description) {
			originID := SpanID{SpanID: origin.SpanID()}
			if originID == span.ID {
				// renderStepError early-returns on any non-empty ErrorOrigins,
				// so a self-origin would suppress the leaf error message.
				continue
			}
			linked := db.initSpan(originID)
			span.AddErrorOrigin(linked)
		}
	}

	if span.causalBeneath && span.ParentSpan != nil {
		markCausalBeneath(span.ParentSpan)
	}
	if joined || lateLinked {
		// The roll-up counts, running and revealed spans of what arrived
		// beneath the span before it did, counted as they stood...
		span.recreditLateParent()
	}
	if joined {
		// ...then the time of the evaluations that credited the span or
		// spans beneath it before it had any ancestors, which propagates
		// them again
		span.recreditAncestors()
	}

	// keep track of intervals seen for a digest, one span per start time; a
	// copy of another session's call is none of this trace's
	if span.CallDigest != "" && !span.Copy {
		spans := db.Intervals[span.CallDigest]
		i := slices.IndexFunc(spans, func(other *Span) bool {
			// ==, not Equal: the key equality a map[time.Time] used
			return other.StartTime == span.StartTime //nolint:staticcheck // QF1009: deliberately ==, see above
		})
		if i >= 0 {
			spans[i] = span
		} else {
			db.Intervals[span.CallDigest] = append(spans, span)
		}
	}

	if span.CallDigest != "" && span.CallPayload != "" {
		// Span channel: a spanned call carries its base64 payload on the span
		// itself. Decode eagerly into the same store the log channel fills so
		// nothing downstream has to know which channel carried a call.
		//
		// Then let go of the payload: it's the bulk of a call span's
		// attributes, and db.Calls holds the call now. Snapshot encodes it
		// again for a frontend that needs it.
		if _, known := db.Calls[span.CallDigest]; known {
			span.CallPayload = ""
			span.callPayloadElided = true
		} else {
			var spanCall callpbv1.Call
			if err := spanCall.Decode(span.CallPayload); err == nil {
				db.addCall(span.CallDigest, &spanCall)
				span.CallPayload = ""
				span.callPayloadElided = true
			} else {
				slog.Warn("failed to decode span call payload", "digest", span.CallDigest, "err", err)
			}
		}
	}

	if !span.ParentID.IsValid() && span.Received {
		// keep track of the trace's root span
		if db.RootSpan == nil {
			db.RootSpan = span
		}

		if !db.PrimarySpan.IsValid() {
			// default primary to root span, though we might never see a "root
			// span" in a nested scenario.
			db.PrimarySpan = span.ID
		}

		if !db.KeepRunningSpans && span == db.RootSpan && !span.IsRunning() {
			// If the root span is completed, we should mark any still-running spans
			// as canceled.
			for _, span := range db.Spans.Order {
				if span.IsRunning() {
					span.Canceled = true
					span.LeftRunning = true
					span.EndTime = db.RootSpan.EndTime
					span.PropagateStatusToParentsAndLinks()
					db.update(span)
				}
			}
		}
	} else if !db.KeepRunningSpans && db.RootSpan != nil && !db.RootSpan.IsRunning() && span.IsRunning() {
		// Same as above (cancel running spans when root ends), but handled for
		// incoming span updates too.
		span.Canceled = true
		span.LeftRunning = true
		span.EndTime = db.RootSpan.EndTime
		span.PropagateStatusToParentsAndLinks()
	}

	if span.CallDigest != "" && span.Output != "" {
		// output -> creator (usually just the one)
		creators := db.CreatorSpans[span.Output]
		if creators == nil {
			creators = &SpanSet{}
			db.CreatorSpans[span.Output] = creators
		}
		creators.add(span)

		db.resolvePendingResumeOutputs(span.Output, span.TraceID)
		db.resolvePendingLogs(span.Output, span.TraceID)
	}

	if span.Service {
		db.resolvePendingServiceLogs(span)
	}

	db.maybeResumeOutput(span)

	// finally, install the span if we don't already have it
	//
	// this dance is a little clumsy because we want to make sure parent spans
	// are inserted before their child spans, so we find-or-allocate the span but
	// aggressively initialize its parent span
	//
	// FIXME: refactor? can we keep some sort of flat map of spans an append
	// children to them instead of having the single big ordered list?
	db.Spans.Add(span)
	db.mutations++
	db.noteTestSpanUpdated(span)

	// Last, so the indexes only ever hold spans the DB itself holds.
	db.indexAgentSpan(span)
	db.noteAgentAncestry(span)
	db.indexKindSpan(span)
	db.noteRunning(span)
}

// markCausalBeneath marks span and its ancestors as holding cause links
// (Span.causalBeneath).
func markCausalBeneath(span *Span) {
	for s, depth := span, 0; s != nil && !s.causalBeneath && depth < 10_000; s, depth = s.ParentSpan, depth+1 {
		s.causalBeneath = true
	}
}

func (db *DB) linkResumedOutput(span *Span, creator *Span) {
	changed := addToSpanSet(&creator.ChildSpans, span)
	addToSpanSet(&creator.effectsViaLinks, span)
	addToSpanSet(&span.causesViaLinks, creator)
	markCausalBeneath(span)
	markCausalBeneath(creator)
	if changed {
		db.update(creator)
	}
}

func (db *DB) creatorSpanForDigestInTrace(dig string, traceID trace.TraceID) *Span {
	creators, ok := db.CreatorSpans[dig]
	if !ok {
		return nil
	}

	var best *Span
	for _, creator := range creators.Spans() {
		if creator.TraceID.TraceID != traceID {
			continue
		}
		if best == nil || creator.StartTime.After(best.StartTime) {
			best = creator
		}
	}

	return best
}

func (db *DB) maybeResumeOutput(span *Span) {
	if span.ResumeOutput == "" {
		return
	}

	creator := db.creatorSpanForDigestInTrace(span.ResumeOutput, span.TraceID.TraceID)
	if creator == nil {
		key := resumeOutputKey{
			TraceID: span.TraceID,
			Output:  span.ResumeOutput,
		}
		if db.pendingResumeOutputs[key] == nil {
			db.pendingResumeOutputs[key] = &SpanSet{}
		}
		db.pendingResumeOutputs[key].add(span)
		return
	}

	db.linkResumedOutput(span, creator)
}

func (db *DB) resolvePendingResumeOutputs(output string, traceID TraceID) {
	key := resumeOutputKey{
		TraceID: traceID,
		Output:  output,
	}
	pending, ok := db.pendingResumeOutputs[key]
	if !ok {
		return
	}
	creator := db.creatorSpanForDigestInTrace(output, traceID.TraceID)
	if creator == nil {
		return
	}
	delete(db.pendingResumeOutputs, key)
	for _, span := range pending.Spans() {
		db.linkResumedOutput(span, creator)
		span.PropagateStatusToParentsAndLinks()
		db.update(span)
	}
}

func (db *DB) resolvePendingLogs(output string, traceID TraceID) {
	key := resumeOutputKey{
		TraceID: traceID,
		Output:  output,
	}
	pending, ok := db.pendingLogsByOutput[key]
	if !ok {
		return
	}
	creator := db.creatorSpanForDigestInTrace(output, traceID.TraceID)
	if creator == nil {
		return
	}
	delete(db.pendingLogsByOutput, key)
	for _, record := range pending {
		// not initSpan: the creator may be the span being integrated, not
		// installed yet, and a placeholder installed for it would take its place
		creator.HasLogs = true
		if IsLogPresence(record) {
			continue
		}
		if creator.ID == db.PrimarySpan && !db.PrimaryLogsOnDemand {
			db.PrimaryLogs[creator.ID] = append(db.PrimaryLogs[creator.ID], record)
		}
		db.resolvedLogsBySpan[creator.ID] = append(db.resolvedLogsBySpan[creator.ID], record)
	}
}

// resolvePendingServiceLogs claims parked digest-routed log records whose own
// span is this service's exec span. A service's stdio names the call that
// created it (DagDigestAttr, see routeLog), but the records can arrive before
// the exec span's snapshot does: routeLog then finds neither a creator span
// nor a known Service span and parks the record under its digest. On a warm,
// fully-cached trace the creator's span is never emitted, so nothing else
// will ever claim them — do it here, when the exec span shows up. Records
// from other spans sharing the digest stay parked for the creator path.
func (db *DB) resolvePendingServiceLogs(span *Span) {
	for key, records := range db.pendingLogsByOutput {
		if key.TraceID != span.TraceID {
			continue
		}
		var kept []sdklog.Record
		var claimed bool
		for _, record := range records {
			if (SpanID{SpanID: record.SpanID()}) != span.ID {
				kept = append(kept, record)
				continue
			}
			claimed = true
			if IsLogPresence(record) {
				continue
			}
			if span.ID == db.PrimarySpan && !db.PrimaryLogsOnDemand {
				db.PrimaryLogs[span.ID] = append(db.PrimaryLogs[span.ID], record)
			}
			db.resolvedLogsBySpan[span.ID] = append(db.resolvedLogsBySpan[span.ID], record)
		}
		if !claimed {
			continue
		}
		span.HasLogs = true
		if len(kept) == 0 {
			delete(db.pendingLogsByOutput, key)
		} else {
			db.pendingLogsByOutput[key] = kept
		}
	}
}

func (db *DB) DrainResolvedLogs(spanID SpanID) []sdklog.Record {
	logs := db.resolvedLogsBySpan[spanID]
	delete(db.resolvedLogsBySpan, spanID)
	return logs
}

func (db *DB) routeLog(record sdklog.Record) (SpanID, *resumeOutputKey) {
	var targetDig string
	record.WalkAttributes(func(kv attribute.KeyValue) bool {
		if kv.Key == telemetry.DagDigestAttr {
			if value, ok := LogValueString(kv.Value); ok {
				targetDig = value
			}
			return false
		}
		return true
	})
	return db.routeLogTarget(TraceID{TraceID: record.TraceID()}, SpanID{SpanID: record.SpanID()}, targetDig)
}

// LogTarget is the span dagui routes a log record of traceID and spanID,
// carrying digest as its dagger.io/dag.digest (if any), to: see routeLog.
// It is invalid while the digest's creator has not arrived.
func (db *DB) LogTarget(traceID TraceID, spanID SpanID, digest string) SpanID {
	target, _ := db.routeLogTarget(traceID, spanID, digest)
	return target
}

func (db *DB) routeLogTarget(traceID TraceID, fallback SpanID, targetDig string) (SpanID, *resumeOutputKey) {
	if targetDig == "" {
		return fallback, nil
	}

	if creator := db.creatorSpanForDigestInTrace(targetDig, traceID.TraceID); creator != nil {
		return creator.ID, nil
	}

	// A service's stdio names the call that created the service (the engine
	// stamps DagDigestAttr with e.g. the asService call digest) so the stream
	// renders beneath the API call that installed it. On a warm, fully-cached
	// trace that call's span is never emitted, so no creator will ever arrive
	// to claim parked lines. The record's own span is the service's
	// long-lived exec span: attach the stream there, keeping it beneath the
	// service instance — and, via log roll-up, in whatever row displays it,
	// e.g. `dagger start`'s per-service display span — instead of parking it
	// forever. (On a cold trace a record can win a race against the creator
	// span's arrival and land here too; it stays in the same subtree.)
	if span, ok := db.Spans.Map[fallback]; ok && span.Service {
		return fallback, nil
	}

	key := resumeOutputKey{
		TraceID: traceID,
		Output:  targetDig,
	}
	return SpanID{}, &key
}

func (db *DB) LogTargetSpanID(record sdklog.Record) SpanID {
	spanID, _ := db.routeLog(record)
	return spanID
}

func (db *DB) HighLevelSpan(call *callpbv1.Call) *Span {
	return db.MostInterestingSpan(db.Simplify(call, false).Digest)
}

func (db *DB) MostInterestingSpan(dig string) *Span {
	// a folding DB retains the spans rendering looks up (fold_args.go)
	db.fold.ask(dig, digestCall)
	var earliest *Span
	var earliestCached bool
	// a copy: sorting it must not reorder db.Intervals
	vs := slices.Clone(db.Intervals[dig])
	sort.Slice(vs, func(i, j int) bool {
		return vs[i].StartTime.Before(vs[j].StartTime)
	})
	for _, span := range vs {
		// a running vertex is always most interesting, and these are already in
		// order
		if span.IsRunningOrEffectsRunning() {
			return span
		}
		switch {
		case earliest == nil:
			// always show _something_
			earliest = span
			earliestCached = span.Cached
		case span.Cached:
			// don't allow a cached vertex to override a non-cached one
		case earliestCached:
			// unclear how this would happen, but non-cached versions are always more
			// interesting
			earliest = span
		case span.StartTime.Before(earliest.StartTime):
			// prefer the earliest active interval
			earliest = span
		}
	}
	return earliest
}

// func (db *DB) IsTransitiveDependency(dig, depDig string) bool {
// 	for _, v := range db.Intervals[dig] {
// 		for _, dig := range v.Inputs {
// 			if dig == depDig {
// 				return true
// 			}
// 			if db.IsTransitiveDependency(dig, depDig) {
// 				return true
// 			}
// 		}
// 		// assume they all have the same inputs
// 		return false
// 	}
// 	return false
// }

func (*DB) Close() error {
	return nil
}

func (db *DB) Call(dig string) *callpbv1.Call {
	return db.call(dig, nil)
}

// call resolves a digest to its call, remembering which digests the creator
// walk has already visited.
//
// The walk needs that memory because CreatorSpans is keyed on a span's OUTPUT
// digest while it answers with the span's CALL digest, and the two are
// routinely the same value — a span that is its own creator. As long as an
// exact call is present that branch returns first and the question never
// arises; when one is MISSING, which is exactly the case a resume has to
// report (design §9's first row: "call <digest> never reached this client"),
// the walk recurred on the digest it started from and blew the stack instead.
// Found by the end-to-end restore test, feeding it a capture whose call
// payloads were withheld.
func (db *DB) call(dig string, seen map[string]bool) *callpbv1.Call {
	// First, check if we have the exact call.
	if decoded, ok := db.Calls[dig]; ok {
		return decoded
	}

	// Otherwise, try to find the call through creator spans: a folding DB
	// retains those it's asked for (fold_args.go).
	db.fold.ask(dig, digestOutput)
	if creators, ok := db.CreatorSpans[dig]; ok {
		if seen == nil {
			seen = map[string]bool{}
		}
		seen[dig] = true
		// Try each creator in order
		for _, creator := range creators.Spans() {
			if seen[creator.CallDigest] {
				continue
			}
			if creatorCall := db.call(creator.CallDigest, seen); creatorCall != nil {
				return creatorCall
			}
		}
	}

	// No call found
	return nil
}

// CallIDForDigest rebuilds the ID of the dagql call with the given digest
// from the call payloads this client has ingested.
//
// It resolves through DB.Call, so it needs no SPAN carrying the digest — only
// the payload. That distinction is the whole reason it lives here: span
// emission dedupes per session by call digest (core.ShouldEmitTelemetry), so
// an identical chain suppresses the second span while the payload still rides
// the log channel (hack/designs/resume-from-trace.md §3.2, failure mode 2).
// A rebuild keyed on spans cannot serve that case at all, and it is exactly
// the case a resume anchor lands in.
//
// A gap is reported rather than papered over: the ID is not rebuildable, and
// the caller must degrade (a read-only roster entry, a refused restore)
// rather than act on a truncated chain.
func (db *DB) CallIDForDigest(digest string) (*call.ID, error) {
	recipe, err := db.CallRecipe(digest)
	if err != nil {
		return nil, err
	}
	dag := &callpbv1.DAG{
		Value: &callpbv1.DAG_Recipe{
			Recipe: recipe,
		},
	}

	var id call.ID
	if err := id.FromProto(dag); err != nil {
		return nil, err
	}
	return &id, nil
}

// CallRecipe gathers the complete recipe behind a call digest -- every frame
// its ID closure references -- without decoding it into an ID, for callers
// that inspect what a recipe would do before anyone evaluates it. It fails
// like CallIDForDigest when a frame never reached this client.
func (db *DB) CallRecipe(digest string) (*callpbv1.RecipeDAG, error) {
	if digest == "" {
		return nil, fmt.Errorf("no call digest")
	}
	rootCall := db.Call(digest)
	if rootCall == nil {
		return nil, fmt.Errorf("cannot rebuild ID: %s",
			missingCall{digest: digest})
	}

	recipe := &callpbv1.RecipeDAG{
		// Not `digest`: DB.Call can answer through a creator span, in which
		// case the chain that rebuilds is the creator's.
		RootDigest:    rootCall.Digest,
		CallsByDigest: map[string]*callpbv1.Call{},
	}
	// Report the gap here rather than letting decode trip over it below: this
	// is the only layer that knows which frame referenced the missing call,
	// and a chain deep enough to matter turns the decode error into a stack of
	// "failed to decode receiver Call" with a bare digest at the bottom.
	//
	// A gap means some frame's payload never reached this client -- no span
	// carried it and no closure record did -- so the ID is not rebuildable.
	if missing := extractIntoDAG(recipe, db, rootCall.Digest); len(missing) > 0 {
		return nil, fmt.Errorf("cannot rebuild ID for %s: %s",
			frameLabel(rootCall), missing[0])
	}
	return recipe, nil
}

func (db *DB) MustCall(dig string) *callpbv1.Call {
	call := db.Call(dig)
	if call == nil {
		// Rather than blowing up, fill in an "easter egg."
		call = &callpbv1.Call{
			Field: "no",
			Type: &callpbv1.Type{
				NamedType: "Missing",
			},
			Args: []*callpbv1.Argument{
				{
					Name: "digest",
					Value: &callpbv1.Literal{
						Value: &callpbv1.Literal_String_{
							String_: dig,
						},
					},
				},
			},
			Digest: dig,
		}
	}
	return call
}

func (db *DB) Simplify(call *callpbv1.Call, force bool) *callpbv1.Call {
	// a folding DB retains the spans rendering looks up (fold_args.go)
	db.fold.ask(call.Digest, digestOutput)
	creators, ok := db.CreatorSpans[call.Digest]
	if !ok {
		return call
	}

	for _, creator := range creators.Spans() {
		if creator.CallDigest == "" {
			continue
		}
		if creatorCall := db.Call(creator.CallDigest); creatorCall != nil {
			return creatorCall // TODO: re-simplify?
		}
	}

	return call
}

type WalkDecision int

const (
	WalkContinue WalkDecision = iota
	WalkSkip
	WalkPassthrough
	WalkStop
)

func WalkTree(tree []*TraceTree, f func(*TraceTree, int) WalkDecision) {
	var walk func([]*TraceTree, int)
	walk = func(rows []*TraceTree, depth int) {
		for _, row := range rows {
			switch f(row, depth) {
			case WalkContinue:
				walk(row.ChildTrees(), depth+1)
			case WalkPassthrough:
				walk(row.ChildTrees(), depth)
			case WalkSkip:
				continue
			case WalkStop:
				return
			}
		}
	}
	walk(tree, 0)
}

func (db *DB) FindResource(filter attribute.KeyValue) *resource.Resource {
	for _, res := range db.Resources {
		for _, kv := range res.Attributes() {
			if kv.Key == filter.Key && kv.Value == filter.Value {
				return res
			}
		}
	}
	return nil
}
