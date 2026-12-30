package telemetryattrs

const (
	// GenAIAgentIDAttr and GenAIAgentNameAttr are OpenTelemetry's GenAI agent
	// identity attributes, as semconv v1.40.0 named them. semconv v1.43.0, the
	// version used here, no longer defines the gen_ai attributes, and the UI
	// and Dagger Cloud match on these keys.
	GenAIAgentIDAttr   = "gen_ai.agent.id"
	GenAIAgentNameAttr = "gen_ai.agent.name"

	// WorkloadTransfersAttr marks, in the workload export, the spans of an
	// engine that records its external transfers, the readings of its
	// executions and helper commands, and the results that each session uses.
	// Without it, the work below a call is unknown, not zero. Version 2 keys
	// readings by span and records helper commands and uses; version 1 keyed
	// readings by execution ID.
	WorkloadTransfersAttr = "dagger.io/workload.transfers"
	WorkloadTransfersV2   = "2"

	// A workload input or output span records one external transfer to or
	// from the engine. Kind is filesync, registry, http, or llm. Bytes are
	// absent when the transfer could not be measured. Identity names the
	// transferred content, for example a manifest or content digest; it never
	// contains a URL.
	WorkloadInputSpan            = "workload.input"
	WorkloadOutputSpan           = "workload.output"
	WorkloadTransferKindAttr     = "dagger.io/workload.transfer.kind"
	WorkloadTransferBytesAttr    = "dagger.io/workload.transfer.bytes"
	WorkloadTransferIdentityAttr = "dagger.io/workload.transfer.identity"

	// A workload use span records that a session needed the content of a
	// result: its files or command outputs, not only its metadata. It is sent
	// once per session and result, with the result's digest after
	// evaluation. The work that produced the result is below the lazy
	// evaluation spans with the same digest.
	WorkloadUseSpan       = "workload.use"
	WorkloadUseDigestAttr = "dagger.io/workload.use.digest"

	// DagContentPreferredDigestAttr is the operation's content-preferred identity
	// at span completion (string). Prefer its recorded output content digest;
	// otherwise hash its recipe using recursively content-preferred inputs.
	// This supplements dagger.io/dag.digest without changing recipe identity.
	// It is observational: no evaluation or e-graph canonicalization is forced.
	// Pending API spans reflect currently known content; lazy spans report again
	// after evaluation. Consumers must not assume this is a cache-hit decision.
	DagContentPreferredDigestAttr = "dagger.io/dag.content_preferred_digest"

	// ExecutionContentPreferredDigestAttr is the content-preferred digest of
	// the call that owns an execution, recorded on exec.run (string). It is read
	// when the execution ends. Its inputs are evaluated by then, so it matches
	// the digest that later cache hits of the same call report, also when an
	// input learned its content lazily.
	ExecutionContentPreferredDigestAttr = "dagger.io/execution.content_preferred_digest"

	// ExecutionMemoryOOMKillAttr and ExecutionMemoryOOMAttr are the counts of
	// the exec's cgroup memory.events when the execution ended, on exec.run
	// (int64). They are absent when the file couldn't be read, and 0 is a
	// reading.
	//
	// OOMKill is the number of processes of the exec that an OOM killer
	// killed, also when the exec itself exited 0. OOM is the number of times
	// that a cgroup inside the exec went over its own memory limit. A kill
	// with OOM 0 came from outside the exec: the machine's memory or the
	// limit of a cgroup above it, which these counts can't tell apart.
	ExecutionMemoryOOMKillAttr = "dagger.io/execution.memory.oom_kill"
	ExecutionMemoryOOMAttr     = "dagger.io/execution.memory.oom"

	// CloudEngineAttr reports that telemetry was produced by a Dagger Cloud
	// Engine. It is a resource attribute on client and engine telemetry. (bool)
	CloudEngineAttr = "dagger.io/cloud.engine"

	// EngineRemoteCacheAttr reports that the engine runs with the remote
	// cache: its remote cache integration is attached, which takes the remote
	// cache service's URL and an engine token. It is a resource attribute on a
	// session's spans and logs, from the engine's start, before it has
	// connected to the service, and absent on any other engine, such as one a
	// test starts inside a check. (bool)
	EngineRemoteCacheAttr = "dagger.io/engine.remote_cache"

	// EngineSessionAttr is the ID of the engine session whose telemetry this
	// is. It is a resource attribute on a session's own spans and logs, so
	// sessions that share one trace stay apart. (string)
	EngineSessionAttr = "dagger.io/engine.session"

	// EngineCacheAttr names the engine's dagql cache: its identity and the
	// generation, the number of engine starts on that identity, as
	// "<identity>/<generation>". The identity is "<id>@<pool>": a random ID
	// kept in the cache's database across the engine's restarts, and the
	// engine's cache pool, "<engine version>+r<dagql.ValueBundleVersion>".
	// Neither holds a "/". It is a resource attribute on a session's spans and
	// logs, and an attribute of every engine cache event. Together with
	// dagger.io/cache.result.id it names one entry of one cache for the
	// cache's lifetime. (string)
	EngineCacheAttr = "dagger.io/engine.cache"

	// TelemetryOriginClientIDAttr records the immutable client identity captured
	// from the emission context. Session-owned trace and log exporters use it to
	// route each record to the origin client's DB and every validated ancestor
	// DB. (string)
	TelemetryOriginClientIDAttr = "dagger.io/telemetry.origin_client_id"

	// TelemetryCloudPublishedAttr marks a span or log record in a client's
	// telemetry store that another writer already publishes to Dagger Cloud:
	// the stream of a scale-out engine that confirmed publishing its own
	// session. The engine's store-to-Cloud forwarder leaves it out. (bool)
	TelemetryCloudPublishedAttr = "dagger.io/telemetry.cloud_published"

	// TelemetryCopyAttr (bool true) marks a span or log record that a session
	// holds as a copy of what another session's run emitted, which the call
	// waiting on that run shows (engine/telemetry's CopySpans and CopyLogs). A
	// copy is for display only: it is never the evidence of a call, a cache
	// decision, a check or a profile, so every reader that takes such evidence
	// from spans skips it. (bool)
	TelemetryCopyAttr = "dagger.io/telemetry.copy"

	// TelemetryCopyOfAttr is the ID of the span that a copied span is a copy
	// of, as it is in the trace of the run that emitted it. (string)
	TelemetryCopyOfAttr = "dagger.io/telemetry.copy.of"

	// TelemetryCopyCutAttr (bool true) marks a copied span that was ended where
	// its copy stopped, not where the span it copies ended: the run went on, or
	// its copy reached its size limit. (bool)
	TelemetryCopyCutAttr = "dagger.io/telemetry.copy.cut"

	// TelemetryCopyErrorAttr marks a copied span whose original failed, and
	// holds the original's status message, which can be empty: the mark is
	// the attribute, not a message. A copy never carries the failure itself:
	// the run's failure is not passed to the calls that waited on it. (string)
	TelemetryCopyErrorAttr = "dagger.io/telemetry.copy.error"

	// TelemetryClientIngestedAttr is a resource attribute the engine stamps on
	// the telemetry a client posts about itself over its session connection
	// (engine.ClientTelemetryIngestHeader): the ID of that client. The
	// client's own telemetry streams leave these records out, since the
	// client emitted them; everything else that reads the store sees them
	// like any other record. (string)
	TelemetryClientIngestedAttr = "dagger.io/telemetry.client_ingested"

	UIResumeOutputAttr = "dagger.io/ui.resume.output"

	// UIFunctionPlumbingAttr marks the span of the work that runs a module
	// function call without being its body: a module entrypoint's own span,
	// where it starts the module's process. When the function fails, its
	// plumbing fails with it, and a frontend shows the function's own failure
	// instead of the plumbing's. (bool)
	UIFunctionPlumbingAttr = "dagger.io/ui.function_plumbing"

	// QueryRequestSpanAttr marks the span the engine opens for a client's query
	// request. What the query runs sits under it, a check's span included, so
	// the engine doesn't drop it. (bool)
	QueryRequestSpanAttr = "dagger.io/query.request"

	// Dagger Cloud's /v1/traces stream stamps these on every span it emits
	// when asked for view=dagui (api/otlp/stream.go in dagger.io). They are
	// egress-only: nothing publishes them, and a live session never sees
	// them. They carry what an incremental, lazily-expanding view of a
	// stored trace needs and the OTLP span form otherwise lacks.
	//
	// UIChildCountAttr is the span's total child count in Cloud, so a span
	// whose children have not been fetched still shows as expandable. (int)
	UIChildCountAttr = "dagger.io/ui.child_count"
	// UIHasLogsAttr reports whether Cloud holds logs for the span, so a span
	// whose logs have not been fetched still shows as having them. (bool)
	UIHasLogsAttr = "dagger.io/ui.has_logs"
	// UIPartialAttr marks a span served from an incremental (priority-only)
	// selection: the trace holds more beneath it than the stream carried,
	// and a client must fetch children on demand. (bool)
	UIPartialAttr = "dagger.io/ui.partial"
	// UIUpdateTimeUnixNanoAttr is the Cloud-side time the span row was last
	// updated, which a client passes back as the `before` bound of a later
	// backfill so that fetch is bounded rather than live. (int)
	UIUpdateTimeUnixNanoAttr = "dagger.io/ui.update_time_unix_nano"

	// LogRoleAttr describes a semantic role for an OTLP log record whose body
	// carries data rather than ordinary log output. LogRoleSpanName means the
	// body is the latest display name for the span the record is attributed to;
	// frontends fold it into the live span instead of rendering it as text.
	LogRoleAttr     = "dagger.io/log.role"
	LogRoleSpanName = "span.name"
	// LogRolePresence marks a body-less record standing in for a span's
	// display text in a push that omits it (GET /v1/logs?display=presence):
	// the span (or, with dagger.io/dag.digest, the digest's creator span)
	// has logs, to be read on demand.
	LogRolePresence = "log.presence"
	// LogRowAttr is a log record's row ID in the engine's live store it was
	// read from (clientdb.Log.ID), positive and increasing in storage order.
	// It is transport-only: the engine sets it on the records of on-demand
	// log queries (POST /v1/logs/query) alone, so a reader can tell a row it
	// already holds from a new one when two reads return it. IDs are
	// per-store, so they compare only within one store's reads. A record
	// without it has no identity. (int)
	LogRowAttr = "dagger.io/log.row"

	// LogHumanOnlyAttr marks a log record written for people reading the
	// trace, not for a model: frontends render it as usual, while the logs an
	// LLM reads (tool results, ReadLogs) leave it out. Use it for engine
	// diagnostics whose substance reaches the model some other way, or not at
	// all. (bool)
	LogHumanOnlyAttr = "dagger.io/log.human_only"

	// Media logs keep a payload-free textual placeholder in Body. These string
	// attributes let capable frontends replace that placeholder with inline
	// media without changing log ordering or leaking base64 to text outputs.
	// Kind is image, audio, or document; Data is standard base64-encoded bytes.
	LogMediaKindAttr     = "dagger.io/log.media.kind"
	LogMediaMIMETypeAttr = "dagger.io/log.media.mime_type"
	LogMediaDataAttr     = "dagger.io/log.media.data"

	// Attributed network byte metrics are exact eBPF counters from an operation's
	// network boundary. "Internal" means the packet's remote address belongs to
	// a configured internal network; "external" means it does not.
	NetworkRxBytes         = "dagger.io/metrics.network.rx.bytes"
	NetworkTxBytes         = "dagger.io/metrics.network.tx.bytes"
	NetworkInternalRxBytes = "dagger.io/metrics.network.internal.rx.bytes"
	NetworkInternalTxBytes = "dagger.io/metrics.network.internal.tx.bytes"
	NetworkExternalRxBytes = "dagger.io/metrics.network.external.rx.bytes"
	NetworkExternalTxBytes = "dagger.io/metrics.network.external.tx.bytes"
	NetworkAvailable       = "dagger.io/metrics.network.available"

	// Estimated network byte metrics are conservative protocol-level lower
	// bounds for operations without their own kernel network boundary.
	NetworkEstimatedRxBytes = "dagger.io/metrics.network.estimated.rx.bytes"
	NetworkEstimatedTxBytes = "dagger.io/metrics.network.estimated.tx.bytes"

	// DagPartialAttr marks a successful lazy-evaluation resume span that
	// completed one part while the result still had deferred work. Such a
	// resumption does not resolve the owning API span's pending state. (bool)
	DagPartialAttr = "dagger.io/dag.partial"

	// LazyAnchorAttr marks a lazy result's evaluation span that carries the
	// result's cause links in its session: later evaluations of the result
	// in the session link only this span. (bool)
	LazyAnchorAttr = "dagger.io/lazy.anchor"

	// GenerateSkippedAttr marks a span reporting a workspace module that
	// best-effort `dagger generate` skipped because it could not be loaded. The
	// TUI collects these into a persisted "SKIPPED MODULES" final-report section
	// (like a check that did not pass) so they survive the live tree collapsing
	// on a successful run. (bool)
	GenerateSkippedAttr = "dagger.io/generate.skipped"

	// GenerateRegeneratedAttr marks a span (named like the skipped-module span)
	// under which `dagger generate` loaded a module it had skipped again, with
	// the run's changes applied, because those changes touched the module. The
	// span's status is the outcome -- it loads, or it still fails with the
	// post-generation error -- and the TUI's SKIPPED MODULES report shows that
	// in place of the pre-generation load error. (bool)
	GenerateRegeneratedAttr = "dagger.io/generate.regenerated"

	// CheckGeneratorAttr marks a staleness check span that found its generator
	// out of date, with the generator's dag:// address: running that generator
	// is what fixes the check, so the TUI suggests `dagger generate` for it
	// alongside `dagger check`. Unset when the generator itself failed, since
	// running it would only repeat the failure. (string)
	CheckGeneratorAttr = "dagger.io/check.generator"

	// CheckCollectionItemAttr marks checks selected through a collection item.
	// Status publishers can keep these under the parent run while retaining
	// each result in the trace. Ordinary checks explicitly report false. (bool)
	CheckCollectionItemAttr = "dagger.io/check.collection_item"

	// CheckCollectionGroupAttr marks the summary of a collection check. (bool)
	CheckCollectionGroupAttr = "dagger.io/check.collection_group"

	// DagBlockedAttr marks a lazy-evaluation resume span that aborted because a
	// prerequisite result's evaluation failed, rather than because the result's
	// own deferred work failed. The UI treats a blocked resumption as if the
	// deferred work never ran: the owning API spans return to pending instead
	// of being marked caused-failed.
	DagBlockedAttr = "dagger.io/dag.blocked"

	// DagLeftRunningAttr marks a span that was still running when the run that
	// produced it ended, and was sealed on that account rather than because
	// anything canceled it. It qualifies dagger.io/dag.canceled, which is why
	// it is a second attribute: the UI reports "left running after the root
	// span completed" instead of "says it is canceled".
	//
	// dagui derives this fact for its OWN root (DB.integrateSpan cancels
	// everything still running when the root ends) and needs no attribute to
	// do it. It exists for a trace IMPORTED from another session
	// (hack/designs/resume-from-trace.md §5.1.2), whose root is not this DB's
	// root and therefore never triggers that sweep: the importer seals the
	// capture's unfinished spans itself, on the protobuf, and this is how it
	// says so. (bool)
	DagLeftRunningAttr = "dagger.io/dag.left_running"

	// LLMCallDigestAttr is set on LLM prompt/response telemetry spans. Its
	// value is the DAG digest of the corresponding withPrompt or withResponse
	// call, enabling the TUI to branch from that point in the conversation.
	// A response's spans start streaming before its withResponse exists, so
	// they open with the request state's digest and are re-stamped with the
	// withResponse digest before they end. (string)
	LLMCallDigestAttr = "dagger.io/llm.call.digest"

	// LLMToolHeaderArgNamesAttr is set on a tool call's display span when it
	// starts: the names of the arguments its header summarizes, in order,
	// without their values -- the tool's required arguments, then a few
	// optional ones worth showing (see core's toolHeaderArgNames). Its
	// values arrive with llm.tool.arg_values once the call ends; until then,
	// a live frontend fills them in from the arguments the span streams, so
	// a running call's header is the one it ends with. ([]string)
	LLMToolHeaderArgNamesAttr = "dagger.io/llm.tool.header_arg_names"

	// LLMToolResultTokensAttr is set on a tool-call telemetry span with an
	// estimated token count for the result the tool fed back into the model's
	// context. It lets the TUI flag tool calls whose (often huge) output is
	// the biggest driver of context growth, so an inordinate one is easy to
	// spot in a conversation. The count is an estimate (chars/4), not a
	// provider-reported figure. (int64)
	LLMToolResultTokensAttr = "dagger.io/llm.tool.result_tokens" //nolint:gosec // attribute name, not a credential

	// LLMRequestIDAttr is set on the LLM token gauges (llm.input_tokens and
	// friends) with an ID unique to one provider request attempt. A provider
	// records cumulative usage while a request streams, and every request of
	// an agent shares the span the gauges also carry, so without it two
	// requests would form one gauge series: the SDK would keep only the
	// later one's value per export, and a consumer summing a series'
	// increases would miss the rest. IDs sort by the request's start, so a
	// consumer showing one value per span can pick the latest request's
	// among points exported together. (string)
	LLMRequestIDAttr = "dagger.io/llm.request.id"

	// LLM message origin (dagger.io/llm.origin.*).
	//
	// Stamped on a user-role LLM message span whose message arrived through
	// an agent mailbox with recorded provenance
	// (hack/designs/agent-messaging.md §4.1): who put it on the record, the
	// sending (or observed) agent's identity, the message's short ref, and
	// the ref of the message it answers. Absent on the user's own prompts —
	// the unmarked common case. Frontends use these to attribute another
	// agent's words to their sender and to render engine lifecycle events
	// compactly, instead of drawing every consumed message as if the user
	// typed it.

	// LLMMessageOriginKindAttr is the origin kind token: one of
	// LLMMessageOriginKindUser, LLMMessageOriginKindAgent, or
	// LLMMessageOriginKindEvent. (string)
	LLMMessageOriginKindAttr  = "dagger.io/llm.origin.kind"
	LLMMessageOriginKindUser  = "USER"
	LLMMessageOriginKindAgent = "AGENT"
	LLMMessageOriginKindEvent = "EVENT"

	// LLMMessageOriginAgentNameAttr is the display name of the sending
	// (AGENT) or observed (EVENT) agent. (string)
	LLMMessageOriginAgentNameAttr = "dagger.io/llm.origin.agent.name"

	// LLMMessageOriginRefAttr is the message's short ref within the receiving
	// agent's runtime, e.g. "#3" — the deterministic token replies name.
	// (string)
	LLMMessageOriginRefAttr = "dagger.io/llm.origin.ref"

	// LLMMessageOriginReplyToAttr is the ref of the message this one answers,
	// in the sender's own runtime, when it is a reply. (string)
	LLMMessageOriginReplyToAttr = "dagger.io/llm.origin.reply_to"

	// LLM history compaction (dagger.io/llm.compaction*).
	//
	// Stamped on the encapsulated "compact LLM history" span, which covers one
	// real summary generation, from just before its provider request until the
	// result is installed or given up on. A check below the threshold and a
	// supplied summary (LLM.withCompactionSummary) emit no span. The span also
	// carries the gen_ai.agent.* identity of the agent whose conversation is
	// compacted, absent for a standalone conversation.
	//
	// Every attribute but the outcome and after is set at span start, so live
	// clients see it. They never carry conversation content. Compaction itself
	// doesn't depend on any of this: LLM.messages(includeCompacted:) is the
	// record of what was replaced.

	// LLMCompactionAttr marks the span. (bool, always true)
	LLMCompactionAttr = "dagger.io/llm.compaction"

	// LLMCompactionModeAttr is what started the compaction: "auto" for the
	// check before a model request, "manual" for an explicit compact call.
	// (string)
	LLMCompactionModeAttr = "dagger.io/llm.compaction.mode"
	LLMCompactionAuto     = "auto"
	LLMCompactionManual   = "manual"

	// LLMCompactionThresholdAttr is the effective occupied-token threshold
	// that triggered an automatic compaction, raised if the previous one left
	// the context near or above it. Absent for a manual one. (int64)
	LLMCompactionThresholdAttr = "dagger.io/llm.compaction.threshold"

	// LLMCompactionBeforeAttr and LLMCompactionAfterAttr are the estimated
	// tokens occupying the context window (LLM.contextTokens) before and after
	// the compaction. They are neither cumulative usage nor the size of the
	// summary request. Before starts from the last response's reported usage,
	// if any, and so includes e.g. tool schemas; after sizes the new messages
	// alone, until a request measures them. After is set at span end, only
	// when the outcome is "applied": otherwise the context is unchanged.
	// (int64)
	LLMCompactionBeforeAttr = "dagger.io/llm.compaction.before"
	LLMCompactionAfterAttr  = "dagger.io/llm.compaction.after"

	// LLMCompactionOutcomeAttr is what became of the conversation, set at span
	// end. (string)
	//
	//   - "applied": the summary replaced the older messages. For an agent
	//     compacted explicitly, its runtime committed the edit.
	//   - "discarded": the model finished, but the summary was unusable (e.g.
	//     cut off by an output limit, or with a tool call, which is never run)
	//     or, in an automatic compaction, no smaller than what it would
	//     replace. Or it didn't finish within the time a
	//     compaction gets. Only the usage reported so far was recorded. An
	//     automatic compaction lets the step go on with its context as it was.
	//   - "failed": the request or the edit failed.
	//   - "cancelled": the caller canceled before the summary was installed.
	LLMCompactionOutcomeAttr = "dagger.io/llm.compaction.outcome"
	LLMCompactionApplied     = "applied"
	LLMCompactionDiscarded   = "discarded"
	LLMCompactionFailed      = "failed"
	LLMCompactionCancelled   = "cancelled"

	// ServiceAttr marks the long-lived exec span of a started service. It is
	// the authoritative "a service instance ran here" marker: the span exists
	// iff the service actually started, is running exactly while the service
	// is up, and its subtree carries the service's stdout/stderr. The span
	// cause-links to the API spans that installed the Service value (e.g.
	// Container.asService), so consumers can discover services cheaply deep
	// within a trace, name one by its origin, and treat its logs as belonging
	// beneath those install spans (which both dagui's tree and clientdb's
	// SelectLogsBeneathSpan descendant walk do). (bool)
	ServiceAttr = "dagger.io/service"

	// ServiceNameAttr carries a human-readable name for a service span, for
	// display alongside ServiceAttr (the engine stamps the service's network
	// hostname). Also used standalone by `dagger start`'s per-service display
	// spans (core/modtree.go). Defined here because the canonical constant
	// would live in the external github.com/dagger/otel-go package, which we
	// cannot modify. (string)
	ServiceNameAttr = "dagger.io/service.name"

	// ServiceURLsAttr marks a service-readiness marker span, carrying the
	// local URLs at which a just-started service is reachable. `dagger start`
	// stamps it on the `ready <url>` span it starts beneath a service's
	// display span once the health check passes (core/modtree.go); the TUI
	// uses it to surface readiness alongside the service when a run leads
	// with its services. Predates the dagger.io/ attribute prefix
	// convention. (string slice)
	ServiceURLsAttr = "service.urls"

	// Streaming progress over OTel logs.
	//
	// A log record carrying ProgressItemAttr is progress data, not log text:
	// it reports absolute completion for one named item of work (a layer
	// being fetched, a file being transferred) within the span the record is
	// attached to. The TUI folds these records into progress bars instead of
	// rendering them as logs.
	//
	// Records are keyed by (span, item): each new record replaces the item's
	// previous state, so emitters can throttle freely and consumers only keep
	// the latest values.

	// ProgressItemAttr uniquely names the item within its span, e.g. a layer
	// digest. (string)
	ProgressItemAttr = "dagger.io/progress.item"
	// ProgressCurrentAttr is the item's absolute completed amount. (int64)
	ProgressCurrentAttr = "dagger.io/progress.current"
	// ProgressTotalAttr is the item's expected final amount. Zero or absent
	// means the total is unknown (indeterminate). (int64)
	ProgressTotalAttr = "dagger.io/progress.total"
	// ProgressUnitAttr optionally names the unit of current/total, e.g.
	// "bytes", for human-readable display. (string)
	ProgressUnitAttr = "dagger.io/progress.unit"
)

// Call payloads over OTel logs.
//
// A client rebuilds a dagql call ID by walking the chain a call references
// and looking up a payload for EVERY frame it reaches (dagui's
// extractIntoDAG). New engines therefore publish a call's root and complete
// transitive closure as log records when they emit that call's span, minus
// frames already sent to the same delivery domain.
//
// CallPayloadContentType is the dagger.io/content.type value identifying such
// a record: its body is one deterministic protobuf encoding of callpbv1.Call.
// The payload carries its own Call.Digest, which consumers use verbatim. Like
// every content type, it describes the body — records carry it under the
// ordinary core instrumentation scope.
const CallPayloadContentType = "application/vnd.dagger.call+proto"

// CallPayloadDigestAttr repeats a call payload record's embedded Call.Digest
// as a log attribute, so a log store can find a payload by digest without
// decoding bodies. The body stays authoritative; consumers that decode it
// need not read this.
//
// It is deliberately not dagger.io/dag.digest: on a log record that key
// already means "render this beneath the call that created the digest"
// (dagui's routeLog), which a payload record must never trigger.
const CallPayloadDigestAttr = "dagger.io/dag.call.digest"

// Agent directory (dagger.io/agent.*).
//
// Async agents (hack/designs/async-agents.md) are long-lived, addressable
// evaluation loops. The design deliberately renounces a session-wide agent
// namespace — you can only message an agent whose ID you hold — and makes
// TELEMETRY the discovery plane instead: the loop span is the authoritative
// "an agent runtime lives here" marker, and a client builds its roster by
// folding these attributes out of the trace it already ingests.
//
// The vocabulary is split across the two telemetry record types on purpose,
// because they have different mutability:
//
//   - IMMUTABLE identity facts (AgentAttr, AgentIDAttr, AgentNameAttr,
//     AgentCallDigestAttr) ride SPAN attributes on the loop span. They are
//     known when the span starts and never change, which is the only thing
//     span attributes can express: a live span is exported as a snapshot
//     taken at start (LiveSpanProcessor.OnStart), and heartbeats re-export
//     that same frozen snapshot, so an attribute written later would never
//     reach a client.
//
//   - MUTABLE state (AgentStateAttr, AgentStopReasonAttr,
//     AgentSnapshotDigestAttr) rides revisioned agent control LOG RECORDS
//     (engine/agentcontrol), each a complete projection of the agent rather
//     than a delta. The highest revision in a namespace wins.
//
// A control record is agent data, not log text: consumers fold it into the
// agent's roster entry and must not render it as output.
const (
	// AgentAttr marks the long-lived loop span of a started agent runtime.
	// The span exists iff the loop actually started, runs exactly as long as
	// the loop does, and its subtree carries the agent's turns. (bool)
	AgentAttr = "dagger.io/agent"

	// AgentIDAttr is the agent's spawn-minted instance ID — the identity that
	// makes two spawns of an identical composition two different agents. It
	// is the roster's grouping key, NOT the span ID: a resume-retry relaunches
	// the loop, so one agent can own several loop spans over its life. (string)
	AgentIDAttr = "dagger.io/agent.id"

	// AgentNameAttr is the agent's display label, for showing in a roster
	// alongside AgentIDAttr. It carries no identity: two agents may share a
	// name. (string)
	AgentNameAttr = "dagger.io/agent.name"

	// AgentCallDigestAttr is the DAG digest of the call that produced the
	// agent value, letting a client reconstruct a real, sendable handle from
	// the trace — the same trick LLMCallDigestAttr plays for branching from a
	// message. This is what turns the directory from a readout into an
	// address book; a client that cannot resolve the digest (e.g. one that
	// attached late and lacks the call payload) must degrade to a read-only
	// roster entry rather than fail. (string)
	AgentCallDigestAttr = "dagger.io/agent.call.digest"

	// AgentStateAttr carries the agent's projected lifecycle state: one of
	// the AgentState enum tokens ("IDLE", "RUNNING", "WAITING_INPUT",
	// "PAUSED", "STOPPED", "FAILED"). (string)
	AgentStateAttr = "dagger.io/agent.state"

	// AgentStopReasonAttr distinguishes a stop somebody asked for from a stop
	// the session's teardown performed: "EXPLICIT" | "SESSION". Empty unless
	// the state is STOPPED.
	//
	// Without it every agent in a cleanly closed session looks dismissed:
	// session close kills every runtime (AgentRuntimes.KillAll), so a
	// deliberately stopped worker and a merely torn-down one both project
	// STOPPED — and a client restoring that trace must either resurrect the
	// dismissals or restore nothing at all. (string)
	AgentStopReasonAttr = "dagger.io/agent.stop.reason"

	// AgentSnapshotDigestAttr carries the recipe digest of the agent's last
	// committed LLM call, updated on every commit (each step, each drained
	// message, and once at loop start for the seed).
	//
	// This is the resume anchor: a client rebuilds the conversation's ID from
	// the call-payload log records above and re-hydrates the instance from it;
	// archive finalization verifies the anchor's recipe closure was delivered.
	// (string)
	AgentSnapshotDigestAttr = "dagger.io/agent.snapshot.digest"

	// AgentRewindFromDigestAttr and AgentRewindToDigestAttr mark a REWIND
	// marker span: a conversation message span the engine emits beneath the
	// loop span when Agent.reseed replaces the committed conversation with
	// one of its own ancestors (inline prompt editing). From is the RECIPE
	// digest of the conversation being abandoned, To the recipe digest of the
	// one adopted — the LLM state just before the edited prompt.
	//
	// Like AgentSnapshotDigestAttr they are recipe digests, but their consumer
	// is the transcript, not resume: every message span carries the recipe
	// digest of the LLM call it belongs to (LLMCallDigestAttr), so a client
	// walks the call payloads from From back to To and marks every message on
	// that stretch as no longer part of the conversation. Without this the
	// trace renders a linear transcript while the model's history has forked.
	// A reseed that is not a rewind (compaction, a workspace rebind, a model
	// change) emits no marker: nothing the transcript shows was abandoned.
	// (string)
	AgentRewindFromDigestAttr = "dagger.io/agent.rewind.from"
	AgentRewindToDigestAttr   = "dagger.io/agent.rewind.to"
)

// wcprof × OTel vocabulary.
//
// These attributes let the engine emit, on its ordinary OTel spans, the
// wait-edge / shared-execution / causal-parent information that the native
// wcprof recorder records inline (engine/wcprof). They are the *only* new
// vocabulary the OTel profiling source introduces; everything else reuses
// existing dagger.io/* attributes. A single definition is shared by the
// offline analyzer and the engine emit sites, so the two can never diverge on a
// key or an encoding. Three conventions organize the vocabulary below: the
// wait-edge wire format (a wait is a link on the WAITER carrying the target op
// and the blocked interval, never a fan-in of links on the target); the
// target-before-primitive ordering that guarantees a joiner always reads a valid
// wait target; and the causal-parent override that lets lazy-re-pointed work keep
// its UI parent while naming its real cause.
const (
	// WcprofOpKindAttr (string) carries the wcprof op kind for a span when the
	// engine knows it, so the loader classifies the op without guessing —
	// e.g. "call_exec", "lazy", "service_start", "exec", "internal", "io". When
	// present it always wins over the loader's structural classification.
	WcprofOpKindAttr = "wcprof.op.kind"

	// WcprofWorkTypeAttr (string) coarsely attributes an op's self-time so
	// analysis can separate engine overhead from user workload and external
	// I/O: one of "engine", "user", "external". Absent ⇒ "engine".
	WcprofWorkTypeAttr = "wcprof.work_type"

	// WcprofParentAttr (string) is an explicit *causal*-parent override for a
	// span whose parentId is deliberately a non-causal UI parent (the lazy
	// re-point: deferred work keeps rendering under the producer call that returned
	// it, a span that already ended, so parentId there cannot be its cause). Its
	// value is the causal parent's OTel span
	// id encoded as the lower-hex string hex.EncodeToString(spanID[:]) — the
	// 16-char form spans/links use on the wire — so the stamping span processor
	// and the loader cannot diverge on encoding. The loader's causal parent is
	// WcprofParentAttr ?? parentId; it only ever *reads* this, never derives it.
	WcprofParentAttr = "wcprof.parent"

	// Wait-edge link attributes. A wait edge is emitted as a span link on the
	// *waiter*'s span carrying LinkPurposeAttr=LinkPurposeWait, plus these.
	// Timestamps are absolute Unix nanoseconds encoded as decimal strings: the
	// engine only knows wall-clock at emit time (the trace epoch is unknowable
	// until all spans are ingested, so the loader rebases), and decimal strings
	// round-trip exactly through Cloud's map[string]any JSON decode where a
	// number would be coerced to float64 and lose nanosecond precision above
	// 2^53.
	//
	// WcprofWaitStartUnixNanoAttr / WcprofWaitEndUnixNanoAttr bound the blocked
	// interval (decimal-string absolute Unix nanos).
	WcprofWaitStartUnixNanoAttr = "wcprof.wait.start_unix_ns"
	WcprofWaitEndUnixNanoAttr   = "wcprof.wait.end_unix_ns"
	// WcprofWaitReasonAttr (string) names why the waiter blocked: one of
	// "singleflight", "call_exec", "lazy", "service", "lock", "exec", "io",
	// "attach", or, for a reported task, "dependency".
	WcprofWaitReasonAttr = "wcprof.wait.reason"
	// WcprofWaitIdentAttr (string) names the awaited resource for waits that
	// have no target span (reason "lock"), in place of the link's target span id.
	WcprofWaitIdentAttr = "wcprof.wait.ident"

	// WcprofExecArgvAttr (string) carries the user command of a container-exec
	// processRun span so the offline analyzer ranks the exec by its real argv
	// (e.g. "go build") instead of the anonymous exec.processRun blob. Its value
	// is the scrubbed, bounded argv encoded as a single scalar JSON-array string
	// (e.g. `["go","build","./..."]`) — the SAME bytes the native recorder interns
	// as its MetaID, so both sources reconstruct an identical argv (cross-source
	// parity). It is a scalar string (not an OTLP array) so it survives Cloud's
	// map[string]any attribute decode bit-exact, like the decimal-string wait
	// timings above.
	WcprofExecArgvAttr = "wcprof.exec.argv"

	// Reporting contract: clients and programs inside execs report their own
	// work, its dependencies and their limited resources with these, on spans
	// whose WcprofOpKindAttr is "task", "task_group", "resource" or
	// "acquire". engine/wcprof/contract decodes them.
	//
	// WcprofLabelAttr (string) names an op for comparisons, e.g. a Go import
	// path.
	WcprofLabelAttr = "wcprof.label"
	// WcprofProducerAttr (string) identifies the producer of a reported span,
	// the same on all its spans, for completeness accounting.
	WcprofProducerAttr = "wcprof.producer"
	// WcprofResourceNameAttr, WcprofResourceCapacityAttr (decimal string) and
	// WcprofResourcePolicyAttr ("priority_fifo" or "fifo") describe a
	// "resource" span. The instance's ID is that span's span ID.
	WcprofResourceNameAttr     = "wcprof.resource.name"
	WcprofResourceCapacityAttr = "wcprof.resource.capacity"
	WcprofResourcePolicyAttr   = "wcprof.resource.policy"
	// On an "acquire" span: WcprofResourceIDAttr is the resource span's span
	// ID (lower-hex); WcprofResourcePriorityAttr a decimal string, larger
	// first; WcprofResourcePriorityInputsAttr an optional JSON object string
	// of what the priority was computed from; WcprofResourceGrantedUnixNanoAttr
	// when the unit was granted (decimal string, absent if never); and
	// WcprofResourceOutcomeAttr "released", "cancelled" or "held". The span
	// starts at the request and ends at the release.
	WcprofResourceIDAttr              = "wcprof.resource.id"
	WcprofResourcePriorityAttr        = "wcprof.resource.priority"
	WcprofResourcePriorityInputsAttr  = "wcprof.resource.priority_inputs"
	WcprofResourceGrantedUnixNanoAttr = "wcprof.resource.granted_unix_ns"
	WcprofResourceOutcomeAttr         = "wcprof.resource.outcome"
	// A producer's completeness carrier: WcprofProducerCompleteAttr (bool
	// true) with WcprofProducerSpanCountAttr, the number of its other spans
	// carrying WcprofProducerAttr, and WcprofProducerDroppedAttr, how many it
	// failed to export (both decimal strings).
	WcprofProducerCompleteAttr  = "wcprof.producer.complete"
	WcprofProducerSpanCountAttr = "wcprof.producer.span_count"
	WcprofProducerDroppedAttr   = "wcprof.producer.dropped"

	// WcprofUsageAttrPrefix prefixes an exec.run span's resource readings,
	// one set per scope (see wcprof's UsageScope constants):
	// <prefix><scope>.cpu_user_us, .cpu_system_us, and when known
	// .mem_peak_bytes, .faults_minor, .faults_major, .faults_huge,
	// .cpu_stall_us and .mem_stall_us, int64 attributes, the same readings the
	// recorder dumps as usage events.
	WcprofUsageAttrPrefix = "wcprof.usage."

	// LinkPurposeWait is a new value for telemetry.LinkPurposeAttr
	// ("dagger.io/link.purpose"), alongside the existing "cause"/"error_origin"
	// (defined in github.com/dagger/otel-go, which this repo cannot edit). It
	// marks a span link as a runtime wait edge for the wcprof analyzer.
	LinkPurposeWait = "wait"

	// WaitSessionAttr (bool true) marks the span of a call that waits on the
	// run of another session, started when the call joins that run and ended
	// when the wait ends, as a child of the call's span. It is what a live view
	// reads of a joined call that is still waiting, since the wait edge
	// (LinkPurposeWait) is emitted only when a wait ends: the call shows as
	// waiting on another session while the span runs.
	WaitSessionAttr = "dagger.io/wait.session"

	// Completeness checksum (leaf-drop detection). The reference-based
	// validation signals (OrphanedParents/UnresolvedWaitTargets) catch loss that breaks an
	// EDGE, but a dropped LEAF span that nothing references leaves no evidence — so a
	// large Cloud trace with the residual CLI→Cloud export drop could pass validation while
	// silently incomplete. The producer therefore declares how many spans it emitted,
	// and the loader refuses a trace that received fewer (faithful data or refuse,
	// never a wrong answer). A dropped leaf is otherwise undetectable from the trace.

	// WcprofEngineSpanAttr (bool true) marks a span the ENGINE emitted for a trace
	// while wcprof records — the counted, ranking-critical population. Stamped at span
	// creation by the engine's per-session span-count processor (engine/server). A
	// trace with no marks and no declared total wasn't recorded, and the loader reports
	// its completeness as unknown. The loader counts
	// these to reconcile against the declared total; CLI-shell and HTTP/buildkit
	// spans (which the engine does not count) are unmarked and excluded, so they
	// cannot cause a false pass/fail.
	WcprofEngineSpanAttr = "wcprof.engine_span"

	// WcprofSessionSpanCountAttr (string-encoded int, like the other wcprof numeric
	// attrs) is the EXACT TOTAL number of engine spans the engine emitted for this
	// trace, stamped at SESSION TEARDOWN on the WcprofSessionCompleteAttr carrier
	// span — after every query is drained and every service stopped, so it is the
	// final total, not a running floor. The loader compares the count of received
	// WcprofEngineSpanAttr spans to this declared total: because the declaration is
	// the exact final (received <= total always), received < total ⇒ spans dropped ⇒
	// hard-fail; absent on a trace with marked spans ⇒ unverifiable ⇒ hard-fail.
	WcprofSessionSpanCountAttr = "wcprof.session_span_count"

	// WcprofSessionCompleteAttr (bool true) marks the dedicated session-teardown
	// carrier span that declares WcprofSessionSpanCountAttr. It is a pure count
	// messenger, NOT a unit of work and NOT a counted engine span: the producer's
	// span-count processor skips it (so it is excluded from the total it carries —
	// no chicken-and-egg) and the loader drops it from the compiled ops (so the
	// graph and simulation are untouched) after reading its count.
	WcprofSessionCompleteAttr = "wcprof.session_complete"
)

// Cache-evidence contract (dagger.io/cache.*).
//
// These attributes record, on the ordinary per-call span the engine already
// emits, the cache-decision facts that otherwise exist only transiently inside
// dagql's lookup: what the cache decided (outcome/route), why a miss missed
// (expiry, session-resource filtering, unknown input), and the engine-derived
// structural identity of the call (self digest, ordered structural inputs,
// pairing digest, recorded output content digest). They exist so a trace
// consumer can explain cache non-reuse from recorded facts instead of
// re-deriving engine internals from span shapes.
//
// Wire shape: every value is an OTLP STRING except the structural-input
// list, which is a native OTLP string ARRAY (StringSliceValue). The string
// values follow the wcprof×OTel precedent above and for the same reason —
// Cloud ingestion JSON-encodes each attribute value into a ClickHouse
// Map(String,String) and the read path re-decodes heuristically (bare or
// quoted true/false become bools, leading-digit values become numbers,
// quoted strings round-trip as strings). The value tokens below are chosen
// so that trip is loss-free: enum tokens and digest values
// (algorithm-prefixed) can never collide with true/false/null or a leading
// digit; the boolean facts are emitted as "true" only when true (absent
// means false) and intentionally decode into real bools; the unknown-input
// index, result numbers and Unix times are decimal strings. The array values
// (structural inputs, dependencies, parts) survive the same trip as JSON
// arrays of strings, which is exactly how consumers read them back.
//
// Producer condition: the attributes are stamped by core.AroundFunc's completion
// callback from a request-only evidence carrier (dagql.CacheDecision) that
// core allocates only when the call reports (CallRequest.CacheReported) on a
// recording span and is not ProfileSkip-classified — so suppressed,
// deduplicated, introspection, meta and profile-skipped calls record nothing.
// A call that shows no span of its own, hidden or without telemetry, reports on
// a span made for that alone, which no view shows.
const (
	// CacheContractAttr is the producer-contract version marker. Consumers must
	// read cache.* facts only from spans carrying this marker and treat unknown
	// versions as not eligible. Semantics of every fact within a version are
	// frozen once released; new optional facts may be added under the same
	// version (presence-detected); any semantic change to an existing fact
	// requires bumping the version. Stamped whenever the evidence carrier
	// stamps, so it governs every other cache.* attribute on the span.
	CacheContractAttr = "dagger.io/cache.contract"
	// CacheContractV1 is the current (and first) contract version value.
	CacheContractV1 = "1"

	// CacheOutcomeAttr is what the cache decided for this call: one of
	// CacheOutcomeHit (reused a cached result), CacheOutcomeExecuted (miss —
	// the resolver ran), CacheOutcomeJoined (deduplicated into concurrent
	// identical in-flight work under the same concurrency key), or
	// CacheOutcomeUncached (DoNotCache policy: no lookup, no dedupe, no
	// publication). A hit on a still-pending lazy shell stamps
	// CacheOutcomeHit — the lookup fact — while the separate evaluation facts
	// (dagger.io/dag.cached, dagger.io/dag.pending) keep their existing
	// meaning.
	CacheOutcomeAttr     = "dagger.io/cache.outcome"
	CacheOutcomeHit      = "hit"
	CacheOutcomeExecuted = "executed"
	CacheOutcomeJoined   = "joined"
	CacheOutcomeUncached = "uncached"

	// CacheHitRouteAttr (hits only) is how the hit was found:
	// CacheHitRouteRecipe (exact match of the call's key), CacheHitRouteDigest
	// (extra-digest equivalence, e.g. a content digest carried by the request),
	// or CacheHitRouteStructural (structural term over the call's self digest
	// and its inputs' equivalence classes), or CacheHitRouteReadRecord (a
	// module function's call at another commit, which read the same as this
	// call does: the calls the function made were made again here, and
	// returned what they did there), or CacheHitRouteScope (an earlier call of
	// the same session, whose result depends on more than the call's key names,
	// and is reused only there).
	CacheHitRouteAttr       = "dagger.io/cache.hit.route"
	CacheHitRouteRecipe     = "recipe"
	CacheHitRouteDigest     = "digest"
	CacheHitRouteStructural = "structural"
	CacheHitRouteReadRecord = "read-record"
	CacheHitRouteScope      = "scope"

	// CacheHitFoundOnlyAttr ("true", hits only, absent otherwise) records that
	// only a digest that only finds results reached the entry, so the engine
	// learned nothing of the call from the hit: the call's digests and term
	// name nothing about the value it returned.
	CacheHitFoundOnlyAttr = "dagger.io/cache.hit.found_only"

	// CacheHitRemoteAttr ("true", hits only, absent otherwise) records that
	// the value the hit served came from the remote cache: a Cloud merge
	// installed it, and no local work has replaced it since. A merge that
	// kept the engine's own value, or a Cloud holding alone, does not count.
	// The fact survives an engine restart.
	CacheHitRemoteAttr = "dagger.io/cache.hit.remote"
	// CacheHitMergedAtAttr (with CacheHitRemoteAttr) is the time the merge
	// that installed the served value committed, in decimal-string absolute
	// Unix nanoseconds, comparable with CacheLookupAtAttr. The engine keeps it
	// in memory only, so it is absent for a value restored after a restart.
	CacheHitMergedAtAttr = "dagger.io/cache.hit.merged_at_unix_ns"
	// CacheHitMergedRouteAttr (with CacheHitMergedAtAttr) is the route that
	// merge brought the served value by: "set_file" (a part of a set file
	// the engine restored), "deferred" (a merge of roots the engine's
	// lookups deferred to its queue), "lookup" (a merge answering one of the
	// engine's lookups), or "unnamed". CacheHitMergeAttr is the service's
	// number for a deferred or a lookup merge, as in its remotecache.merge
	// spans, in decimal;
	// CacheHitMergedFileAttr names a set file's. CacheHitFirstUseAttr
	// ("true", absent otherwise) records that the record's payload was still
	// left for its first use when the lookup chose it: this hit's decode
	// prepared it, unless another use racing it did first.
	CacheHitMergedRouteAttr = "dagger.io/cache.hit.merged_route"
	CacheHitMergeAttr       = "dagger.io/cache.hit.merge"
	CacheHitMergedFileAttr  = "dagger.io/cache.hit.merged_file"
	CacheHitFirstUseAttr    = "dagger.io/cache.hit.first_use"

	// What a hit's own time after its lookup is made of (hits only, each
	// absent when there is nothing to say). CacheHitLoadedAtAttr is when the
	// hit's value was loaded: its payload, and those of the results it
	// references, decoded where they weren't yet. CacheHitServedAtAttr is
	// when the cache handed the hit back, its retention edge and the
	// session's record of it done. Both are decimal-string absolute Unix
	// nanoseconds, comparable with CacheLookupAtAttr: with the span's start
	// and end they split its time into the lookup, the load, the serving and
	// the span's end. CacheHitDecodedAttr is how many entries the load
	// decoded, in decimal. CacheHitWaitsAttr is what the hit's own work after
	// its lookup waited for, to the span's end, as "<kind>=<nanoseconds>"
	// strings sorted by kind: "graph.<writer>" for the cache's graph lock,
	// by the kind of writer whose release let each wait in (lookup,
	// publication, restore, merge, export, offer, part, teach,
	// dependency, evaluation, upkeep, hold, other, or readers when no writer
	// did), "decode" for another caller's decode of an entry the hit loads,
	// and "attach" for an entry's dependency attachment.
	CacheHitLoadedAtAttr = "dagger.io/cache.hit.loaded_at_unix_ns"
	CacheHitServedAtAttr = "dagger.io/cache.hit.served_at_unix_ns"
	CacheHitDecodedAttr  = "dagger.io/cache.hit.decoded"
	CacheHitWaitsAttr    = "dagger.io/cache.hit.waits"

	// CacheLookupAtAttr is the time the call's cache lookup chose its
	// candidates, in decimal-string absolute Unix nanoseconds, for hit,
	// executed and joined calls (an uncached call does no lookup). It is read
	// under the same lock a merge commits under, so it orders the lookup
	// against CacheHitMergedAtAttr exactly; the span's start is earlier.
	CacheLookupAtAttr = "dagger.io/cache.lookup.at_unix_ns"

	// CacheMissIncompatibleCandidatesAttr ("true", executed misses only, absent
	// otherwise) records that non-expired candidate results existed but none
	// satisfied this session's resource requirements (secrets/sockets the
	// session has not loaded). It is an existence flag, not a count: expiry is
	// applied during candidate accumulation, so on a miss a non-empty candidate
	// set means every surviving candidate failed the session-resource filter.
	CacheMissIncompatibleCandidatesAttr = "dagger.io/cache.miss.incompatible_candidates"

	// CacheMissUnavailablePartsAttr ("true", executed misses only, absent
	// otherwise) records that a candidate result existed but was passed by for
	// want of a file, which the call runs again to make. Either
	//
	//   - a part of the value that a demand found no source for is still
	//     incomplete: another engine sent the value without that part, and the
	//     offer of it is gone or failed; or
	//   - a merged record named the run that made the value, or one below it,
	//     and not all of the run's files have been offered. A service that keeps
	//     the rule of protocol.Row.Run causes this only by losing a file later:
	//     a set file's table then lists it as gone.
	CacheMissUnavailablePartsAttr = "dagger.io/cache.miss.unavailable_parts"

	// CacheMissSawExpiredAttr ("true", executed misses only, absent otherwise)
	// records that TTL expiry eliminated at least one otherwise-matching result
	// during candidate accumulation.
	CacheMissSawExpiredAttr = "dagger.io/cache.miss.saw_expired"

	// CacheMissUnknownInputAttr (executed misses only) is the decimal-string
	// index into this span's CacheStructuralInputsAttr list of the first input
	// digest that had no equivalence class at lookup time, which made the
	// structural (equivalence) lookup impossible. The semantics are
	// deliberately narrow: "equivalence lookup was skipped because this input
	// digest was unknown to the cache at that moment" — digest knowledge is
	// current cache state, not history, so this does NOT mean "first run".
	// Absent when every input was known.
	CacheMissUnknownInputAttr = "dagger.io/cache.miss.unknown_input"

	// The two serve-time misses: the lookup chose a hit, and serving it then
	// failed, so the call executed. Each is "true", executed misses only,
	// absent otherwise. A call that joined after one stamps neither, as for
	// the other miss facts.
	//
	// CacheMissProducerReleasedAttr: the hit's attachment was refused because
	// the session that produced it was released first.
	CacheMissProducerReleasedAttr = "dagger.io/cache.miss.producer_released"
	// CacheMissRequirementsGrewAttr: the hit's session-resource requirements
	// grew after it was chosen, beyond what this session has loaded.
	CacheMissRequirementsGrewAttr = "dagger.io/cache.miss.requirements_grew"

	// CacheReadPlansCheckedAttr and CacheReadStepsCheckedAttr (decimal
	// strings, hits and executed misses, absent when no plan was checked) say
	// what a module function's call that missed by its own key cost before it
	// ran or was answered by a record of what the function read at another
	// commit (CacheHitRouteReadRecord): how many plans of such reads were made
	// again here, and how many steps those made. A check that finds nothing
	// costs them as one that answers.
	CacheReadPlansCheckedAttr = "dagger.io/cache.read.plans_checked"
	CacheReadStepsCheckedAttr = "dagger.io/cache.read.steps_checked"
	// CacheReadStepsByManifestAttr (a decimal string, present when it is not
	// zero) is how many of those steps a manifest digest answered alone: the
	// cache held no result of the step, and the class of its digest was the
	// answer the record had. A hit on a record whose steps all found a result
	// does not have it.
	CacheReadStepsByManifestAttr = "dagger.io/cache.read.steps_by_manifest"
	// CacheReadPlansEvictedAttr (a decimal string, present when it is not
	// zero) is how many plans of what the function read the cache evicted to
	// keep the record of this call: a base keeps at most eight plans for one
	// set of the call's inputs, and a record that is one too many evicts the
	// plan used longest ago, with its records, or is not kept when it is that
	// plan itself. Without it the call evicted none.
	CacheReadPlansEvictedAttr = "dagger.io/cache.read.plans_evicted"

	// CacheReadUnrecordedAttr (executed calls of module functions that
	// succeeded, absent when a record of what the function read was kept and
	// for a call that failed, which has no result to keep one for) says why
	// none was: a
	// fixed code, such as "uncheckable_read" or "hook_declined", for the rule
	// that ended the function's chance of one. Without a record no call of
	// the function at another commit is answered from this one, though the same call can be
	// (CacheReuseRecordedAttr). The detail
	// of the reason stays in the engine's log, and no value of the call is
	// reported. CacheReadUnrecordedCallAttr is the call that ended the chance
	// ("Query.currentWorkspace"), absent when the function's own result or the
	// hook did.
	CacheReadUnrecordedAttr     = "dagger.io/cache.read.unrecorded"
	CacheReadUnrecordedCallAttr = "dagger.io/cache.read.unrecorded_call"

	// CallReadsAttr (calls of module functions that returned the entry of
	// another call, and calls that are answered with one for a time, absent
	// otherwise) is the records of what the function read
	// that the call made or was answered by, for the remote cache to send
	// with the call it keeps to an engine that runs the function at another
	// commit: a JSON list of records (dagql.TransferredRead) that
	// name their classes by digests, compressed with zstd and base64 encoded.
	// What binds the call to the entry for a time is the first of them. They
	// are at most 16 KiB compressed. If they are more, the last ones are left out, and
	// CacheReadOmittedBytesAttr (a decimal string, as the other cache facts
	// are) says how large they all were compressed, so a trace shows why an engine
	// that started fresh ran the function.
	CallReadsAttr             = "dagger.io/cache.call.reads"
	CacheReadOmittedBytesAttr = "dagger.io/cache.read_omitted_bytes"

	// CallExtrasAttr (calls that returned the entry of another recipe, absent
	// otherwise) is the extra digests of the call's own request: a JSON array of
	// {"Digest","Label"}, [] for none (protocol.EncodeCallExtras). With the
	// call's key (CacheCallKeyAttr), CacheSelfDigestAttr and
	// CacheStructuralInputsAttr it is the call the remote cache keeps on the
	// entry, so that the call hits on an engine that gets the entry. Absent on
	// an uncached call, on one that declined reuse of its result and on one
	// that no other session can match, none of which is kept.
	CallExtrasAttr = "dagger.io/cache.call.extras"

	// Remote candidates a miss lost, each "true", executed misses only,
	// absent otherwise. A remote candidate is a value a Cloud merge installed
	// (as for CacheHitRemoteAttr).
	//
	// CacheMissExpiredRemoteAttr (with CacheMissSawExpiredAttr): a candidate
	// expiry eliminated was a remote one.
	CacheMissExpiredRemoteAttr = "dagger.io/cache.miss.expired_remote"
	// CacheMissIncompatibleRemoteAttr (with
	// CacheMissIncompatibleCandidatesAttr): a candidate this session's
	// resources did not satisfy was a remote one.
	CacheMissIncompatibleRemoteAttr = "dagger.io/cache.miss.incompatible_remote"
	// CacheMissChosenRemoteAttr (with a serve-time miss,
	// CacheMissProducerReleasedAttr or CacheMissRequirementsGrewAttr): the hit
	// the lookup chose, and then failed to serve, was a remote one.
	CacheMissChosenRemoteAttr = "dagger.io/cache.miss.chosen_remote"

	// CacheMissFreshInputsAttr (executed misses only) lists, as decimal-string
	// indices into CacheStructuralInputsAttr (native string array), the
	// inputs whose equivalence class was the input of no term at lookup time,
	// so the structural lookup could match nothing: the inputs new to the
	// cache. Like CacheMissUnknownInputAttr, it reads current cache state, not
	// history. It is recorded only when every input was known (no
	// CacheMissUnknownInputAttr), and absent when there are none. A
	// receiver's structural input is its V: the dagger.io/dag.digest of the
	// call span that produced it, unless a run is apart in or below it.
	CacheMissFreshInputsAttr = "dagger.io/cache.miss.fresh_inputs"

	// CacheMissRemoteLookupAttr (executed misses only) is what the miss did
	// about asking the remote cache service for the call's value:
	// CacheMissRemoteLookupQueued when it queued a lookup,
	// CacheMissRemoteLookupAsked when the call's recipe was already asked for
	// on the engine's connection, CacheMissRemoteLookupDropped when the lookup
	// queue was full. Absent when the miss asked nothing: no connection serves
	// lookups, or the call is keyed to its session, client or call and has no
	// extra digest, so no other engine can have it.
	//
	// A deployed service reads these values to tell whether a call asked it,
	// and serves engines of several releases. So changing one is a change of
	// the wire (engine/remotecache/protocol).
	CacheMissRemoteLookupAttr    = "dagger.io/cache.miss.remote_lookup"
	CacheMissRemoteLookupQueued  = "queued"
	CacheMissRemoteLookupAsked   = "asked"
	CacheMissRemoteLookupDropped = "dropped"

	// CacheAdoptedAttr ("true", executed and joined calls, absent otherwise)
	// records that the publication of the call's value adopted its recipe's
	// live current entry instead: the call ran, its new value was released,
	// and CacheResultIDAttr names the adopted entry. CacheAdoptedRemoteAttr
	// ("true") adds that the entry's value came from a Cloud merge, and
	// CacheAdoptedMergedAtAttr is when that merge committed, in decimal-string
	// absolute Unix nanoseconds (in memory only, as for CacheHitMergedAtAttr).
	// Publication adopts by the recipe of the returned value's frame, which
	// can differ from the recipe the lookup used, so the merge can have
	// committed before or after the lookup: compare CacheAdoptedMergedAtAttr
	// with CacheLookupAtAttr, which is on the same clock.
	CacheAdoptedAttr         = "dagger.io/cache.adopted"
	CacheAdoptedRemoteAttr   = "dagger.io/cache.adopted.remote"
	CacheAdoptedMergedAtAttr = "dagger.io/cache.adopted.merged_at_unix_ns"

	// CacheValueRemoteAttr ("true", on a lazy-evaluation span, absent
	// otherwise) records that the value of the entry the attempt evaluated
	// came from a Cloud merge, as the attempt left it. With CacheOfferPartAttr
	// on the same span, it tells an evaluation an offer install satisfied
	// from one that ran. CacheValueMergedAtAttr is when that merge committed,
	// in decimal-string absolute Unix nanoseconds (in memory only).
	CacheValueRemoteAttr   = "dagger.io/cache.value.remote"
	CacheValueMergedAtAttr = "dagger.io/cache.value.merged_at_unix_ns"

	// CacheValueRerunNoOffersAttr ("true", on a lazy-evaluation span, absent
	// otherwise) marks the run of a value's recipe that the engine counted in
	// EngineStopEvent.RecordRerunsNoOffers: the value came from another
	// engine's record with no download address for any of its parts, so the
	// engine made it again. CacheResultIDAttr on the same span names the
	// entry, and each entry is marked on one span, the first run that logged
	// it.
	CacheValueRerunNoOffersAttr = "dagger.io/cache.value.rerun_no_offers"

	// CacheSelfDigestAttr is the engine-derived structural self digest of the
	// call: the operation, its literal arguments (sensitive values redacted),
	// implicit inputs, list selection and schema view — with reference-valued
	// inputs factored out into CacheStructuralInputsAttr. Two calls with equal
	// self digests are "the same operation over possibly different inputs".
	CacheSelfDigestAttr = "dagger.io/cache.self_digest"

	// CacheStructuralInputsAttr is the exact ordered structural-input digest
	// list the engine's equivalence lookup keys on — receiver, reference-valued
	// arguments in argument order, digest-witnessed strings, then the module
	// reference — emitted as a native OTLP string ARRAY (StringSliceValue),
	// the one non-STRING value in this contract. An input that is a result is
	// there by its V, which is a call's digest only where no run is apart in or
	// below it. Order is semantic:
	// CacheMissUnknownInputAttr indexes into this list. An empty-but-present
	// array means "structural identity stamped, no structural inputs";
	// absence means no structural identity was stamped at all. It is a
	// different projection than dagger.io/dag.inputs (which deduplicates and
	// omits the module), and that attribute is unchanged.
	CacheStructuralInputsAttr = "dagger.io/cache.structural_inputs"

	// CachePairingDigestAttr is the self digest computed with implicit inputs
	// excluded: "this operation, these literal arguments, this view/selection —
	// over whatever inputs, in whatever scope". It is the engine-authored
	// cross-run pairing anchor: equal pairing digests are counterpart
	// CANDIDATES for run-to-run comparison (an index, not proof), so
	// per-client/per-session implicit inputs can never break candidate
	// discovery, while remaining visible by name in dagger.io/dag.call. For a
	// call with no implicit inputs it equals CacheSelfDigestAttr.
	CachePairingDigestAttr = "dagger.io/cache.pairing_digest"

	// CacheCallerAttr is the recipe digest (dagger.io/dag.digest) of the
	// nearest enclosing cached call: the call this one was made while
	// running, a resolver's own call for the calls it selects, a module
	// function's call for the calls the module makes. It is omitted for a
	// call at its session's top. The remote cache service orders what it
	// sends an engine by it: an engine asks for its run's calls from the
	// top down, and never for those below a call it is served.
	CacheCallerAttr = "dagger.io/cache.caller"

	// CacheCallKeyAttr is the call's K, the call hashed with each input's V,
	// which names what it computes. Absent where it is the recipe digest of
	// the call (dagger.io/dag.digest). Calls over two runs of one receiver
	// share that digest and differ in their K.
	CacheCallKeyAttr = "dagger.io/cache.call.key"

	// CacheOutputContentDigestAttr is the completed result's RECORDED content
	// digest — the last content-labeled extra digest on the result's
	// authoritative call frame at span completion — emitted only when
	// non-empty, for any stamped outcome that returned a result (hit,
	// executed, and joined calls alike). It is deliberately the recorded fact
	// only (never the derived content-preferred digest): absence means "no
	// recorded content identity at completion", nothing more. A lazy result may
	// gain its content digest only after this span ends; that later fact is
	// simply not claimed here.
	CacheOutputContentDigestAttr = "dagger.io/cache.output.content_digest"

	// CacheFollowsFromInputsAttr ("true", absent otherwise) is the call's
	// field's declaration that its result is a function of its inputs and
	// arguments alone (dagql.FieldSpec.FollowsFromInputs): another engine's
	// run of the call is the same result wherever their inputs are. It rides
	// every call row with a cache decision, so the remote cache service reads
	// it from the row, as it learns each record, without the schema.
	CacheFollowsFromInputsAttr = "dagger.io/cache.follows_from_inputs"

	// CacheReuseDeclinedAttr ("true", absent otherwise) is the call's
	// resolver's declaration that its result is its caller's alone
	// (dagql.DeclineReuse): no other call may be answered with it, whatever
	// the call's key says. It rides every call span that ends with the mark,
	// whether the call made its result or returned one the cache held, and
	// whether or not the span has cache evidence. The span's request recipe
	// (dag.digest) is the call's key, which names no result the call
	// answered: a reader that learns calls from spans, as the remote cache
	// service does, must not attach the request, its term or the result's
	// content digest to the result, and must learn the result only under its
	// own recipe (dag.output).
	CacheReuseDeclinedAttr = "dagger.io/cache.reuse_declined"

	// CacheReuseRecordedAttr ("true", absent otherwise) rides beside
	// CacheReuseDeclinedAttr on a call whose result can answer a later call all
	// the same, though not by the call's key: the result was made of more than
	// the key says, such as where a Git ref was, or the call stands for a
	// shorter time than the entry it returned. The record that says when it can
	// is in the entry's own, or on the span as CallReadsAttr. A reader that keeps
	// entries for later calls keeps this one with its record, and still nothing of
	// the request. One that doesn't know the attribute keeps nothing, as for any
	// call that declined reuse.
	CacheReuseRecordedAttr = "dagger.io/cache.reuse_recorded"

	// CacheResultIDAttr is the decimal-string engine-local result number of
	// the call's cache-backed result, stamped for any stamped outcome that
	// returned one. Together with the cache identity resource attribute
	// (EngineCacheAttr) it names one entry of one cache for the cache's
	// lifetime.
	CacheResultIDAttr = "dagger.io/cache.result.id"

	// CacheRecipeAttr is the recipe digest of the entry a call returned, on
	// the span of a call hidden from the session's view, which reports only
	// its cache decision. Such a span carries no dagger.io/dag.output, which
	// would make it the result's creator in the session's rendering
	// (dagui.DB.CreatorSpans), nor its call frame: a consumer of the cache
	// contract reads this in its place.
	CacheRecipeAttr = "dagger.io/cache.recipe"

	// The entry's state in its cache, stamped beside CacheResultIDAttr when
	// the span ends, so a consumer can follow the cache's ownership without
	// the engine's internals. A lazy-evaluation span carries CacheResultIDAttr,
	// CacheDepsAttr, CachePartsAttr and CacheOutputContentDigestAttr for the
	// entry it evaluated, and no CacheOutcomeAttr.

	// CacheDepsAttr lists the result numbers of the entry's dependencies, of
	// every kind, as decimal strings (native string array). An empty list
	// records that the entry has none.
	CacheDepsAttr = "dagger.io/cache.deps"
	// CacheRetainedAttr is "true" when the entry has a retention edge, the
	// record that keeps it after its session, or when this call's publication
	// adds one; absent otherwise. It states the edge at the span's end, from
	// any source: this call, another call of the entry, or a merge that
	// rooted its record. What this call itself kept is CachePersistedAttr.
	CacheRetainedAttr = "dagger.io/cache.retained"
	// CachePersistedAttr is "true" on a call span when the call itself kept
	// its result past its session: its field is persistable and neither the
	// call nor the value it returned declined to persist, so its publication
	// or its hit gives the entry a retention edge of its own; absent
	// otherwise. It is the call's own, where CacheRetainedAttr is the entry's
	// state from any source: a call that keeps nothing reports the edge
	// another gave its entry as retained, and not as persisted.
	CachePersistedAttr = "dagger.io/cache.persisted"
	// CacheRetentionExpiresAttr is the retention edge's expiry, in decimal
	// Unix seconds, when retained and the edge expires.
	CacheRetentionExpiresAttr = "dagger.io/cache.retention.expires"
	// CacheExpiresAttr is the entry's own expiry, when it stops serving as a
	// cache hit, in decimal Unix seconds, when it has one.
	CacheExpiresAttr = "dagger.io/cache.expires"
	// CachePartsAttr lists the entry's complete parts: the parts its record
	// reports complete, including absent and metadata ones, which own no
	// filesystem bytes. Each is its part address (native string array). On a
	// lazy-evaluation span, it lists them as the attempt left them. The
	// attribute is omitted when there are none.
	CachePartsAttr = "dagger.io/cache.parts"
	// CachePartSizesAttr lists the raw, uncompressed size of each part in
	// CachePartsAttr, index-aligned, as decimal byte counts (native string
	// array). A File that travels as its own content is its file's size;
	// another part is the sum of the usage each layer of its snapshot chain
	// recorded when it was committed, which overcounts files a later layer
	// replaced or deleted. A part with no filesystem bytes is 0. It is stamped
	// only by an engine with the remote cache, beside CachePartsAttr, and
	// omitted when a size could not be read.
	CachePartSizesAttr = "dagger.io/cache.parts.sizes"
	// CacheSharedIntervalAttr is, on a lazy-evaluation span, when an earlier
	// evaluation did work that this one used too: a request that brought some
	// of this one's files along with its own, say. It is that work's start and
	// end, as decimal Unix nanoseconds (native string array). This span's own
	// time leaves the work out, so computing the value again takes both.
	// Absent on any other span.
	CacheSharedIntervalAttr = "dagger.io/cache.shared.interval"
	// CacheTypeAttr is the name of the entry's type, such as "Container".
	CacheTypeAttr = "dagger.io/cache.type"
	// CacheReplacementsAttr is the decimal-string count of the times the
	// entry's value was replaced in place under the same result number, read
	// with the state beside it: the parts, dependencies and expiry it names
	// belong to that value. Absent while the count is 0.
	CacheReplacementsAttr = "dagger.io/cache.replacements"
	// CacheValueAttr is the V of the entry, the digest that names what it
	// holds, read with the state beside it. A lazy-evaluation span of a bound
	// entry has it, also where it is the recipe digest of the entry's call. A
	// call's span leaves it out there, since the span gives that digest as
	// dag.output, or as dagger.io/cache.recipe on a call hidden from the
	// session's view. Absent from every span of an unbound entry, whose V names
	// a run that hasn't happened, and where the engine can't derive the digest.
	CacheValueAttr = "dagger.io/cache.value"
	// CacheValueWasAttr is the V the entry was made with, where it holds
	// another since it took a run or follows from an entry that did. No run
	// has the one it was made with: what was asked over the entry before is
	// asked over its value. Absent otherwise.
	CacheValueWasAttr = "dagger.io/cache.value.was"
	// CacheValueRunAttr names the run whose value the entry holds, where it
	// took one, as "cache/number/replacements" (protocol.ParseRunName): the
	// engine cache that made the run, by the ID that cache reports, its entry's
	// number there and that entry's replacement count. Absent on an entry that
	// holds no other entry's run.
	CacheValueRunAttr = "dagger.io/cache.value.run"
	// CacheUnboundAttr is "true" on an unbound entry: one whose step can differ
	// and hasn't run, or that follows from such an entry, so that no run of it
	// is named yet. Absent once it is bound.
	CacheUnboundAttr = "dagger.io/cache.unbound"
	// CacheUnboundCallAttr is an unbound entry's O: its call hashed with each
	// bound input's V and each unbound input's O. Absent where it is the recipe
	// digest of the call, and on a bound entry.
	CacheUnboundCallAttr = "dagger.io/cache.unbound.call"
	// CacheMixedAttr is "true" on an entry closed to new sessions for holding
	// parts of more than one run, and on one computed from such an entry. It is
	// no copy of the run its V names.
	CacheMixedAttr = "dagger.io/cache.mixed"
	// CacheRunAdoptersAttr (a native string array, read by
	// protocol.ParseAdoption) names entries that took another's run, and the
	// steps renamed above them, that no span had named: those of the call or
	// lazy evaluation, or of one before it. Each is "number/replacements/V", then
	// "/Was", the V it gave up for V, where that is another. An entry that took
	// a run adds it as CacheValueRunAttr names it, after Was, whose place stays,
	// empty, where it is unknown. A step that still stands on one that hasn't
	// run adds "/unbound" after Was: V is then only what was asked over.
	CacheRunAdoptersAttr = "dagger.io/cache.run_adopters"

	// CacheStoredPartAttr is, on a lazy-evaluation span whose attempt opened
	// a part this engine saved before (as a value restored from the engine's
	// own state is opened on its first use), that part's address, as in
	// CachePartsAttr. Such an attempt ran none of the value's step: a reader
	// that takes an evaluation for the engine computing the value leaves it
	// out, as it leaves out an offer's install (CacheOfferPartAttr). Absent on
	// any other span, and on an attempt that failed.
	CacheStoredPartAttr = "dagger.io/cache.stored.part"

	// A part installed from a Cloud offer, stamped on the lazy-evaluation
	// span of the task that installed it, which names the receiving entry
	// (CacheResultIDAttr). That task installs one part, and the demanding
	// call is an ancestor of the span by causal parent (WcprofParentAttr,
	// else the parent). Calls that join an install in progress wait on that
	// span.
	//
	// CacheOfferPartAttr is the installed part's address, as in
	// CachePartsAttr.
	CacheOfferPartAttr = "dagger.io/cache.offer.part"
	// CacheOfferBytesAttr is the decimal-string count of bytes downloaded for
	// the part: layers the engine already had are not downloaded.
	CacheOfferBytesAttr = "dagger.io/cache.offer.bytes"
	// CacheOfferDurationAttr is the decimal-string count of nanoseconds from
	// the start of the part's import to its install, over which the layers'
	// downloads run at once while the layers apply in order.
	CacheOfferDurationAttr = "dagger.io/cache.offer.duration_ns"
	// CacheOfferWaitedAttr is the decimal-string count of nanoseconds from the
	// start of the part's demand to the start of its import: selecting a
	// source, the demand's other work, and waits for other writers.
	CacheOfferWaitedAttr = "dagger.io/cache.offer.waited_ns"
	// CacheOfferLayersAttr is the decimal-string count of layers in the
	// offered chain, downloaded or not.
	CacheOfferLayersAttr = "dagger.io/cache.offer.layers"
	// CacheOfferRequestsAttr is the decimal-string count of HTTP requests
	// made for the part's content, reopened and renewed ones included.
	CacheOfferRequestsAttr = "dagger.io/cache.offer.requests"
	// CacheOfferResumesAttr is the decimal-string count of those requests
	// that resumed a response of a pack that ended before its end, from the
	// byte where it broke.
	CacheOfferResumesAttr = "dagger.io/cache.offer.resumes"
	// CacheOfferTTFBAttr is the decimal-string count of nanoseconds, summed
	// over those requests, from sending each to its response headers.
	CacheOfferTTFBAttr = "dagger.io/cache.offer.ttfb_ns"
	// CacheOfferConnsNewAttr is the decimal-string count of those requests
	// that opened a new connection rather than reusing an idle one.
	CacheOfferConnsNewAttr = "dagger.io/cache.offer.conns_new"
	// CacheOfferRenewAttr is the decimal-string count of nanoseconds spent
	// getting fresh content addresses from the service, waits on another
	// source's renewal included.
	CacheOfferRenewAttr = "dagger.io/cache.offer.renew_ns"
	// CacheOfferReadWaitAttr is the decimal-string count of nanoseconds spent
	// blocked reading the part's content, CacheOfferTTFBAttr included, summed
	// over the layers' reads, which run at once.
	CacheOfferReadWaitAttr = "dagger.io/cache.offer.read_wait_ns"
	// CacheOfferLayerWaitAttr is the decimal-string count of nanoseconds spent
	// waiting for another import of the same layer onto the same parent.
	CacheOfferLayerWaitAttr = "dagger.io/cache.offer.layer_wait_ns"
	// CacheOfferSlotWaitAttr is the decimal-string count of nanoseconds the
	// import's layers spent waiting for one of the engine's decode slots,
	// because as many layers as the slots were decoding already.
	CacheOfferSlotWaitAttr = "dagger.io/cache.offer.slot_wait_ns"
	// CacheOfferFetchAttr is the decimal-string count of nanoseconds the
	// import spent, layer by layer, getting each layer's blob into the local
	// content store: waiting for its download, or downloading it, and
	// writing, verifying and committing it. A blob downloaded ahead while
	// earlier layers applied counts in CacheOfferReadWaitAttr, not here.
	CacheOfferFetchAttr = "dagger.io/cache.offer.fetch_ns"
	// CacheOfferApplyAttr is the decimal-string count of nanoseconds spent
	// applying the fetched blobs to their snapshots.
	CacheOfferApplyAttr = "dagger.io/cache.offer.apply_ns"
	// CacheOfferImportAttr is the decimal-string count of nanoseconds the
	// chain's import took: CacheOfferLayerWaitAttr, CacheOfferSlotWaitAttr,
	// CacheOfferFetchAttr, CacheOfferApplyAttr and the snapshots' bookkeeping.
	CacheOfferImportAttr = "dagger.io/cache.offer.import_ns"
	// CacheOfferCommitAttr is the decimal-string count of nanoseconds from
	// the end of the import to the install: preparing and committing the
	// part, and retrying a refused commit.
	CacheOfferCommitAttr = "dagger.io/cache.offer.commit_ns"
	// CacheOfferStreamsAttr is the decimal-string count of the most
	// requests one of the part's blobs had open at once: 1 for a blob read on
	// one stream, more for a large blob read in ranged chunks.
	CacheOfferStreamsAttr = "dagger.io/cache.offer.streams"
	// CacheOfferRangeAttr is whether the blob store answered the part's
	// ranged requests: "206" when every answer was partial content, "200"
	// when any was the whole object instead, "off" when no request was made.
	CacheOfferRangeAttr = "dagger.io/cache.offer.range"
	// CacheOfferStatusesAttr counts each HTTP status of the part's
	// requests, as "206=5,403=1", in status order.
	CacheOfferStatusesAttr = "dagger.io/cache.offer.statuses"
	// CacheOfferAheadAttr is the decimal-string count of the part's layers
	// whose blob started downloading early, while the layer before it
	// applied.
	CacheOfferAheadAttr = "dagger.io/cache.offer.ahead"
	// CacheOfferJoinedAttr is the decimal-string count of the part's layers
	// whose blob came from a download another import had in progress.
	CacheOfferJoinedAttr = "dagger.io/cache.offer.joined"
	// CacheOfferPrefetchedAttr is the decimal-string count of the part's
	// layers whose blob background prefetching held, or was downloading,
	// when the import started.
	CacheOfferPrefetchedAttr = "dagger.io/cache.offer.prefetched"
	// CacheOfferPackedAttr is the decimal-string count of the part's layers
	// whose blob came with its pack's: read, joined, or held from an earlier
	// read.
	CacheOfferPackedAttr = "dagger.io/cache.offer.packed"

	// CacheSessionSpansAttr is the decimal-string count of the spans of one
	// session that carry CacheResultIDAttr, stamped on the session's
	// WcprofSessionCompleteAttr carrier span, which marks the session's end.
	CacheSessionSpansAttr = "dagger.io/cache.session.spans"
)

// Cache volume mounts.
//
// When the engine has prepared a cache volume's backing snapshot for an exec
// or service mount, or with cacheVolumes.dir has acquired its directory, it
// reports the preparation as a CacheVolumeMountEvent on the span that mounts
// the volume, with the attributes below. It is for diagnosing runs from their
// traces, so it is an event: neither the CLI nor Dagger Cloud shows events.
// The span belongs to the session, so its EngineCacheAttr resource attribute
// names the engine cache it ran in: another identity is another cache
// database (a new disk, or the same disk after the engine wiped its cache)
// or an engine of another cache pool, another generation on the same
// identity is another start of that cache, and the same generation is the
// same engine process.
const (
	CacheVolumeMountEvent = "cache volume mount"

	// CacheVolumeKeyAttr is the volume's key. (string)
	CacheVolumeKeyAttr = "dagger.io/cache_volume.key"
	// CacheVolumeNamespaceAttr is the volume's namespace, as the engine
	// resolved it when the caller gave none. (string)
	CacheVolumeNamespaceAttr = "dagger.io/cache_volume.namespace"
	// CacheVolumeSharingAttr is the volume's sharing mode: SHARED, LOCKED or
	// PRIVATE. (string)
	CacheVolumeSharingAttr = "dagger.io/cache_volume.sharing"
	// CacheVolumeTargetAttr is the path the volume is mounted at. (string)
	CacheVolumeTargetAttr = "dagger.io/cache_volume.target"
	// CacheVolumeSnapshotAttr is the ID of the volume's backing snapshot in
	// the engine's snapshot store. It stays the same when the engine reopens
	// the snapshot after a restart. (string)
	CacheVolumeSnapshotAttr = "dagger.io/cache_volume.snapshot"
	// CacheVolumeDirAttr is, with cacheVolumes.dir, the volume's ID in the
	// cache volume directory, set in place of CacheVolumeSnapshotAttr. Every
	// engine given the directory gives the volume the same ID. (string)
	CacheVolumeDirAttr = "dagger.io/cache_volume.dir"

	// CacheVolumeStateAttr is how the volume object got its backing snapshot,
	// reported by the first mount preparation since it got it; later
	// preparations report CacheVolumeStateReused. With cacheVolumes.dir, it
	// is how this engine got the volume's directory, reported by the
	// engine's first mount of it. It says nothing about the contents of the
	// volume. (string)
	CacheVolumeStateAttr = "dagger.io/cache_volume.state"
	// CacheVolumeStateNew: the engine created the snapshot, or the
	// directory, without a source directory.
	CacheVolumeStateNew = "new"
	// CacheVolumeStateSeeded: the engine created the snapshot, or the
	// directory, from the volume's source directory.
	CacheVolumeStateSeeded = "seeded"
	// CacheVolumeStateReopened: the engine reopened an existing snapshot from
	// disk, as after a restart, or after it released the volume and later
	// restored it from its cache. With cacheVolumes.dir: the volume was
	// already in the directory when this engine first mounted it, left by an
	// earlier engine or an earlier run of this one.
	CacheVolumeStateReopened = "reopened"
	// CacheVolumeStateOpen: another volume object of the same client already
	// had the snapshot open. Not reported with cacheVolumes.dir.
	CacheVolumeStateOpen = "open"
	// CacheVolumeStateReused: a mount of the volume was already prepared
	// since it got its snapshot; with cacheVolumes.dir, this engine already
	// mounted the volume.
	CacheVolumeStateReused = "reused"
	// CacheVolumeStateFilled: with cacheVolumes.dir, the engine filled the
	// directory from a copy of the volume that the remote cache service sent,
	// before its first mount of it. CacheVolumeFromAttr says which run saved
	// the copy.
	CacheVolumeStateFilled = "filled"
	// CacheVolumeFromAttr says which run saved the copy that the volume was
	// filled from, as the remote cache service names it, on a mount that
	// reports CacheVolumeStateFilled. (string)
	CacheVolumeFromAttr = "dagger.io/cache_volume.from"
)

// Engine cache events (dagger.io/engine.cache).
//
// Outside any session, the engine reports what happens to its dagql cache as
// OpenTelemetry log records on its own logger provider, exported to Dagger
// Cloud under the engine's own token when the engine-events switch is on.
// Each record's instrumentation scope is EngineEventScope, its body is the
// JSON encoding of the event's type below (an OTLP string), and it carries
// EngineEventAttr (the event's kind) and EngineCacheAttr (the cache's
// identity, which names its pool, and its generation). The record's timestamp
// is the engine's clock when the event happened; the process resource names the
// engine instance (service.instance.id).
const (
	// EngineEventScope is the instrumentation scope of engine cache events.
	EngineEventScope = "dagger.io/engine.cache"
	// EngineEventAttr is the record attribute holding the event's kind.
	EngineEventAttr = "dagger.io/engine.event"

	// EngineEventStart: the engine opened, and possibly restored, its cache
	// (EngineStartEvent).
	EngineEventStart = "engine.start"
	// EngineEventPrune: a prune run dropped retention edges
	// (EnginePruneEvent). Runs that drop none send nothing.
	EngineEventPrune = "engine.prune"
	// EngineEventParts: complete parts of entries that their spans left out
	// (EnginePartsEvent).
	EngineEventParts = "engine.parts"
	// EngineEventRead: work read a part of an entry for the first time
	// (EngineReadEvent).
	EngineEventRead = "engine.read"
	// EngineEventStop: the engine closed its cache (EngineStopEvent).
	EngineEventStop = "engine.stop"
)

// EngineStartEvent is the body of an engine.start event.
type EngineStartEvent struct {
	EngineVersion string `json:"engineVersion"`
	EngineName    string `json:"engineName"`
	// Restored reports that the engine opened the cache's existing database
	// rather than starting empty.
	Restored bool `json:"restored"`
	// RestoredEntries counts the entries the restore installed, not
	// counting type definitions.
	RestoredEntries int `json:"restoredEntries"`
	// WipedCache is the ID of a cache database this start wiped, if any: the
	// ID alone, without a pool, because the database can have been used by an
	// engine of another one.
	WipedCache string `json:"wipedCache,omitempty"`
}

// EnginePruneEvent is the body of an engine.prune event: every retention
// edge one prune run dropped.
type EnginePruneEvent struct {
	Drops []EngineRetentionDrop `json:"drops"`
}

// EngineRetentionDrop is one retention edge a prune run dropped.
type EngineRetentionDrop struct {
	// ResultID is the entry's result number.
	ResultID uint64 `json:"resultId"`
	// DroppedAtUnixNano is the engine's clock when it dropped the edge.
	DroppedAtUnixNano int64 `json:"droppedAtUnixNano"`
}

// EnginePartsEvent is the body of an engine.parts event: the complete parts
// entries' spans left out, which the engine reports once it can read each
// entry's record.
type EnginePartsEvent struct {
	Parts []EnginePart `json:"parts"`
}

// EnginePart is one complete part of an entry that its spans left out.
type EnginePart struct {
	// ResultID is the entry's result number.
	ResultID uint64 `json:"resultId"`
	// Part is the part's address, as in dagger.io/cache.parts.
	Part string `json:"part"`
	// Deps are the result numbers of the entry's dependencies.
	Deps []uint64 `json:"deps"`
	// Replacements is the entry's replacement count (CacheReplacementsAttr),
	// when not 0: the part and the dependencies are its current value's.
	Replacements uint64 `json:"replacements,omitempty"`
	// RawSize is the part's raw size, as CachePartSizesAttr gives a span's,
	// when the engine read it; absent when it didn't.
	RawSize *int64 `json:"rawSize,omitempty"`
}

// EngineReadEvent is the body of an engine.read event: the parts of entries
// that work evaluated or installed for its use. An entry is named when work
// reads a part of it for the first time, with every part read of it so far,
// or once, with no part, when work read it whole: each report about an
// entry is complete.
type EngineReadEvent struct {
	Reads []EngineRead `json:"reads"`
}

// EngineRead is one part of an entry that work read.
type EngineRead struct {
	// ResultID is the entry's result number.
	ResultID uint64 `json:"resultId"`
	// Part is the part read, as the part of an address in
	// dagger.io/cache.parts names it; empty for the whole entry.
	Part string `json:"part,omitempty"`
	// Session and At say where the part was read when every session that
	// gets there makes the read again: when no call above it, up to the
	// session's top, is a cached call that isn't session-bound. They are the
	// session, and when, in Unix nanoseconds on the engine's clock. Such a
	// read is reported once per part and session, beside the engine-wide
	// report of the entry, which leaves both empty.
	Session string `json:"session,omitempty"`
	At      int64  `json:"at,omitempty"`
}

// EngineStopEvent is the body of an engine.stop event.
type EngineStopEvent struct {
	// Clean reports that the engine saved its cache for its next start.
	Clean bool `json:"clean"`
	// SavedEntries counts the entries the save wrote.
	SavedEntries int `json:"savedEntries"`
	// PeakResident is the engine process's peak resident memory, in bytes,
	// or 0 when unknown.
	PeakResident int64 `json:"peakResident,omitempty"`
	// Restores are what the engine did with each set file the remote cache
	// service had it restore, in the order they ended.
	Restores []EngineRestore `json:"restores,omitempty"`
	// PartsWithoutSource counts, by reason, the parts work read with no
	// source to read them from over the engine's life, each made again: by
	// an operation of the value, or by running its call again (call_run)
	// (dagql.Cache.PartsWithoutSource).
	PartsWithoutSource map[string]uint64 `json:"partsWithoutSource,omitempty"`
	// RecordRerunsNoOffers counts the entries that ran their recipe
	// again over the engine's life because their record from another engine
	// had no download address for any part
	// (dagql.Cache.RecordRerunsNoOffers). It counts entries, not parts:
	// no part of such an entry is read, so none is in PartsWithoutSource.
	RecordRerunsNoOffers uint64 `json:"recordRerunsNoOffers,omitempty"`
	// PackReads counts, over the engine's life, what its reads of packs did
	// when a response ended before its end: resumed, each request for the rest
	// of the range from the byte where the response broke, and resume_gave_up,
	// each early end a read did not resume because it was out of resumes or the
	// request for the rest failed, which fails the read
	// (dagql.PartContentSource.PackReads).
	PackReads map[string]uint64 `json:"packReads,omitempty"`
	// UncountedMisses counts the lookup misses the engine dropped before a
	// restored part could count them as late (EngineRestorePart.Late): a
	// run with any undercounts its late lookups.
	UncountedMisses uint64 `json:"uncountedMisses,omitempty"`
	// FirstUse is what the engine's calls, and its save, spent preparing the
	// payloads of records restores left for their first use
	// (dagql.Cache.FirstUse).
	FirstUse EngineFirstUse `json:"firstUse,omitzero"`
	// LookupLockWaits are the calls' lookups' waits for the cache's graph
	// lock (dagql.Cache.LookupLockWaits).
	LookupLockWaits EngineLookupLockWaits `json:"lookupLockWaits,omitzero"`
	// StopCuts counts the remote cache exports and cache volume copies that
	// had not reached the service when the engine gave up on them, over its
	// life.
	StopCuts EngineStopCuts `json:"stopCuts,omitzero"`
	// VolumeFills are what the remote cache service offered the engine's
	// cache volumes, and what the engine did with the offers, over its life.
	VolumeFills EngineVolumeFills `json:"volumeFills,omitzero"`
}

// EngineVolumeFills counts, over the engine's life, the cache volumes the
// remote cache service offered the engine and what became of them. The engine
// fills a volume from its copy when it connects, before a step mounts it, so a
// volume that no step mounts is downloaded for nothing. An engine that was
// offered no volume has none of these counts.
type EngineVolumeFills struct {
	// Offered counts the volumes the service sent copies of, each once however
	// often the service offered it, such as again after the engine
	// reconnected, and those already on the engine included.
	Offered int `json:"offered"`
	// Started counts the fills begun. A volume that was on the engine already,
	// or was being created, starts none.
	Started int `json:"started"`
	// Unmounted counts the fills that no step mounted the volume of before the
	// engine stopped, among them those whose volume garbage collection removed
	// before a step mounted it. A fill that failed or was cancelled leaves no
	// volume, and is not counted.
	Unmounted int `json:"unmounted"`
	// UnmountedBytes is the bytes the fills counted in Unmounted downloaded,
	// which were downloaded for nothing. The bytes of a fill that failed or was
	// cancelled are in DownloadedBytes only.
	UnmountedBytes int64 `json:"unmountedBytes"`
	// DownloadedBytes is the bytes the fills read from the service's store,
	// counted as each read ends, those of a fill that failed or was cancelled
	// included.
	DownloadedBytes int64 `json:"downloadedBytes"`
}

// EngineStopCuts counts the remote cache exports and cache volume copies that
// had not reached the service when the engine gave up on them, over its life.
// The engine gives up when no session has run for 20 seconds and work is
// still in progress, and again when its stop waits too long for the work in
// progress.
//
// An export counts until the engine has sent the end of its upload to the
// service. A copy counts until the service's answer to it reaches the
// engine. What the engine does after that, such as releasing what an export
// held and writing a copy's state, is not counted. Work that ended on its own
// before the engine gave up, with or without an error, is not counted, and
// neither is an export the engine refused because it had already given up.
//
// Two windows remain in the count of copies. A copy whose acknowledgment had
// just arrived can count, though the service has it. A copy whose upload had
// already failed for another reason, and whose failure the engine was still
// reporting to the service, can count too, though the engine's giving up did
// not keep it from the service.
type EngineStopCuts struct {
	// Exports counts the exports whose upload had not ended when the engine
	// gave up on them, including those still capturing the results to
	// upload. Each export counts once, however many roots it held.
	Exports int `json:"exports"`
	// VolumeCopies counts the copies of cache volumes that had not reached
	// the service when the engine gave up on them, whether waiting for their
	// turn, packing, waiting for a connection or uploading, and the copies it
	// did not begin because it had already given up or was stopping. Copies
	// that ended for any other reason, and copies refused because the
	// connection to the service had already ended, are not counted.
	VolumeCopies int `json:"volumeCopies"`
}

// EngineLookupLockWaits are the calls' lookups' waits for the cache's graph
// lock over the engine's life, by the kind of writer whose release let each
// in: "lookup", "publication", "restore" (a set file's part's merge),
// "merge" (another merge of the service's records), "export", "offer",
// "part" (fetching, installing or settling parts), "teach" (a call's
// teaching of what its result is the same as), "dependency" (a call's
// explicit dependencies), "evaluation" (a lazy evaluation's bookkeeping),
// "upkeep" (a session's release, a prune, a measurement or a save), "hold"
// (the service's holds on entries), "other" (a writer that named no kind),
// or "readers" (no writer let it in: the lookup waited for readers to
// leave). Landing are the waits begun while a whole
// set file was landing on the engine, from its arrival to its end, and
// Other the rest. A lookup that took the lock at once isn't counted.
type EngineLookupLockWaits struct {
	Landing map[string]EngineLockWaits `json:"landing,omitempty"`
	Other   map[string]EngineLockWaits `json:"other,omitempty"`
}

// EngineLockWaits count waits for a lock: how many, their summed time, and
// the longest, in nanoseconds. A restore's window has no longest.
type EngineLockWaits struct {
	Waits   int64 `json:"waits"`
	Total   int64 `json:"total"`
	Longest int64 `json:"longest,omitempty"`
}

// EngineFirstUsePath counts the first uses that came by one path: the
// payloads prepared, refused ones included, and the time that took in all
// and at the longest, in nanoseconds. A restore's window has no longest.
type EngineFirstUsePath struct {
	Prepared int64 `json:"prepared"`
	Total    int64 `json:"total"`
	Longest  int64 `json:"longest,omitempty"`
}

// EngineFirstUse counts the payloads of restored records the engine's calls
// prepared at their first use, and those refused, with the time preparing
// took in all and at the longest, in nanoseconds. The longest is named: its
// record's recipe, its payload's size in bytes, and its time split into
// preparing the payload and waiting for the entry's payload lock, in
// nanoseconds. The Save fields count the payloads of the records nothing
// used, which the engine's save prepared before it wrote them, and those
// refused, with the time that took summed over them and the save's wall time
// spent on them, in nanoseconds. Paths splits the first uses by the path
// they came by: "lookup" (a call's decode of its hit), "export", "offer",
// "part" (fetching or installing an entry's parts), "merge" or "restore" (a
// merge warming the parts of the entries it lands on), and "other". Routes splits them by the route
// that brought their records (EngineFirstUseRoute).
type EngineFirstUse struct {
	Prepared        int64  `json:"prepared,omitempty"`
	Refused         int64  `json:"refused,omitempty"`
	Total           int64  `json:"total,omitempty"`
	Longest         int64  `json:"longest,omitempty"`
	LongestRecipe   string `json:"longestRecipe,omitempty"`
	LongestBytes    int64  `json:"longestBytes,omitempty"`
	LongestPrepare  int64  `json:"longestPrepare,omitempty"`
	LongestLockWait int64  `json:"longestLockWait,omitempty"`
	// Paths are the first uses by path.
	Paths        map[string]EngineFirstUsePath `json:"paths,omitempty"`
	SavePrepared int64                         `json:"savePrepared,omitempty"`
	SaveRefused  int64                         `json:"saveRefused,omitempty"`
	SaveTotal    int64                         `json:"saveTotal,omitempty"`
	SaveWall     int64                         `json:"saveWall,omitempty"`
	// Routes are the first uses by route.
	Routes map[string]EngineFirstUseRoute `json:"routes,omitempty"`
}

// EngineFirstUseRoute counts what one route brought the engine and what of
// it the engine's calls first used, over the engine's life. The route is
// "set_file" (the parts of the set files the engine restored), "deferred"
// (the merges of roots the engine's lookups deferred to its queue),
// "lookup" (the merges answering the engine's lookups) or "unnamed". Merges are the
// merges committed, a set file's parts each one; Sent the records they
// carried, held rows aside; Merged the records they installed, which leaves
// out those the engine already held a value for; FirstUses the first uses
// of those records, refused ones included, with Total their time in
// nanoseconds; and Used the merges at least one of whose records was first
// used. A record merged and never used is Merged less FirstUses.
type EngineFirstUseRoute struct {
	Merges    int64 `json:"merges"`
	Sent      int64 `json:"sent"`
	Merged    int64 `json:"merged"`
	FirstUses int64 `json:"firstUses,omitempty"`
	Total     int64 `json:"total,omitempty"`
	Used      int64 `json:"used,omitempty"`
}

// EngineRestore is what an engine did with one set file: the check's name,
// which file of its set ("head" or "whole"), its digest and size; when its
// restore arrived and its download began and ended, on the engine's clock,
// in Unix nanoseconds (0 when not fetched); each part that merged; whether
// every part merged, whether the engine had merged it whole already, and
// what stopped it. PeakBefore and PeakAfter are the engine's peak resident
// memory in bytes before its first part and after its last, 0 when unknown.
// Decode, Precheck, Prepare and Commit are the wall time its parts took to
// decode, to check for their merges ahead of them, to prepare the rest of
// their merges and to commit them, in all, in nanoseconds. FirstPart is
// when the last part of a head's first part committed, on the engine's
// clock, in Unix nanoseconds, 0 for a file with none or one that stopped
// before (remotecache.RestoreReport.FirstPart). Ended is
// when the file's restore ended, on the engine's clock, in Unix nanoseconds,
// and Window what the engine did from the file's arrival to then, for a file
// it downloaded and ended.
type EngineRestore struct {
	Check        string               `json:"check"`
	Kind         string               `json:"kind"`
	Digest       string               `json:"digest"`
	Bytes        int64                `json:"bytes"`
	Arrived      int64                `json:"arrived"`
	FetchStarted int64                `json:"fetchStarted,omitempty"`
	Fetched      int64                `json:"fetched,omitempty"`
	Parts        []EngineRestorePart  `json:"parts,omitempty"`
	Complete     bool                 `json:"complete,omitempty"`
	Already      bool                 `json:"already,omitempty"`
	Error        string               `json:"error,omitempty"`
	PeakBefore   int64                `json:"peakBefore,omitempty"`
	PeakAfter    int64                `json:"peakAfter,omitempty"`
	Decode       int64                `json:"decode,omitempty"`
	Precheck     int64                `json:"precheck,omitempty"`
	Prepare      int64                `json:"prepare,omitempty"`
	Commit       int64                `json:"commit,omitempty"`
	FirstPart    int64                `json:"firstPart,omitempty"`
	Ended        int64                `json:"ended,omitempty"`
	Window       *EngineRestoreWindow `json:"window,omitempty"`
}

// EngineRestoreWindow is what the engine did between a set file's arrival
// and its end, its last commit or what stopped it: what else used the engine
// while the file landed. Every count is the engine's, whatever it was for,
// and the windows of files that land together overlap. Durations are in
// nanoseconds. Wall is exact; the counts are read beside the restore,
// each reading started as the window begins and ends, so a count can take in
// work past either end: the time until the reading runs, which grows when
// the engine is short of CPU, and the reading's own, about 15 µs for each of
// the engine's threads.
//
// Wall is the window's length. CPU is the engine process's CPU time, user
// and system, and GCCPU the part of it the Go runtime estimates its garbage
// collector took, GCAssist the part of that the goroutines that allocated
// were made to do themselves, and GCCycles the collections that completed. SchedWaits
// and SchedWait are the waits of runnable goroutines for a processor, as the
// Go runtime samples them in its /sched/latencies histogram, how many and
// their time estimated from the histogram's buckets: the engine's own
// goroutines waiting their turn. RunqWait is the time the engine process's
// threads were runnable and waiting for a CPU, as the kernel counts it: the
// engine waiting for cores that others, such as the check's execs, hold. It
// is absent when it couldn't be read. LookupLockWaits are the lookups' waits
// for the graph lock begun in the window, by the kind of writer that let
// each in (EngineLookupLockWaits); and FirstUses the first uses in it, by
// path (EngineFirstUse).
type EngineRestoreWindow struct {
	Wall            int64                         `json:"wall"`
	CPU             int64                         `json:"cpu"`
	GCCPU           int64                         `json:"gcCpu,omitempty"`
	GCAssist        int64                         `json:"gcAssist,omitempty"`
	GCCycles        int64                         `json:"gcCycles,omitempty"`
	SchedWaits      int64                         `json:"schedWaits,omitempty"`
	SchedWait       int64                         `json:"schedWait,omitempty"`
	RunqWait        *int64                        `json:"runqWait,omitempty"`
	LookupLockWaits map[string]EngineLockWaits    `json:"lookupLockWaits,omitempty"`
	FirstUses       map[string]EngineFirstUsePath `json:"firstUses,omitempty"`
}

// EngineRestorePart is one merged part of a set file: its records, when it
// committed (Unix nanoseconds), and the lookups that missed before it
// committed and that it would have served, with the longest and shortest
// time from such a miss to the commit; then how long its commit waited for
// the cache's lock and held it; then its own decode, its check for its merge
// ahead of it, the rest of its merge's preparation and the merge's commit,
// and how long the merge waited behind the
// merges that answer lookups before it began; then how long its merge's
// preparation waited for the cache's lock, in all and by the kind of writer
// that let each wait in, as EngineLookupLockWaits names them; then how long
// its merge waited for its decode and check, which run while the part before
// it merges. Durations are in nanoseconds.
type EngineRestorePart struct {
	Records          int              `json:"records"`
	Committed        int64            `json:"committed"`
	Late             int              `json:"late,omitempty"`
	WorstLate        int64            `json:"worstLate,omitempty"`
	LeastLate        int64            `json:"leastLate,omitempty"`
	LockWait         int64            `json:"lockWait,omitempty"`
	CommitHold       int64            `json:"commitHold,omitempty"`
	Decode           int64            `json:"decode,omitempty"`
	Precheck         int64            `json:"precheck,omitempty"`
	Prepare          int64            `json:"prepare,omitempty"`
	Commit           int64            `json:"commit,omitempty"`
	PriorityWait     int64            `json:"priorityWait,omitempty"`
	PrepareLockWait  int64            `json:"prepareLockWait,omitempty"`
	PrepareLockWaits map[string]int64 `json:"prepareLockWaits,omitempty"`
	DecodeWait       int64            `json:"decodeWait,omitempty"`
}
