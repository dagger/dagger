package dagui

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

func testID(id byte) SpanID {
	return SpanID{SpanID: trace.SpanID{id}}
}

func testSnapshot(id byte, name string, parent SpanID, status TestStatus) SpanSnapshot {
	start := time.Unix(int64(id), 0)
	return SpanSnapshot{
		ID:           testID(id),
		TraceID:      TraceID{TraceID: trace.TraceID{1}},
		Name:         name,
		StartTime:    start,
		EndTime:      start.Add(time.Second),
		ParentID:     parent,
		TestCaseName: name,
		TestStatus:   status,
		Status:       sdktrace.Status{Code: codes.Ok},
	}
}

func TestProcessAttributeTestMetadata(t *testing.T) {
	var snapshot SpanSnapshot
	snapshot.ProcessAttribute(string(semconv.TestCaseNameKey), "case-a")
	snapshot.ProcessAttribute(string(semconv.TestSuiteNameKey), "suite-a")
	snapshot.ProcessAttribute(string(semconv.TestSuiteRunStatusKey), semconv.TestSuiteRunStatusSkipped.Value.AsString())
	if snapshot.TestCaseName != "case-a" {
		t.Fatalf("expected test case name, got %q", snapshot.TestCaseName)
	}
	if snapshot.TestSuiteName != "suite-a" {
		t.Fatalf("expected test suite name, got %q", snapshot.TestSuiteName)
	}
	if snapshot.TestStatus != TestStatusSkipped {
		t.Fatalf("expected skipped status, got %q", snapshot.TestStatus)
	}
}

func TestProcessAttributeTestStatusNormalizationAndPrecedence(t *testing.T) {
	var pass SpanSnapshot
	pass.ProcessAttribute(string(semconv.TestCaseResultStatusKey), semconv.TestCaseResultStatusPass.Value.AsString())
	if pass.TestStatus != TestStatusSuccess {
		t.Fatalf("expected pass to normalize to success, got %q", pass.TestStatus)
	}

	var fail SpanSnapshot
	fail.ProcessAttribute(string(semconv.TestCaseResultStatusKey), semconv.TestCaseResultStatusFail.Value.AsString())
	if fail.TestStatus != TestStatusFailure {
		t.Fatalf("expected fail to normalize to failure, got %q", fail.TestStatus)
	}

	for _, unknown := range []string{"passed", "successful", "ok", "failed", "error", "skip", "abort", "timeout", "timed-out", "timedout", "running"} {
		if got := normalizeTestStatus(unknown); got != TestStatusUnset {
			t.Fatalf("expected %q to be ignored, got %q", unknown, got)
		}
	}

	for _, strong := range []string{"failure", "timed_out", "aborted", "skipped"} {
		var snapshot SpanSnapshot
		snapshot.ProcessAttribute(string(semconv.TestSuiteRunStatusKey), strong)
		snapshot.ProcessAttribute(string(semconv.TestCaseResultStatusKey), "pass")
		if snapshot.TestStatus == TestStatusSuccess {
			t.Fatalf("expected %q not to be overwritten by pass", strong)
		}
	}
}

func TestTestClassification(t *testing.T) {
	db := NewDB()
	db.ImportSnapshots([]SpanSnapshot{
		{
			ID:           testID(1),
			TraceID:      TraceID{TraceID: trace.TraceID{1}},
			Name:         "explicit failure",
			StartTime:    time.Unix(1, 0),
			EndTime:      time.Unix(2, 0),
			TestCaseName: "explicit failure",
			TestStatus:   TestStatusFailure,
			Status:       sdktrace.Status{Code: codes.Ok},
		},
		{
			ID:           testID(2),
			TraceID:      TraceID{TraceID: trace.TraceID{1}},
			Name:         "explicit skipped",
			StartTime:    time.Unix(2, 0),
			EndTime:      time.Unix(3, 0),
			TestCaseName: "explicit skipped",
			TestStatus:   TestStatusSkipped,
			Status:       sdktrace.Status{Code: codes.Ok},
		},
		{
			ID:           testID(3),
			TraceID:      TraceID{TraceID: trace.TraceID{1}},
			Name:         "span failure",
			StartTime:    time.Unix(3, 0),
			EndTime:      time.Unix(4, 0),
			TestCaseName: "span failure",
			Status:       sdktrace.Status{Code: codes.Error},
		},
		{
			ID:           testID(4),
			TraceID:      TraceID{TraceID: trace.TraceID{1}},
			Name:         "running",
			StartTime:    time.Unix(4, 0),
			EndTime:      time.Unix(3, 0),
			TestCaseName: "running",
		},
		{
			ID:           testID(5),
			TraceID:      TraceID{TraceID: trace.TraceID{1}},
			Name:         "explicit success",
			StartTime:    time.Unix(5, 0),
			EndTime:      time.Unix(6, 0),
			TestCaseName: "explicit success",
			TestStatus:   TestStatusSuccess,
			Status:       sdktrace.Status{Code: codes.Error},
		},
	})

	view := db.TestView()
	assertCategory := func(name string, want TestCategory) {
		t.Helper()
		node := view.FindCaseByName(name)
		if node == nil {
			t.Fatalf("missing test node %q", name)
		}
		if node.Category != want {
			t.Fatalf("%s: expected %s, got %s", name, want, node.Category)
		}
	}
	assertCategory("explicit failure", TestCategoryFailing)
	assertCategory("explicit skipped", TestCategorySkipped)
	assertCategory("span failure", TestCategoryFailing)
	assertCategory("running", TestCategoryRunning)
	assertCategory("explicit success", TestCategoryPassing)
}

func TestTestNodeNames(t *testing.T) {
	db := NewDB()
	snapshot := testSnapshot(1, "baz", SpanID{}, TestStatusSuccess)
	snapshot.TestCaseName = "TestFoo/TestBar/baz"
	db.ImportSnapshots([]SpanSnapshot{snapshot})

	view := db.TestView()
	node := view.FindCaseByName("TestFoo/TestBar/baz")
	if node == nil {
		t.Fatal("expected lookup by fully-qualified test name")
	}
	if node.Name != "baz" {
		t.Fatalf("expected local test name from span name, got %q", node.Name)
	}
	if node.FullName != "TestFoo/TestBar/baz" {
		t.Fatalf("expected fully-qualified test name, got %q", node.FullName)
	}
	if view.FindCaseByName("baz") != node {
		t.Fatal("expected lookup by local name alias to find the same node")
	}
}

func TestTestHierarchyCountsAndSuites(t *testing.T) {
	db := NewDB()
	parent := testSnapshot(1, "parent", SpanID{}, TestStatusSuccess)
	childA := testSnapshot(2, "child-a", parent.ID, TestStatusSuccess)
	childB := testSnapshot(3, "child-b", parent.ID, TestStatusSuccess)
	db.ImportSnapshots([]SpanSnapshot{parent, childA, childB})

	view := db.TestView()
	parentNode := view.FindCaseByName("parent")
	if parentNode == nil {
		t.Fatal("missing parent test node")
	}
	if got := parentNode.Counts.Total(); got != 2 {
		t.Fatalf("expected only the two leaf subtests to count, got %d", got)
	}
	if got := parentNode.Counts.Passing; got != 2 {
		t.Fatalf("expected two passing leaves, got %d", got)
	}

	db = NewDB()
	failedParent := testSnapshot(1, "parent", SpanID{}, TestStatusFailure)
	passingChild := testSnapshot(2, "child", failedParent.ID, TestStatusSuccess)
	db.ImportSnapshots([]SpanSnapshot{failedParent, passingChild})
	parentNode = db.TestView().FindCaseByName("parent")
	if parentNode.Counts.Failing != 1 || parentNode.Counts.Passing != 1 || parentNode.Category != TestCategoryFailing {
		t.Fatalf("expected failing parent + passing child counts/category, got counts=%+v category=%s", parentNode.Counts, parentNode.Category)
	}

	db = NewDB()
	passingParent := testSnapshot(1, "parent", SpanID{}, TestStatusSuccess)
	failingChild := testSnapshot(2, "child", passingParent.ID, TestStatusFailure)
	db.ImportSnapshots([]SpanSnapshot{passingParent, failingChild})
	parentNode = db.TestView().FindCaseByName("parent")
	if parentNode.Counts.Failing != 1 || parentNode.Counts.Passing != 0 || parentNode.Category != TestCategoryFailing {
		t.Fatalf("expected only the failing child to count, got counts=%+v category=%s", parentNode.Counts, parentNode.Category)
	}

	db = NewDB()
	failedParent = testSnapshot(1, "parent", SpanID{}, TestStatusFailure)
	failingChild = testSnapshot(2, "child", failedParent.ID, TestStatusFailure)
	db.ImportSnapshots([]SpanSnapshot{failedParent, failingChild})
	parentNode = db.TestView().FindCaseByName("parent")
	if parentNode.Counts.Failing != 1 || parentNode.Counts.Total() != 1 {
		t.Fatalf("expected a failing parent not to double-count its failing child, got counts=%+v", parentNode.Counts)
	}

	db = NewDB()
	suite := SpanSnapshot{
		ID:            testID(1),
		TraceID:       TraceID{TraceID: trace.TraceID{1}},
		Name:          "suite",
		StartTime:     time.Unix(1, 0),
		EndTime:       time.Unix(2, 0),
		TestSuiteName: "suite",
		Status:        sdktrace.Status{Code: codes.Ok},
	}
	caseInSuite := testSnapshot(2, "case", suite.ID, TestStatusSuccess)
	db.ImportSnapshots([]SpanSnapshot{suite, caseInSuite})
	suiteNode := db.TestView().FindSuiteByName("suite")
	if suiteNode == nil || suiteNode.Kind != TestNodeSuite {
		t.Fatalf("expected real suite node, got %#v", suiteNode)
	}
	if got := suiteNode.Counts.Total(); got != 1 {
		t.Fatalf("expected suite-only node not to count as a test, got %d", got)
	}

	db = NewDB()
	orphanA := testSnapshot(1, "case-a", SpanID{}, TestStatusSuccess)
	orphanA.TestSuiteName = "virtual-suite"
	orphanB := testSnapshot(2, "case-b", SpanID{}, TestStatusSuccess)
	orphanB.TestSuiteName = "virtual-suite"
	db.ImportSnapshots([]SpanSnapshot{orphanA, orphanB})
	virtualSuite := db.TestView().FindSuiteByName("virtual-suite")
	if virtualSuite == nil || virtualSuite.Kind != TestNodeVirtualSuite || virtualSuite.Span != nil {
		t.Fatalf("expected virtual suite node, got %#v", virtualSuite)
	}
	if got := virtualSuite.Counts.Total(); got != 2 {
		t.Fatalf("expected virtual suite not to count itself, got %d", got)
	}

	db = NewDB()
	realSuite := SpanSnapshot{
		ID:            testID(1),
		TraceID:       TraceID{TraceID: trace.TraceID{1}},
		Name:          "real-suite",
		StartTime:     time.Unix(1, 0),
		EndTime:       time.Unix(2, 0),
		TestSuiteName: "real-suite",
		Status:        sdktrace.Status{Code: codes.Ok},
	}
	orphanCaseA := testSnapshot(2, "case-a", SpanID{}, TestStatusSuccess)
	orphanCaseA.TestSuiteName = "real-suite"
	orphanCaseB := testSnapshot(3, "case-b", SpanID{}, TestStatusSuccess)
	orphanCaseB.TestSuiteName = "real-suite"
	db.ImportSnapshots([]SpanSnapshot{realSuite, orphanCaseA, orphanCaseB})
	view = db.TestView()
	realSuiteNode := view.FindSuiteByName("real-suite")
	if realSuiteNode == nil || realSuiteNode.Kind != TestNodeSuite {
		t.Fatalf("expected real suite node, got %#v", realSuiteNode)
	}
	if got := realSuiteNode.Counts.Total(); got != 2 {
		t.Fatalf("expected real suite to adopt orphan cases, got %d", got)
	}
	if caseNode := view.FindCaseByName("case-a"); caseNode == nil || caseNode.Parent != realSuiteNode {
		t.Fatalf("expected orphan case to be parented by real suite, got %#v", caseNode)
	}

	initialRebuilds := db.testIndex.structuralRebuildCount
	orphanCaseA.TestStatus = TestStatusFailure
	db.ImportSnapshots([]SpanSnapshot{orphanCaseA})
	if db.TestView() != view {
		t.Fatal("expected orphan case status update to reuse grouped view")
	}
	if db.testIndex.structuralRebuildCount != initialRebuilds {
		t.Fatalf("expected no structural rebuild for orphan case status update, got %d -> %d", initialRebuilds, db.testIndex.structuralRebuildCount)
	}
	if realSuiteNode.Counts.Failing != 1 || realSuiteNode.Category != TestCategoryFailing {
		t.Fatalf("expected real suite aggregate to update, got counts=%+v category=%s", realSuiteNode.Counts, realSuiteNode.Category)
	}
}

func TestTestViewForSpanScopesVirtualSuites(t *testing.T) {
	db := NewDB()
	checkA := SpanSnapshot{
		ID:        testID(1),
		TraceID:   TraceID{TraceID: trace.TraceID{1}},
		Name:      "check-a",
		StartTime: time.Unix(1, 0),
		EndTime:   time.Unix(2, 0),
		CheckName: "check-a",
	}
	checkB := SpanSnapshot{
		ID:        testID(2),
		TraceID:   TraceID{TraceID: trace.TraceID{1}},
		Name:      "check-b",
		StartTime: time.Unix(2, 0),
		EndTime:   time.Unix(3, 0),
		CheckName: "check-b",
	}
	caseA := testSnapshot(3, "case-a", checkA.ID, TestStatusSuccess)
	caseA.TestSuiteName = "shared-suite"
	caseB := testSnapshot(4, "case-b", checkB.ID, TestStatusFailure)
	caseB.TestSuiteName = "shared-suite"
	db.ImportSnapshots([]SpanSnapshot{checkA, checkB, caseA, caseB})

	globalSuite := db.TestView().FindSuiteByName("shared-suite")
	if globalSuite == nil || globalSuite.Counts.Total() != 2 {
		t.Fatalf("expected global view to contain both cases, got %#v", globalSuite)
	}

	viewA := db.TestViewForSpan(db.Spans.Map[checkA.ID])
	if got := viewA.Counts.Total(); got != 1 {
		t.Fatalf("expected check-a scoped view to contain one case, got %d", got)
	}
	if viewA.FindCaseByName("case-a") == nil || viewA.FindCaseByName("case-b") != nil {
		t.Fatalf("expected check-a scoped cases only, got case-a=%#v case-b=%#v", viewA.FindCaseByName("case-a"), viewA.FindCaseByName("case-b"))
	}
	suiteA := viewA.FindSuiteByName("shared-suite")
	if suiteA == nil || suiteA.Counts.Total() != 1 || suiteA.Counts.Passing != 1 {
		t.Fatalf("expected check-a scoped suite to contain one passing case, got %#v", suiteA)
	}

	viewB := db.TestViewForSpan(db.Spans.Map[checkB.ID])
	if got := viewB.Counts.Total(); got != 1 {
		t.Fatalf("expected check-b scoped view to contain one case, got %d", got)
	}
	if viewB.FindCaseByName("case-b") == nil || viewB.FindCaseByName("case-a") != nil {
		t.Fatalf("expected check-b scoped cases only, got case-a=%#v case-b=%#v", viewB.FindCaseByName("case-a"), viewB.FindCaseByName("case-b"))
	}
	suiteB := viewB.FindSuiteByName("shared-suite")
	if suiteB == nil || suiteB.Counts.Total() != 1 || suiteB.Counts.Failing != 1 {
		t.Fatalf("expected check-b scoped suite to contain one failing case, got %#v", suiteB)
	}
}

func TestTestViewsRespectRootRelativeContainment(t *testing.T) {
	const missingParentID byte = 99

	root := testSnapshot(1, "root metadata ignored", SpanID{}, TestStatusSuccess)
	root.TestCaseName = ""
	visible := testSnapshot(2, "visible", root.ID, TestStatusSuccess)
	boundary := boundarySnapshot(3, 1)
	direct := testSnapshot(4, "direct boundary test", boundary.ID, TestStatusFailure)
	nestedBarrier := SpanSnapshot{
		ID:          testID(5),
		TraceID:     TraceID{TraceID: trace.TraceID{1}},
		Name:        "nested encapsulation",
		ParentID:    boundary.ID,
		Encapsulate: true,
	}
	nested := testSnapshot(6, "nested contained test", nestedBarrier.ID, TestStatusFailure)
	severed := testSnapshot(7, "severed orphan", testID(missingParentID), TestStatusSkipped)
	importedRoot := SpanSnapshot{ID: testID(8), TraceID: TraceID{TraceID: trace.TraceID{2}}, Name: "imported root"}
	imported := testSnapshot(9, "imported test", importedRoot.ID, TestStatusSuccess)
	imported.TraceID = importedRoot.TraceID

	db := NewDB()
	db.ImportSnapshots([]SpanSnapshot{root, visible, boundary, direct, nestedBarrier, nested, severed, importedRoot, imported})

	global := db.TestView()
	for _, name := range []string{"visible", "severed orphan", "imported test"} {
		if global.FindCaseByName(name) == nil {
			t.Errorf("global all-traces view lost %q", name)
		}
	}
	for _, name := range []string{"direct boundary test", "nested contained test"} {
		if global.FindCaseByName(name) != nil {
			t.Errorf("global all-traces view let boundary-owned %q escape", name)
		}
	}

	boundarySpan := db.Spans.Map[boundary.ID]
	scoped := db.TestViewForSpan(boundarySpan)
	if scoped.FindCaseByName("direct boundary test") == nil {
		t.Fatal("a root's own Boundary must not hide its direct test")
	}
	for _, name := range []string{"nested contained test", "visible", "severed orphan", "imported test"} {
		if scoped.FindCaseByName(name) != nil {
			t.Errorf("boundary-scoped view unexpectedly included %q", name)
		}
	}
	if again := db.TestViewForSpan(boundarySpan); again != scoped {
		t.Fatal("repeated scoped reads must keep using the per-root memo")
	}
}

// Test producers mark every test as a boundary to contain its implementation
// work. Those boundaries must not hide the subtests that make up the test report.
func TestTestViewsRollUpThroughTestBoundaries(t *testing.T) {
	for _, toolOwned := range []bool{false, true} {
		for _, incremental := range []bool{false, true} {
			t.Run(fmt.Sprintf("tool=%t/incremental=%t", toolOwned, incremental), func(t *testing.T) {
				root := checkSnapshot(1, "root", SpanID{}, "")
				if toolOwned {
					root = toolCallSnapshot(1, 0, "test")
				}
				suite := testSnapshot(2, "suite", root.ID, TestStatusFailure)
				suite.TestCaseName = ""
				suite.TestSuiteName = "suite"
				suite.Boundary = true
				parent := testSnapshot(3, "parent", suite.ID, TestStatusFailure)
				parent.Boundary = true
				nested := testSnapshot(4, "nested", parent.ID, TestStatusFailure)
				nested.Boundary = true
				failed := testSnapshot(5, "failed", nested.ID, TestStatusFailure)
				failed.Boundary = true
				passed := testSnapshot(6, "passed", nested.ID, TestStatusSuccess)
				skipped := testSnapshot(7, "skipped", nested.ID, TestStatusSkipped)
				snapshots := []SpanSnapshot{root, suite, parent, nested, failed, passed, skipped}
				db := NewDB()
				if incremental {
					db.TestView()
					for _, snapshot := range snapshots {
						db.ImportSnapshots([]SpanSnapshot{snapshot})
						db.TestView()
					}
				} else {
					db.ImportSnapshots(snapshots)
				}

				want := TestCounts{Failing: 1, Passing: 1, Skipped: 1}
				assertView := func(view *TestView) {
					t.Helper()
					if view.Counts != want {
						t.Fatalf("expected leaf counts %+v, got %+v", want, view.Counts)
					}
					for _, snapshot := range []SpanSnapshot{parent, nested, failed, passed, skipped} {
						if view.BySpan[snapshot.ID] == nil {
							t.Fatalf("lost test %q", snapshot.Name)
						}
					}
					if view.BySpan[failed.ID].Parent != view.BySpan[nested.ID] || view.BySpan[nested.ID].Parent != view.BySpan[parent.ID] {
						t.Fatal("lost subtest hierarchy")
					}
				}
				if toolOwned {
					if db.HasTests() {
						t.Fatal("tool-owned tests escaped into the global report")
					}
				} else {
					assertView(db.TestView())
				}
				assertView(db.TestViewForSpan(db.Spans.Map[root.ID]))
				assertView(db.TestViewForSpan(db.Spans.Map[parent.ID]))
				if spanMayRollUp(db.Spans.Map[failed.ID], db.Spans.Map[root.ID], nil) {
					t.Fatal("test boundaries must still contain ordinary work roll-ups")
				}
			})
		}
	}
}

func TestTestBoundaryMetadataUpdates(t *testing.T) {
	db := NewDB()
	boundary := boundarySnapshot(1, 0)
	child := testSnapshot(2, "child", boundary.ID, TestStatusFailure)
	db.ImportSnapshots([]SpanSnapshot{boundary, child})
	if db.HasTests() {
		t.Fatal("ordinary boundary must contain its tests")
	}

	for _, suite := range []bool{false, true} {
		if suite {
			boundary.TestSuiteName = "suite"
		} else {
			boundary.TestCaseName = "parent"
		}
		db.ImportSnapshots([]SpanSnapshot{boundary})
		view := db.TestView()
		if view.BySpan[child.ID] == nil || view.BySpan[child.ID].Parent != view.BySpan[boundary.ID] {
			t.Fatal("adding test metadata must reveal and adopt the subtest")
		}
		if view.Counts != (TestCounts{Failing: 1}) {
			t.Fatalf("expected one failed leaf, got %+v", view.Counts)
		}
		boundary.TestCaseName = ""
		boundary.TestSuiteName = ""
		db.ImportSnapshots([]SpanSnapshot{boundary})
		if db.HasTests() {
			t.Fatal("removing test metadata must restore boundary containment")
		}
		if db.TestViewForSpan(db.Spans.Map[boundary.ID]).BySpan[child.ID] == nil {
			t.Fatal("contained test must remain visible in its owning scope")
		}
	}
}

func TestTestViewRebuildsWhenAncestorBecomesBoundary(t *testing.T) {
	db := NewDB()
	root := SpanSnapshot{ID: testID(1), TraceID: TraceID{TraceID: trace.TraceID{1}}, Name: "root"}
	orphan := testSnapshot(2, "temporarily orphaned", testID(3), TestStatusSuccess)
	db.ImportSnapshots([]SpanSnapshot{root, orphan})

	before := db.TestView()
	if before.FindCaseByName("temporarily orphaned") == nil {
		t.Fatal("nil-root view must preserve a test whose loaded chain has no boundary")
	}

	boundary := boundarySnapshot(3, 1)
	db.ImportSnapshots([]SpanSnapshot{boundary})
	after := db.TestView()
	if after == before {
		t.Fatal("loading a containing boundary must invalidate the global test view")
	}
	if after.FindCaseByName("temporarily orphaned") != nil {
		t.Fatal("test escaped after its previously missing ancestor became a boundary")
	}
	if scoped := db.TestViewForSpan(db.Spans.Map[boundary.ID]); scoped.FindCaseByName("temporarily orphaned") == nil {
		t.Fatal("the same test must remain visible relative to its owning boundary")
	}
}

func TestContainedTestDiscoveryKeepsGlobalViewIncremental(t *testing.T) {
	db := NewDB()
	root := SpanSnapshot{ID: testID(1), TraceID: TraceID{TraceID: trace.TraceID{1}}, Name: "root"}
	boundary := boundarySnapshot(2, 1)
	db.ImportSnapshots([]SpanSnapshot{root, boundary})

	global := db.TestView()
	rebuilds := db.testIndex.structuralRebuildCount
	contained := testSnapshot(3, "tool-owned", boundary.ID, TestStatusSuccess)
	db.ImportSnapshots([]SpanSnapshot{contained})

	if after := db.TestView(); after != global {
		t.Fatal("discovering a contained test must preserve the unchanged global view")
	}
	if db.testIndex.structuralRebuildCount != rebuilds {
		t.Fatalf("contained test triggered a global rebuild: %d -> %d", rebuilds, db.testIndex.structuralRebuildCount)
	}
	if scoped := db.TestViewForSpan(db.Spans.Map[boundary.ID]); scoped.FindCaseByName("tool-owned") == nil {
		t.Fatal("contained test was not retained for its boundary-scoped view")
	}
}

func TestPartitionTests(t *testing.T) {
	db := NewDB()
	failing := testSnapshot(1, "failing", SpanID{}, TestStatusFailure)
	running := testSnapshot(2, "running", SpanID{}, TestStatusInProgress)
	passing := testSnapshot(3, "passing", SpanID{}, TestStatusSuccess)
	skipped := testSnapshot(4, "skipped", SpanID{}, TestStatusSkipped)
	mixedParent := testSnapshot(5, "mixed", SpanID{}, TestStatusSuccess)
	mixedChild := testSnapshot(6, "mixed child", mixedParent.ID, TestStatusSkipped)
	suite := SpanSnapshot{
		ID:            testID(7),
		TraceID:       TraceID{TraceID: trace.TraceID{1}},
		Name:          "suite",
		StartTime:     time.Unix(7, 0),
		EndTime:       time.Unix(8, 0),
		TestSuiteName: "suite",
	}
	db.ImportSnapshots([]SpanSnapshot{failing, running, passing, skipped, mixedParent, mixedChild, suite})

	partition := PartitionTests(db.TestView().Roots)
	if len(partition.Failing) != 1 || partition.Failing[0].Name != "failing" {
		t.Fatalf("expected failing partition to contain failing node, got %#v", partition.Failing)
	}
	if len(partition.Running) != 1 || partition.Running[0].Name != "running" {
		t.Fatalf("expected running partition to contain running node, got %#v", partition.Running)
	}
	if len(partition.Passing) != 1 || partition.Passing[0].Name != "passing" {
		t.Fatalf("expected passing partition to contain passing node, got %#v", partition.Passing)
	}
	if len(partition.Skipped) != 1 || partition.Skipped[0].Name != "skipped" {
		t.Fatalf("expected skipped partition to contain skipped node, got %#v", partition.Skipped)
	}
	if len(partition.Mixed) != 1 || partition.Mixed[0].Name != "mixed" {
		t.Fatalf("expected mixed partition to contain mixed node, got %#v", partition.Mixed)
	}
	if len(partition.Suites) != 1 || partition.Suites[0].Name != "suite" {
		t.Fatalf("expected suites partition to contain suite node, got %#v", partition.Suites)
	}
}

func TestTestIndexIncrementalBehavior(t *testing.T) {
	db := NewDB()
	first := testSnapshot(1, "first", SpanID{}, TestStatusSuccess)
	db.ImportSnapshots([]SpanSnapshot{first})

	view := db.TestView()
	idx := db.testIndex
	if idx.initialScanCount != 1 {
		t.Fatalf("expected one initial scan, got %d", idx.initialScanCount)
	}
	initialRebuilds := idx.structuralRebuildCount
	if db.TestView() != view {
		t.Fatal("expected cached test view to be reused")
	}
	if idx.initialScanCount != 1 {
		t.Fatalf("expected cached view not to rescan spans, got %d scans", idx.initialScanCount)
	}

	nonTest := SpanSnapshot{
		ID:        testID(9),
		TraceID:   TraceID{TraceID: trace.TraceID{1}},
		Name:      "non-test",
		StartTime: time.Unix(9, 0),
		EndTime:   time.Unix(10, 0),
	}
	db.ImportSnapshots([]SpanSnapshot{nonTest})
	if db.TestView() != view {
		t.Fatal("expected non-test update not to rebuild test view")
	}
	if idx.structuralRebuildCount != initialRebuilds {
		t.Fatalf("expected no structural rebuild for non-test update, got %d -> %d", initialRebuilds, idx.structuralRebuildCount)
	}

	updatedFirst := testSnapshot(1, "first", SpanID{}, TestStatusFailure)
	db.ImportSnapshots([]SpanSnapshot{updatedFirst})
	if db.TestView() != view {
		t.Fatal("expected aggregate-only update to reuse test view pointer")
	}
	if idx.structuralRebuildCount != initialRebuilds {
		t.Fatalf("expected no structural rebuild for status update, got %d -> %d", initialRebuilds, idx.structuralRebuildCount)
	}
	if node := view.FindCaseByName("first"); node == nil || node.Counts.Failing != 1 || node.Category != TestCategoryFailing {
		t.Fatalf("expected status update to update counts/category, got %#v", node)
	}

	second := testSnapshot(2, "second", SpanID{}, TestStatusSuccess)
	db.ImportSnapshots([]SpanSnapshot{second})
	newView := db.TestView()
	if newView == view {
		t.Fatal("expected structural update to rebuild test view")
	}
	if idx.initialScanCount != 1 {
		t.Fatalf("expected structural rebuild not to rescan all spans, got %d scans", idx.initialScanCount)
	}
	if idx.structuralRebuildCount != initialRebuilds+1 {
		t.Fatalf("expected one structural rebuild for added test, got %d -> %d", initialRebuilds, idx.structuralRebuildCount)
	}
	if got := newView.Counts.Total(); got != 2 {
		t.Fatalf("expected two tests after adding second test, got %d", got)
	}
}

func TestFilterCasesKeepsCaselessFailingSuite(t *testing.T) {
	db := NewDB()
	start := time.Unix(100, 0)
	suite := func(id byte, name string, status TestStatus, code codes.Code) SpanSnapshot {
		return SpanSnapshot{
			ID:            testID(id),
			TraceID:       TraceID{TraceID: trace.TraceID{1}},
			Name:          name,
			StartTime:     start,
			EndTime:       start.Add(time.Second),
			TestSuiteName: name,
			TestStatus:    status,
			Status:        sdktrace.Status{Code: code},
			Final:         true,
		}
	}
	db.ImportSnapshots([]SpanSnapshot{
		// A test package that failed with no cases, e.g. a compile failure.
		suite(1, "broken/pkg", TestStatusFailure, codes.Error),
		// A package with no test files: case-less but only skipped.
		suite(2, "empty/pkg", TestStatusSkipped, codes.Ok),
	})
	view := db.TestView()

	filtered := view.FilterCases(func(*TestNode) bool { return true })
	node := filtered.FindSuiteByName("broken/pkg")
	if node == nil {
		t.Fatal("case-less failing suite must survive FilterCases")
	}
	if node.Span == nil {
		t.Fatal("case-less failing suite must keep its span (summaries render from it)")
	}
	if node.Category != TestCategoryFailing {
		t.Fatalf("case-less failing suite must stay failing, got %v", node.Category)
	}
	if filtered.FindSuiteByName("empty/pkg") != nil {
		t.Fatal("case-less skipped suite is noise and must stay pruned")
	}

	// A claimed (keep=false) case-less failing suite is dropped, so a check's
	// own test report doesn't repeat into the global section.
	claimed := view.FilterCases(func(*TestNode) bool { return false })
	if claimed.FindSuiteByName("broken/pkg") != nil {
		t.Fatal("claimed case-less suite must be dropped")
	}
}

func TestViewForSpanMemoizedPerFrame(t *testing.T) {
	db := NewDB()
	db.ImportSnapshots([]SpanSnapshot{
		{
			ID:        testID(1),
			TraceID:   TraceID{TraceID: trace.TraceID{1}},
			Name:      "check root",
			StartTime: time.Unix(1, 0),
			EndTime:   time.Unix(5, 0),
			Status:    sdktrace.Status{Code: codes.Ok},
		},
		testSnapshot(2, "case-a", testID(1), TestStatusSuccess),
	})
	root := db.Spans.Map[testID(1)]

	first := db.TestViewForSpan(root)
	if first == nil || !first.HasTests() {
		t.Fatal("expected a test view for the root")
	}
	if again := db.TestViewForSpan(root); again != first {
		t.Fatal("repeated same-frame reads must hit the memo")
	}

	// New span data must invalidate the memo -- even data arriving through a
	// plain DB mutation rather than a test-index change.
	db.ImportSnapshots([]SpanSnapshot{
		testSnapshot(3, "case-b", testID(1), TestStatusFailure),
	})
	fresh := db.TestViewForSpan(root)
	if fresh == first {
		t.Fatal("memo must be invalidated by new span data")
	}
	if fresh.Counts.Failing != 1 {
		t.Fatalf("fresh view must include the new failing case, got %+v", fresh.Counts)
	}

	// Spans unrelated to any test -- most of a live agent session -- cannot
	// change a scoped view, so they must not rebuild it.
	other := SpanSnapshot{
		ID:        testID(9),
		TraceID:   TraceID{TraceID: trace.TraceID{1}},
		Name:      "unrelated",
		StartTime: time.Unix(9, 0),
	}
	db.ImportSnapshots([]SpanSnapshot{other})
	other.EndTime = time.Unix(10, 0)
	db.ImportSnapshots([]SpanSnapshot{other})
	if again := db.TestViewForSpan(root); again != fresh {
		t.Fatal("unrelated span updates must not invalidate scoped views")
	}

	// A status-only update to a contained test changes the view's aggregates,
	// in place.
	db.ImportSnapshots([]SpanSnapshot{
		testSnapshot(3, "case-b", testID(1), TestStatusSuccess),
	})
	if updated := db.TestViewForSpan(root); updated.Counts.Failing != 0 || updated.Counts.Passing != 2 {
		t.Fatalf("status update must refresh the scoped view, got %+v", updated.Counts)
	}
}

// bruteForceTestViewForSpan is the reference ViewForSpan: every test span in
// the DB that rolls up to root, without the reverse index or the memo.
func bruteForceTestViewForSpan(db *DB, root *Span) *TestView {
	nodes := make(map[SpanID]*TestNode)
	for id, span := range db.Spans.Map {
		if !testSpanHasNode(span) || !testMayRollUp(span, root, nil) {
			continue
		}
		nodes[id] = newTestNode(span)
	}
	return buildScopedTestView(nodes)
}

func renderTestViewForComparison(view *TestView) string {
	var out strings.Builder
	fmt.Fprintf(&out, "counts %+v\n", view.Counts)
	var walk func([]*TestNode, int)
	walk = func(nodes []*TestNode, depth int) {
		for _, node := range nodes {
			var rep SpanID
			if node.RepresentativeSpan != nil {
				rep = node.RepresentativeSpan.ID
			}
			fmt.Fprintf(&out, "%s%s kind=%d name=%q full=%q self=%s category=%s counts=%+v rep=%s\n",
				strings.Repeat("  ", depth), node.ID, node.Kind, node.Name, node.FullName,
				node.SelfCategory, node.Category, node.Counts, rep)
			walk(node.Children, depth+1)
		}
	}
	walk(view.Roots, 0)
	return out.String()
}

// TestViewForSpanMatchesFullScan drives random structural, metadata and status
// updates -- including late parents (placeholders), reparenting and
// containment flags -- and checks every span's memoized, reverse-indexed
// scoped view against a full scan and a fresh build after each one. The
// status mode settles a random structure first, then mostly changes statuses,
// so memoized views go through long runs of in-place refreshes.
func TestViewForSpanMatchesFullScan(t *testing.T) {
	for _, mode := range []string{"mixed", "status"} {
		t.Run(mode, func(t *testing.T) {
			testViewForSpanMatchesFullScan(t, mode == "status")
		})
	}
}

func testViewForSpanMatchesFullScan(t *testing.T, statusHeavy bool) {
	const spans = 24
	for seed := range int64(50) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			db := NewDB()
			snapshots := make([]SpanSnapshot, spans+1)
			for i := 1; i <= spans; i++ {
				snapshots[i] = testSnapshot(byte(i), fmt.Sprintf("span-%d", i), SpanID{}, TestStatusUnset)
				snapshots[i].TestCaseName = ""
				if i > 1 {
					// Parents always have lower IDs, so reparenting can't cycle.
					snapshots[i].ParentID = testID(byte(1 + rng.Intn(i-1)))
				}
			}
			for step := range 300 {
				i := 1 + rng.Intn(spans)
				snap := &snapshots[i]
				op := rng.Intn(10)
				if statusHeavy && step >= 50 && rng.Intn(10) != 0 {
					op = 5 + rng.Intn(3)
				}
				switch op {
				case 0:
					if snap.TestCaseName == "" {
						snap.TestCaseName = fmt.Sprintf("case-%d", i)
					} else {
						snap.TestCaseName = ""
					}
				case 1:
					if snap.TestSuiteName == "" {
						snap.TestSuiteName = fmt.Sprintf("suite-%d", rng.Intn(3))
					} else {
						snap.TestSuiteName = ""
					}
				case 2:
					snap.Boundary = !snap.Boundary
				case 3:
					snap.Encapsulate = !snap.Encapsulate
				case 4:
					if i > 1 {
						snap.ParentID = testID(byte(1 + rng.Intn(i-1)))
					}
				case 5:
					snap.TestStatus = []TestStatus{
						TestStatusUnset, TestStatusSuccess, TestStatusFailure,
						TestStatusSkipped, TestStatusInProgress,
					}[rng.Intn(5)]
				case 6:
					if snap.Status.Code == codes.Error {
						snap.Status.Code = codes.Ok
					} else {
						snap.Status.Code = codes.Error
					}
				case 7:
					if snap.EndTime.After(snap.StartTime) {
						snap.EndTime = snap.StartTime.Add(-time.Second)
					} else {
						snap.EndTime = snap.StartTime.Add(time.Second)
					}
				case 8:
					// Shared names leave start times to decide the order.
					snap.Name = fmt.Sprintf("name-%d", rng.Intn(3))
				case 9:
					// Sorting reads start times; keep the span's running state.
					shift := time.Duration(rng.Intn(5)-2) * time.Second
					snap.StartTime = snap.StartTime.Add(shift)
					snap.EndTime = snap.EndTime.Add(shift)
				}
				db.ImportSnapshots([]SpanSnapshot{*snap})
				if got, want := renderTestViewForComparison(db.TestView()), renderTestViewForComparison(bruteForceTestViewForSpan(db, nil)); got != want {
					t.Fatalf("step %d: global view diverged from full scan\ngot:\n%s\nwant:\n%s", step, got, want)
				}
				for id, span := range db.Spans.Map {
					got := renderTestViewForComparison(db.TestViewForSpan(span))
					want := renderTestViewForComparison(bruteForceTestViewForSpan(db, span))
					if got != want {
						t.Fatalf("step %d: scoped view for %s diverged from full scan\ngot:\n%s\nwant:\n%s", step, id, got, want)
					}
					if fresh := renderTestViewForComparison(db.testIndex.buildViewForSpan(span)); got != fresh {
						t.Fatalf("step %d: scoped view for %s diverged from a fresh build\ngot:\n%s\nwant:\n%s", step, id, got, fresh)
					}
				}
			}
			if statusHeavy && db.testIndex.scopedRefreshCount == 0 {
				t.Fatal("status updates never took the in-place path")
			}
		})
	}
}

// The suite and ordinary ancestor both receive propagated status updates. The
// number of sibling tests must not affect the index work of those notifications.
func sharedAncestorTests(count int) (*DB, SpanSnapshot) {
	db := NewDB()
	suite := testSnapshot(1, "suite", SpanID{}, TestStatusUnset)
	suite.TestCaseName = ""
	suite.TestSuiteName = "suite"
	ancestor := testSnapshot(2, "shared ancestor", suite.ID, TestStatusUnset)
	ancestor.TestCaseName = ""
	snapshots := []SpanSnapshot{suite, ancestor}
	for i := range count {
		test := testSnapshot(3, fmt.Sprintf("case-%06d", i), ancestor.ID, TestStatusUnset)
		binary.BigEndian.PutUint64(test.ID.SpanID[:], uint64(i+100))
		snapshots = append(snapshots, test)
	}
	work := testSnapshot(4, "work", snapshots[2].ID, TestStatusUnset)
	work.TestCaseName = ""
	snapshots = append(snapshots, work)
	db.ImportSnapshots(snapshots)
	// The work is also a causal continuation of the case, so its activity and
	// failures affect the case's aggregate rather than only RunningSpans.
	addToSpanSet(&db.Spans.Map[work.ID].causesViaLinks, db.Spans.Map[work.ParentID])
	db.TestView()
	return db, work
}

func TestTestIndexStatusUpdatesSkipStructuralWork(t *testing.T) {
	for _, count := range []int{1, 128, 2048} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			db, work := sharedAncestorTests(count)
			view := db.TestView()
			idx := db.testIndex
			checks, reindexes, rebuilds := idx.structureCheckCount, idx.ancestorReindexCount, idx.structuralRebuildCount
			for i := range 10 {
				running := i%2 == 0
				if running {
					work.EndTime = work.StartTime.Add(-time.Second)
					// A running snapshot replaces only an end the DB assumed.
					db.Spans.Map[work.ID].LeftRunning = true
				} else {
					work.EndTime = work.StartTime.Add(time.Second)
				}
				db.ImportSnapshots([]SpanSnapshot{work})
				if db.TestView() != view {
					t.Fatal("aggregate update replaced the global view")
				}
				want := TestCounts{Passing: count}
				category := TestCategoryPassing
				if running {
					want = TestCounts{Passing: count - 1, Running: 1}
					category = TestCategoryRunning
				}
				if view.Counts != want || view.FindSuiteByName("suite").Category != category {
					t.Fatalf("stale aggregates: counts=%+v suite=%s, want %+v/%s", view.Counts, view.FindSuiteByName("suite").Category, want, category)
				}
			}
			// Causal failures also arrive via db.update rather than a test's own
			// metadata. They must still dirty the test's aggregate.
			work.Status.Code = codes.Error
			db.ImportSnapshots([]SpanSnapshot{work})
			if db.TestView().Counts != (TestCounts{Passing: count - 1, Failing: 1}) {
				t.Fatalf("causal failure was lost: %+v", view.Counts)
			}
			if idx.structureCheckCount != checks || idx.ancestorReindexCount != reindexes || idx.structuralRebuildCount != rebuilds {
				t.Fatalf("status updates did structural work: checks %d -> %d, reindexes %d -> %d, rebuilds %d -> %d", checks, idx.structureCheckCount, reindexes, idx.ancestorReindexCount, rebuilds, idx.structuralRebuildCount)
			}
		})
	}
}

func BenchmarkTestIndexDescendantStatusUpdates(b *testing.B) {
	for _, count := range []int{1, 128, 2048} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			db, work := sharedAncestorTests(count)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if i%2 == 0 {
					work.EndTime = work.StartTime.Add(-time.Second)
				} else {
					work.EndTime = work.StartTime.Add(time.Second)
				}
				// Measure ingestion, not rendering or aggregate tree traversal.
				db.ImportSnapshots([]SpanSnapshot{work})
			}
		})
	}
}

func spanIDFor(n uint64) SpanID {
	var id SpanID
	binary.BigEndian.PutUint64(id.SpanID[:], n)
	return id
}

// collectionCheckTests is a live collection check, as Cloud renders it: a
// host check with one child check per item, each running its own tests.
func collectionCheckTests(items, tests int) (*DB, *Span, []*Span, [][]SpanSnapshot) {
	db := NewDB()
	host := checkSnapshot(1, "host", SpanID{}, "host")
	snapshots := []SpanSnapshot{host}
	cases := make([][]SpanSnapshot, items)
	for i := range items {
		item := checkSnapshot(2, fmt.Sprintf("item-%03d", i), host.ID, fmt.Sprintf("host/item-%03d", i))
		item.ID = spanIDFor(uint64(100 + i))
		snapshots = append(snapshots, item)
		for j := range tests {
			test := testSnapshot(3, fmt.Sprintf("Test%03d", j), item.ID, TestStatusSuccess)
			test.ID = spanIDFor(uint64(1_000_000 + i*tests + j))
			test.TestSuiteName = "pkg"
			cases[i] = append(cases[i], test)
		}
		snapshots = append(snapshots, cases[i]...)
	}
	db.ImportSnapshots(snapshots)
	itemSpans := make([]*Span, items)
	for i := range items {
		itemSpans[i] = db.Spans.Map[spanIDFor(uint64(100+i))]
	}
	return db, db.Spans.Map[host.ID], itemSpans, cases
}

func TestViewForSpanInvalidatesOnlyAffectedRoots(t *testing.T) {
	db, host, items, cases := collectionCheckTests(3, 2)
	itemA, itemB := items[0], items[1]
	hostView := db.TestViewForSpan(host)
	viewA := db.TestViewForSpan(itemA)
	viewB := db.TestViewForSpan(itemB)
	if hostView.Counts != (TestCounts{Passing: 6}) || viewA.Counts != (TestCounts{Passing: 2}) {
		t.Fatalf("unexpected initial counts: host=%+v a=%+v", hostView.Counts, viewA.Counts)
	}

	running := cases[0][1]
	running.TestStatus = TestStatusInProgress
	running.EndTime = time.Time{}
	db.ImportSnapshots([]SpanSnapshot{running})

	if again := db.TestViewForSpan(itemB); again != viewB {
		t.Fatal("a test status update rebuilt an unrelated sibling item's view")
	}
	newA := db.TestViewForSpan(itemA)
	if newA.Counts != (TestCounts{Passing: 1, Running: 1}) || newA.FindSuiteByName("pkg").Category != TestCategoryRunning {
		t.Fatalf("stale item aggregates: %+v", newA.Counts)
	}
	newHost := db.TestViewForSpan(host)
	if newHost.Counts != (TestCounts{Passing: 5, Running: 1}) {
		t.Fatalf("stale host aggregates: %+v", newHost.Counts)
	}
	if testView := db.TestViewForSpan(db.Spans.Map[running.ID]); testView.Counts != (TestCounts{Running: 1}) {
		t.Fatalf("stale view rooted at the test itself: %+v", testView.Counts)
	}
	// A status-only update is refreshed in place rather than rebuilt: the
	// host's view spans every test.
	if newA != viewA || newHost != hostView {
		t.Fatal("a status-only update rebuilt its ancestors' views")
	}
	assertScopedViewsFresh(t, db)
}

// assertScopedViewsFresh checks every span's memoized scoped view against one
// built from scratch.
func assertScopedViewsFresh(t *testing.T, db *DB) {
	t.Helper()
	for id, span := range db.Spans.Map {
		got := renderTestViewForComparison(db.TestViewForSpan(span))
		want := renderTestViewForComparison(db.testIndex.buildViewForSpan(span))
		if got != want {
			t.Fatalf("scoped view for %s diverged from a fresh build\ngot:\n%s\nwant:\n%s", id, got, want)
		}
	}
}

func TestViewForSpanRefreshesStatusInPlace(t *testing.T) {
	// Tool-owned tests never reach the global view, whose own structural
	// rebuilds would otherwise clear the memo before the scoped checks run.
	for _, toolOwned := range []bool{false, true} {
		t.Run(fmt.Sprintf("tool=%t", toolOwned), func(t *testing.T) {
			testViewForSpanRefreshesStatusInPlace(t, toolOwned)
		})
	}
}

func testViewForSpanRefreshesStatusInPlace(t *testing.T, toolOwned bool) {
	db := NewDB()
	host := checkSnapshot(1, "host", SpanID{}, "host")
	if toolOwned {
		host = toolCallSnapshot(1, 0, "test")
	}
	item := checkSnapshot(2, "item", host.ID, "host/item")
	parent := testSnapshot(3, "TestParent", item.ID, TestStatusSuccess)
	parent.TestSuiteName = "pkg"
	childA := testSnapshot(4, "TestParent/a", parent.ID, TestStatusSuccess)
	childA.TestSuiteName = "pkg"
	childB := testSnapshot(5, "TestParent/b", parent.ID, TestStatusSuccess)
	childB.TestSuiteName = "pkg"
	orphan := testSnapshot(6, "TestOrphan", item.ID, TestStatusSuccess)
	orphan.TestSuiteName = "pkg"
	db.ImportSnapshots([]SpanSnapshot{host, item, parent, childA, childB, orphan})
	hostSpan := db.Spans.Map[host.ID]
	hostView := db.TestViewForSpan(hostSpan)
	assertScopedViewsFresh(t, db)
	refreshes := db.testIndex.scopedRefreshCount

	steps := []func(){
		// A failed parent counts only while no subtest accounts for the
		// failure (SelfCounts), so these change its counts through its
		// children as well as its own status.
		func() { parent.TestStatus = TestStatusFailure },
		func() { childA.TestStatus = TestStatusFailure },
		func() { childA.TestStatus = TestStatusSuccess },
		func() { childB.TestStatus = TestStatusSkipped },
		func() { parent.TestStatus = TestStatusSuccess },
		func() { orphan.TestStatus = TestStatusInProgress; orphan.EndTime = time.Time{} },
		func() { orphan.Status.Code = codes.Error; orphan.TestStatus = TestStatusUnset },
		func() { orphan.EndTime = orphan.StartTime.Add(time.Second) },
	}
	for i, step := range steps {
		step()
		db.ImportSnapshots([]SpanSnapshot{parent, childA, childB, orphan})
		if db.TestViewForSpan(hostSpan) != hostView {
			t.Fatalf("step %d: a status-only update rebuilt the host's view", i)
		}
		assertScopedViewsFresh(t, db)
	}
	if db.testIndex.scopedRefreshCount == refreshes {
		t.Fatal("status updates never took the in-place path")
	}

	// Anything sorting or grouping reads still rebuilds.
	for i, step := range []func(){
		func() { childA.Name = "TestParent/z" },
		func() { childB.StartTime = time.Unix(0, 0) },
		func() { orphan.TestSuiteName = "other" },
		func() { orphan.TestCaseName = "TestRenamed" },
		func() { orphan.TestCaseName, orphan.TestSuiteName = "", "orphan-suite" },
	} {
		step()
		db.ImportSnapshots([]SpanSnapshot{childA, childB, orphan})
		if db.TestViewForSpan(hostSpan) == hostView {
			t.Fatalf("rebuild step %d: a metadata or ordering change kept the host's view", i)
		}
		hostView = db.TestViewForSpan(hostSpan)
		assertScopedViewsFresh(t, db)
	}
}

func TestViewForSpanInvalidatesOldAndNewAncestorsOnReparent(t *testing.T) {
	db, host, items, cases := collectionCheckTests(3, 2)
	itemA, itemB, itemC := items[0], items[1], items[2]
	bridge := checkSnapshot(4, "bridge", itemA.ID, "")
	moved := cases[0][1]
	moved.ParentID = bridge.ID
	db.ImportSnapshots([]SpanSnapshot{bridge, moved})
	global := db.TestView()
	hostView := db.TestViewForSpan(host)
	viewC := db.TestViewForSpan(itemC)
	if db.TestViewForSpan(itemA).Counts.Total() != 2 || db.TestViewForSpan(itemB).Counts.Total() != 2 {
		t.Fatal("unexpected initial scope")
	}

	// Move the bridge (an ordinary ancestor of the test) to another item. The
	// test's global containment and nearest test parent are unchanged, so the
	// index does not rebuild: only the ancestry-targeted invalidation keeps
	// both items' views current.
	bridge.ParentID = itemB.ID
	db.ImportSnapshots([]SpanSnapshot{bridge})
	if db.TestView() != global {
		t.Fatal("reparenting an ordinary ancestor rebuilt the global view")
	}
	if got := db.TestViewForSpan(itemA).Counts.Total(); got != 1 {
		t.Fatalf("old ancestor kept the moved test: %d tests", got)
	}
	if got := db.TestViewForSpan(itemB).Counts.Total(); got != 3 {
		t.Fatalf("new ancestor missed the moved test: %d tests", got)
	}
	if db.TestViewForSpan(itemC) != viewC {
		t.Fatal("reparenting rebuilt an unrelated item's view")
	}
	if got := db.TestViewForSpan(host).Counts.Total(); got != hostView.Counts.Total() {
		t.Fatalf("the common ancestor's view changed size: %d -> %d", hostView.Counts.Total(), got)
	}

	// Move the test itself back under the first item directly.
	moved.ParentID = itemA.ID
	db.ImportSnapshots([]SpanSnapshot{moved})
	if a, b := db.TestViewForSpan(itemA).Counts.Total(), db.TestViewForSpan(itemB).Counts.Total(); a != 2 || b != 2 {
		t.Fatalf("test reparent was not reflected: a=%d b=%d", a, b)
	}
	if db.TestViewForSpan(db.Spans.Map[bridge.ID]).HasTests() {
		t.Fatal("the test's old parent kept it")
	}
}

func TestViewForSpanInvalidatesOnContainmentChanges(t *testing.T) {
	// Tool-owned tests never reach the global view, so containment changes
	// beneath the tool call never rebuild the index: the memo must notice
	// them by ancestry alone.
	db := NewDB()
	tool := toolCallSnapshot(1, 0, "test")
	item := checkSnapshot(2, "item", tool.ID, "item")
	other := checkSnapshot(3, "other", tool.ID, "other")
	wrapper := checkSnapshot(4, "wrapper", item.ID, "")
	test := testSnapshot(5, "test", wrapper.ID, TestStatusSuccess)
	otherTest := testSnapshot(6, "other test", other.ID, TestStatusSuccess)
	db.ImportSnapshots([]SpanSnapshot{tool, item, other, wrapper, test, otherTest})
	if db.HasTests() {
		t.Fatal("tool-owned tests escaped into the global view")
	}
	toolSpan, itemSpan := db.Spans.Map[tool.ID], db.Spans.Map[item.ID]
	wrapperSpan, otherSpan := db.Spans.Map[wrapper.ID], db.Spans.Map[other.ID]
	otherView := db.TestViewForSpan(otherSpan)
	if db.TestViewForSpan(toolSpan).Counts.Total() != 2 || !db.TestViewForSpan(itemSpan).HasTests() {
		t.Fatal("unexpected initial scope")
	}
	rebuilds := db.testIndex.structuralRebuildCount

	for _, encapsulate := range []bool{false, true} {
		if encapsulate {
			wrapper.Encapsulate = true
		} else {
			wrapper.Boundary = true
		}
		db.ImportSnapshots([]SpanSnapshot{wrapper})
		if db.TestViewForSpan(itemSpan).HasTests() || db.TestViewForSpan(toolSpan).Counts.Total() != 1 {
			t.Fatalf("encapsulate=%t: a new barrier did not contain the test above it", encapsulate)
		}
		if !db.TestViewForSpan(wrapperSpan).HasTests() {
			t.Fatalf("encapsulate=%t: a root's own barrier must not hide its test", encapsulate)
		}
		wrapper.Boundary, wrapper.Encapsulate = false, false
		db.ImportSnapshots([]SpanSnapshot{wrapper})
		if !db.TestViewForSpan(itemSpan).HasTests() || db.TestViewForSpan(toolSpan).Counts.Total() != 2 {
			t.Fatalf("encapsulate=%t: removing the barrier did not reveal the test", encapsulate)
		}
	}

	// A test discovered beneath an already-memoized root must reach it.
	emptyView := db.TestViewForSpan(wrapperSpan)
	late := testSnapshot(7, "late", wrapper.ID, TestStatusFailure)
	db.ImportSnapshots([]SpanSnapshot{late})
	if v := db.TestViewForSpan(wrapperSpan); v == emptyView || v.FindCaseByName("late") == nil {
		t.Fatal("a new test was missing from its memoized parent's view")
	}
	if db.TestViewForSpan(toolSpan).Counts != (TestCounts{Passing: 2, Failing: 1}) {
		t.Fatalf("a new test was missing from its memoized ancestor's view: %+v", db.TestViewForSpan(toolSpan).Counts)
	}

	if db.TestViewForSpan(otherSpan) != otherView {
		t.Fatal("changes under one item rebuilt an unrelated item's view")
	}
	if db.testIndex.structuralRebuildCount != rebuilds {
		t.Fatal("expected contained changes to avoid structural rebuilds")
	}
}

// A span that loses its last test stops receiving index updates, so a flag
// change it makes meanwhile must not be measured, once a test is beneath it
// again, against the signature recorded before.
func TestViewForSpanTracksAncestorFlagsAcrossUntracking(t *testing.T) {
	db := NewDB()
	tool := toolCallSnapshot(1, 0, "test")
	item := checkSnapshot(2, "item", tool.ID, "item")
	wrapper := checkSnapshot(3, "wrapper", item.ID, "")
	other := checkSnapshot(4, "other", item.ID, "")
	test := testSnapshot(5, "test", wrapper.ID, TestStatusSuccess)
	db.ImportSnapshots([]SpanSnapshot{tool, item, wrapper, other, test})
	itemSpan := db.Spans.Map[item.ID]
	steps := []func() SpanSnapshot{
		func() SpanSnapshot { test.ParentID = other.ID; return test },
		func() SpanSnapshot { wrapper.Boundary = true; return wrapper },
		func() SpanSnapshot { test.ParentID = wrapper.ID; return test },
		func() SpanSnapshot { wrapper.Boundary = false; return wrapper },
	}
	for i, step := range steps {
		assertScopedViewsFresh(t, db)
		db.ImportSnapshots([]SpanSnapshot{step()})
		assertScopedViewsFresh(t, db)
		if i == len(steps)-1 && db.TestViewForSpan(itemSpan).Counts.Total() != 1 {
			t.Fatal("the test was lost from its item after its wrapper's barrier was removed")
		}
	}
}

// BenchmarkTestViewForSpanLiveCollection is a Cloud render frame during a
// live collection check: one test's status changes, then the page asks for
// the scoped view of every item and (as Cloud does) of the host. The items
// case isolates the per-item views from the host's, which spans every test.
func BenchmarkTestViewForSpanLiveCollection(b *testing.B) {
	const items, tests = 50, 100
	for _, withHost := range []bool{false, true} {
		name := "items"
		if withHost {
			name = "items+host"
		}
		b.Run(name, func(b *testing.B) {
			db, host, itemSpans, cases := collectionCheckTests(items, tests)
			render := func() {
				for _, item := range itemSpans {
					db.TestViewForSpan(item)
				}
				if withHost {
					db.TestViewForSpan(host)
				}
			}
			render()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				// A running test is a running span too: its activity reaches
				// the item and host, which see updates of their own.
				snap := &cases[i%items][(i/items)%tests]
				if snap.TestStatus == TestStatusInProgress {
					snap.TestStatus = TestStatusSuccess
					snap.EndTime = snap.StartTime.Add(time.Second)
				} else {
					snap.TestStatus = TestStatusInProgress
					snap.EndTime = time.Time{}
				}
				db.ImportSnapshots([]SpanSnapshot{*snap})
				render()
			}
		})
	}
}

func TestTestIndexReparentingWithoutGlobalRebuild(t *testing.T) {
	db := NewDB()
	left := testSnapshot(1, "left", SpanID{}, TestStatusUnset)
	left.TestCaseName = ""
	right := testSnapshot(2, "right", SpanID{}, TestStatusUnset)
	right.TestCaseName = ""
	bridge := testSnapshot(3, "bridge", left.ID, TestStatusUnset)
	bridge.TestCaseName = ""
	test := testSnapshot(4, "test", bridge.ID, TestStatusSuccess)
	db.ImportSnapshots([]SpanSnapshot{left, right, bridge, test})
	global := db.TestView()
	leftSpan, rightSpan := db.Spans.Map[left.ID], db.Spans.Map[right.ID]
	if !db.TestViewForSpan(leftSpan).HasTests() || db.TestViewForSpan(rightSpan).HasTests() {
		t.Fatal("incorrect initial scope")
	}
	bridge.ParentID = right.ID
	db.ImportSnapshots([]SpanSnapshot{bridge})
	if db.TestView() != global {
		t.Fatal("reparenting between ordinary ancestors need not rebuild the global view")
	}
	if db.TestViewForSpan(leftSpan).HasTests() || !db.TestViewForSpan(rightSpan).HasTests() {
		t.Fatal("scoped views did not follow reparenting")
	}
	if got := db.testIndex.ancestorIDsByTest[test.ID]; !slices.Equal(got, []SpanID{bridge.ID, right.ID}) {
		t.Fatalf("ancestry index did not follow reparenting: %v", got)
	}
	if _, stale := db.testIndex.testsByAncestor[left.ID][test.ID]; stale {
		t.Fatal("old reverse ancestry entry survived reparenting")
	}
	// The new ancestor must now be able to hide the test, even though the
	// preceding reparent did not change its global containment signature.
	right.Boundary = true
	db.ImportSnapshots([]SpanSnapshot{right})
	if db.TestView().HasTests() || !db.TestViewForSpan(rightSpan).HasTests() {
		t.Fatal("new ancestor's boundary did not contain the reparented test")
	}
}

func TestTestIndexLateAncestorAndMetadataChanges(t *testing.T) {
	db := NewDB()
	test := testSnapshot(3, "test", testID(2), TestStatusSuccess)
	db.ImportSnapshots([]SpanSnapshot{test})
	global := db.TestView()
	// Fill the placeholder with an ordinary span pointing to another missing
	// ancestor. No global structure changes, but the ancestry index must grow.
	bridge := testSnapshot(2, "bridge", testID(1), TestStatusUnset)
	bridge.TestCaseName = ""
	db.ImportSnapshots([]SpanSnapshot{bridge})
	if db.TestView() != global {
		t.Fatal("extending an ordinary ancestor chain rebuilt the global view")
	}
	if got := db.testIndex.ancestorIDsByTest[test.ID]; !slices.Equal(got, []SpanID{bridge.ID, testID(1)}) {
		t.Fatalf("missing extended ancestry: %v", got)
	}
	ancestor := testSnapshot(1, "late suite", SpanID{}, TestStatusSuccess)
	ancestor.TestCaseName = ""
	ancestor.TestSuiteName = "late suite"
	db.ImportSnapshots([]SpanSnapshot{ancestor})
	view := db.TestView()
	if node := view.BySpan[test.ID]; node == nil || node.Parent != view.BySpan[ancestor.ID] {
		t.Fatal("late suite did not adopt its descendant")
	}
	ancestor.TestSuiteName = ""
	db.ImportSnapshots([]SpanSnapshot{ancestor})
	view = db.TestView()
	if view.BySpan[ancestor.ID] != nil || view.BySpan[test.ID].Parent != nil {
		t.Fatal("removed suite metadata left stale parentage")
	}
	bridge.TestCaseName = "new parent case"
	db.ImportSnapshots([]SpanSnapshot{bridge})
	view = db.TestView()
	if view.BySpan[test.ID].Parent != view.BySpan[bridge.ID] {
		t.Fatal("new case metadata did not reparent its descendant")
	}
	bridge.TestCaseName = "renamed case"
	bridge.Name = "renamed"
	db.ImportSnapshots([]SpanSnapshot{bridge})
	view = db.TestView()
	if view.FindCaseByName("new parent case") != nil || view.FindCaseByName("renamed case") == nil {
		t.Fatal("metadata rename did not update name indexes")
	}
}

func TestTestIndexContainedChangesKeepAncestry(t *testing.T) {
	for _, flag := range []string{"Boundary", "Encapsulate"} {
		t.Run(flag, func(t *testing.T) {
			db := NewDB()
			outer := boundarySnapshot(1, 0)
			inner := testSnapshot(2, "inner", outer.ID, TestStatusSuccess)
			test := testSnapshot(3, "test", inner.ID, TestStatusSuccess)
			db.ImportSnapshots([]SpanSnapshot{outer, inner, test})
			global := db.TestView()
			idx := db.testIndex
			reindexes := idx.ancestorReindexCount
			if flag == "Boundary" {
				inner.Boundary = true
			} else {
				inner.Encapsulate = true
			}
			db.ImportSnapshots([]SpanSnapshot{inner})
			if db.TestView() != global || idx.ancestorReindexCount != reindexes {
				t.Fatal("unchanged containment/ancestry caused rebuilding or reindexing")
			}
			contained := db.TestViewForSpan(db.Spans.Map[outer.ID]).BySpan[test.ID] == nil
			if contained != (flag == "Encapsulate") {
				t.Fatal("test boundaries must admit subtests; encapsulation must still contain them")
			}
			// Simultaneous metadata and flag removal must still process descendants.
			inner.TestCaseName = ""
			inner.Boundary = false
			inner.Encapsulate = false
			db.ImportSnapshots([]SpanSnapshot{inner})
			if db.TestView() != global || db.TestViewForSpan(db.Spans.Map[outer.ID]).BySpan[test.ID] == nil {
				t.Fatal("contained metadata/flag removal was not reflected in scoped view")
			}
			// Re-add metadata under the boundary without rebuilding globally, then
			// remove the boundary. The test must have been reindexed on re-add.
			inner.TestCaseName = "inner"
			db.ImportSnapshots([]SpanSnapshot{inner})
			if db.TestView() != global {
				t.Fatal("contained metadata addition rebuilt global view")
			}
			// Also remove/re-add a leaf, which has no affected descendants to
			// refresh its local signature on removal.
			test.TestCaseName = ""
			db.ImportSnapshots([]SpanSnapshot{test})
			if db.TestViewForSpan(db.Spans.Map[outer.ID]).BySpan[test.ID] != nil {
				t.Fatal("removed contained leaf remained in scoped view")
			}
			test.TestCaseName = "test"
			db.ImportSnapshots([]SpanSnapshot{test})
			if _, indexed := idx.testsByAncestor[outer.ID][test.ID]; !indexed {
				t.Fatal("re-added contained leaf was not reindexed")
			}
			outer.Boundary = false
			db.ImportSnapshots([]SpanSnapshot{outer})
			view := db.TestView()
			if view.BySpan[inner.ID] == nil || view.BySpan[test.ID].Parent != view.BySpan[inner.ID] {
				t.Fatal("boundary removal lost the re-added test parent")
			}
		})
	}
}
