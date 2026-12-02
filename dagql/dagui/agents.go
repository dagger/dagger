package dagui

import (
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/dagger/dagger/engine/agentcontrol"
)

// The client half of the agent directory (hack/designs/async-agents.md §3.3).
//
// Async agents have no session-wide namespace on purpose — you can only
// message an agent whose ID you hold — so a client discovers the agents in a
// session by folding the trace it already ingests, rather than by querying
// for them. The engine publishes each runtime as a long-lived loop span
// carrying its identity, plus revisioned control records (engine/agentcontrol)
// over the log stream; everything below is the consumer of that contract.

// AgentNode is one agent instance in the session's roster: the loop span (or
// spans) the engine published for it, the identity carried on them, and the
// lifecycle state of its selected control revision.
type AgentNode struct {
	// Control is the selected complete revision, and the only source of the
	// lifecycle fields below. Nil for an agent seen only through its loop
	// spans, which is displayable but not restorable.
	Control *agentcontrol.Agent

	// ID is the agent's spawn-minted runtime handle — the grouping key. It is
	// deliberately NOT the span ID: a resume after a failure relaunches the
	// loop under a fresh span, and both spans belong to the same agent.
	ID string

	// Name is the agent's display label. It carries no identity: two agents
	// may legitimately share one.
	Name string

	// ParentID is the handle of the agent this one belongs under — a
	// worker's chief, a reviewer's worker — or empty for a top-level agent.
	// It is always the ID of another node in the same Agents() result, and
	// following it never loops. See DB.agentParent for where it comes from.
	ParentID string

	// CallDigest is the digest of the call that produced the agent value,
	// for reconstructing a sendable handle. Empty when the engine could not
	// derive it, in which case the agent is observable but not addressable.
	CallDigest string

	// Spans are the agent's loop spans, oldest first. The last is current.
	Spans []*Span

	// State is the agent's lifecycle state.
	State string

	// StopReason says what ended a STOPPED agent: EXPLICIT for a stop
	// somebody asked for, SESSION for the one session teardown performs on
	// every surviving runtime. The projection is STOPPED either way, so this
	// is the only thing telling a dismissal apart from a clean exit.
	StopReason string

	// SnapshotDigest is the recipe digest of the agent's last committed
	// conversation — the resume anchor. A client rebuilds that conversation's
	// ID from the call payloads it has ingested and re-hydrates the instance
	// from it.
	SnapshotDigest string
}

// Span returns the agent's current loop span — the one a caller should scope
// a view to, or read timing from.
func (node *AgentNode) Span() *Span {
	if len(node.Spans) == 0 {
		return nil
	}
	return node.Spans[len(node.Spans)-1]
}

// Live reports whether the agent's loop is currently running: its newest
// loop span has not ended. This is a fact about the SPAN, not the projected
// state — a paused agent is still live, and a stopped one is not.
func (node *AgentNode) Live() bool {
	span := node.Span()
	if node.Control != nil && (span == nil || span.TraceID.String() != node.Control.Trace) {
		return false
	}
	return span != nil && span.IsRunning()
}

// AgentState returns the lifecycle state (IDLE, RUNNING, PAUSED, ...) the
// control records last reported for the agent whose loop span is span, from
// the incarnation published in span's own trace. A loop span stays open for
// its agent's whole life, idle turns included, so this — not the span's
// running-ness — says whether the agent is actually working. False for a span
// that is not an agent loop span, or whose agent has no control record in
// that trace.
func (db *DB) AgentState(span *Span) (string, bool) {
	if span == nil || !span.Agent || span.AgentID == "" {
		return "", false
	}
	trace := span.TraceID.String()
	var found *agentcontrol.Agent
	for _, a := range db.agentControl.Agents() {
		if a.Handle != span.AgentID || a.Trace != trace {
			continue
		}
		if found == nil || a.Activity.After(found.Activity) ||
			(a.Activity.Equal(found.Activity) && a.Revision > found.Revision) {
			found = &a
		}
	}
	if found == nil {
		return "", false
	}
	return found.State, true
}

// Agents returns every agent published into the trace, ordered by when each
// first appeared, so a roster keeps a stable order as agents come and go.
//
// Unlike SurfacedServices this is deliberately FLAT and unfiltered by
// Boundary/Encapsulate containment: an agent spawned deep inside a module
// call — a staff worker, born under its chief's tool-call span — is exactly
// the agent the roster exists to surface, so hiding contained ones would
// defeat the purpose. Nesting is carried instead as each node's ParentID
// (see DB.agentParent), for callers that want a chief/worker tree.
//
// The result is cached until something it is built from changes — a loop
// span's identity or start time, a control record, the live trace, or the
// arrival of a span an agent's ancestry was waiting on — so the
// many reads a frontend makes per span batch and per frame are free while a
// large trace streams in; callers must treat the returned nodes as read-only.
func (db *DB) Agents() []*AgentNode {
	live := db.liveTraceID()
	if db.agentsInit && db.agentsAt == db.agentsGen && db.agentsLive == live {
		return db.agents
	}
	db.agents = db.buildAgents(live)
	db.agentsAt = db.agentsGen
	db.agentsLive = live
	db.agentsInit = true
	return db.agents
}

// agentSpanIndex holds the DB's agent loop spans — those with Agent set and a
// non-empty AgentID — so the roster is built from them alone rather than by
// scanning every span in the DB, which on a large imported trace meant
// rescanning hundreds of thousands of spans per ingested batch.
type agentSpanIndex struct {
	// spans is in the order each span first became an agent loop span,
	// which is the tie-break for loop spans with equal start times.
	spans []*Span
	// keys is what the roster last read off each indexed span.
	keys map[SpanID]agentSpanKey
}

// agentSpanKey is everything the roster reads off a loop span at build time.
// Re-integrating a span without changing any of it — the common case of a
// loop span's repeated in-flight exports — leaves the roster as it was.
type agentSpanKey struct {
	id, name, callDigest string
	start                time.Time
}

func (key agentSpanKey) equal(other agentSpanKey) bool {
	return key.id == other.id &&
		key.name == other.name &&
		key.callDigest == other.callDigest &&
		key.start.Equal(other.start)
}

// indexAgentSpan brings the agent span index up to date with a span whose
// fields were just (re)set: agent attributes can arrive on a later export
// than the span's first, and a replacing snapshot can drop them again.
func (db *DB) indexAgentSpan(span *Span) {
	if db.Spans.Map[span.ID] != span {
		// Not the span the DB holds for this ID; only those are agents.
		return
	}
	idx := &db.agentSpans
	old, indexed := idx.keys[span.ID]
	if !span.Agent || span.AgentID == "" {
		if indexed {
			delete(idx.keys, span.ID)
			idx.spans = slices.DeleteFunc(idx.spans, func(s *Span) bool {
				return s == span
			})
			db.agentsGen++
		}
		return
	}
	key := agentSpanKey{
		id:         span.AgentID,
		name:       span.AgentName,
		callDigest: span.AgentCallDigest,
		start:      span.StartTime,
	}
	if indexed && old.equal(key) {
		return
	}
	if idx.keys == nil {
		idx.keys = map[SpanID]agentSpanKey{}
	}
	if !indexed {
		idx.spans = append(idx.spans, span)
	}
	idx.keys[span.ID] = key
	db.agentsGen++
}

func (db *DB) buildAgents(live TraceID) []*AgentNode {
	byID := map[string]*AgentNode{}
	var order []*AgentNode
	for _, span := range db.agentSpans.spans {
		node, ok := byID[span.AgentID]
		if !ok {
			node = &AgentNode{ID: span.AgentID}
			byID[span.AgentID] = node
			order = append(order, node)
		}
		node.Spans = append(node.Spans, span)
	}

	for _, node := range order {
		sort.SliceStable(node.Spans, func(i, j int) bool {
			return node.Spans[i].Before(node.Spans[j])
		})
		// Identity is immutable, but a relaunched loop re-stamps it; take
		// the newest non-empty value so a re-spawned loop span can correct
		// a partially stamped predecessor.
		for _, span := range node.Spans {
			if span.AgentName != "" {
				node.Name = span.AgentName
			}
			if span.AgentCallDigest != "" {
				node.CallDigest = span.AgentCallDigest
			}
		}
	}

	// Lifecycle comes only from control revisions: select one per handle,
	// preferring the live trace's records over imported ones, and the newest
	// among either. The live trace can hold several sessions' records for one
	// agent: a CLI that closes its session while idle and connects another
	// re-hydrates the agent into the new one.
	selected := map[string]agentcontrol.Agent{}
	liveTrace := live.String()
	for _, projection := range db.agentControl.Agents() {
		old, exists := selected[projection.Handle]
		if exists {
			if old.Trace == liveTrace && projection.Trace != liveTrace {
				continue
			}
			if (old.Trace == liveTrace) == (projection.Trace == liveTrace) && !newerAgentRecord(projection, old) {
				continue
			}
		}
		selected[projection.Handle] = projection
	}
	for handle, projection := range selected {
		node := byID[handle]
		if node == nil {
			node = &AgentNode{ID: handle}
			byID[handle] = node
			order = append(order, node)
		}
		node.Control = &projection
		node.Name, node.CallDigest = projection.Name, projection.CallDigest
		node.State, node.StopReason = projection.State, projection.StopReason
		if projection.State == "STOPPED" && projection.StopReason == "SESSION" && projection.PreTeardownState != "" &&
			db.parkedSessions[projection.Session] {
			// The live CLI closed this session while idle, and re-hydrates
			// the agent into the next one: until then it is what it was,
			// not stopped.
			node.State, node.StopReason = projection.PreTeardownState, ""
		}
		node.SnapshotDigest = projection.Digest
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := order[i].Spans, order[j].Spans
		if len(a) == 0 && len(b) == 0 {
			return order[i].ID < order[j].ID
		}
		if len(a) == 0 || len(b) == 0 {
			return len(a) > len(b)
		}
		return a[0].Before(b[0])
	})
	db.linkAgentParents(order, byID)
	return order
}

// linkAgentParents sets each node's ParentID, then breaks any loop the
// sources managed to describe, so every chain of parents ends at a root.
func (db *DB) linkAgentParents(order []*AgentNode, byID map[string]*AgentNode) {
	// The gaps are re-derived from scratch: a chain that has since reached
	// its root no longer waits on anything.
	clear(db.agentAncestryGaps)
	for _, node := range order {
		node.ParentID = db.agentParent(node, byID)
	}
	// Cut each loop at its earliest member in roster order: walking up from
	// a node and arriving back at it means the node closes a loop, and making
	// it a root opens the loop for every later member too. A walk is bounded
	// by the roster's size, which also stops it on a loop it is not part of.
	for _, node := range order {
		parent := node.ParentID
		for range order {
			if parent == "" {
				break
			}
			if parent == node.ID {
				node.ParentID = ""
				break
			}
			parent = byID[parent].ParentID
		}
	}
}

// agentParent is the handle of the agent node belongs under, by the first
// source that names a known agent:
//
//  1. The control record's Parent: the engine records the spawning agent's
//     handle there, so it holds even when the spawn's spans are nested
//     somewhere else entirely, or were never exported.
//  2. Span ancestry: the nearest ancestor of the node's loop span that is
//     another agent's loop span. This covers agents whose control record
//     names no parent — those that predate the field, and agents spawned by
//     a nested client (an integration test's `go test` run inside a worker)
//     whose engine never knew the worker spawned them — as well as agents
//     with no control record at all. Newest loop span first, so a relaunch
//     that moved is placed where it lives now.
//
// Neither naming anyone makes node a root. A parent outside the roster
// counts as nobody: a node can only be placed under a node.
//
// An ancestry walk that ends at a span the DB has not received yet may be
// cut short — its ancestors are on their way — so the span is noted as a gap,
// and receiving it invalidates the roster (see noteAgentAncestry).
func (db *DB) agentParent(node *AgentNode, byID map[string]*AgentNode) string {
	known := func(id string) bool {
		_, ok := byID[id]
		return ok && id != node.ID
	}
	if node.Control != nil && known(node.Control.Parent) {
		return node.Control.Parent
	}
	for i := len(node.Spans) - 1; i >= 0; i-- {
		span := node.Spans[i]
		for parent := span.ParentSpan; parent != nil; parent = parent.ParentSpan {
			if parent.Agent && known(parent.AgentID) {
				return parent.AgentID
			}
			if parent.ParentSpan == nil && !parent.Received {
				if db.agentAncestryGaps == nil {
					db.agentAncestryGaps = map[SpanID]struct{}{}
				}
				db.agentAncestryGaps[parent.ID] = struct{}{}
			}
		}
	}
	return ""
}

// noteAgentAncestry invalidates the roster when a span arrives that some
// agent's ancestry walk stopped at for want of it: its own parent may be the
// agent that walk was looking for. Span arrivals are far too frequent to
// invalidate on all of them, and ancestry is otherwise fixed once received.
func (db *DB) noteAgentAncestry(span *Span) {
	if _, ok := db.agentAncestryGaps[span.ID]; !ok || !span.Received {
		return
	}
	delete(db.agentAncestryGaps, span.ID)
	if span.ParentID.IsValid() {
		db.agentsGen++
	}
}

// SetSessionParked records whether the live CLI closed the engine session
// with the given ID while idle, meaning to re-hydrate its agents into another:
// until it has, the roster shows the agents that session's teardown stopped
// as they were.
func (db *DB) SetSessionParked(sessionID string, parked bool) {
	if db.parkedSessions[sessionID] == parked {
		return
	}
	if parked {
		if db.parkedSessions == nil {
			db.parkedSessions = map[string]bool{}
		}
		db.parkedSessions[sessionID] = true
	} else {
		delete(db.parkedSessions, sessionID)
	}
	db.agentsGen++
}

// newerAgentRecord reports whether a is a later record of an agent than b:
// by activity, then by revision.
func newerAgentRecord(a, b agentcontrol.Agent) bool {
	return a.Activity.After(b.Activity) || (a.Activity.Equal(b.Activity) && a.Revision > b.Revision)
}

// AgentRestore is one entry of a restore plan: what a resuming client needs
// to re-hydrate one agent instance from a trace it has ingested.
type AgentRestore struct {
	// Source identifies the control revision's ordering domain. Zero for an
	// agent with no control record, which is never restorable.
	Source agentcontrol.Key
	// ID is the agent's spawn-minted runtime handle — the identity it is
	// restored UNDER, which is what makes the restored agent the same agent
	// (its old loop spans and its new ones fold into one roster entry, and
	// the chief's recorded chain binds its workers by this ID).
	ID string

	// Name is the display label to restore it with.
	Name string

	// State is the state to re-hydrate the instance into: IDLE, PAUSED,
	// FAILED or STOPPED, already mapped per design §3.1. Never RUNNING or
	// WAITING_INPUT — those describe a loop, and the loop died with the
	// session that published the trace.
	State string

	// Error is the loop error a FAILED agent carries, from its control
	// record. Empty for every other state.
	Error string

	// SnapshotDigest is the recipe digest of the agent's last committed
	// conversation: the anchor the client rebuilds an ID from
	// (DB.CallIDForDigest) and re-hydrates the instance through.
	SnapshotDigest string

	// ParentAgentID is the runtime handle of the agent that spawned this one
	// — a worker's chief. Empty for a top-level agent, which is the fact
	// focus selection is made of (§3.1c).
	ParentAgentID string

	// LastActivity is when this agent was last seen doing anything. It
	// exists for the other half of §3.1c's focus rule — several top-level
	// agents means focusing the most recently ACTIVE one, which roster order
	// cannot answer, since that orders by when each agent first appeared.
	LastActivity time.Time

	// Err says why this entry cannot be restored: the trace has no control
	// record for it, or its record carries a capture failure or incomplete
	// lifecycle facts. These are refusals rather than guesses (§3.2, §4.4).
	//
	// The entry is still reported, carrying every fact that did resolve, so
	// a caller can name the agent in its failure and a best-effort restore
	// can skip exactly this one.
	Err error
}

// Restorable reports whether this entry can be re-hydrated: an entry with an
// Err is one the trace does not carry enough to restore, which fails the
// command rather than being restored on a guess.
func (entry AgentRestore) Restorable() bool {
	return entry.Err == nil
}

// RestorePlan projects the trace's agents into what a resuming client needs
// to re-hydrate them, in roster order.
//
// Deliberately a projection, not a query: async-agents §3.3 renounced
// Query.agents because telemetry is the directory, and resume keeps that
// property — an agent whose spans a client cannot see stays unreachable to
// it. The §3.1 state mapping is agentcontrol.Agent.RestoreState, shared with
// archive verification so it cannot drift between callers.
//
// Agents this session already holds are left out: an agent with a control
// record or loop span in the LIVE trace has a runtime entry here already,
// whether it was spawned in this session or restored into it earlier, and
// re-hydrating it is precisely what LLM.spawn(handle:) refuses. That is what
// makes running a restore twice a no-op instead of a second re-hydration —
// and it takes the trace ID to see, because a re-hydrated agent republishes
// its control record into the new trace (§4.5), so nothing else about its
// entry distinguishes it from a source-trace one.
func (db *DB) RestorePlan() []AgentRestore {
	live := db.liveTraceID()
	var plan []AgentRestore
	for _, node := range db.Agents() {
		if node.publishedIn(live) {
			continue
		}
		plan = append(plan, node.restoreEntry())
	}
	return plan
}

// liveTraceID is the trace this client's own session publishes into: the
// primary span's, or the root's when nothing set a primary. Both are the live
// CLI's by the time an import runs — a resume must not repoint them (§5.1.1)
// — so anything else in the DB was imported.
func (db *DB) liveTraceID() TraceID {
	if span, ok := db.Spans.Map[db.PrimarySpan]; ok && span != nil && span.TraceID.IsValid() {
		return span.TraceID
	}
	if db.RootSpan != nil {
		return db.RootSpan.TraceID
	}
	return TraceID{}
}

// publishedIn reports whether any of the agent's spans belong to the given
// trace. An invalid trace ID matches nothing: with no live session to compare
// against, every agent is foreign.
func (node *AgentNode) publishedIn(traceID TraceID) bool {
	if !traceID.IsValid() {
		return false
	}
	if node.Control != nil && node.Control.Trace == traceID.String() {
		return true
	}
	for _, span := range node.Spans {
		if span.TraceID == traceID {
			return true
		}
	}
	return false
}

func (node *AgentNode) restoreEntry() AgentRestore {
	a := node.Control
	if a == nil {
		return AgentRestore{ID: node.ID, Name: node.Name,
			Err: fmt.Errorf("agent %q (%s) has no control record: "+
				"this trace predates agent control records, so it carries nothing to restore it from",
				node.Name, node.ID)}
	}
	return RestoreEntryFromControl(*a)
}
