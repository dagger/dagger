package dagui

import (
	"fmt"
	"iter"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dagger/dagger/engine/telemetryattrs"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/dagql/call/callpbv1"
	"github.com/dagger/dagger/engine/slog"
)

// spanStateCategory represents the primary state of a span for rollup counting
type spanStateCategory uint8

const (
	stateUnknown spanStateCategory = iota
	stateRunning
	statePending
	stateCached
	stateCanceled
	stateFailed
	stateSuccess
)

// RollUpState caches the computed state for rendering RollUp progress bars
type RollUpState struct {
	PendingCount  int
	RunningCount  int
	CachedCount   int
	SuccessCount  int
	FailedCount   int
	CanceledCount int
}

func (st *RollUpState) Reset() {
	st.PendingCount = 0
	st.RunningCount = 0
	st.CachedCount = 0
	st.SuccessCount = 0
	st.FailedCount = 0
	st.CanceledCount = 0
}

// incrementCategory adds 1 to the count for the given category
func (st *RollUpState) incrementCategory(cat spanStateCategory) {
	switch cat {
	case stateRunning:
		st.RunningCount++
	case statePending:
		st.PendingCount++
	case stateCached:
		st.CachedCount++
	case stateCanceled:
		st.CanceledCount++
	case stateFailed:
		st.FailedCount++
	case stateSuccess:
		st.SuccessCount++
	}
}

// decrementCategory subtracts 1 from the count for the given category
func (st *RollUpState) decrementCategory(cat spanStateCategory) {
	switch cat {
	case stateRunning:
		st.RunningCount--
	case statePending:
		st.PendingCount--
	case stateCached:
		st.CachedCount--
	case stateCanceled:
		st.CanceledCount--
	case stateFailed:
		st.FailedCount--
	case stateSuccess:
		st.SuccessCount--
	}
}

type Span struct {
	SpanSnapshot

	// The span's relations to other spans. Each is nil while empty (see
	// SpanSet), which most of them are.
	ParentSpan    *Span    `json:"-"`
	ChildSpans    *SpanSet `json:"-"`
	RunningSpans  *SpanSet `json:"-"`
	FailedLinks   *SpanSet `json:"-"`
	CanceledLinks *SpanSet `json:"-"`
	RevealedSpans *SpanSet `json:"-"`
	ErrorOrigins  *SpanSet `json:"-"`

	// ProgressSpans tracks descendant spans carrying progress, so rows
	// representing a subtree (collapsed, or with hidden descendants) can
	// render it.
	ProgressSpans *SpanSet `json:"-"`

	causesViaLinks  *SpanSet
	effectsViaLinks *SpanSet
	// causalBeneath marks a span that, or something beneath which, has
	// cause links either way: what's counted on it may reach its ancestors
	// some other way than through it (see recreditLateParent).
	causalBeneath bool

	// installSites holds the causes of a lazy evaluation that are sites its
	// result was installed at (the calls that returned or received it), not
	// the call it evaluates. The engine links the evaluated call with no
	// purpose, and each install site as a cause, so that a failure of the
	// evaluation reaches every call the user sees holding the result, and a
	// pending call is resolved by it. The evaluation's time belongs to the
	// evaluated call alone.
	installSites *SpanSet

	// credited marks a span whose Activity holds time propagated from the
	// deferred evaluations of it or of spans beneath it, so that a span
	// joining its parent late passes that time on (recreditAncestors).
	credited bool

	// Pre-computed RollUp state for rendering progress bars
	// Maintained incrementally for all spans, not just those marked RollUp
	rollUpState *RollUpState

	db *DB

	// Indicates that this span was actually exported to the database, and not
	// just allocated due to a span parent or other relationship.
	Received bool

	// callPayloadElided is set once integrateSpan has decoded the span's
	// CallPayload into db.Calls and dropped it; Snapshot re-encodes it.
	callPayloadElided bool

	// updateQueued marks the span as listed in db.updatedSpans.
	updateQueued bool

	// Cached state classification for incremental updates
	lastRollUpCategory spanStateCategory

	// NOTE: a name updated by a log record lives in db.namesFromLog, and the
	// Call/Base cache in db.spanCalls, not here: few spans need either. Mind
	// the size of this struct, which is multiplied by every span in a trace
	// (see BenchmarkSpanFootprint).
}

// spanCalls caches a span's Call and Base.
type spanCalls struct {
	call *callpbv1.Call
	base *callpbv1.Call
}

// cachedCalls returns the span's Call/Base cache.
func (span *Span) cachedCalls() spanCalls {
	if span.db == nil {
		return spanCalls{}
	}
	return span.db.spanCalls[span]
}

// cacheCalls updates the span's Call/Base cache.
func (span *Span) cacheCalls(update func(*spanCalls)) {
	calls := span.db.spanCalls[span]
	update(&calls)
	if span.db.spanCalls == nil {
		span.db.spanCalls = map[*Span]spanCalls{}
	}
	span.db.spanCalls[span] = calls
}

// Snapshot returns a snapshot of the span's current state.
func (span *Span) Snapshot() SpanSnapshot {
	// Never decrease this value; it may have been calculated from a SQL query,
	// indicating that the span has children but we didn't fetch them
	// (incremental loading).
	span.ChildCount = max(span.ChildCount, countChildren(span.ChildSpans, FrontendOpts{}))
	reasons := &SpanReasons{}
	span.Failed_, reasons.FailedReason_ = span.FailedReason()
	span.Cached_, reasons.CachedReason_ = span.CachedReason()
	span.Pending_, reasons.PendingReason_ = span.PendingReason()
	span.Canceled_, reasons.CanceledReason_ = span.CanceledReason()
	span.SpanReasons = reasons
	snapshot := span.SpanSnapshot
	snapshot.Final = true // NOTE: applied to copy
	snapshot.Progress = span.Progress.Clone()
	if span.callPayloadElided && snapshot.CallPayload == "" && span.db != nil {
		// hand the frontend the payload the span arrived with
		if call := span.db.Calls[snapshot.CallDigest]; call != nil {
			if payload, err := call.Encode(); err == nil {
				snapshot.CallPayload = payload
			}
		}
	}
	return snapshot
}

func (span *Span) Call() *callpbv1.Call {
	if cached := span.cachedCalls().call; cached != nil {
		return cached
	}
	if span.CallDigest == "" {
		return nil
	}
	call := span.db.Call(span.CallDigest)
	if call != nil {
		span.cacheCalls(func(calls *spanCalls) { calls.call = call })
	}
	return call
}

// CallID rebuilds the ID of the call this span reports on. It is the DB-level
// walk (DB.CallIDForDigest) narrowed to a span's own digest: the span is where
// most callers start, but nothing about the rebuild needs one.
func (span *Span) CallID() (*call.ID, error) {
	if span.CallDigest == "" {
		return nil, fmt.Errorf("no call for span")
	}
	return span.db.CallIDForDigest(span.CallDigest)
}

func (span *Span) Base() *callpbv1.Call {
	if cached := span.cachedCalls().base; cached != nil {
		return cached
	}

	call := span.Call()
	if call == nil {
		return nil
	}

	// TODO: respect an already-set base value computed server-side, and client
	// subsequently requests necessary DAG
	if call.ReceiverDigest != "" {
		parentCall := span.db.Call(call.ReceiverDigest)
		if parentCall == nil {
			suffix := "." + call.Field
			if span.Name != "" && strings.HasSuffix(span.Name, suffix) {
				baseName := strings.TrimSuffix(span.Name, suffix)
				if baseName != "" {
					base := &callpbv1.Call{
						Digest: call.ReceiverDigest,
						Type: &callpbv1.Type{
							NamedType: baseName,
						},
					}
					if span.db.fold == nil {
						// a folding DB may read the receiver's creator back later
						span.cacheCalls(func(calls *spanCalls) { calls.base = base })
					}
					return base
				}
			}
		}
		parentCall = span.db.MustCall(call.ReceiverDigest)
		if parentCall != nil {
			base := span.db.Simplify(parentCall, span.Internal)
			if base != nil && span.db.fold == nil {
				// a folding DB may read the receiver's creators back later
				// (fold_args.go), so it doesn't cache what they say
				span.cacheCalls(func(calls *spanCalls) { calls.base = base })
			}
			return base
		}
	}

	return nil
}

func countChildren(set *SpanSet, opts FrontendOpts) int {
	count := 0
	for _, child := range set.Spans() {
		if child.Passthrough && !opts.Debug {
			count += countChildren(child.ChildSpans, opts)
		} else {
			count += 1
		}
	}
	return count
}

type SpanSnapshot struct {
	// NOTE: fields are grouped to avoid alignment padding (the bools sit
	// together below), since this struct is multiplied by every span in a
	// trace. Keep it that way when adding fields.

	// Monotonically increasing number for each update seen for this span.
	Version int

	ID       SpanID
	TraceID  TraceID
	ParentID SpanID `json:",omitzero"`

	Name      string
	StartTime time.Time
	EndTime   time.Time

	Activity Activity `json:",omitzero"`

	Links []SpanLink `json:",omitempty"`

	Status sdktrace.Status `json:",omitzero"`

	// reasons for the statuses derived from the span and any causal
	// continuations (Failed_, Cached_, Pending_ and Canceled_ below); nil
	// unless the span was snapshotted (see Span.Snapshot) or arrived as a
	// snapshot carrying them. Read them with Reasons.
	*SpanReasons

	// Indicates that this snapshot is in its final state and should be trusted
	// over any state derived from the local state.
	// This is used for snapshots that come from a remote server.
	Final bool

	// statuses derived from the span and any causal continuations
	Failed_   bool `json:",omitempty"`
	Cached_   bool `json:",omitempty"`
	Pending_  bool `json:",omitempty"`
	Canceled_ bool `json:",omitempty"`

	// statuses reported by the span via attributes
	Canceled bool `json:",omitempty"`
	Cached   bool `json:",omitempty"`
	Pending  bool `json:",omitempty"`

	// Blocked marks a lazy-evaluation resume span that aborted because a
	// prerequisite failed. A blocked resumption is treated as if the deferred
	// work never ran: it neither resolves the owning span's pending state nor
	// propagates failure to it.
	Blocked bool `json:",omitempty"`

	// Partial marks a successful lazy-evaluation resume span that completed
	// one part while the result still had deferred work. It does not resolve
	// the owning span's pending state.
	Partial bool `json:",omitempty"`

	// An extra flag to indicate that a span was canceled because the root span
	// completed while the span was still running.
	LeftRunning bool `json:",omitempty"`

	// UI preferences reported by the span, or applied to it (sync=>passthrough)
	Internal     bool `json:",omitempty"`
	Encapsulate  bool `json:",omitempty"`
	Encapsulated bool `json:",omitempty"`
	Passthrough  bool `json:",omitempty"`
	Ignore       bool `json:",omitempty"`
	Boundary     bool `json:",omitempty"`
	Reveal       bool `json:",omitempty"`
	RollUpLogs   bool `json:",omitempty"`
	RollUpSpans  bool `json:",omitempty"`

	// FunctionPlumbing marks the work that runs a module function call
	// without being its body (telemetryattrs.UIFunctionPlumbingAttr).
	FunctionPlumbing bool `json:",omitempty"`

	// WaitsOnSession marks the span a call keeps while it waits on a run of
	// another session, a child of the call's span (telemetryattrs.WaitSessionAttr).
	WaitsOnSession bool `json:",omitempty"`

	// Copy marks a span that is a copy of what a run of another session
	// emitted, shown beneath the call that waits on that run
	// (telemetryattrs.TelemetryCopyAttr). It is what the run did, not work of
	// the session that shows it: no row's time breakdown counts it, and it
	// stands for no call of its own trace.
	Copy bool `json:",omitempty"`

	// CopyFailed marks a copy of a span that failed
	// (telemetryattrs.TelemetryCopyErrorAttr). A copy holds no status of its
	// own, so the failure of what it copies does not reach the spans above it.
	// The failure is this mark, not CopyError: the message can be empty, and
	// the encodings a snapshot is synced in (encoding/gob among them) leave a
	// zero value out, so an empty message cannot say that the span failed. See
	// IsFailedCopy.
	CopyFailed bool `json:",omitempty"`

	// CopyError is the status message of the span a copy of a failed span is
	// of, and is empty when that span failed with no message.
	CopyError string `json:",omitempty"`

	// CopyCut marks a copy that ended where its copy stopped, not where the
	// span it copies ended (telemetryattrs.TelemetryCopyCutAttr). See
	// IsCutCopy.
	CopyCut bool `json:",omitempty"`

	// Check status (see CheckName)
	CheckPassed bool `json:",omitempty"`

	// CheckCollectionGroup marks the check that groups a collection's item
	// checks. It isn't a re-runnable unit itself: its items are.
	CheckCollectionGroup bool `json:",omitempty"`

	// Set on a span reporting a workspace module that best-effort generate
	// skipped because it could not be loaded.
	GenerateSkipped bool `json:",omitempty"`
	// GenerateRegenerated marks the span `dagger generate` emits when its
	// changes touch a module it skipped, so the report can show it as
	// regenerated instead of failed.
	GenerateRegenerated bool `json:",omitempty"`

	// Service marks the long-lived exec span of a started service instance
	// (running exactly while the service is up; cause-links to the API spans
	// that installed the Service value).
	Service bool `json:",omitempty"`

	// Agent marks the long-lived loop span of a started agent runtime (see
	// AgentID).
	Agent bool `json:",omitempty"`

	LLMThinking bool `json:",omitempty"`

	HasLogs bool `json:",omitempty"`

	// childrenReported is the number of children the trace's stream reported
	// for the span (telemetryattrs.UIChildCountAttr), plus one; zero when it
	// reported none. Unlike ChildCount, it is never raised to the children
	// received, so it tells whether they all have (see DB.PartialTrace).
	childrenReported int32

	// Test attributes
	TestCaseName  string     `json:",omitempty"`
	TestSuiteName string     `json:",omitempty"`
	TestStatus    TestStatus `json:",omitempty"`

	// Check name (see CheckPassed)
	CheckName string `json:",omitempty"`

	// CheckGenerator is the address of the generator a stale staleness check
	// covers: running it fixes the check. Empty when the generator failed.
	CheckGenerator string `json:",omitempty"`

	// Generator name
	GeneratorName string `json:",omitempty"`

	// Service name
	ServiceName string `json:",omitempty"`

	// ServiceURLs marks a service-readiness marker span: the local URLs at
	// which a just-started service is reachable (`dagger start`'s `ready <url>`
	// span). Also stamped on the service's display span itself, so its
	// collapsed row can show where to point a browser (see idtui's
	// renderServiceURLs).
	ServiceURLs []string `json:",omitempty"`

	// The Agent flag marks the long-lived loop span of a started agent
	// runtime (running exactly while the loop does; its subtree carries the
	// agent's turns). AgentID is the spawn-minted runtime handle that
	// identifies the agent ACROSS loop spans — a resume-retry relaunches the
	// loop, so one agent can own several. AgentCallDigest is the digest of
	// the call that produced the agent value, from which a client can
	// reconstruct a sendable handle.
	AgentID         string `json:",omitempty"`
	AgentName       string `json:",omitempty"`
	AgentCallDigest string `json:",omitempty"`

	// AgentRewindFrom and AgentRewindTo mark a rewind marker: a message span
	// the engine emits beneath the loop span when an agent's conversation is
	// replaced by one of its own ancestors (inline prompt editing). From is
	// the recipe digest of the abandoned conversation, To the adopted one;
	// the messages between them are no longer in the model's history (see
	// DB.Rewinds).
	AgentRewindFrom string `json:",omitempty"`
	AgentRewindTo   string `json:",omitempty"`

	ActorEmoji  string `json:",omitempty"`
	Message     string `json:",omitempty"`
	ContentType string `json:",omitempty"`

	LLMRole          string   `json:",omitempty"`
	LLMTool          string   `json:",omitempty"`
	LLMToolServer    string   `json:",omitempty"`
	LLMToolArgNames  []string `json:",omitempty"`
	LLMToolArgValues []string `json:",omitempty"`
	// LLMToolHeaderArgs names the arguments a tool call's header summarizes,
	// recorded when its display span starts, before their values
	// (LLMToolArgValues) arrive with its end (see DB.ToolArgsSummary).
	LLMToolHeaderArgs []string `json:",omitempty"`
	LLMCallDigest     string   `json:",omitempty"`

	// LLM message origin: recorded provenance for a user-role message that
	// arrived through an agent mailbox (engine/telemetryattrs' llm.origin.*
	// vocabulary). Kind is USER, AGENT, or EVENT; AgentName names the
	// sending (AGENT) or observed (EVENT) agent; Ref is the message's
	// short ref (e.g. "#3") and ReplyTo the ref of the message it answers.
	// All empty for the user's own prompts, the unmarked common case.
	LLMOriginKind      string `json:",omitempty"`
	LLMOriginAgentName string `json:",omitempty"`
	LLMOriginRef       string `json:",omitempty"`
	LLMOriginReplyTo   string `json:",omitempty"`

	// LLMToolResultTokens is an estimate of the token size of a tool call's
	// result (the output it fed back into the model's context). The TUI shows
	// it on the tool-call row so an outsized, context-bloating result is easy
	// to spot.
	LLMToolResultTokens int64 `json:",omitempty"`

	Inputs []string `json:",omitempty"`
	Output string   `json:",omitempty"`

	ResumeOutput string `json:",omitempty"`

	CallDigest string `json:",omitempty"`
	// CallPayload carries the span-embedded call payload (dagger.io/dag.call):
	// a spanned call's frame rides its own span, while frames without a span
	// of their own arrive over the call-payload log channel.
	CallPayload string `json:",omitempty"`
	CallScope   string `json:",omitempty"`

	ChildCount int `json:",omitempty"`

	// Progress holds streaming-progress items attributed directly to this
	// span, folded from progress log records. It lives in the snapshot so
	// remote frontends receive it without reprocessing the raw records.
	Progress *SpanProgress `json:",omitempty"`

	// RowWaits holds the row's waiting computed from its whole subtree, once
	// the DB computes it (DB.UpdateRowWaits). It lives in the snapshot so
	// remote frontends receive it rather than compute it from a part of the
	// trace.
	RowWaits *RowWaits `json:",omitempty"`

	ExtraAttributes SpanAttributes `json:",omitempty"`
}

// SpanReasons are the reasons a snapshot gives for its derived statuses.
//
// Only snapshots handed to or received from a remote frontend carry them,
// so SpanSnapshot embeds a pointer: four slices on every span would cost 96
// bytes apiece (see BenchmarkSpanFootprint). Its fields marshal inline, as
// they did when SpanSnapshot held them directly.
type SpanReasons struct {
	FailedReason_   []string `json:",omitempty"`
	CachedReason_   []string `json:",omitempty"`
	PendingReason_  []string `json:",omitempty"`
	CanceledReason_ []string `json:",omitempty"`
}

// noReasons is what Reasons returns for a snapshot without any.
var noReasons SpanReasons

// Reasons returns the snapshot's status reasons, never nil. The result
// must not be modified.
func (snapshot *SpanSnapshot) Reasons() *SpanReasons {
	if snapshot.SpanReasons == nil {
		return &noReasons
	}
	return snapshot.SpanReasons
}

type SpanLink struct {
	SpanContext SpanContext
	Purpose     string

	// Wait-edge metadata, present when Purpose is LinkPurposeWait: the window
	// during which the linking span was provably blocked on the link target,
	// and why.
	WaitReason string    `json:",omitempty"`
	WaitStart  time.Time `json:",omitempty"`
	WaitEnd    time.Time `json:",omitempty"`
}

// ProcessAttribute ingests one OTel link attribute. Wait timestamps are
// absolute Unix nanoseconds encoded as decimal strings (chosen so they
// round-trip bit-exact through JSON attribute maps).
func (link *SpanLink) ProcessAttribute(name string, val any) {
	str, ok := val.(string)
	if !ok {
		return
	}
	switch name {
	case telemetry.LinkPurposeAttr:
		// A handful of purposes and reasons, on every link: share them.
		link.Purpose = internAttrString(str)
	case telemetryattrs.WcprofWaitReasonAttr:
		link.WaitReason = internAttrString(str)
	case telemetryattrs.WcprofWaitStartUnixNanoAttr:
		if ns, err := strconv.ParseInt(str, 10, 64); err == nil {
			link.WaitStart = time.Unix(0, ns)
		}
	case telemetryattrs.WcprofWaitEndUnixNanoAttr:
		if ns, err := strconv.ParseInt(str, 10, 64); err == nil {
			link.WaitEnd = time.Unix(0, ns)
		}
	}
}

// IsWait reports whether the link is a well-formed wait edge.
func (link *SpanLink) IsWait() bool {
	return link.Purpose == telemetryattrs.LinkPurposeWait && link.WaitEnd.After(link.WaitStart)
}

// LLMAgentOriginMessage reports whether this span is a conversation message
// recorded with AGENT provenance: another agent's words, delivered through a
// mailbox, rather than a prompt the user typed. Frontends render these
// sender-attributed instead of user-styled.
func (snapshot *SpanSnapshot) LLMAgentOriginMessage() bool {
	return snapshot.LLMOriginKind == telemetryattrs.LLMMessageOriginKindAgent
}

// LLMEventOriginMessage reports whether this span is a conversation message
// recorded with EVENT provenance: the engine reporting a subscribed agent's
// lifecycle transition. Frontends render these as compact one-liners rather
// than prompt bubbles.
func (snapshot *SpanSnapshot) LLMEventOriginMessage() bool {
	return snapshot.LLMOriginKind == telemetryattrs.LLMMessageOriginKindEvent
}

// AgentRewindMarker reports whether this span is a rewind marker: the row at
// which an agent's conversation forked away from the messages above it.
// Frontends render it as a resume point and treat the messages it abandoned
// (DB.SupersededBy) as no longer part of the conversation.
func (snapshot *SpanSnapshot) AgentRewindMarker() bool {
	return snapshot.AgentRewindFrom != "" && snapshot.AgentRewindTo != ""
}

func (snapshot *SpanSnapshot) ProcessAttribute(name string, val any) { //nolint: gocyclo
	defer func() {
		// a bit of a shortcut, but there shouldn't be much going on
		// here and all the conversion error handling code is
		// annoying
		if err := recover(); err != nil {
			slog.Warn("panic processing attribute", "name", name, "val", val, "err", err)
		}
	}()

	switch name {
	case telemetry.DagDigestAttr:
		snapshot.CallDigest = val.(string)

	case telemetry.DagCallAttr:
		snapshot.CallPayload = val.(string)

	case telemetry.DagCallScopeAttr:
		snapshot.CallScope = val.(string)

	case telemetry.CachedAttr:
		snapshot.Cached = val.(bool)

	case telemetry.CanceledAttr:
		snapshot.Canceled = val.(bool)

	case telemetry.PendingAttr:
		snapshot.Pending = val.(bool)

	case telemetryattrs.DagBlockedAttr:
		snapshot.Blocked = val.(bool)

	case telemetryattrs.DagLeftRunningAttr:
		snapshot.LeftRunning = val.(bool)
	case telemetryattrs.DagPartialAttr:
		snapshot.Partial = val.(bool)

	case telemetry.UIEncapsulateAttr:
		snapshot.Encapsulate = val.(bool)

	case telemetryattrs.UIFunctionPlumbingAttr:
		snapshot.FunctionPlumbing = val.(bool)

	case telemetryattrs.WaitSessionAttr:
		snapshot.WaitsOnSession = val.(bool)

	case telemetryattrs.TelemetryCopyAttr:
		snapshot.Copy = val.(bool)

	case telemetryattrs.TelemetryCopyErrorAttr:
		// Present for any failure, whatever its message.
		snapshot.CopyFailed = true
		snapshot.CopyError = val.(string)

	case telemetryattrs.TelemetryCopyCutAttr:
		snapshot.CopyCut = val.(bool)

	case telemetry.UIEncapsulatedAttr:
		snapshot.Encapsulated = val.(bool)

	case telemetry.UIRevealAttr:
		snapshot.Reveal = val.(bool)

	case telemetry.UIBoundaryAttr:
		snapshot.Boundary = val.(bool)

	case telemetry.UIInternalAttr:
		snapshot.Internal = val.(bool)

	case telemetry.UIPassthroughAttr:
		snapshot.Passthrough = val.(bool)

	case telemetry.UIActorEmojiAttr:
		snapshot.ActorEmoji = val.(string)

	case telemetry.UIMessageAttr:
		snapshot.Message = val.(string)

	case telemetry.UIRollUpLogsAttr:
		snapshot.RollUpLogs = val.(bool)

	case telemetry.UIRollUpSpansAttr:
		snapshot.RollUpSpans = val.(bool)

	case telemetry.CheckNameAttr:
		snapshot.CheckName = val.(string)

	case telemetry.CheckPassedAttr:
		// TODO: redundant with span status?
		snapshot.CheckPassed = val.(bool)

	case telemetryattrs.CheckGeneratorAttr:
		snapshot.CheckGenerator = val.(string)

	case telemetryattrs.CheckCollectionGroupAttr:
		snapshot.CheckCollectionGroup = val.(bool)

	case telemetry.GeneratorNameAttr:
		snapshot.GeneratorName = val.(string)

	case telemetryattrs.GenerateSkippedAttr:
		snapshot.GenerateSkipped = val.(bool)

	case telemetryattrs.GenerateRegeneratedAttr:
		snapshot.GenerateRegenerated = val.(bool)

	case telemetryattrs.ServiceAttr:
		snapshot.Service = val.(bool)

	case telemetryattrs.ServiceNameAttr:
		snapshot.ServiceName = val.(string)

	case telemetryattrs.ServiceURLsAttr:
		snapshot.ServiceURLs = sliceOf[string](val)

	case telemetryattrs.AgentAttr:
		snapshot.Agent = val.(bool)

	case telemetryattrs.AgentIDAttr:
		snapshot.AgentID = val.(string)

	case telemetryattrs.AgentNameAttr:
		snapshot.AgentName = val.(string)

	case telemetryattrs.AgentCallDigestAttr:
		snapshot.AgentCallDigest = val.(string)

	case telemetryattrs.AgentRewindFromDigestAttr:
		snapshot.AgentRewindFrom = val.(string)

	case telemetryattrs.AgentRewindToDigestAttr:
		snapshot.AgentRewindTo = val.(string)

	case telemetry.LLMRoleAttr:
		snapshot.LLMRole = val.(string)

	case "llm.thinking":
		snapshot.LLMThinking = val.(bool)

	case telemetry.LLMToolAttr:
		snapshot.LLMTool = val.(string)

	case telemetry.LLMToolServerAttr:
		snapshot.LLMToolServer = val.(string)

	case telemetry.LLMToolArgNamesAttr:
		snapshot.LLMToolArgNames = sliceOf[string](val)

	case telemetry.LLMToolArgValuesAttr:
		snapshot.LLMToolArgValues = sliceOf[string](val)

	case telemetryattrs.LLMToolHeaderArgNamesAttr:
		snapshot.LLMToolHeaderArgs = sliceOf[string](val)

	case telemetryattrs.LLMCallDigestAttr:
		snapshot.LLMCallDigest = val.(string)

	case telemetryattrs.LLMMessageOriginKindAttr:
		snapshot.LLMOriginKind = val.(string)

	case telemetryattrs.LLMMessageOriginAgentNameAttr:
		snapshot.LLMOriginAgentName = val.(string)

	case telemetryattrs.LLMMessageOriginRefAttr:
		snapshot.LLMOriginRef = val.(string)

	case telemetryattrs.LLMMessageOriginReplyToAttr:
		snapshot.LLMOriginReplyTo = val.(string)

	case telemetryattrs.LLMToolResultTokensAttr:
		snapshot.LLMToolResultTokens = asInt64(val)

	case telemetry.DagInputsAttr:
		snapshot.Inputs = sliceOf[string](val)

	case telemetry.DagOutputAttr:
		snapshot.Output = val.(string)

	case telemetryattrs.UIResumeOutputAttr:
		snapshot.ResumeOutput = val.(string)

	case telemetryattrs.UIChildCountAttr:
		// Cloud's incremental view: children exist that this snapshot's
		// stream did not carry, so the span stays expandable.
		snapshot.ChildCount = int(asInt64(val))
		snapshot.childrenReported = int32(min(asInt64(val), math.MaxInt32-1)) + 1

	case telemetryattrs.UIHasLogsAttr:
		snapshot.HasLogs = val.(bool)

	case telemetryattrs.UIPartialAttr, telemetryattrs.UIUpdateTimeUnixNanoAttr:
		// Fetch bookkeeping for the client driving the incremental stream,
		// not span state.

	case telemetryattrs.QueryRequestSpanAttr:
		// Tells the engine how to deliver the span, not span state.

	case telemetry.ContentTypeAttr:
		snapshot.ContentType = val.(string)

	case string(semconv.TestCaseNameKey):
		snapshot.TestCaseName = val.(string)

	case string(semconv.TestSuiteNameKey):
		snapshot.TestSuiteName = val.(string)

	case string(semconv.TestSuiteRunStatusKey), string(semconv.TestCaseResultStatusKey):
		snapshot.TestStatus = mergeTestStatus(snapshot.TestStatus, normalizeTestStatus(val.(string)))

	case "rpc.service":
		// encapsulate these by default; we only maybe want to see these if their
		// parent failed, since some happy paths might involve _expected_ failures
		snapshot.Encapsulated = true

	default:
		if err := snapshot.ExtraAttributes.setValue(name, val); err != nil {
			slog.Warn("failed to marshal attribute", "attribute", name, "val", val)
			return
		}
	}
}

func sliceOf[T any](val any) []T {
	if direct, ok := val.([]T); ok {
		return direct
	}
	slice := val.([]any)
	ts := make([]T, len(slice))
	for i, v := range slice {
		ts[i] = v.(T)
	}
	return ts
}

// asInt64 coerces an OTel attribute value to int64. The live SDK path yields an
// int64 directly; the defensive float64 case covers values that round-tripped
// through a JSON number.
func asInt64(val any) int64 {
	switch v := val.(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	default:
		return 0
	}
}

// PropagateStatusToParentsAndLinks updates the running and failed state of all
// parent spans, linked spans, and their parents to reflect the span.
//
// NOTE: failed state propagates through causal links, not through the direct
// parent span.
func (span *Span) PropagateStatusToParentsAndLinks() {
	// Update the span's own activity to reflect its current state
	span.Activity.Add(span)

	propagate := func(parent *Span, causal, running, activity bool) bool {
		var changed bool
		if running && span.IsRunningOrEffectsRunning() {
			changed = addToSpanSet(&parent.RunningSpans, span)
		} else {
			changed = removeFromSpanSet(&parent.RunningSpans, span)
		}
		if causal && span.IsFailed() && !span.Blocked {
			// Blocked resumptions carry a cascaded prerequisite failure, not a
			// failure of the parent's own work; they don't mark the parent
			// caused-failed. The prerequisite's own resume span propagates the
			// real failure to its own causal targets.
			changed = addToSpanSet(&parent.FailedLinks, span) || changed
			// Propagate error origins across explicit causal links so the
			// caused-failed span renders the leaf error rather than its own
			// (possibly cascaded) status description. Self-references are
			// dropped — renderStepError treats any non-empty ErrorOrigins as
			// "errored elsewhere, don't repeat".
			for _, origin := range span.ErrorOrigins.Spans() {
				if origin.ID == parent.ID {
					continue
				}
				changed = parent.AddErrorOrigin(origin) || changed
			}
		}
		if causal && span.IsCanceled() {
			changed = addToSpanSet(&parent.CanceledLinks, span) || changed
		}
		if activity {
			parent.credited = true
			if parent.Activity.Add(span) {
				changed = true
			}
		}
		return changed
	}

	for parent := range span.Parents {
		// don't propagate failure, to respect encapsulation
		// don't propagate activity, since these are direct parents
		if propagate(parent, false, true, false) {
			span.db.update(parent)
		}
	}

	for causal, timed := range span.attributedCauses {
		// propagate failure, since causal spans inherit it, and running
		// state and activity too when the span's time is theirs
		if propagate(causal, true, timed, timed) {
			span.db.update(causal)
		}
		if !timed {
			continue
		}

		for parent := range causal.Parents {
			// don't propagate failure, to respect encapsulation
			// do propagate activity, since these are indirect parents
			if propagate(parent, false, true, true) {
				span.db.update(parent)
			}
		}
	}

	// Handle revealed spans propagation separately to stop at revealed parents
	if span.Reveal {
		for parent := range span.Parents {
			if parent.AddRevealedSpan(span) {
				span.db.update(parent)
			}

			if parent.Boundary || parent.Encapsulate || parent.Reveal {
				break
			}
		}
	}

	// Update RollUp state for ancestors incrementally
	span.updateRollUpAncestors()

	if span.db != nil {
		span.db.noteTestSpanUpdated(span)
		// the span's own Activity may have changed above
		span.db.noteRunning(span)
	}
}

// currentStateCategory determines the span's current state category for rollup counting
func (span *Span) currentStateCategory() spanStateCategory {
	if span.IsRunningOrEffectsRunning() {
		return stateRunning
	} else if span.IsPending() {
		return statePending
	} else if span.IsCached() {
		return stateCached
	} else if span.IsCanceled() {
		return stateCanceled
	} else if span.IsFailedOrCausedFailure() {
		return stateFailed
	} else {
		// Success (completed but not cached, canceled, or failed)
		return stateSuccess
	}
}

// updateRollUpAncestors incrementally updates RollUp state for all ancestors
// This is O(depth) instead of O(descendants) per update
func (span *Span) updateRollUpAncestors() {
	// Determine the span's current state category
	newCategory := span.currentStateCategory()
	oldCategory := span.lastRollUpCategory

	// If the category hasn't changed, no update needed
	if newCategory == oldCategory {
		return
	}

	// Update the cached category
	span.lastRollUpCategory = newCategory

	span.rollUpAncestors(nil, func(current *Span) {
		// Lazily initialize rollUpState for all spans
		if current.rollUpState == nil {
			current.rollUpState = &RollUpState{}
		}

		// Incrementally update this ancestor's counts
		if oldCategory != stateUnknown {
			current.rollUpState.decrementCategory(oldCategory)
		}
		current.rollUpState.incrementCategory(newCategory)
	})
}

// rollUpAncestors visits, once each, the spans whose roll-up counts include
// span's: its parent and causal parents, theirs, and so on up. The walk
// doesn't go past stop (which is visited) when it's set: rollUpAncestors
// then reports whether it reached stop.
func (span *Span) rollUpAncestors(stop *Span, visit func(*Span)) (reachedStop bool) {
	w := span.db.takeRollUpWalk()
	defer span.db.putRollUpWalk(w)
	w.stop = stop
	w.enqueue(span)
	for head := 0; head < len(w.queue); head++ {
		current := w.queue[head]
		if _, ok := w.visited[current]; ok {
			continue
		}
		w.visited[current] = struct{}{}
		visit(current)
		if current == stop {
			reachedStop = true
			continue
		}
		w.enqueue(current)
	}
	return reachedStop
}

// rollUpWalk is the scratch of a rollUpAncestors walk, which a DB keeps
// for the next.
type rollUpWalk struct {
	stop    *Span
	visited map[*Span]struct{}
	// lazy holds the lazy evaluations passed through
	lazy  map[*Span]struct{}
	queue []*Span
}

// rollUpWalkKeep bounds the visited spans of a walk whose scratch a DB
// keeps: clearing a map costs its capacity, not its length.
const rollUpWalkKeep = 4096

func (db *DB) takeRollUpWalk() *rollUpWalk {
	if db != nil {
		if n := len(db.rollUpWalks); n > 0 {
			w := db.rollUpWalks[n-1]
			db.rollUpWalks = db.rollUpWalks[:n-1]
			return w
		}
	}
	return &rollUpWalk{visited: map[*Span]struct{}{}}
}

func (db *DB) putRollUpWalk(w *rollUpWalk) {
	if db == nil || len(w.visited) > rollUpWalkKeep || len(w.lazy) > rollUpWalkKeep {
		return
	}
	clear(w.visited)
	clear(w.lazy)
	clear(w.queue)
	w.queue = w.queue[:0]
	w.stop = nil
	db.rollUpWalks = append(db.rollUpWalks, w)
}

// enqueue queues the spans s's roll-up counts reach directly: its parent,
// and its causes, through lazy evaluations as attributedCausesUntil goes,
// but no further: each cause queues its own in turn. (Following every path
// of causes from each span, as attributedCausesUntil does, visits the same
// spans, as many times as there are paths to them.)
func (w *rollUpWalk) enqueue(s *Span) {
	if s.ParentSpan != nil {
		w.queue = append(w.queue, s.ParentSpan)
	}
	eachRollUpCause(s, w.stop, &w.lazy, func(cause *Span) {
		w.queue = append(w.queue, cause)
	})
}

// eachRollUpCause calls f with each cause of s its roll-up counts reach,
// passing through lazy evaluations (but not stop) to their causes, as
// attributedCausesUntil does. lazy notes the lazy evaluations passed
// through, so each is passed through once.
func eachRollUpCause(s, stop *Span, lazy *map[*Span]struct{}, f func(*Span)) {
	for _, cause := range s.causesViaLinks.Spans() {
		if !cause.isLazyEvaluation() {
			f(cause)
			continue
		}
		if cause == stop {
			continue
		}
		if *lazy == nil {
			*lazy = map[*Span]struct{}{}
		}
		if _, ok := (*lazy)[cause]; ok {
			continue
		}
		(*lazy)[cause] = struct{}{}
		eachRollUpCause(cause, stop, lazy, f)
	}
}

// recreditLateParent credits the spans that became span's ancestors when it
// joined its parent with what arrived beneath span before it did: the
// roll-up counts, running spans and revealed spans that reached span while it
// had no parent, and stopped there. It's how a subtree delivered in an
// earlier batch than its root's parent link -- an import read children
// first, or a span read back into a DB holding its descendants -- ends up
// counted as if it had arrived in order. The spans beneath it are updated as
// usual, so a remote frontend learns of the new aggregates.
//
// Only called when span arrives and links to its parent (or, for a span
// without one, to its causes), after its links are established.
func (span *Span) recreditLateParent() {
	db := span.db
	if span.ChildSpans.Len() == 0 && db.fold.ownCounts(span).isZero() {
		return
	}

	// Running spans reach every direct ancestor (see
	// PropagateStatusToParentsAndLinks): span holds those beneath it.
	if span.RunningSpans.Len() > 0 {
		for parent := range span.Parents {
			changed := false
			for _, running := range span.RunningSpans.Spans() {
				if running.IsRunningOrEffectsRunning() {
					changed = addToSpanSet(&parent.RunningSpans, running) || changed
				}
			}
			if changed {
				db.update(parent)
			}
		}
	}

	// Revealed spans reach ancestors up to the first that stops them,
	// inclusive.
	if span.RevealedSpans.Len() > 0 && !span.Boundary && !span.Encapsulate && !span.Reveal {
		for parent := range span.Parents {
			changed := false
			for _, revealed := range span.RevealedSpans.Spans() {
				changed = parent.AddRevealedSpan(revealed) || changed
			}
			if changed {
				db.update(parent)
			}
			if parent.Boundary || parent.Encapsulate || parent.Reveal {
				break
			}
		}
	}

	span.recreditLateRollUps()
}

// creditLateSubtree credits the spans of gained not in reached with span
// and what's counted on it, noting them in credited.
func (span *Span) creditLateSubtree(gained []*Span, reached *lateReachSet, credited []bool) {
	cat := span.lastRollUpCategory
	for k, ancestor := range gained {
		if reached.has(k) {
			continue
		}
		if ancestor.rollUpState == nil {
			ancestor.rollUpState = &RollUpState{}
		}
		if cat != stateUnknown {
			ancestor.rollUpState.incrementCategory(cat)
		}
		if span.rollUpState != nil {
			addRollUp(ancestor.rollUpState, *span.rollUpState, 1)
		}
		span.db.fold.creditLateBeneath(ancestor, span)
		credited[k] = true
	}
}

// lateReach finds, for the spans beneath one that joined its ancestors late
// (stop), which of the ancestors it gained (gained) their counts reach some
// other way than through it, and whether they reach it at all: what
// rollUpAncestors(stop) visits of gained, and whether it reaches stop.
// It remembers the answer for every span it walks, so the ancestry the
// spans beneath stop share is walked once, not once per span beneath.
type lateReach struct {
	stop *Span
	// index is the position of each span in gained.
	index map[*Span]int
	words int
	memo  map[*Span]*lateReachSet
	// failed is set once a walk met a cycle, or an ancestry too deep for
	// the recursion: memo can't be trusted, and reach walks instead.
	failed bool
}

// lateReachSet is what a span's counts reach: the spans of gained (a bit
// for each, by index) and stop.
type lateReachSet struct {
	bits []uint64
	// shared marks bits as another set's, to copy before changing.
	shared bool
	stop   bool
	// walking marks a set still being found: meeting it again is a cycle.
	walking bool
}

// lateReachMaxDepth bounds lateReach's recursion: past it, it walks.
const lateReachMaxDepth = 20_000

func newLateReach(stop *Span, gained []*Span) *lateReach {
	lr := &lateReach{
		stop:  stop,
		index: make(map[*Span]int, len(gained)),
		words: (len(gained) + 63) / 64,
		memo:  map[*Span]*lateReachSet{},
	}
	for k, s := range gained {
		lr.index[s] = k
	}
	return lr
}

// reach returns what s's counts reach, and whether they reach stop.
func (lr *lateReach) reach(s *Span) (*lateReachSet, bool) {
	if !lr.failed {
		r := lr.of(s, 0)
		if !lr.failed {
			return r, r.stop
		}
	}
	r := &lateReachSet{}
	r.stop = s.rollUpAncestors(lr.stop, func(a *Span) {
		if k, ok := lr.index[a]; ok {
			r.set(k, lr.words)
		}
	})
	return r, r.stop
}

func (lr *lateReach) of(s *Span, depth int) *lateReachSet {
	if r, ok := lr.memo[s]; ok {
		if r.walking {
			lr.failed = true
		}
		return r
	}
	if depth > lateReachMaxDepth {
		lr.failed = true
		return &lateReachSet{}
	}
	if s.causesViaLinks.Len() == 0 && s.ParentSpan != nil && s.ParentSpan != lr.stop {
		if _, ok := lr.index[s.ParentSpan]; !ok {
			// it reaches what its parent does, and its parent, which
			// isn't to be told apart
			r := lr.of(s.ParentSpan, depth+1)
			lr.memo[s] = r
			return r
		}
	}
	r := &lateReachSet{walking: true}
	lr.memo[s] = r
	add := func(up *Span) {
		if lr.failed {
			return
		}
		if up == lr.stop {
			r.stop = true
			return
		}
		if k, ok := lr.index[up]; ok {
			r.set(k, lr.words)
		}
		r.union(lr.of(up, depth+1), lr.words)
	}
	if s.ParentSpan != nil {
		add(s.ParentSpan)
	}
	if s.causesViaLinks.Len() > 0 {
		var lazy map[*Span]struct{}
		eachRollUpCause(s, lr.stop, &lazy, add)
	}
	r.walking = false
	return r
}

func (r *lateReachSet) has(k int) bool {
	return r != nil && k/64 < len(r.bits) && r.bits[k/64]&(1<<(k%64)) != 0
}

func (r *lateReachSet) set(k, words int) {
	if r.has(k) {
		return
	}
	r.own(words)
	r.bits[k/64] |= 1 << (k % 64)
}

func (r *lateReachSet) union(o *lateReachSet, words int) {
	r.stop = r.stop || o.stop
	if len(o.bits) == 0 {
		return
	}
	if r.bits == nil {
		r.bits, r.shared = o.bits, true
		return
	}
	if &r.bits[0] == &o.bits[0] {
		return
	}
	subset := true
	for i, w := range o.bits {
		if w&^r.bits[i] != 0 {
			subset = false
			break
		}
	}
	if subset {
		return
	}
	r.own(words)
	for i, w := range o.bits {
		r.bits[i] |= w
	}
}

// own makes r's bits its own to change.
func (r *lateReachSet) own(words int) {
	if r.bits != nil && !r.shared {
		return
	}
	bits := make([]uint64, words)
	copy(bits, r.bits)
	r.bits, r.shared = bits, false
}

// recreditLateRollUps credits span's ancestors, causal ones included, with
// every span counted on span that reached it only through span: before span
// arrived, nothing led up from it.
func (span *Span) recreditLateRollUps() {
	db := span.db
	if span.rollUpState == nil || *span.rollUpState == (RollUpState{}) {
		// nothing beneath span counted yet, e.g. its subtree arrived in
		// the same batch: it propagates through the new links
		return
	}
	var gained []*Span
	span.rollUpAncestors(nil, func(s *Span) {
		if s != span {
			gained = append(gained, s)
		}
	})
	if len(gained) == 0 {
		return
	}
	if !span.causalBeneath {
		// without cause links beneath it, what's counted on span reached
		// it only from beneath, and reaches its ancestors only through it
		for _, ancestor := range gained {
			if ancestor.rollUpState == nil {
				ancestor.rollUpState = &RollUpState{}
			}
			addRollUp(ancestor.rollUpState, *span.rollUpState, 1)
			db.fold.creditLateBeneath(ancestor, span)
			db.update(ancestor)
		}
		return
	}
	credited := make([]bool, len(gained))
	// A folding DB counts the folded spans a retained span owns on the
	// spans it reaches, like one more span beneath it (see foldAgg): they
	// reach the new ancestors too.
	if own := db.fold.ownCounts(span); !own.isZero() {
		for k, ancestor := range gained {
			db.fold.creditLate(ancestor, own)
			credited[k] = true
		}
	}
	seen := map[*Span]bool{span: true}
	// reach finds, for each span walked, the spans of gained its counts
	// reach some other way than through span
	reach := newLateReach(span, gained)
	queue := slices.Clone(span.ChildSpans.Spans())
	for head := 0; head < len(queue); head++ {
		beneath := queue[head]
		if seen[beneath] {
			continue
		}
		seen[beneath] = true
		cat := beneath.lastRollUpCategory
		reached, ok := reach.reach(beneath)
		if !ok {
			// joined beneath span some other way (e.g. a link that
			// isn't causal for roll-ups)
			queue = append(queue, beneath.ChildSpans.Spans()...)
			continue
		}
		if !beneath.causalBeneath {
			// nor has anything beneath it causes: it and what's counted
			// on it reach the same, in one step
			beneath.creditLateSubtree(gained, reached, credited)
			continue
		}
		queue = append(queue, beneath.ChildSpans.Spans()...)
		own := db.fold.ownCounts(beneath)
		if cat == stateUnknown && own.isZero() {
			// not counted anywhere yet: it will be, through the new parent
			continue
		}
		for k, ancestor := range gained {
			if reached.has(k) {
				// counted already, through another way up
				continue
			}
			if cat != stateUnknown {
				if ancestor.rollUpState == nil {
					ancestor.rollUpState = &RollUpState{}
				}
				ancestor.rollUpState.incrementCategory(cat)
			}
			if !own.isZero() {
				db.fold.creditLate(ancestor, own)
			}
			credited[k] = true
		}
	}
	for k, ancestor := range gained {
		if credited[k] {
			db.update(ancestor)
		}
	}
}

// initializeRollUpState computes the initial RollUp state by traversing descendants once
// This can be used to rebuild state from scratch if needed (e.g., for debugging or recovery).
// Under normal operation, the incremental updates in updateRollUpAncestors are sufficient.
//
//nolint:unused
func (span *Span) initializeRollUpState() {
	if span.rollUpState == nil {
		span.rollUpState = &RollUpState{}
	} else {
		span.rollUpState.Reset()
	}

	// Recursively count all descendants
	for child := range span.Descendants {
		category := child.currentStateCategory()
		span.rollUpState.incrementCategory(category)
		// Also initialize the child's cached category for future incremental updates
		child.lastRollUpCategory = category
	}
}

// Descendants recursively iterates through all descendant spans
func (span *Span) Descendants(f func(*Span) bool) {
	var collect func(*Span) bool
	collect = func(s *Span) bool {
		// Use ChildSpans directly since we don't have opts here
		for _, child := range s.ChildSpans.Spans() {
			if !f(child) {
				return false
			}
			// Recursively collect grandchildren
			if !collect(child) {
				return false
			}
		}
		return true
	}

	collect(span)
}

// RollUpState returns the pre-computed RollUp state for rendering progress bars
func (span *Span) RollUpState() *RollUpState {
	return span.rollUpState
}

func (span *Span) ChildOrRevealedSpans(opts FrontendOpts) (*SpanSet, bool) {
	verbosity := opts.Verbosity
	if v, ok := opts.SpanVerbosity[span.ID]; ok {
		verbosity = v
	}
	if span.RevealedSpans.Len() > 0 && !opts.RevealNoisySpans && verbosity < ShowSpammyVerbosity {
		return span.RevealedSpans, true
	} else {
		return span.ChildSpans, false
	}
}

func (span *Span) IsOK() bool {
	return span.Status.Code == codes.Ok
}

func (span *Span) IsFailed() bool {
	return span.Status.Code == codes.Error
}

func (span *Span) IsUnset() bool {
	return span.Status.Code == codes.Unset
}

// Errors returns the individual errored spans contributing to the span's
// Failed or CausedFailure status.
func (span *Span) Errors() *SpanSet {
	errs := NewSpanSet()
	if span.IsFailed() {
		errs.add(span)
	}
	if errs.Len() > 0 {
		return errs
	}
	for _, failed := range span.FailedLinks.Spans() {
		errs.add(failed)
	}
	return errs
}

func (span *Span) IsFailedOrCausedFailure() bool {
	return span.IsFailed() || span.FailedLinks.Len() > 0 || (span.Final && span.Failed_)
}

func (span *Span) FailedReason() (bool, []string) {
	var reasons []string
	if span.IsFailed() {
		reasons = append(reasons, "span itself errored")
	}
	for _, failed := range span.FailedLinks.Spans() {
		reasons = append(reasons, "span has failed link: "+failed.Name)
	}
	if len(reasons) == 0 && span.Final && span.Failed_ {
		reasons = append(reasons, span.Reasons().FailedReason_...)
	}
	return len(reasons) > 0, reasons
}

func (span *Span) IsCanceled() bool {
	return span.Canceled || span.CanceledLinks.Len() > 0
}

// IsFailedCopy reports whether the span is a copy of a span that failed. A
// copy never carries the failure itself (it is what a run did, shown beneath
// the call that waited on it, and the run's failure is not that call's), so
// IsFailed, IsFailedOrCausedFailure and the roll-up counts above it stay as
// they are. A frontend that shows the copy as the run's work shows it as
// failed too, so that it does not read as a success.
func (span *Span) IsFailedCopy() bool {
	return span.Copy && span.CopyFailed
}

// IsCutCopy reports whether the span is a copy that ended where its copy
// stopped, not where the span it copies ended: the run went on, or the copy
// reached its size limit. It never ended as the run's span did, so a frontend
// that shows the copy shows it as stopped, as it shows a canceled span, and
// not as having succeeded. IsCanceled and the roll-up counts above it stay as
// they are.
func (span *Span) IsCutCopy() bool {
	return span.Copy && span.CopyCut
}

func (span *Span) CanceledReason() (bool, []string) {
	if span.Final {
		return span.Canceled_, span.Reasons().CanceledReason_
	}
	var reasons []string
	if span.LeftRunning {
		reasons = append(reasons, "span was left running after the root span completed")
	} else if span.Canceled {
		reasons = append(reasons, "span says it is canceled")
	}
	for _, canceled := range span.CanceledLinks.Spans() {
		reasons = append(reasons, "span has canceled link: "+canceled.Name)
	}
	return len(reasons) > 0, reasons
}

func (span *Span) Parents(f func(*Span) bool) {
	if span.ParentSpan != nil {
		if !f(span.ParentSpan) {
			return
		}
		for parent := range span.ParentSpan.Parents {
			if !f(parent) {
				break
			}
		}
	}
}

// FirstMissingAncestor returns the nearest ancestor span that was referenced
// as a parent but not received in full by this DB. IsFoldedPlaceholder
// distinguishes a known folded snapshot from an ancestor not yet observed.
// It returns nil when the whole ancestor chain was received.
func (span *Span) FirstMissingAncestor() *Span {
	if span == nil {
		return nil
	}
	for cur := span.ParentSpan; cur != nil; cur = cur.ParentSpan {
		if !cur.Received {
			return cur
		}
	}
	return nil
}

func (span *Span) Hidden(opts FrontendOpts) bool {
	verbosity := opts.Verbosity
	if v, ok := opts.SpanVerbosity[span.ID]; ok {
		verbosity = v
	}
	if span.IsInternal() && verbosity < ShowInternalVerbosity {
		// internal spans are hidden by default
		return true
	}
	return span.EncapsulationHidden(opts)
}

// EncapsulationHidden reports whether the span is hidden as an encapsulated
// internal detail of a parent that didn't fail. Encapsulated steps are
// hidden - even on error, e.g. a registry's routine 401 auth challenge -
// unless their parent errors. Spans carrying streaming progress are always
// shown: they only accumulate progress when real work happens (e.g. a cold
// pull), and their bars render in their place when they're hidden anyway.
func (span *Span) EncapsulationHidden(opts FrontendOpts) bool {
	if span.HasProgress() {
		return false
	}
	verbosity := opts.Verbosity
	if v, ok := opts.SpanVerbosity[span.ID]; ok {
		verbosity = v
	}
	return span.ParentSpan != nil &&
		(span.Encapsulated || span.ParentSpan.Encapsulate) &&
		!span.ParentSpan.IsFailed() &&
		verbosity < ShowEncapsulatedVerbosity
}

// HasProgress reports whether the span carries streaming-progress state.
func (span *Span) HasProgress() bool {
	return span.Progress != nil && len(span.Progress.Order) > 0
}

func (span *Span) IsRunning() bool {
	return span.EndTime.Before(span.StartTime)
}

// CausalSpans iterates over the spans that directly cause this span.
func (span *Span) CausalSpans(f func(*Span) bool) {
	if span.causesViaLinks.Len() == 0 {
		// Most spans have no causes; skip allocating the recursive visitor.
		return
	}
	var visit func(*Span) bool
	visit = func(s *Span) bool {
		if !f(s) {
			return false
		}
		for cause := range s.CausalSpans {
			if !visit(cause) {
				return false
			}
		}
		return true
	}
	for _, cause := range span.causesViaLinks.Spans() {
		if !visit(cause) {
			return
		}
	}
}

// attributedCauses iterates over the spans that cause this span, as
// CausalSpans does, passing through lazy evaluations. A later evaluation of a
// lazy result may link an earlier one rather than the call that returned the
// result; its status and activity belong to that call, not to the earlier
// evaluation or the call that started it.
//
// It also reports whether the span's time belongs to each cause: not to a
// site a lazy evaluation's result was only installed at (see installSites),
// nor to anything reached through one.
func (span *Span) attributedCauses(f func(cause *Span, timed bool) bool) {
	span.attributedCausesUntil(nil, f)
}

// attributedCausesUntil is attributedCauses, not passing through stop (which
// is visited) to its own causes.
func (span *Span) attributedCausesUntil(stop *Span, f func(cause *Span, timed bool) bool) {
	if span.causesViaLinks.Len() == 0 {
		// Most spans have no causes; skip allocating the recursive visitor.
		return
	}
	var visit func(s *Span, timed bool) bool
	visit = func(s *Span, timed bool) bool {
		for _, cause := range s.causesViaLinks.Spans() {
			causeTimed := timed && !s.installedAt(cause)
			if !cause.isLazyEvaluation() && !f(cause, causeTimed) {
				return false
			}
			if cause == stop {
				continue
			}
			if !visit(cause, causeTimed) {
				return false
			}
		}
		return true
	}
	visit(span, true)
}

// recreditAncestors propagates again the evaluations that credited span, or
// spans beneath it, with their time while span had no parent. A span that
// arrives after the spans beneath it, or after its own evaluations, joins
// its ancestors only then, and their share of that time stopped at it.
func (span *Span) recreditAncestors() {
	var visit func(s *Span, depth int)
	visit = func(s *Span, depth int) {
		if !s.credited || depth > 100 {
			return
		}
		for effect := range s.evaluations {
			effect.PropagateStatusToParentsAndLinks()
		}
		for _, child := range s.ChildSpans.Spans() {
			if child.ParentSpan == s {
				visit(child, depth+1)
			}
		}
	}
	visit(span, 0)
}

// installedAt reports whether span is a lazy evaluation linked to site only
// as a site its result was installed at, not as the call it evaluates.
func (span *Span) installedAt(site *Span) bool {
	_, ok := span.installSites.Get(site.ID)
	return ok
}

func (span *Span) EffectSpans(f func(*Span) bool) {
	for _, span := range span.effectsViaLinks.Spans() {
		if !f(span) {
			return
		}
	}
}

// IsRunningOrEffectsRunning reports whether the span's row is running: the
// span itself, or the work that continues it. A check's row is not, once the
// check's own span has ended (see CheckEnded).
func (span *Span) IsRunningOrEffectsRunning() bool {
	return !span.CheckEnded() && span.WorkRunning()
}

// WorkRunning reports whether the span, or any work attributed to it, is
// running, whether or not that work can still change what the span reports.
func (span *Span) WorkRunning() bool {
	return span.IsRunning() ||
		// leverage the work that goes into span.Activity, rather than having two
		// sources of truth
		span.Activity.IsRunning()
}

// hasOwnEnd reports whether the DB holds the span's own end, as opposed to
// none, or one it assumed (see LeftRunning). A running snapshot of such a span
// was taken before its end, even one that arrives after it, such as one a
// nested client posts late: it says nothing newer, and must not make the span
// run again.
func (span *Span) hasOwnEnd() bool {
	return span.Received && !span.IsRunning() && !span.LeftRunning
}

// CheckEnded reports whether the span is a check whose own span has ended. Its
// verdict is then in. A deferred evaluation or a service beneath it may still
// run, or only look like it does because its end never arrived, but neither
// keeps the check running.
func (span *Span) CheckEnded() bool {
	return span.CheckName != "" && span.Received && !span.IsRunning()
}

// ActiveDuration is the time the span's row has been active as of now: its own
// work and the work attributed to it.
func (span *Span) ActiveDuration(now time.Time) time.Duration {
	var dur time.Duration
	for ival := range span.activeIntervals(now) {
		dur += ival.End.Sub(ival.Start)
	}
	return dur
}

// activeIntervals is Activity.Intervals, up to the check's end for an ended
// check (see untilCheckEnd).
func (span *Span) activeIntervals(now time.Time) iter.Seq[Interval] {
	if !span.CheckEnded() {
		return span.Activity.Intervals(now)
	}
	return slices.Values(span.untilCheckEnd(slices.Collect(span.Activity.Intervals(span.EndTime))))
}

// untilCheckEnd drops from ivals, in place, the time after an ended check's
// own end: no work then is part of the check, so its duration neither grows
// while leftover work runs nor takes in where the trace's end cut that work
// off.
func (span *Span) untilCheckEnd(ivals []Interval) []Interval {
	if !span.CheckEnded() {
		return ivals
	}
	kept := ivals[:0]
	for _, ival := range ivals {
		if ival.End.After(span.EndTime) {
			ival.End = span.EndTime
		}
		if ival.End.After(ival.Start) {
			kept = append(kept, ival)
		}
	}
	return kept
}

func (span *Span) IsPending() bool {
	// NB: keep this in extremely close alignment with PendingReason, we don't
	// re-use it so we can minimize allocations

	if span.IsRunningOrEffectsRunning() {
		return false
	}
	if span.Pending || (span.Final && span.Pending_) {
		return !span.hasResolvedEffects()
	}
	return false
}

// hasResolvedEffects reports whether any causal continuation of this span
// actually finished all deferred work. Blocked resumptions and successful
// partial resumptions do not count: the work is still pending.
func (span *Span) hasResolvedEffects() bool {
	for effect := range span.continuations {
		// This remains an any test. A partial effect may remain recorded after
		// a sibling finishes, but that later non-partial effect resolves pending.
		if !effect.Blocked && !effect.Partial {
			return true
		}
	}
	return false
}

// continuations iterates over the spans that continue this span's work: its
// effects, and in turn the effects of those that are lazy evaluations. A
// later evaluation of a lazy result may link an earlier one rather than the
// call that returned the result.
func (span *Span) continuations(f func(*Span) bool) {
	span.continuationsOf(false, f)
}

// evaluations iterates over the continuations that evaluate this span's own
// result: those of its lazy evaluations it isn't linked to only as an install
// site (see installSites). They carry the deferred part of its time.
func (span *Span) evaluations(f func(*Span) bool) {
	span.continuationsOf(true, f)
}

func (span *Span) continuationsOf(evaluated bool, f func(*Span) bool) {
	var seen map[*Span]bool
	for _, effect := range span.effectsViaLinks.Spans() {
		if evaluated && effect.installedAt(span) {
			continue
		}
		if !f(effect) {
			return
		}
		if !effect.isLazyEvaluation() || effect.effectsViaLinks.Len() == 0 {
			continue
		}
		if seen == nil {
			// a later evaluation may link both this span and an earlier one
			seen = map[*Span]bool{span: true}
			for _, direct := range span.effectsViaLinks.Spans() {
				if !evaluated || !direct.installedAt(span) {
					seen[direct] = true
				}
			}
		}
		if !effect.laterContinuations(evaluated, f, seen) {
			return
		}
	}
}

// laterContinuations iterates over the effects of a lazy evaluation not yet
// seen, and in turn theirs, for continuationsOf.
func (span *Span) laterContinuations(evaluated bool, f func(*Span) bool, seen map[*Span]bool) bool {
	for _, effect := range span.effectsViaLinks.Spans() {
		if seen[effect] || evaluated && effect.installedAt(span) {
			continue
		}
		seen[effect] = true
		if !f(effect) {
			return false
		}
		if effect.isLazyEvaluation() && !effect.laterContinuations(evaluated, f, seen) {
			return false
		}
	}
	return true
}

// isLazyEvaluation reports whether the span evaluates a lazy result for the
// call that returned it: a resume, or the opening of a stored part. A copy of
// one, which the copy of a run holds without the link to the call, is none.
func (span *Span) isLazyEvaluation() bool {
	return !span.Copy && isLazyEvaluationName(span.Name)
}

// sessionWait reports whether the span is the wait of its parent call on a run
// of another session. A copy of one, which the copy of a run holds, is the
// run's wait, not the call's own.
func (span *Span) sessionWait() bool {
	return span.WaitsOnSession && !span.Copy
}

func isLazyEvaluationName(name string) bool {
	return strings.HasPrefix(name, "resume ") ||
		strings.HasPrefix(name, "open stored part (")
}

func (span *Span) PendingReason() (bool, []string) {
	if span.IsRunningOrEffectsRunning() {
		var reasons []string
		if span.IsRunning() {
			reasons = append(reasons, "span is running")
		}
		for _, running := range span.RunningSpans.Spans() {
			reasons = append(reasons, "span has running link: "+running.Name)
		}
		return false, reasons
	}
	if span.Pending || (span.Final && span.Pending_) {
		if span.hasResolvedEffects() {
			return false, []string{"span has resumed via causal continuation"}
		}
		if span.effectsViaLinks.Len() > 0 {
			return true, []string{"span only has incomplete resumptions; work is still pending"}
		}
		return true, []string{"span says it is pending"}
	}
	return false, []string{"span has completed"}
}

func (span *Span) IsCached() bool {
	// NB: keep this in extremely close alignment with CachedReason, we don't
	// re-use it so we can minimize allocations

	return span.Cached || (span.Final && span.Cached_)
}

func (span *Span) CachedReason() (bool, []string) {
	if span.Cached {
		return true, []string{"span says it is cached"}
	}
	if span.Final && span.Cached_ {
		return true, span.Reasons().CachedReason_
	}
	return false, []string{"span is not cached"}
}

func (span *Span) HasParent(parent *Span) bool {
	if span.ParentSpan == nil {
		return false
	}
	if span.ParentSpan == parent {
		return true
	}
	return span.ParentSpan.HasParent(parent)
}

// func (step *Step) Inputs() []string {
// 	for _, vtx := range step.db.Intervals[step.Digest] {
// 		return vtx.Inputs // assume all names are equal
// 	}
// 	if step.ID() != nil {
// 		// TODO: in principle this could return arg ID digests, but not needed
// 		return nil
// 	}
// 	return nil
// }

func (span *Span) IsInternal() bool {
	return span.Internal
}

// IsSurfacedKind reports whether the span is of a kind dagui surfaces on
// its own, wherever it sits in the tree, rather than through reveal: LLM
// conversation messages (SurfacedConversation), agent loop spans (Agents),
// checks (SurfacedChecks), generators (SurfacedGenerators), test cases and
// suites (TestView), service instances (SurfacedServices), and `dagger up`
// service display spans (ServiceDisplaySpans).
func (span *Span) IsSurfacedKind() bool {
	return span.LLMRole != "" ||
		span.Agent ||
		span.CheckName != "" ||
		span.GeneratorName != "" ||
		span.TestCaseName != "" ||
		span.TestSuiteName != "" ||
		isServiceInstanceSpan(span) ||
		isServiceDisplaySpan(span)
}

func (span *Span) EndTimeOrFallback(fallbackEnd time.Time) time.Time {
	return span.Activity.EndTimeOrFallback(fallbackEnd)
}

func (span *Span) EndTimeOrNow() time.Time {
	return span.EndTimeOrFallback(time.Now())
}

func (span *Span) Before(other *Span) bool {
	return span.StartTime.Before(other.StartTime)
}

func (span *Span) Classes() []string {
	classes := []string{}
	if span.Cached {
		classes = append(classes, "cached")
	}
	if span.Canceled {
		classes = append(classes, "canceled")
	}
	if span.IsFailed() {
		classes = append(classes, "errored")
	}
	if span.Internal {
		classes = append(classes, "internal")
	}
	return classes
}

func FormatDuration(d time.Duration) string {
	if d < 0 {
		return "INVALID_DURATION"
	}

	days := int64(d.Hours()) / 24
	hours := int64(d.Hours()) % 24
	minutes := int64(d.Minutes()) % 60
	seconds := d.Seconds() - float64(86400*days) - float64(3600*hours) - float64(60*minutes)

	switch {
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", seconds)
	case d < time.Hour:
		return fmt.Sprintf("%dm%ds", minutes, int(math.Round(seconds)))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%dm%ds", hours, minutes, int(math.Round(seconds)))
	default:
		return fmt.Sprintf("%dd%dh%dm%ds", days, hours, minutes, int(math.Round(seconds)))
	}
}
