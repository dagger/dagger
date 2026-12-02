package dagui

import (
	"sort"
)

// ServiceNode is a surfaced service-instance span — the long-lived exec span
// the engine marks with telemetryattrs.ServiceAttr, alive exactly while the
// service runs — with any services started within its subtree nested beneath
// it (e.g. a dev engine service hosting further services).
type ServiceNode struct {
	Span     *Span
	Children []*ServiceNode
}

// Name returns the service's display name: its network hostname
// (ServiceNameAttr), falling back to the span name.
func (node *ServiceNode) Name() string {
	if node.Span.ServiceName != "" {
		return node.Span.ServiceName
	}
	return node.Span.Name
}

// Origin returns the API span that produced the Service value, reached through
// the service span's cause links. It returns nil when a partial trace does not
// contain a named origin span.
func (node *ServiceNode) Origin() *Span {
	for _, cause := range node.Span.causesViaLinks.Spans() {
		if cause.Name != "" {
			return cause
		}
	}
	return nil
}

// SurfacedServices returns the whole trace's service instances as a tree. It
// is SurfacedServicesForSpan relative to the trace root.
func (db *DB) SurfacedServices() []*ServiceNode {
	return db.SurfacedServicesForSpan(nil)
}

// SurfacedServicesForSpan returns the service instances started beneath root
// as a tree, independent of the `reveal` mechanism — the service analog of
// DB.SurfacedChecksForSpan / DB.SurfacedConversationForSpan. A nil root means
// the trace root.
//
// A span marked as a service (telemetryattrs.ServiceAttr) is surfaced only if
// its ancestor chain reaches root with no Boundary or Encapsulate span in
// between — the same zoom-relative containment the other surfaced kinds apply,
// so a service a test drives as a fixture stays hidden, and a zoom sees only
// the services its own subtree started. A chain severed before root (an
// unreceived placeholder, or a reparenting seam the incremental fetch never
// loaded) can't be proven boundary-free and is treated as contained too.
//
// Like the conversation there is no dedup: each service span is its own node,
// nested under the nearest surfaced ancestor service. Roots and children are
// ordered by start time. The result is cached per DB mutation and per root (see
// surfacedTreeMemo), since tool-call rows each ask about their own subtree;
// callers must treat the returned nodes as read-only.
func (db *DB) SurfacedServicesForSpan(root *Span) []*ServiceNode {
	return db.surfacedServices.get(db, db.surfaceRoot(root), isServiceInstanceSpan, buildSurfacedServices)
}

func isServiceInstanceSpan(s *Span) bool { return s.Service && !s.Internal }

// HasRunningService reports whether any service instance of the live trace is
// still running, wherever in the trace it was started: unlike the surfaced
// services, a service a module call started for its own use counts too.
func (db *DB) HasRunningService() bool {
	live := db.liveTraceID()
	for span := range db.kindSpanIter() {
		if span.Service && span.TraceID == live && span.IsRunning() {
			return true
		}
	}
	return false
}

// isServiceDisplaySpan reports whether s is a `dagger up` per-service display
// span (see DB.ServiceDisplaySpans): a service name without the engine's
// service-instance mark.
func isServiceDisplaySpan(s *Span) bool {
	return s.ServiceName != "" && !s.Service && !s.Internal
}

func buildSurfacedServices(candidates []*Span, root *Span) []*ServiceNode {
	type info struct {
		span     *Span
		parentID SpanID
	}
	byID := map[SpanID]*info{}
	for _, span := range candidates {
		if !isServiceInstanceSpan(span) {
			continue
		}

		var parentID SpanID
		if !spanMayRollUp(span, root, func(parent *Span) {
			if !parentID.IsValid() && parent.Service {
				parentID = parent.ID
			}
		}) {
			continue
		}
		byID[span.ID] = &info{span: span, parentID: parentID}
	}

	nodes := make(map[SpanID]*ServiceNode, len(byID))
	for id, in := range byID {
		nodes[id] = &ServiceNode{Span: in.span}
	}
	var roots []*ServiceNode
	for id, in := range byID {
		node := nodes[id]
		if in.parentID.IsValid() {
			if parent, ok := nodes[in.parentID]; ok {
				parent.Children = append(parent.Children, node)
			}
			// A service anchored to a missing ancestor service must not escape
			// as a new root (mirrors the conversation's containment handling).
			continue
		}
		roots = append(roots, node)
	}

	var sortNodes func(ns []*ServiceNode)
	sortNodes = func(ns []*ServiceNode) {
		sort.SliceStable(ns, func(i, j int) bool {
			return ns[i].Span.Before(ns[j].Span)
		})
		for _, n := range ns {
			sortNodes(n.Children)
		}
	}
	sortNodes(roots)
	return roots
}

// ServiceDisplaySpans returns the per-service display spans beneath root, in
// start order: the spans core's ModTreeNode.PrepareUp opens for each `dagger
// up` service, recognizable by a service name (ServiceNameAttr) WITHOUT the
// engine's service-instance mark (ServiceAttr). Each carries the service's
// port-suffixed name, its rolled-up evaluation/health-check/service logs, its
// readiness URLs (ServiceURLs, stamped once the health check passes), and the
// `ready <url>` child span.
//
// Used as dagger start's RootFilter, so the regular trace UI leads with these
// spans from the moment evaluation begins, including build logs and readiness
// URLs. The same zoom-relative containment as other surfaced kinds applies.
// The result is cached per DB mutation and per root; callers must treat the
// returned slice as read-only.
func (db *DB) ServiceDisplaySpans(root *Span) []*Span {
	r := db.surfaceRoot(root)
	key := surfaceRootID(r)
	if db.serviceDisplaysInit && db.serviceDisplaysAt == db.mutations && db.serviceDisplaysRoot == key {
		return db.serviceDisplays
	}
	var displays []*Span
	for span := range db.kindSpanIter() {
		if !isServiceDisplaySpan(span) || !span.Received {
			continue
		}
		if !spanMayRollUp(span, r, nil) {
			continue
		}
		displays = append(displays, span)
	}
	sort.SliceStable(displays, func(i, j int) bool {
		return displays[i].Before(displays[j])
	})
	db.serviceDisplays = displays
	db.serviceDisplaysAt = db.mutations
	db.serviceDisplaysRoot = key
	db.serviceDisplaysInit = true
	return displays
}
