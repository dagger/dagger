package dagql

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/wcprof"
)

// Wall-clock profiling (wcprof) hooks for the dagql cache. These are no-ops
// unless profiling is enabled; call sites gate on wcprof.Enabled(ctx) before
// computing class strings so the disabled path stays an atomic load.

// profCallClass derives the operation class for a call frame, e.g.
// "Container.withExec" or "myModule:Foo.bar" for module-provided fields.
func profCallClass(frame *ResultCall) string {
	if frame == nil {
		return "?"
	}
	field := frame.Field
	if field == "" {
		field = frame.SyntheticOp
	}
	if field == "" {
		field = "?"
	}
	recv := "Query"
	if frame.Receiver != nil {
		recv = ""
		if frame.Receiver.Call != nil {
			recv = profNamedType(frame.Receiver.Call.Type)
		}
		if recv == "" && frame.Receiver.shared != nil {
			if rc := frame.Receiver.shared.loadResultCall(); rc != nil {
				recv = profNamedType(rc.Type)
			}
		}
		if recv == "" {
			recv = "?"
		}
	}
	if frame.Module != nil && frame.Module.Name != "" {
		return frame.Module.Name + ":" + recv + "." + field
	}
	return recv + "." + field
}

func profNamedType(typ *ResultCallType) string {
	for typ != nil {
		if typ.NamedType != "" {
			return typ.NamedType
		}
		typ = typ.Elem
	}
	return ""
}

func profClientID(ctx context.Context) string {
	if md, err := engine.ClientMetadataFromContext(ctx); err == nil {
		return md.ClientID
	}
	return ""
}

func profResultID(res AnyResult) uint64 {
	if res == nil {
		return 0
	}
	shared := res.cacheSharedResult()
	if shared == nil {
		return 0
	}
	return uint64(shared.id)
}

func profErrOutcome(err error) wcprof.Outcome {
	switch {
	case err == nil:
		return wcprof.OutcomeOK
	case errors.Is(err, context.Canceled):
		return wcprof.OutcomeCanceled
	default:
		return wcprof.OutcomeError
	}
}

// Remote-cache hooks. They read the measurement points the remote cache's log
// lines and span attributes already keep, and record them as intervals.

// partInstalledOutcome is the install outcome for a part that installed; the
// others are partInstallFailure's.
const partInstalledOutcome = "installed"

// profBeginInstall starts the profile op of one attempt to install an offered
// part on receiver, from start, where the install's line times it from: the
// part's key, and a part link with its size, the whole chain's, which is what
// a pull of it costs a cache that has none of it.
func profBeginInstall(ctx context.Context, receiver AnyResult, target PersistedPartAddress, layers []snapshots.ExportLayer, start time.Time) (context.Context, *wcprof.Op) {
	if !wcprof.Enabled(ctx) {
		return ctx, nil
	}
	key, _ := partAddressKey(target)
	ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindRemoteCache, "remotecache.install", wcprof.OpOpts{
		Ident:    key,
		ClientID: profClientID(ctx),
		WorkType: wcprof.WorkTypeExternal,
		Start:    start,
	})
	var size int64
	for _, layer := range layers {
		size += layer.Descriptor.Size
	}
	wcprof.Part(ctx, op.ID(), key, profResultID(receiver), size)
	return ctx, op
}

// profEndInstall ends an install's profile op at now, where the install's
// line times it to, with its outcome (one of partInstallFailure's, or
// partInstalledOutcome) and the bytes it downloaded, after recording its
// commit, commitOp, when it got that far (profBeginInstallCommit). ctx is the
// install op's.
func profEndInstall(ctx context.Context, op, commitOp *wcprof.Op, receiver AnyResult, outcome string, downloaded int64, now time.Time) {
	if op == nil {
		return
	}
	result := wcprof.OutcomeError
	switch outcome {
	case partInstalledOutcome:
		result = wcprof.OutcomeOK
	case "canceled":
		result = wcprof.OutcomeCanceled
	case "refused":
		result = wcprof.OutcomeRefused
	case "superseded":
		result = wcprof.OutcomeSuperseded
	case "content":
		wcprof.Fact(ctx, op.ID(), "install.content", 0)
	}
	commitOp.EndAt(result, 0, now)
	op.SetBytes(downloaded)
	op.EndAt(result, profResultID(receiver), now)
}

// profBeginInstallCommit starts the profile op of an install's commit, from
// committing, under the install's op in ctx: the steps and lock waits of the
// commit nest under it (profInstallStep). profEndInstall ends it.
func profBeginInstallCommit(ctx context.Context, committing time.Time) (context.Context, *wcprof.Op) {
	return wcprof.BeginOp(ctx, wcprof.OpKindRemoteCache, "remotecache.install.commit", wcprof.OpOpts{Start: committing})
}

// profInstallStep starts one step of an install's commit as an internal
// profile op, remotecache.install.<step>, under the op in ctx, and returns
// the function that ends it.
func profInstallStep(ctx context.Context, step string) (context.Context, func(error)) {
	ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindInternal, "remotecache.install."+step, wcprof.OpOpts{})
	return ctx, op.EndErr
}

// profDemandStep starts one step of a part demand's pass as an internal
// profile op, part.demand.<step>, under the acquire task's op in ctx, and
// returns the function that ends it.
func profDemandStep(ctx context.Context, step string) (context.Context, func(error)) {
	ctx, op := wcprof.BeginOp(ctx, wcprof.OpKindInternal, "part.demand."+step, wcprof.OpOpts{})
	return ctx, op.EndErr
}

// profRenewal records a renewal of a part's content addresses, from start to
// end: a round trip to the service, or a wait on another source's.
func profRenewal(ctx context.Context, blob digest.Digest, start, end time.Time, err error) {
	if !wcprof.Enabled(ctx) {
		return
	}
	wcprof.RecordOpAt(ctx, wcprof.OpKindRemoteCache, "remotecache.renew", wcprof.OpOpts{
		Ident:    blob.String(),
		WorkType: wcprof.WorkTypeExternal,
	}, start, end, profErrOutcome(err))
}

// profCopy records a capture's copy of its closure's records, from start to
// end.
func profCopy(ctx context.Context, start, end time.Time, err error) {
	wcprof.RecordOpAt(ctx, wcprof.OpKindRemoteCache, "remotecache.export.copy", wcprof.OpOpts{}, start, end, profErrOutcome(err))
}

// profBeginChain starts the profile op of one exported part's chain: the
// builds of the layers it is the first in its export to have, which diff the
// layers that have no blob yet.
func profBeginChain(ctx context.Context, address PersistedPartAddress) (context.Context, *wcprof.Op) {
	if !wcprof.Enabled(ctx) {
		return ctx, nil
	}
	key, _ := partAddressKey(address)
	return wcprof.BeginOp(ctx, wcprof.OpKindRemoteCache, "remotecache.export.chain", wcprof.OpOpts{Ident: key})
}

// profEndChain ends a chain's op with the result it is a part of and the
// bytes of the blobs it computed: 0 when every layer's blob already existed.
func profEndChain(op *wcprof.Op, blobBytes int64, resultID uint64, err error) {
	if op == nil {
		return
	}
	op.SetBytes(blobBytes)
	op.EndWithResult(profErrOutcome(err), resultID)
}

// profExportedParts links each part a bundle offers to its result, with its
// size: its chain's, which is what a pull of it costs a cache that has none
// of it. sources maps the bundle's ordinals to results.
func profExportedParts(ctx context.Context, bundle ValueBundle, sources []ImportedValue) {
	if !wcprof.Enabled(ctx) {
		return
	}
	// A prefix output's part is the layers of the chain it names.
	bundle.Outputs = slices.Clone(bundle.Outputs)
	if err := protocol.ResolveChainPrefixes(&bundle); err != nil {
		return
	}
	outputs := bundle.Outputs
	results := make(map[TransferOrdinal]uint64, len(sources))
	for _, source := range sources {
		results[source.Ordinal] = source.ResultID
	}
	for _, output := range outputs {
		if output.Chain == nil {
			continue
		}
		key, err := partAddressKey(output.Address)
		if err != nil {
			continue
		}
		var size int64
		for _, layer := range output.Chain.Layers {
			size += layer.Descriptor.Size
		}
		wcprof.Part(ctx, 0, key, results[output.Ordinal], size)
	}
}

// cacheFact is a fact's name: its span attribute's, without the
// dagger.io/cache. prefix, so a profile and a trace say it the same way.
func cacheFact(attr string) string {
	return strings.TrimPrefix(attr, "dagger.io/cache.")
}

// profLookupFacts links the facts of a call's cache decision from its op, as
// its span's cache attributes say them: whether a hit was remote, why a miss
// found nothing it could use (its lost candidates, remote or not, and its new
// inputs), and whether its publication adopted a merged entry or kept its
// made value over one. A fact about a result names it.
func profLookupFacts(ctx context.Context, op *wcprof.Op, ev *CacheDecision, res AnyResult) {
	if op == nil || ev == nil {
		return
	}
	fact := func(attr string, resultID uint64) {
		wcprof.Fact(ctx, op.ID(), cacheFact(attr), resultID)
	}
	switch ev.Outcome {
	case CacheOutcomeHit:
		if ev.HitRemote {
			fact(telemetryattrs.CacheHitRemoteAttr, profResultID(res))
			wcprof.Fact(ctx, op.ID(), cacheFact(telemetryattrs.CacheHitRemoteAttr)+"."+ev.HitMergedRoute.String(), 0)
		}
	case CacheOutcomeExecuted:
		for _, f := range []struct {
			set  bool
			attr string
		}{
			{ev.MissIncompatibleCandidates, telemetryattrs.CacheMissIncompatibleCandidatesAttr},
			{ev.MissUnavailableParts, telemetryattrs.CacheMissUnavailablePartsAttr},
			{ev.MissSawExpired, telemetryattrs.CacheMissSawExpiredAttr},
			{ev.MissUnknownInputIndex >= 0, telemetryattrs.CacheMissUnknownInputAttr},
			{ev.MissProducerReleased, telemetryattrs.CacheMissProducerReleasedAttr},
			{ev.MissRequirementsGrew, telemetryattrs.CacheMissRequirementsGrewAttr},
			{ev.MissSawExpired && ev.MissExpiredRemote, telemetryattrs.CacheMissExpiredRemoteAttr},
			{ev.MissIncompatibleCandidates && ev.MissIncompatibleRemote, telemetryattrs.CacheMissIncompatibleRemoteAttr},
			{(ev.MissProducerReleased || ev.MissRequirementsGrew) && ev.HitRemote, telemetryattrs.CacheMissChosenRemoteAttr},
			{len(ev.MissFreshInputs) > 0, telemetryattrs.CacheMissFreshInputsAttr},
		} {
			if f.set {
				fact(f.attr, 0)
			}
		}
		if ev.MissRemoteLookup != "" {
			// what the miss did about asking the service for the call; the
			// service's answer is a fact of its own (RecordRemoteLookupAnswer)
			wcprof.Fact(ctx, op.ID(), cacheFact(telemetryattrs.CacheMissRemoteLookupAttr)+"."+ev.MissRemoteLookup, 0)
		}
	}
	if (ev.Outcome == CacheOutcomeExecuted || ev.Outcome == CacheOutcomeJoined) && ev.Adopted {
		fact(telemetryattrs.CacheAdoptedAttr, profResultID(res))
		if ev.AdoptedRemote {
			fact(telemetryattrs.CacheAdoptedRemoteAttr, profResultID(res))
			wcprof.Fact(ctx, op.ID(), mergedRecordFact(telemetryattrs.CacheAdoptedRemoteAttr, ev.AdoptedMergedAtUnixNano, ev.LookupAtUnixNano, ev.AdoptedMergedRoute), 0)
		}
	}
	if (ev.Outcome == CacheOutcomeExecuted || ev.Outcome == CacheOutcomeJoined) && ev.KeptOverRemote {
		fact(telemetryattrs.CacheKeptOverRemoteAttr, profResultID(res))
		wcprof.Fact(ctx, op.ID(), mergedRecordFact(telemetryattrs.CacheKeptOverRemoteAttr, ev.KeptOverRemoteMergedAtUnixNano, ev.LookupAtUnixNano, ev.KeptOverRemoteMergedRoute), 0)
	}
}

// mergedRecordFact is the fact that tells, of the Cloud merge whose record a
// call adopted or kept its value over, whether the merge committed before the
// call's lookup, and by which route: attr's fact, then merged_before_lookup or
// merged_after_lookup, or merged_unknown when either time is unknown (0), then
// the route. A record that committed before the lookup was there to be found
// and was not usable, and one that committed after was not there yet.
func mergedRecordFact(attr string, mergedAtUnixNano, lookupAtUnixNano int64, route MergeRoute) string {
	when := "merged_unknown"
	switch {
	case mergedAtUnixNano == 0 || lookupAtUnixNano == 0:
	case mergedAtUnixNano <= lookupAtUnixNano:
		when = "merged_before_lookup"
	default:
		when = "merged_after_lookup"
	}
	return cacheFact(attr) + "." + when + "." + route.String()
}

// RecordRemoteLookupAnswer records, as a fact of the call whose profile op is
// opID, what the remote cache service answered for the lookup its miss queued
// (the status it answered, or "other" for one this engine doesn't know): the
// Cloud has no record of the call (unknown), has no stored value of it
// (notStored), or sent none now and may send one as a merge later (deferred).
// It does nothing for a miss whose call isn't recorded (opID 0).
func RecordRemoteLookupAnswer(ctx context.Context, opID uint64, status string) {
	if opID == 0 {
		return
	}
	switch status {
	case "unknown", "notStored", "deferred":
	default:
		status = "other"
	}
	// the op ID in the context opts the fact into recording, as the call was
	wcprof.Fact(wcprof.ContextWithOpID(ctx, opID), opID, cacheFact(telemetryattrs.CacheMissRemoteLookupAttr)+".answer."+status, 0)
}

// attachHolder is the op and span holding a result's dependency attachment
// open: its publication's, or a merge's that replaces its value.
type attachHolder struct {
	opID uint64
	span trace.SpanContext
}

// newAttachHolder returns the holder of an attachment opened under the op
// opID and the span span, or nil when neither is recorded.
func newAttachHolder(opID uint64, span trace.Span) *attachHolder {
	var sc trace.SpanContext
	if span != nil && span.IsRecording() {
		sc = span.SpanContext()
	}
	if opID == 0 && !sc.IsValid() {
		return nil
	}
	return &attachHolder{opID: opID, span: sc}
}

// attachWait is a publication's wait for an attachment another holds open.
type attachWait struct {
	native  *wcprof.Wait
	span    trace.Span
	target  trace.SpanContext
	startNS int64
}

// beginAttachWait starts the publication's attach wait on holder, read with
// waitCh under the attachment's mutex: on the op in ctx, and as a wait link on
// span when the holder has a span to target. A merge has none, so the trace
// leaves a wait on one as the publication's own time, as before. An
// attachment that has closed since is no wait, and its holder may be gone.
func beginAttachWait(ctx context.Context, span trace.Span, waitCh <-chan struct{}, holder *attachHolder) attachWait {
	var w attachWait
	if !wcprof.Enabled(ctx) && (span == nil || !span.IsRecording()) {
		return w
	}
	select {
	case <-waitCh:
		return w
	default:
	}
	var target uint64
	if holder != nil {
		target, w.target = holder.opID, holder.span
	}
	w.native = wcprof.BeginWait(ctx, target, wcprof.WaitReasonAttach)
	if span != nil && span.IsRecording() && w.target.IsValid() {
		w.span = span
		w.startNS = time.Now().UnixNano()
	}
	return w
}

// end records the wait up to now.
func (w attachWait) end(ctx context.Context) {
	w.native.End()
	if w.span != nil {
		EmitOTelWait(trace.ContextWithSpan(ctx, w.span), w.target, wcprof.WaitReasonAttach, w.startNS, time.Now().UnixNano())
	}
}

// mergeSteps times the steps of a merge's commit under the graph lock, so
// that a recording says which step takes the time of a long hold. Its steps
// follow one another from the moment the commit took the lock: each ends where
// the next begins, and is named for the work it did. They are recorded once
// the lock is free.
type mergeSteps struct {
	last  time.Time
	steps []mergeStep
}

type mergeStep struct {
	name       string
	start, end time.Time
}

// beginMergeSteps starts timing the steps of a commit that took the graph
// lock at locked, or returns nil, which times nothing, when work under ctx
// isn't recorded: every method of a nil *mergeSteps is a nil check.
func beginMergeSteps(ctx context.Context, locked time.Time) *mergeSteps {
	if !wcprof.Enabled(ctx) {
		return nil
	}
	return &mergeSteps{last: locked}
}

// done ends the step that began where the last one ended, as name.
func (s *mergeSteps) done(name string) {
	if s == nil {
		return
	}
	now := time.Now()
	s.steps = append(s.steps, mergeStep{name: name, start: s.last, end: now})
	s.last = now
}

// record records the commit's hold of the graph lock, from locked for held,
// or to the end of its last step when that is later, as an op of ctx's whose
// ident counts its rows and the rows that install a record, and each step as
// an op under it.
func (s *mergeSteps) record(ctx context.Context, locked time.Time, held time.Duration, rows []*mergeRow, kept int) {
	if s == nil {
		return
	}
	end := locked.Add(held)
	if n := len(s.steps); n > 0 && s.steps[n-1].end.After(end) {
		end = s.steps[n-1].end
	}
	installs := 0
	for _, row := range rows {
		if row.action.installs() {
			installs++
		}
	}
	id := wcprof.RecordOpAt(ctx, wcprof.OpKindRemoteCache, "remotecache.merge.commit", wcprof.OpOpts{
		Ident: fmt.Sprintf("rows=%d installs=%d", len(rows)+kept, installs),
	}, locked, end, wcprof.OutcomeOK)
	if id == 0 {
		return
	}
	ctx = wcprof.ContextWithOpID(ctx, id)
	for _, step := range s.steps {
		wcprof.RecordOpAt(ctx, wcprof.OpKindRemoteCache, "remotecache.merge.commit."+step.name, wcprof.OpOpts{}, step.start, step.end, wcprof.OutcomeOK)
	}
}
