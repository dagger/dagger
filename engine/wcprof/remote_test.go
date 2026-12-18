package wcprof

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// An op's byte count is recorded and survives a dump.
func TestOpBytesRoundtrip(t *testing.T) {
	r := withTestRecorder(t, 0)
	ctx := context.Background()

	_, op := BeginOp(ctx, OpKindRemoteCache, "remotecache.install", OpOpts{Ident: "/rootfs", Bytes: 5})
	op.SetBytes(1234)
	op.End(OutcomeOK)
	RecordOp(ctx, OpKindIO, "snapshot.import.fetch[download]", OpOpts{Bytes: 99}, 1, 2, OutcomeOK)

	var buf bytes.Buffer
	if err := r.WriteDump(&buf, false); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(buf.Bytes(), []byte(`"b":1234`)) {
		t.Fatal(`dump has no "b" key for the op's bytes`)
	}
	header, events, err := ReadDump(&buf)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]DumpEvent{}
	for _, ev := range events {
		got[header.Strings[ev.ClassID]] = ev
	}
	if ev := got["remotecache.install"]; ev.Bytes != 1234 || ev.OpKind != "remote_cache" {
		t.Fatalf("install op: %+v", ev)
	}
	if ev := got["snapshot.import.fetch[download]"]; ev.Bytes != 99 {
		t.Fatalf("fetch op: %+v", ev)
	}
}

// RecordOpAt and RecordWaitAt place intervals stamped with time.Time on the
// recorder's clock, under the current op.
func TestRecordAtUsesRecorderClock(t *testing.T) {
	r := withTestRecorder(t, 0)
	ctx, parent := BeginOp(context.Background(), OpKindRemoteCache, "remotecache.export", OpOpts{})

	start := time.Now()
	time.Sleep(2 * time.Millisecond)
	end := time.Now()
	id := RecordOpAt(ctx, OpKindRemoteCache, "remotecache.export.walk", OpOpts{Bytes: 7, ResultID: 3}, start, end, OutcomeOK)
	if id == 0 {
		t.Fatal("RecordOpAt recorded nothing")
	}
	RecordWaitAt(ctx, "dagql.Cache.egraphMu", WaitReasonLock, start, end)
	_, stamped := BeginOp(ctx, OpKindRemoteCache, "remotecache.install", OpOpts{Start: start})
	stamped.EndAt(OutcomeOK, 9, end)
	if RecordOpAt(ctx, OpKindRemoteCache, "zero", OpOpts{}, time.Time{}, end, OutcomeOK) != 0 {
		t.Fatal("RecordOpAt with a zero start recorded an op")
	}
	parent.End(OutcomeOK)

	var op, wait, begun *Event
	for _, ev := range drainEvents(r) {
		switch {
		case ev.Type == EventTypeOp && ev.OpID == stamped.ID():
			begun = &ev
		case ev.Type == EventTypeOp && ev.OpID == id:
			op = &ev
		case ev.Type == EventTypeWait:
			wait = &ev
		}
	}
	if op == nil || wait == nil {
		t.Fatalf("missing events: op=%v wait=%v", op, wait)
	}
	wantStart := int64(start.Sub(r.epoch))
	wantEnd := int64(end.Sub(r.epoch))
	if op.StartNS != wantStart || op.EndNS != wantEnd || op.EndNS-op.StartNS < int64(2*time.Millisecond) {
		t.Fatalf("op interval [%d,%d], want [%d,%d]", op.StartNS, op.EndNS, wantStart, wantEnd)
	}
	if op.ParentID != parent.ID() || op.Bytes != 7 || op.ResultID != 3 {
		t.Fatalf("op: %+v", op)
	}
	if wait.ParentID != parent.ID() || wait.Reason != WaitReasonLock || wait.StartNS != wantStart || wait.EndNS != wantEnd {
		t.Fatalf("wait: %+v", wait)
	}
	if begun == nil || begun.StartNS != wantStart || begun.EndNS != wantEnd || begun.ResultID != 9 {
		t.Fatalf("op begun and ended at stamps: %+v, want [%d,%d]", begun, wantStart, wantEnd)
	}
	if got := r.strings.snapshot()[wait.IdentID]; got != "dagql.Cache.egraphMu" {
		t.Fatalf("wait ident %q", got)
	}
}

// Facts and parts are links from an op: a fact names something that was
// true of the op, a part a result's part and its size.
func TestFactAndPartLinks(t *testing.T) {
	r := withTestRecorder(t, 0)
	ctx, op := BeginOp(context.Background(), OpKindCall, "Container.from", OpOpts{})
	Fact(ctx, 0, "hit.remote", 12)
	Part(ctx, 0, "/rootfs:layers", 12, 4096)
	op.End(OutcomeHit)

	strs := func() []string { return r.strings.snapshot() }
	var fact, part *Event
	for _, ev := range drainEvents(r) {
		if ev.Type != EventTypeLink {
			continue
		}
		switch ev.LinkKind {
		case LinkKindFact:
			fact = &ev
		case LinkKindPart:
			part = &ev
		}
	}
	if fact == nil || fact.ParentID != op.ID() || fact.ResultID != 12 || strs()[fact.IdentID] != "hit.remote" {
		t.Fatalf("fact link: %+v", fact)
	}
	if part == nil || part.ParentID != op.ID() || part.ResultID != 12 || part.Bytes != 4096 || strs()[part.IdentID] != "/rootfs:layers" {
		t.Fatalf("part link: %+v", part)
	}
	if LinkKindFact.String() != "fact" || LinkKindPart.String() != "part" || OpKindRemoteCache.String() != "remote_cache" {
		t.Fatal("wire names")
	}
}

// With profiling off, the new entry points record nothing.
func TestRemoteHooksDisabled(t *testing.T) {
	prev := global.Load()
	global.Store(nil)
	t.Cleanup(func() { global.Store(prev) })
	ctx := context.Background()
	now := time.Now()
	if RecordOpAt(ctx, OpKindRemoteCache, "x", OpOpts{}, now, now, OutcomeOK) != 0 {
		t.Fatal("RecordOpAt recorded while disabled")
	}
	RecordWaitAt(ctx, "x", WaitReasonLock, now, now)
	Fact(ctx, 0, "x", 1)
	Part(ctx, 0, "x", 1, 1)
	var op *Op
	op.SetBytes(1)
}

// A wait that goes on as another is recorded as two: the first ends where the
// second, on another op, begins (Wait.EndAt, RecordWaitOn).
func TestWaitThatGoesOnAsAnotherWaitIsRecordedAsTwo(t *testing.T) {
	r := withTestRecorder(t, 0)
	ctx, waiter := BeginOp(context.Background(), OpKindCall, "Container.stdout", OpOpts{})
	w := BeginWait(ctx, 11, WaitReasonSingleflight)
	start := time.Now()
	split := start.Add(2 * time.Millisecond)
	end := start.Add(5 * time.Millisecond)
	w.EndAt(split)
	RecordWaitOn(ctx, 12, WaitReasonSingleflight, split, end)
	waiter.End(OutcomeOK)

	var first, second *Event
	for _, ev := range drainEvents(r) {
		if ev.Type != EventTypeWait || ev.ParentID != waiter.ID() {
			continue
		}
		switch ev.TargetID {
		case 11:
			first = &ev
		case 12:
			second = &ev
		}
	}
	if first == nil || second == nil {
		t.Fatalf("want a wait on each op, got %+v and %+v", first, second)
	}
	if first.EndNS != second.StartNS || second.EndNS <= second.StartNS || second.Reason != WaitReasonSingleflight {
		t.Fatalf("the second wait begins where the first ended: %+v, %+v", first, second)
	}
	if want := r.at(split); second.StartNS != want {
		t.Fatalf("the second wait begins at the split %d, got %d", want, second.StartNS)
	}
}

// A wait that ends before it began records nothing, and neither does one with
// no start or no duration: the caller records a wait that began inside another
// from where it began.
func TestWaitEndedBeforeItBeganRecordsNothing(t *testing.T) {
	r := withTestRecorder(t, 0)
	ctx, waiter := BeginOp(context.Background(), OpKindCall, "Container.stdout", OpOpts{})
	w := BeginWait(ctx, 11, WaitReasonSingleflight)
	now := time.Now()
	w.EndAt(now.Add(-time.Hour))
	RecordWaitOn(ctx, 12, WaitReasonSingleflight, time.Time{}, now)
	RecordWaitOn(ctx, 12, WaitReasonSingleflight, now, now)
	RecordWaitOn(ctx, 12, WaitReasonSingleflight, now, now.Add(-time.Millisecond))
	waiter.End(OutcomeOK)
	for _, ev := range drainEvents(r) {
		if ev.Type == EventTypeWait {
			t.Fatalf("no wait should be recorded, got %+v", ev)
		}
	}
}
