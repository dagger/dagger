package dagql

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
)

// checkedUsageValue models a value that other goroutines evaluate in place
// while the cache can already see it. Its checked read fails while an
// evaluation runs. Its plain read is the unguarded read of the value's fields,
// which a pass must not make while an evaluation runs.
type checkedUsageValue struct {
	Int
	// busy is set by the test before the pass starts, or by onChecked.
	busy       atomic.Bool
	plainReads atomic.Int32
	onChecked  func()
}

func (v *checkedUsageValue) CacheUsageIdentitiesChecked() ([]string, error) {
	busy := v.busy.Load()
	if v.onChecked != nil {
		v.onChecked()
	}
	if busy {
		return nil, fmt.Errorf("%w: value is being evaluated", ErrPersistStateNotReady)
	}
	return []string{"live"}, nil
}

func (v *checkedUsageValue) CacheUsageIdentities() []string {
	v.plainReads.Add(1)
	return []string{"unguarded"}
}

func (v *checkedUsageValue) CacheUsageSize(context.Context, CacheUsageSizeProvider, string) (int64, bool, error) {
	return 64, true, nil
}

func publishCheckedUsageValue(t *testing.T, c *Cache, field string, v *checkedUsageValue, recorded ...string) *sharedResult {
	t.Helper()
	frame := cacheTestIntCall(field)
	res, err := c.GetOrInitCall(t.Context(), "checked", noopTypeResolver{}, &CallRequest{ResultCall: frame}, func(context.Context) (AnyResult, error) {
		return cacheTestDetachedResult(frame, v), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	row := res.cacheSharedResult()
	if len(recorded) > 0 {
		links := make([]PersistedSnapshotRefLink, 0, len(recorded))
		for _, id := range recorded {
			links = append(links, PersistedSnapshotRefLink{RefKey: id, Role: "snapshot"})
		}
		row.storeSnapshotOwnerLinks(links)
	}
	return row
}

func sampledIdentities(t *testing.T, c *Cache, row *sharedResult) []string {
	t.Helper()
	sample, err := c.collectUsageMeasurementInputs(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := sample.close(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	input, ok := sample.inputs[row.id]
	if !ok {
		t.Fatalf("row %d was not sampled", row.id)
	}
	return slices.Clone(input.ownIdentities)
}

// While an evaluation mutates a value, the pass never makes the value's
// unguarded read. It uses the links the row last recorded, and the pass is
// not deferred because of it.
func TestCacheUsageUsesRecordedLinksForABusyValue(t *testing.T) {
	c, err := NewCache(t.Context(), "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	v := &checkedUsageValue{Int: NewInt(1)}
	v.busy.Store(true)
	row := publishCheckedUsageValue(t, c, "busy", v, "recorded")

	if got := sampledIdentities(t, c, row); !slices.Equal(got, []string{"recorded"}) {
		t.Fatalf("identities of a busy value = %v, want the recorded links", got)
	}
	if err := c.measureAllResultSizes(t.Context()); err != nil {
		t.Fatalf("a busy value deferred the usage pass: %v", err)
	}
	if reads := v.plainReads.Load(); reads != 0 {
		t.Fatalf("the pass made %d unguarded reads of a value that was being evaluated", reads)
	}
}

// A value nothing is evaluating is read through its checked read, which wins
// over its plain one.
func TestCacheUsageReadsAnIdleValueThroughItsCheckedRead(t *testing.T) {
	c, err := NewCache(t.Context(), "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	v := &checkedUsageValue{Int: NewInt(1)}
	row := publishCheckedUsageValue(t, c, "idle", v, "recorded")

	if got := sampledIdentities(t, c, row); !slices.Equal(got, []string{"live"}) {
		t.Fatalf("identities of an idle value = %v, want the value's own", got)
	}
	if reads := v.plainReads.Load(); reads != 0 {
		t.Fatalf("the pass made %d plain reads of a value with a checked read", reads)
	}
}

// An evaluation that publishes links while the pass samples its value moves
// the row's payload revision, so the next round reads the value as it is then.
func TestCacheUsageResamplesABusyValueOncePublished(t *testing.T) {
	c, err := NewCache(t.Context(), "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	v := &checkedUsageValue{Int: NewInt(1)}
	v.busy.Store(true)
	row := publishCheckedUsageValue(t, c, "published", v, "recorded")
	var reads atomic.Int32
	v.onChecked = func() {
		if reads.Add(1) == 1 {
			// The evaluation finishes and records what it made.
			v.busy.Store(false)
			row.storeSnapshotOwnerLinks([]PersistedSnapshotRefLink{{RefKey: "live", Role: "snapshot"}})
		}
	}

	if got := sampledIdentities(t, c, row); !slices.Equal(got, []string{"live"}) {
		t.Fatalf("identities after the evaluation published = %v, want the value's own", got)
	}
	if got := reads.Load(); got != 2 {
		t.Fatalf("checked reads = %d, want one per round", got)
	}
}

// A failed read of one value leaves every other row sampled as before.
func TestCacheUsageBusyValueDoesNotAffectOtherRows(t *testing.T) {
	c, err := NewCache(t.Context(), "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	busy := &checkedUsageValue{Int: NewInt(1)}
	busy.busy.Store(true)
	busyRow := publishCheckedUsageValue(t, c, "busy-one", busy, "recorded")
	idle := &checkedUsageValue{Int: NewInt(2)}
	idleRow := publishCheckedUsageValue(t, c, "idle-one", idle)

	sample, err := c.collectUsageMeasurementInputs(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := sample.close(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	if got := sample.inputs[busyRow.id].ownIdentities; !slices.Equal(got, []string{"recorded"}) {
		t.Fatalf("busy row identities = %v", got)
	}
	if got := sample.inputs[idleRow.id].ownIdentities; !slices.Equal(got, []string{"live"}) {
		t.Fatalf("idle row identities = %v", got)
	}
}
