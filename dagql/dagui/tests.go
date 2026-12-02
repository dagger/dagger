package dagui

import (
	"cmp"
	"net/url"
	"slices"
	"time"
)

// TestStatus is the normalized OpenTelemetry semantic status for a test span.
//
// OpenTelemetry has separate well-known values for test.case.result.status
// (pass/fail) and test.suite.run.status (success, failure, skipped, aborted,
// timed_out, in_progress). The UI only needs render categories, so case-level
// pass/fail values are normalized to success/failure.
type TestStatus string

const (
	TestStatusUnset      TestStatus = ""
	TestStatusSuccess    TestStatus = "success"
	TestStatusFailure    TestStatus = "failure"
	TestStatusSkipped    TestStatus = "skipped"
	TestStatusAborted    TestStatus = "aborted"
	TestStatusTimedOut   TestStatus = "timed_out"
	TestStatusInProgress TestStatus = "in_progress"
)

func normalizeTestStatus(raw string) TestStatus {
	switch raw {
	case "pass", "success":
		return TestStatusSuccess
	case "fail", "failure":
		return TestStatusFailure
	case "skipped":
		return TestStatusSkipped
	case "aborted":
		return TestStatusAborted
	case "timed_out":
		return TestStatusTimedOut
	case "in_progress":
		return TestStatusInProgress
	default:
		return TestStatusUnset
	}
}

func mergeTestStatus(current, next TestStatus) TestStatus {
	if next == TestStatusUnset {
		return current
	}
	if testStatusPriority(next) >= testStatusPriority(current) {
		return next
	}
	return current
}

func testStatusPriority(status TestStatus) int {
	switch status {
	case TestStatusFailure, TestStatusTimedOut, TestStatusAborted:
		return 4
	case TestStatusSkipped:
		return 3
	case TestStatusInProgress:
		return 2
	case TestStatusSuccess:
		return 1
	default:
		return 0
	}
}

func (s TestStatus) IsFailing() bool {
	switch s {
	case TestStatusFailure, TestStatusTimedOut, TestStatusAborted:
		return true
	default:
		return false
	}
}

func (s TestStatus) IsSkipped() bool {
	return s == TestStatusSkipped
}

func (s TestStatus) IsRunning() bool {
	return s == TestStatusInProgress
}

func (s TestStatus) IsSuccess() bool {
	return s == TestStatusSuccess
}

// TestCategory is the aggregate/render category for a test node.
type TestCategory uint8

const (
	TestCategoryFailing TestCategory = iota
	TestCategoryRunning
	TestCategorySkipped
	TestCategoryPassing
	TestCategoryMixed
)

func (c TestCategory) String() string {
	switch c {
	case TestCategoryFailing:
		return "failing"
	case TestCategoryRunning:
		return "running"
	case TestCategorySkipped:
		return "skipped"
	case TestCategoryPassing:
		return "passing"
	case TestCategoryMixed:
		return "mixed"
	default:
		return "unknown"
	}
}

// TestCounts tallies counted test cases by render category.
type TestCounts struct {
	Failing int
	Running int
	Passing int
	Skipped int

	// Unreported counts checks and generators whose span ended without a
	// final state. Tests never set it.
	Unreported int
}

func (c TestCounts) Total() int {
	return c.Failing + c.Running + c.Passing + c.Skipped + c.Unreported
}

func (c TestCounts) add(other TestCounts) TestCounts {
	return TestCounts{
		Failing: c.Failing + other.Failing,
		Running: c.Running + other.Running,
		Passing: c.Passing + other.Passing,
		Skipped: c.Skipped + other.Skipped,

		Unreported: c.Unreported + other.Unreported,
	}
}

func (c TestCounts) sub(other TestCounts) TestCounts {
	return TestCounts{
		Failing: c.Failing - other.Failing,
		Running: c.Running - other.Running,
		Passing: c.Passing - other.Passing,
		Skipped: c.Skipped - other.Skipped,

		Unreported: c.Unreported - other.Unreported,
	}
}

func countForCategory(category TestCategory) TestCounts {
	switch category {
	case TestCategoryFailing:
		return TestCounts{Failing: 1}
	case TestCategoryRunning:
		return TestCounts{Running: 1}
	case TestCategorySkipped:
		return TestCounts{Skipped: 1}
	default:
		return TestCounts{Passing: 1}
	}
}

// TestNodeKind identifies whether a test node is a real test case, a real
// suite span, or a synthetic suite grouping.
type TestNodeKind uint8

const (
	TestNodeCase TestNodeKind = iota
	TestNodeSuite
	TestNodeVirtualSuite
)

// TestNodeID is stable across view rebuilds. Real test case and suite nodes
// use "span:<span-id>"; virtual suites use "suite:<url-escaped-suite-name>".
type TestNodeID string

type TestNode struct {
	ID   TestNodeID
	Kind TestNodeKind

	// Name is the local display name for this node. Real test nodes use the
	// backing span name; virtual suites use their synthetic suite name.
	Name string

	// FullName is the fully-qualified semantic name reported by test.case.name
	// or test.suite.name. Use this for stable lookups and URL compatibility.
	FullName string

	// Span is nil for virtual suites.
	Span *Span

	Parent   *TestNode
	Children []*TestNode

	// RepresentativeSpan is the first real descendant span for a virtual suite.
	// It is not a pseudo-span: virtual suites keep Span nil because they are
	// synthetic, and this span is only used to focus/open a related trace and
	// sort the synthetic node.
	RepresentativeSpan *Span

	// SelfCategory is the backing span's own category before child aggregation.
	// Category is the aggregate category for the rendered node and includes the
	// counted test cases under it.
	SelfCategory TestCategory
	Category     TestCategory
	Counts       TestCounts

	suiteName string
	// start is the span's start time when the node was built. Sorting reads
	// it live, so a changed start time means the view's order is stale.
	start time.Time
}

// SelfCounts returns the counts this node contributes for itself, before its
// children are rolled up.
//
// Only leaf test cases count: the test producer emits a test.case.name span
// for every `=== RUN`, so a parent test like TestDirectory is a real span even
// though it is just a grouping around its subtests. Counting it alongside its
// subtests inflates the totals (one subtest under one parent reported "2
// passed"). Suites (real or virtual) never counted in the first place.
//
// A parent that itself failed is still counted when no descendant recorded a
// failure -- e.g. a t.Fatal or panic in the parent after its subtests passed.
// Otherwise its failure would vanish from the tallies entirely and the header
// could claim everything passed while a FAIL entry is listed below it.
func (n *TestNode) SelfCounts() TestCounts {
	if n == nil || n.Kind != TestNodeCase {
		return TestCounts{}
	}
	if len(n.Children) == 0 {
		return countForCategory(n.SelfCategory)
	}
	if n.SelfCategory == TestCategoryFailing {
		for _, child := range n.Children {
			if child.Counts.Failing > 0 {
				// A descendant already accounts for the failure.
				return TestCounts{}
			}
		}
		return TestCounts{Failing: 1}
	}
	return TestCounts{}
}

type TestView struct {
	Roots []*TestNode

	ByID         map[TestNodeID]*TestNode
	BySpan       map[SpanID]*TestNode
	CasesByName  map[string][]*TestNode
	SuitesByName map[string][]*TestNode

	Counts TestCounts
}

func (v *TestView) HasTests() bool {
	return v != nil && len(v.Roots) > 0
}

func (v *TestView) FindCaseByName(name string) *TestNode {
	if v == nil {
		return nil
	}
	matches := v.CasesByName[name]
	if len(matches) == 0 {
		return nil
	}
	return matches[0]
}

func (v *TestView) FindSuiteByName(name string) *TestNode {
	if v == nil {
		return nil
	}
	matches := v.SuitesByName[name]
	if len(matches) == 0 {
		return nil
	}
	return matches[0]
}

type TestPartition struct {
	Failing []*TestNode
	Running []*TestNode
	Suites  []*TestNode
	// Mixed keeps aggregate test-case nodes with heterogeneous child results in
	// an explicit bucket so the sidebar can render them after suites but before
	// fully passing or skipped tests.
	Mixed   []*TestNode
	Passing []*TestNode
	Skipped []*TestNode
}

func PartitionTests(nodes []*TestNode) TestPartition {
	var partition TestPartition
	for _, node := range nodes {
		if node == nil {
			continue
		}
		if node.Kind == TestNodeSuite || node.Kind == TestNodeVirtualSuite {
			partition.Suites = append(partition.Suites, node)
			continue
		}
		switch node.Category {
		case TestCategoryFailing:
			partition.Failing = append(partition.Failing, node)
		case TestCategoryRunning:
			partition.Running = append(partition.Running, node)
		case TestCategorySkipped:
			partition.Skipped = append(partition.Skipped, node)
		case TestCategoryPassing:
			partition.Passing = append(partition.Passing, node)
		case TestCategoryMixed:
			partition.Mixed = append(partition.Mixed, node)
		}
	}
	return partition
}

func (span *Span) TestCategory() TestCategory {
	if span == nil {
		return TestCategoryPassing
	}
	if span.TestStatus != TestStatusUnset {
		switch {
		case span.TestStatus.IsFailing():
			return TestCategoryFailing
		case span.TestStatus.IsSkipped():
			return TestCategorySkipped
		case span.TestStatus.IsRunning():
			return TestCategoryRunning
		default:
			return TestCategoryPassing
		}
	}
	switch {
	case span.IsFailedOrCausedFailure():
		return TestCategoryFailing
	case span.IsRunningOrEffectsRunning():
		return TestCategoryRunning
	default:
		return TestCategoryPassing
	}
}

type TestIndex struct {
	db *DB

	initialBuilt   bool
	structureDirty bool
	aggregateDirty bool

	nodesBySpan map[SpanID]*TestNode
	dirtySpans  map[SpanID]struct{}

	knownTestSpans map[SpanID]*Span

	// globalIncluded and globalParentBySpan record the containment-sensitive
	// structure of the nil-root/all-traces view. testsByAncestor indexes every
	// known test by each real parent ID (including unreceived placeholders), and
	// ancestorIDsByTest supports replacing that index after reparenting. Together
	// they preserve the incremental cached view for unrelated updates while
	// efficiently detecting ancestors that add/remove a Boundary or reconnect a
	// severed chain.
	globalIncluded     map[SpanID]bool
	globalParentBySpan map[SpanID]SpanID
	testsByAncestor    map[SpanID]map[SpanID]struct{}
	ancestorIDsByTest  map[SpanID][]SpanID

	// spanStructure records only tests and their real ancestors. Propagated
	// status/activity updates do not change these local signatures, so they
	// must not recheck every test beneath a shared ancestor.
	spanStructure map[SpanID]testSpanStructure

	cachedView   *TestView
	version      uint64
	builtVersion uint64

	// perSpanViews memoizes ViewForSpan per root. Render passes read the same
	// roots several times per frame (claims seeding, row predicates, rollups)
	// and every check/tool row asks for its own view.
	//
	// A root's view holds the known tests whose real parent chain (ParentSpan,
	// placeholders included) reaches it, filtered by the containment flags of
	// the spans in between, with aggregates computed from those tests'
	// status. An update to span S can therefore only change the views rooted
	// at S or at one of its ancestors, and spanUpdated handles only updates
	// to a known test or to a real ancestor of one: updates to spans
	// unrelated to any test -- the bulk of a live agent session -- leave the
	// memo intact.
	//
	// A status-only update to a test refreshes the views holding it in place,
	// so memoized views are not immutable: like the global view, they change
	// between reads. Any other change to a test, or a change to an ancestor's
	// parent or containment flags, drops the affected views for a rebuild,
	// along both S's current chain and the chain the ancestry index last
	// recorded for it, which still names the old ancestors after a reparent
	// (see updateScopedViews and invalidateScopedViews). Structural changes to
	// the global view clear the whole memo (see markStructureDirty).
	perSpanViews map[SpanID]*TestView

	scopedRefreshScratch []scopedRefresh
	scopedRefreshCount   int

	initialScanCount       int
	structuralRebuildCount int
	structureCheckCount    int
	ancestorReindexCount   int
}

// ParentID and ParentSpan are separate: integrateSpan notifies the index both
// before and after wiring the parent. Neither notification may hide the other.
// Received is not structural: placeholders participate in the real chain too.
type testSpanStructure struct {
	parentID    SpanID
	parent      *Span
	boundary    bool
	encapsulate bool
	hasNode     bool
}

func testStructure(span *Span) testSpanStructure {
	return testSpanStructure{
		parentID:    span.ParentID,
		parent:      span.ParentSpan,
		boundary:    span.Boundary,
		encapsulate: span.Encapsulate,
		hasNode:     testSpanHasNode(span),
	}
}

func (db *DB) TestView() *TestView {
	if db.testIndex == nil {
		db.testIndex = &TestIndex{db: db}
	}
	return db.testIndex.View()
}

func (db *DB) TestViewForSpan(root *Span) *TestView {
	if db.testIndex == nil {
		db.testIndex = &TestIndex{db: db}
	}
	return db.testIndex.ViewForSpan(root)
}

func (db *DB) HasTests() bool {
	return db.TestView().HasTests()
}

func (db *DB) noteTestSpanUpdated(span *Span) {
	if db == nil || db.testIndex == nil || span == nil {
		return
	}
	db.testIndex.spanUpdated(span)
}

func (idx *TestIndex) View() *TestView {
	if !idx.initialBuilt {
		idx.buildInitial()
	}
	if idx.structureDirty {
		idx.rebuildStructure()
	} else if idx.aggregateDirty {
		idx.applyAggregateUpdates()
	}
	return idx.cachedView
}

func (idx *TestIndex) ViewForSpan(root *Span) *TestView {
	if root == nil {
		return idx.View()
	}
	// Bring the index up to date first: a pending structural rebuild clears
	// the memo before any view is built from it.
	idx.View()

	// Serve repeated reads from the memo until an update invalidates this
	// root (see perSpanViews).
	if view, ok := idx.perSpanViews[root.ID]; ok {
		return view
	}
	view := idx.buildViewForSpan(root)
	if idx.perSpanViews == nil {
		idx.perSpanViews = make(map[SpanID]*TestView)
	}
	idx.perSpanViews[root.ID] = view
	return view
}

// updateScopedViews brings the memoized scoped views up to date with an
// update to span, a known test or a real ancestor of one. It must run before
// spanUpdated records span's new structure or forgets its ancestry.
//
// When span's structural signature (parent, containment flags, whether it is a
// test) is unchanged, membership and containment are unchanged in every view.
// An ordinary ancestor then changes no view at all: views read nothing else of
// it. A test whose metadata and start time -- everything sorting and suite
// grouping read -- are unchanged as well has only had its status change, so
// the views holding it are refreshed in place, as applyAggregateUpdates does
// for the global view. Anything else drops the affected views for a rebuild.
func (idx *TestIndex) updateScopedViews(span *Span, known, hasNodeMetadata bool) {
	if len(idx.perSpanViews) == 0 {
		return
	}
	previous, ok := idx.spanStructure[span.ID]
	if !ok || previous != testStructure(span) || known != hasNodeMetadata {
		idx.invalidateScopedViews(span)
		return
	}
	if !known {
		return
	}

	// Only the views rooted at span or an ancestor can hold it. Check every
	// node first, so a metadata change never leaves some views refreshed and
	// others dropped.
	kind, name, fullName, suiteName, _ := testNodeMetadata(span)
	refresh := idx.scopedRefreshScratch[:0]
	for root := span; root != nil; root = root.ParentSpan {
		view := idx.perSpanViews[root.ID]
		if view == nil {
			continue
		}
		node := view.BySpan[span.ID]
		if node == nil {
			// Contained below root, before and after.
			continue
		}
		if node.Kind != kind || node.Name != name || node.FullName != fullName ||
			node.suiteName != suiteName || !node.start.Equal(span.StartTime) {
			idx.invalidateScopedViews(span)
			return
		}
		refresh = append(refresh, scopedRefresh{view, node})
	}
	for _, r := range refresh {
		r.view.refreshAggregates(r.node)
	}
	idx.scopedRefreshCount += len(refresh)
	clear(refresh)
	idx.scopedRefreshScratch = refresh[:0]
}

type scopedRefresh struct {
	view *TestView
	node *TestNode
}

// refreshAggregates recomputes node's status-derived fields from its span,
// then its ancestors' and the view's counts, by replacing each one's old
// contribution with its new one. That costs the node's depth, not the size of
// its suites: a host's suite can hold thousands of cases. A node's own
// contribution depends on its children (only leaves count, plus the
// failing-parent guard in SelfCounts), so each one on the path is taken
// before anything changes and recomputed after its child has.
//
// It serves both the global view and the memoized scoped views: all keep
// their nodes' aggregates consistent, and the view's Counts the sum of its
// roots'.
func (v *TestView) refreshAggregates(node *TestNode) {
	type step struct {
		node *TestNode
		self TestCounts
	}
	var buf [16]step
	path := buf[:0]
	for n := node; n != nil; n = n.Parent {
		path = append(path, step{n, n.SelfCounts()})
	}
	node.SelfCategory = node.Span.TestCategory()
	var childBefore, childAfter TestCounts
	for i, s := range path {
		n := s.node
		before := n.Counts
		counts := before.sub(s.self)
		if i > 0 {
			counts = counts.sub(childBefore).add(childAfter)
		}
		n.Counts = counts.add(n.SelfCounts())
		n.Category = aggregateTestCategory(n.Kind, n.SelfCategory, n.Counts)
		childBefore, childAfter = before, n.Counts
	}
	// The last step is one of the view's roots.
	v.Counts = v.Counts.sub(childBefore).add(childAfter)
}

// invalidateScopedViews drops the memoized views that can include span or
// depend on it: the view rooted at span itself and those rooted at its
// ancestors. Membership and containment both follow the real parent chain
// (testsByAncestor, testMayRollUp), so no other root can see span. Links and
// causes are not followed: they affect a test's status, and propagating that
// status updates the test span itself, which arrives here in turn.
//
// The current ParentSpan chain covers the ancestors span has now. The
// ancestry index still records the ones it had when last indexed, which
// differ after a reparent: integrateSpan notifies once before wiring the new
// parent, but cover the old chain from the index too rather than rely on
// that ordering.
func (idx *TestIndex) invalidateScopedViews(span *Span) {
	if len(idx.perSpanViews) == 0 {
		return
	}
	delete(idx.perSpanViews, span.ID)
	for parent := span.ParentSpan; parent != nil; parent = parent.ParentSpan {
		delete(idx.perSpanViews, parent.ID)
	}
	indexed, isTest := idx.ancestorIDsByTest[span.ID]
	if !isTest {
		// An ordinary ancestor has no entry of its own. Every test beneath it
		// was indexed with the same chain above it, so any one will do.
		for testID := range idx.testsByAncestor[span.ID] {
			chain := idx.ancestorIDsByTest[testID]
			if i := slices.Index(chain, span.ID); i >= 0 {
				indexed = chain[i+1:]
			}
			break
		}
	}
	for _, id := range indexed {
		delete(idx.perSpanViews, id)
	}
}

// buildViewForSpan builds the view of the tests that roll up to root. Its
// candidates are root itself and the tests indexed beneath it in
// testsByAncestor, which View keeps current, so a root with no tests beneath
// it costs a map lookup rather than a scan of every test in the session.
// testMayRollUp still decides containment: a boundary or encapsulation between
// a candidate and root hides it.
func (idx *TestIndex) buildViewForSpan(root *Span) *TestView {
	descendants := idx.testsByAncestor[root.ID]
	nodesBySpan := make(map[SpanID]*TestNode, len(descendants)+1)
	add := func(span *Span) {
		if span == nil || !testMayRollUp(span, root, nil) {
			return
		}
		if node := newTestNode(span); node != nil {
			nodesBySpan[span.ID] = node
		}
	}
	add(idx.knownTestSpans[root.ID])
	for id := range descendants {
		add(idx.knownTestSpans[id])
	}
	return buildScopedTestView(nodesBySpan)
}

func newTestNode(span *Span) *TestNode {
	kind, name, fullName, suiteName, ok := testNodeMetadata(span)
	if !ok {
		return nil
	}
	return &TestNode{
		ID:        TestNodeID("span:" + span.ID.String()),
		Kind:      kind,
		Name:      name,
		FullName:  fullName,
		Span:      span,
		suiteName: suiteName,
		start:     span.StartTime,
	}
}

func buildScopedTestView(nodesBySpan map[SpanID]*TestNode) *TestView {
	var roots []*TestNode
	for _, node := range nodesBySpan {
		if parent := nearestTestAncestor(node.Span, nodesBySpan); parent != nil {
			node.Parent = parent
			parent.Children = append(parent.Children, node)
		} else {
			roots = append(roots, node)
		}
	}

	sortTestNodes(roots)
	roots = groupVirtualSuites(roots)
	sortTestNodes(roots)

	return buildTestView(roots, nodesBySpan)
}

func (idx *TestIndex) buildInitial() {
	idx.initialScanCount++
	idx.knownTestSpans = make(map[SpanID]*Span)
	for _, span := range idx.db.Spans.Order {
		if testSpanHasNode(span) {
			idx.knownTestSpans[span.ID] = span
		}
	}
	idx.initialBuilt = true
	idx.structureDirty = true
	idx.rebuildStructure()
}

func (idx *TestIndex) spanUpdated(span *Span) {
	if !idx.initialBuilt {
		return
	}

	hasNodeMetadata := testSpanHasNode(span)
	if idx.knownTestSpans == nil {
		idx.knownTestSpans = make(map[SpanID]*Span)
	}

	node := idx.nodesBySpan[span.ID]
	_, known := idx.knownTestSpans[span.ID]

	// Only tests and their real ancestors shape scoped views, and only the
	// views rooted at the span or its ancestors. This must run before the
	// index below records the span's new structure, or forgets or replaces
	// its previous ancestry. The index may be stale while a structural
	// rebuild is pending, but marking that rebuild cleared the whole memo
	// anyway.
	if hasNodeMetadata || known || node != nil || len(idx.testsByAncestor[span.ID]) > 0 {
		idx.updateScopedViews(span, known, hasNodeMetadata)
	}

	if hasNodeMetadata {
		idx.knownTestSpans[span.ID] = span
	} else if known || node != nil {
		wasIncluded := idx.globalIncluded[span.ID] || node != nil
		idx.indexTestAncestors(span.ID, nil)
		delete(idx.knownTestSpans, span.ID)
		delete(idx.globalIncluded, span.ID)
		delete(idx.globalParentBySpan, span.ID)
		delete(idx.spanStructure, span.ID)
		if wasIncluded {
			idx.markStructureDirty()
		}
		// Still check descendants if this was a contained test: removing its
		// metadata can coincide with removing a containment flag or reparenting.
	}

	if idx.structureDirty {
		return
	}
	if idx.globalTestStructureChanged(span) {
		idx.markStructureDirty()
		return
	}
	if !hasNodeMetadata || !idx.globalIncluded[span.ID] {
		// Non-test updates that do not affect a test's containment/parentage and
		// updates to boundary-contained tests leave the global cached view alone.
		// Their scoped views were already brought up to date above
		// (updateScopedViews).
		return
	}

	if node == nil {
		idx.markStructureDirty()
		return
	}

	kind, name, fullName, suiteName, ok := testNodeMetadata(span)
	// Sorting also reads the start time, so a change to it is structural too.
	if !ok || node.Kind != kind || node.Name != name || node.FullName != fullName ||
		node.suiteName != suiteName || !node.start.Equal(span.StartTime) {
		idx.markStructureDirty()
		return
	}

	// Parentage was checked by globalTestStructureChanged only when a local
	// structural signature changed. Synthetic suite parents need no separate
	// check here: metadata changes above already invalidate their grouping.
	idx.markAggregateDirty(span.ID)
}

// globalTestStructureChanged compares containment and nearest-parent signatures
// only for tests affected by updated: the span itself when it is a test, plus
// tests whose indexed real parent chain contains its ID. Status-only updates
// are O(1), even on a shared ancestor of many tests. Placeholder fills and
// ancestor reparenting still recheck the affected tests after linkage changes.
func (idx *TestIndex) globalTestStructureChanged(updated *Span) bool {
	if updated == nil {
		return false
	}
	affected := idx.testsByAncestor[updated.ID]
	_, updatedIsTest := idx.knownTestSpans[updated.ID]
	if !updatedIsTest && len(affected) == 0 {
		return false
	}
	structure := testStructure(updated)
	if previous, ok := idx.spanStructure[updated.ID]; ok && previous == structure {
		return false
	}
	idx.spanStructure[updated.ID] = structure

	targets := make(map[SpanID]struct{}, len(affected)+1)
	if updatedIsTest {
		targets[updated.ID] = struct{}{}
	}
	for id := range affected {
		targets[id] = struct{}{}
	}
	for id := range targets {
		span := idx.knownTestSpans[id]
		if span == nil {
			continue
		}
		idx.structureCheckCount++
		included := testMayRollUp(span, nil, nil)
		previous, signed := idx.globalIncluded[id]
		if !signed {
			if span.ParentID.IsValid() && span.ParentSpan == nil {
				// integrateSpan records the snapshot before wiring its parent. Defer
				// the new test's signature to the post-integration notification.
				continue
			}
			if !included {
				// A newly discovered contained test changes only scoped views. Keep
				// it indexed for its owning boundary without rebuilding the
				// byte-identical global view.
				idx.globalIncluded[id] = false
				idx.indexTestAncestors(id, span)
				continue
			}
			return true
		}
		if previous != included {
			return true
		}
		var parentID SpanID
		if included {
			testMayRollUp(span, nil, func(parent *Span) {
				if !parentID.IsValid() && testSpanHasNode(parent) {
					parentID = parent.ID
				}
			})
		}
		if idx.globalParentBySpan[id] != parentID {
			return true
		}
		idx.indexTestAncestors(id, span)
	}
	return false
}

func (idx *TestIndex) indexTestAncestors(testID SpanID, span *Span) {
	previous := idx.ancestorIDsByTest[testID]
	if span != nil {
		idx.rememberSpanStructure(span)
		// Containment or metadata changes can leave the real ancestry intact.
		// Compare without allocating or churning the shared reverse-index maps.
		parent := span.ParentSpan
		matched := 0
		for parent != nil && matched < len(previous) && parent.ID == previous[matched] {
			matched++
			parent = parent.ParentSpan
		}
		if parent == nil && matched == len(previous) {
			return
		}
	} else if len(previous) == 0 {
		return
	}
	idx.ancestorReindexCount++
	for _, ancestorID := range previous {
		delete(idx.testsByAncestor[ancestorID], testID)
		if len(idx.testsByAncestor[ancestorID]) == 0 {
			delete(idx.testsByAncestor, ancestorID)
		}
	}
	delete(idx.ancestorIDsByTest, testID)
	defer idx.forgetUntrackedStructure(previous)
	if span == nil {
		return
	}
	for parent := span.ParentSpan; parent != nil; parent = parent.ParentSpan {
		idx.rememberSpanStructure(parent)
		if idx.testsByAncestor[parent.ID] == nil {
			idx.testsByAncestor[parent.ID] = make(map[SpanID]struct{})
		}
		idx.testsByAncestor[parent.ID][testID] = struct{}{}
		idx.ancestorIDsByTest[testID] = append(idx.ancestorIDsByTest[testID], parent.ID)
	}
}

// forgetUntrackedStructure drops the signatures of former ancestors left with
// no test beneath them. Their updates no longer reach spanUpdated, so a
// signature kept for one would go stale, and rememberSpanStructure would
// never refresh it should a test be indexed beneath it again: a later change
// back to the recorded state would then look like no change at all. Known
// tests keep theirs; their own updates keep it current.
func (idx *TestIndex) forgetUntrackedStructure(formerAncestors []SpanID) {
	for _, id := range formerAncestors {
		if len(idx.testsByAncestor[id]) > 0 {
			continue
		}
		if _, known := idx.knownTestSpans[id]; known {
			continue
		}
		delete(idx.spanStructure, id)
	}
}

func (idx *TestIndex) rememberSpanStructure(span *Span) {
	// Do not overwrite a previously observed signature while indexing another
	// test: that could consume a change before spanUpdated handles it.
	if _, ok := idx.spanStructure[span.ID]; !ok {
		idx.spanStructure[span.ID] = testStructure(span)
	}
}

func (idx *TestIndex) markStructureDirty() {
	idx.structureDirty = true
	idx.version++
	// The rebuild may change any test's containment or parentage, and with
	// it any scoped view.
	clear(idx.perSpanViews)
}

func (idx *TestIndex) markAggregateDirty(spanID SpanID) {
	if idx.dirtySpans == nil {
		idx.dirtySpans = make(map[SpanID]struct{})
	}
	idx.dirtySpans[spanID] = struct{}{}
	idx.aggregateDirty = true
	idx.version++
}

func (idx *TestIndex) rebuildStructure() {
	idx.structuralRebuildCount++

	nodesBySpan := make(map[SpanID]*TestNode, len(idx.knownTestSpans))
	idx.globalIncluded = make(map[SpanID]bool, len(idx.knownTestSpans))
	idx.globalParentBySpan = make(map[SpanID]SpanID, len(idx.knownTestSpans))
	idx.testsByAncestor = make(map[SpanID]map[SpanID]struct{})
	idx.ancestorIDsByTest = make(map[SpanID][]SpanID, len(idx.knownTestSpans))
	idx.spanStructure = make(map[SpanID]testSpanStructure)
	for id, span := range idx.knownTestSpans {
		idx.indexTestAncestors(id, span)
		included := testMayRollUp(span, nil, nil)
		idx.globalIncluded[id] = included
		if !included {
			continue
		}
		node := newTestNode(span)
		if node == nil {
			idx.indexTestAncestors(id, nil)
			delete(idx.knownTestSpans, id)
			delete(idx.globalIncluded, id)
			continue
		}
		nodesBySpan[id] = node
	}

	var roots []*TestNode
	for id, node := range nodesBySpan {
		if parent := nearestTestAncestor(node.Span, nodesBySpan); parent != nil {
			node.Parent = parent
			parent.Children = append(parent.Children, node)
			idx.globalParentBySpan[id] = parent.Span.ID
		} else {
			roots = append(roots, node)
		}
	}

	sortTestNodes(roots)
	roots = groupVirtualSuites(roots)
	sortTestNodes(roots)

	idx.nodesBySpan = nodesBySpan
	idx.cachedView = buildTestView(roots, idx.nodesBySpan)
	idx.structureDirty = false
	idx.aggregateDirty = false
	clear(idx.dirtySpans)
	idx.builtVersion = idx.version
}

func buildTestView(roots []*TestNode, nodesBySpan map[SpanID]*TestNode) *TestView {
	view := &TestView{
		Roots:        roots,
		ByID:         make(map[TestNodeID]*TestNode),
		BySpan:       make(map[SpanID]*TestNode, len(nodesBySpan)),
		CasesByName:  make(map[string][]*TestNode),
		SuitesByName: make(map[string][]*TestNode),
	}

	for _, root := range roots {
		computeTestAggregates(root)
		view.Counts = view.Counts.add(root.Counts)
	}

	walkTestNodes(roots, func(node *TestNode) {
		view.ByID[node.ID] = node
		if node.Span != nil {
			view.BySpan[node.Span.ID] = node
		}
		switch node.Kind {
		case TestNodeCase:
			addTestNameIndex(view.CasesByName, node)
		case TestNodeSuite, TestNodeVirtualSuite:
			addTestNameIndex(view.SuitesByName, node)
		}
	})

	return view
}

// FilterCases returns a deep-cloned view containing only the case nodes for
// which keep returns true. Suites (real or virtual) left without surviving
// descendants are pruned, and aggregates/counts are recomputed. When keep
// accepts every case the result is structurally equivalent to v. Spans are
// shared (read-only); only the node tree is cloned.
func (v *TestView) FilterCases(keep func(*TestNode) bool) *TestView {
	if v == nil {
		return nil
	}
	var cloneNode func(*TestNode) *TestNode
	cloneNode = func(n *TestNode) *TestNode {
		if n == nil {
			return nil
		}
		var kids []*TestNode
		for _, child := range n.Children {
			if c := cloneNode(child); c != nil {
				kids = append(kids, c)
			}
		}
		keepSelf := n.Kind == TestNodeCase && keep(n)
		// A FAILING suite with no cases of its own -- e.g. a test package that
		// failed to compile -- has no case children to carry its status, so it
		// must survive on its own or the failure vanishes from the view.
		// Failing only: a skipped case-less suite (a package with no test
		// files) is noise, and a running one shows up once its cases do.
		caselessSuite := n.Kind != TestNodeCase && len(n.Children) == 0
		if caselessSuite && n.Category == TestCategoryFailing && keep(n) {
			keepSelf = true
		}
		if !keepSelf && len(kids) == 0 {
			return nil
		}
		clone := *n
		clone.Parent = nil
		clone.Children = kids
		if clone.Kind != TestNodeCase && !caselessSuite {
			// Re-derive suite status from the retained cases rather than the
			// backing span: a suite kept only for its surviving (e.g. passing)
			// cases must not inherit the failing status contributed by sibling
			// cases that were filtered out. A case-less suite (kept above) is
			// exempt: its own span IS its status, and summaries need the span
			// to render it.
			clone.Kind = TestNodeVirtualSuite
			clone.Span = nil
			clone.RepresentativeSpan = nil
		}
		for _, child := range kids {
			child.Parent = &clone
		}
		return &clone
	}
	var roots []*TestNode
	for _, root := range v.Roots {
		if c := cloneNode(root); c != nil {
			roots = append(roots, c)
		}
	}
	return buildTestView(roots, nil)
}

func addTestNameIndex(index map[string][]*TestNode, node *TestNode) {
	if node.FullName != "" {
		index[node.FullName] = append(index[node.FullName], node)
	}
	if node.Name != "" && node.Name != node.FullName {
		index[node.Name] = append(index[node.Name], node)
	}
}

func (idx *TestIndex) applyAggregateUpdates() {
	if idx.cachedView == nil {
		idx.rebuildStructure()
		return
	}
	// Each refresh costs the node's depth: summing a suite's children instead
	// would cost the size of the suite, for every status change beneath it.
	for spanID := range idx.dirtySpans {
		node := idx.nodesBySpan[spanID]
		if node == nil {
			continue
		}
		idx.cachedView.refreshAggregates(node)
	}
	clear(idx.dirtySpans)
	idx.aggregateDirty = false
	idx.builtVersion = idx.version
}

// testMayRollUp follows the same root-relative containment as spanMayRollUp,
// except that test boundaries contain implementation work, not subtests. Test
// producers mark every case as a boundary; honoring those boundaries here would
// reduce an entire test hierarchy to its outermost suite or case. Non-test
// boundaries (notably agent tool calls) and encapsulation still contain tests.
func testMayRollUp(span, root *Span, visit func(*Span)) bool {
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
		if parent.Encapsulate || (parent.Boundary && !testSpanHasNode(parent)) {
			return false
		}
	}
	return root == nil
}

func testSpanHasNode(span *Span) bool {
	if span == nil {
		return false
	}
	return span.TestCaseName != "" || span.TestSuiteName != ""
}

func testNodeMetadata(span *Span) (TestNodeKind, string, string, string, bool) {
	if span == nil {
		return TestNodeCase, "", "", "", false
	}
	if span.TestCaseName != "" {
		return TestNodeCase, span.Name, span.TestCaseName, span.TestSuiteName, true
	}
	if span.TestSuiteName != "" {
		return TestNodeSuite, span.Name, span.TestSuiteName, span.TestSuiteName, true
	}
	return TestNodeCase, "", "", "", false
}

func nearestTestAncestor(span *Span, nodesBySpan map[SpanID]*TestNode) *TestNode {
	if span == nil {
		return nil
	}
	for parent := range span.Parents {
		if node := nodesBySpan[parent.ID]; node != nil {
			return node
		}
	}
	return nil
}

func groupVirtualSuites(roots []*TestNode) []*TestNode {
	realSuites := make(map[string]*TestNode)
	for _, node := range roots {
		if node.Kind == TestNodeSuite && node.suiteName != "" {
			if realSuites[node.suiteName] == nil {
				realSuites[node.suiteName] = node
			}
		}
	}

	suiteGroups := make(map[string]*TestNode)
	var grouped []*TestNode
	for _, node := range roots {
		if node.Kind != TestNodeCase || node.suiteName == "" {
			grouped = append(grouped, node)
			continue
		}
		if suite := realSuites[node.suiteName]; suite != nil {
			node.Parent = suite
			suite.Children = append(suite.Children, node)
			continue
		}
		suite := suiteGroups[node.suiteName]
		if suite == nil {
			suite = &TestNode{
				ID:                 TestNodeID("suite:" + url.PathEscape(node.suiteName)),
				Kind:               TestNodeVirtualSuite,
				Name:               node.suiteName,
				FullName:           node.suiteName,
				RepresentativeSpan: node.Span,
				suiteName:          node.suiteName,
			}
			suiteGroups[node.suiteName] = suite
			grouped = append(grouped, suite)
		}
		node.Parent = suite
		suite.Children = append(suite.Children, node)
	}
	return grouped
}

func sortTestNodes(nodes []*TestNode) {
	slices.SortFunc(nodes, compareTestNodes)
	for _, node := range nodes {
		sortTestNodes(node.Children)
		if node.Kind == TestNodeVirtualSuite {
			node.RepresentativeSpan = representativeSpan(node)
		}
	}
}

func compareTestNodes(a, b *TestNode) int {
	return cmp.Or(
		cmp.Compare(a.Name, b.Name),
		cmp.Compare(testNodeStart(a).UnixNano(), testNodeStart(b).UnixNano()),
		cmp.Compare(string(a.ID), string(b.ID)),
	)
}

func testNodeStart(node *TestNode) time.Time {
	if node == nil {
		return time.Time{}
	}
	if node.Span != nil {
		return node.Span.StartTime
	}
	if node.RepresentativeSpan != nil {
		return node.RepresentativeSpan.StartTime
	}
	return time.Time{}
}

func representativeSpan(node *TestNode) *Span {
	if node == nil {
		return nil
	}
	if node.Span != nil {
		return node.Span
	}
	for _, child := range node.Children {
		if rep := representativeSpan(child); rep != nil {
			return rep
		}
	}
	return nil
}

func computeTestAggregates(node *TestNode) {
	if node == nil {
		return
	}

	node.Counts = TestCounts{}
	node.SelfCategory = node.Span.TestCategory()

	for _, child := range node.Children {
		computeTestAggregates(child)
		node.Counts = node.Counts.add(child.Counts)
	}
	// Self-count comes last: it depends on the children's aggregate.
	node.Counts = node.Counts.add(node.SelfCounts())
	if node.Kind == TestNodeVirtualSuite && node.RepresentativeSpan == nil {
		node.RepresentativeSpan = representativeSpan(node)
	}
	node.Category = aggregateTestCategory(node.Kind, node.SelfCategory, node.Counts)
}

func aggregateTestCategory(kind TestNodeKind, self TestCategory, counts TestCounts) TestCategory {
	if kind == TestNodeCase {
		// A case's own outcome still shapes its category even when it doesn't
		// contribute to the counts (see SelfCounts): a parent that passed with
		// a single skipped subtest is mixed, not skipped.
		counts = counts.add(countForCategory(self))
	}
	if self == TestCategoryFailing || counts.Failing > 0 {
		return TestCategoryFailing
	}
	if self == TestCategoryRunning || counts.Running > 0 {
		return TestCategoryRunning
	}
	if total := counts.Total(); total > 0 {
		switch {
		case counts.Skipped == total:
			return TestCategorySkipped
		case counts.Passing == total && self != TestCategorySkipped:
			return TestCategoryPassing
		default:
			return TestCategoryMixed
		}
	}
	if kind != TestNodeVirtualSuite {
		switch self {
		case TestCategorySkipped:
			return TestCategorySkipped
		case TestCategoryPassing:
			return TestCategoryPassing
		}
	}
	return TestCategoryMixed
}

func walkTestNodes(nodes []*TestNode, f func(*TestNode)) {
	for _, node := range nodes {
		f(node)
		walkTestNodes(node.Children, f)
	}
}
