package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/platforms"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/engine/volumecopy"
)

// RemoteCacheIntegrationConfig injects an in-process remote cache integration.
// Ordinary engines leave it nil. This is not a schema field, listener or
// service; Run owns the integration's channel consumer and transport.
type RemoteCacheIntegrationConfig struct {
	// Run is called once, after local cache initialization, under a context
	// that outlives the start of the engine's graceful stop: the stop lets the
	// exports in progress finish, then cancels it. Run must return once that
	// context is canceled, including for delivered requests' Done signals, and
	// must not hold a cache operation while waiting for future requests.
	Run func(context.Context, *RemoteCacheAdapter) error
}

var ErrRemoteCacheAdapterClosed = errors.New("remote cache adapter closed")

// remoteCacheStopReserve is the part of the graceful stop's deadline that the
// exports in progress leave to the stop's later phases: closing and
// persisting the cache, the final telemetry flushes. Those took up to about
// 30s on engines that had run a long test suite.
const remoteCacheStopReserve = 30 * time.Second

// DiscardedStateStopReserve is remoteCacheStopReserve for an engine whose
// state is discarded (state.discarded): its stop's later phases are only
// the sessions' end, the telemetry flushes and the cache volume directory,
// each under 0.5s on CI engines. The final telemetry flushes after the stop
// are each bounded by it too.
const DiscardedStateStopReserve = 10 * time.Second

var errRemoteCacheIntegrationExited = errors.New("remote cache integration exited")

// errRemoteCacheTimedOut cancels the exports in progress once the engine
// gives up its remote-cache work (remoteCacheSettleBound).
var errRemoteCacheTimedOut = errors.New("remote cache: the engine gave up its remote-cache work after its last session ended")

// RemoteCacheAdapter forwards control calls to its cache and renewal calls to
// the one bridge attached for it, never to a later attachment.
type RemoteCacheAdapter struct {
	cache   *dagql.Cache
	bridge  *dagql.RemoteCacheBridge
	stopped atomic.Bool
	// closedBy is the first cause close was called with, set before stopped.
	closedBy atomic.Pointer[error]
	cancel   context.CancelCauseFunc
	// runDone is owned by the server and closes when Run returns.
	runDone  chan struct{}
	stopOnce sync.Once
	stopErr  error
	// exportsCut is set by Stop when its drain cut exports off at the
	// drain's deadline.
	exportsCut bool
	// mergeValues is the cache's MergeServiceValues. A test replaces it to
	// return a committed reply with a release error.
	mergeValues func(context.Context, dagql.ValueBundle, dagql.MergeSource) (dagql.MergeReply, error)
	// checkRestore checks a restore's part ahead of its merge, and
	// restoreValues merges the checked part from the Cloud, as mergeValues
	// does a merge's bundle. A test replaces them.
	checkRestore  func(dagql.ValueBundle) (*dagql.CheckedValues, error)
	restoreValues func(context.Context, *dagql.CheckedValues, []dagql.TransferOrdinal, string) (dagql.MergeReply, error)
	// restores are what the restores did with each file, for the engine's
	// stop event.
	restoresMu sync.Mutex
	restores   []remotecache.RestoreReport
	// resent counts the uploads that only a second send got to the blob
	// store, by the connection the first one had (UploadKeptByResend), for
	// the engine's stop event.
	resentMu sync.Mutex
	resent   map[string]uint64
	// uncounted is the cache's count of misses dropped uncounted
	// (dagql.Cache.TrimmedRemoteMisses), taken as close detaches the bridge
	// that keeps it.
	uncounted atomic.Uint64
	// lookupMerges counts the merges in progress that answer lookups,
	// which the others wait for.
	lookupMerges inProgress
	// exports counts the exports in progress, which a graceful stop lets
	// finish.
	exports inProgress
	// busy remembers the rows exports found busy, for their log lines.
	busy busyRows
	// waits are the roots exports left out busy, until they can be
	// captured (TakeReadyRoots), and readyStats what looking for them has
	// cost.
	waits      busyWaits
	readyStats readyStats
	// testBusyReport, set by a test, sees each export's busy report.
	testBusyReport func(busyReport)
	// paused refuses the service's exports while the engine has given up its
	// remote-cache work, and cancels the exports in progress when it does.
	paused exportPause
	// ledger is the server's, whose settle state the adapter reports to Run;
	// nil for an adapter of no server.
	ledger *sessionLedger
	// restoresIdle is called when the connection's restores go idle
	// (RestoresIdle): the server's, which gives back the memory they held, and
	// returns at once; nil for an adapter of no server.
	restoresIdle func()
	// fills fills the engine's cache volumes from the service's copies, and
	// saver saves them when sessions end; nil when they are snapshots.
	fills *volumeFiller
	saver *volumeSaver
	// saves hands the saver's copies to the connection that sends them.
	saves chan *remotecache.VolumeSave
	// stopReserve is remoteCacheStopReserve. A test shortens it.
	stopReserve time.Duration
}

// SettleState reports where the engine stands in settling with the
// service, and a channel closed when that next changes.
func (a *RemoteCacheAdapter) SettleState() (remotecache.SettleState, <-chan struct{}) {
	if a.ledger == nil {
		return remotecache.SettleState{}, nil
	}
	return a.ledger.settleState()
}

// FillVolumes starts filling the engine's cache volumes from the copies the
// service sent. It does nothing when cache volumes are snapshots.
func (a *RemoteCacheAdapter) FillVolumes(copies []protocol.VolumeCopy, get remotecache.VolumeGetter) {
	if a.fills == nil || a.stopped.Load() {
		return
	}
	a.fills.fill(copies, get)
}

// TakeVolumeSave waits for the next copy of a cache volume that a session's end
// made, for the connection to send to the service.
func (a *RemoteCacheAdapter) TakeVolumeSave(ctx context.Context) (*remotecache.VolumeSave, error) {
	select {
	case save := <-a.saves:
		return save, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// offerVolumeSave hands a copy to the connection, once one takes it. It reports
// false if the save's context ends first: with no connection, the save waits
// for the engine to give up its remote-cache work.
func (a *RemoteCacheAdapter) offerVolumeSave(save *remotecache.VolumeSave) bool {
	select {
	case a.saves <- save:
		return true
	case <-save.Ctx.Done():
		return false
	}
}

// Settled records the service's Settled for a settle of period that listed
// sessions.
func (a *RemoteCacheAdapter) Settled(period uint64, sessions []protocol.SettleSession) {
	if a.ledger != nil {
		a.ledger.settledFor(period, sessions)
	}
}

// opKind is what an operation that exportPause admits is, for the count of
// what the engine gave up.
type opKind int

const (
	// opExport is an export of results the service asked for.
	opExport opKind = iota
	// opVolumeCopy is the save of a cache volume's copy.
	opVolumeCopy
)

// pausedOp is an operation exportPause admitted and that has not ended.
type pausedOp struct {
	pause  *exportPause
	id     uint64
	cancel context.CancelCauseFunc
	kind   opKind
	// cut is set once the engine gave the operation up, so that giving it up
	// again does not count it again. ended is set once the operation's
	// transfer to the service ended: what is left of the operation is the
	// engine's own cleanup, which giving up does not count.
	cut, ended bool
}

// release ends the operation.
func (op *pausedOp) release() {
	op.pause.mu.Lock()
	delete(op.pause.running, op.id)
	op.pause.mu.Unlock()
	op.cancel(nil)
}

// transferEnded records that the operation's transfer to the service ended,
// because the service has the data or the transfer failed. Giving the
// operation up later does not count it. An operation given up before is
// counted still.
func (op *pausedOp) transferEnded() {
	p := op.pause
	p.mu.Lock()
	op.ended = true
	hook := p.afterTransfer
	p.mu.Unlock()
	if hook != nil {
		hook(op.kind)
	}
}

// exportPause refuses exports while paused, and cancels the exports in
// progress when it pauses. It counts the exports and the volume copies the
// engine gave up while they were in progress, which the engine's stop event
// reports.
type exportPause struct {
	mu      sync.Mutex
	paused  bool
	next    uint64
	running map[uint64]*pausedOp
	cuts    telemetryattrs.EngineStopCuts
	// afterTransfer, set by a test, runs in the goroutine of an operation
	// whose transfer ended, so that the test can give the engine up while the
	// operation cleans up.
	afterTransfer func(opKind)
}

// begin admits an operation of kind unless paused, under a context pause
// cancels; the operation's release ends it.
func (p *exportPause) begin(ctx context.Context, kind opKind) (_ context.Context, _ *pausedOp, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.paused {
		return ctx, nil, false
	}
	ctx, cancel := context.WithCancelCause(ctx)
	id := p.next
	p.next++
	if p.running == nil {
		p.running = map[uint64]*pausedOp{}
	}
	op := &pausedOp{pause: p, id: id, cancel: cancel, kind: kind}
	p.running[id] = op
	return ctx, op, true
}

// cutLocked counts op as given up, once, unless its transfer to the service
// ended.
func (p *exportPause) cutLocked(op *pausedOp) {
	if op.cut || op.ended {
		return
	}
	op.cut = true
	switch op.kind {
	case opExport:
		p.cuts.Exports++
	case opVolumeCopy:
		p.cuts.VolumeCopies++
	}
}

// pause gives up the operations in progress: it counts those whose transfer to
// the service has not ended, cancels them all, and refuses new ones until
// resume.
func (p *exportPause) pause() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.paused = true
	for _, op := range p.running {
		p.cutLocked(op)
		op.cancel(errRemoteCacheTimedOut)
	}
}

// giveUp counts the operations in progress, whose transfer to the service has
// not ended, that the engine's stop gives up waiting for. It cancels none: the
// adapter's close does.
func (p *exportPause) giveUp() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, op := range p.running {
		p.cutLocked(op)
	}
}

// copyNotBegun counts a volume copy the engine did not begin because it had
// given up or stopped.
func (p *exportPause) copyNotBegun() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cuts.VolumeCopies++
}

// stopCuts is what the engine gave up so far.
func (p *exportPause) stopCuts() telemetryattrs.EngineStopCuts {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cuts
}

func (p *exportPause) resume() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.paused = false
}

func newRemoteCacheAdapter(cache *dagql.Cache, bridge *dagql.RemoteCacheBridge) *RemoteCacheAdapter {
	return &RemoteCacheAdapter{
		cache:         cache,
		bridge:        bridge,
		cancel:        func(error) {},
		runDone:       make(chan struct{}),
		mergeValues:   cache.MergeServiceValues,
		checkRestore:  cache.CheckRestoreValues,
		restoreValues: cache.RestoreCheckedValues,
		saves:         make(chan *remotecache.VolumeSave),
		stopReserve:   remoteCacheStopReserve,
	}
}

func (a *RemoteCacheAdapter) TakeRenewalRequest(ctx context.Context) (*dagql.RenewalRequest, error) {
	if a.stopped.Load() {
		return nil, ErrRemoteCacheAdapterClosed
	}
	request, err := a.bridge.TakeRenewalRequest(ctx)
	if errors.Is(err, dagql.ErrRemoteCacheBridgeClosed) {
		err = fmt.Errorf("%w: %w", ErrRemoteCacheAdapterClosed, err)
	}
	return request, err
}

func (a *RemoteCacheAdapter) ReplyRenewal(reply dagql.RenewalReply) dagql.RenewalReplyDisposition {
	if a.stopped.Load() {
		return dagql.RenewalReplyDiscarded
	}
	return a.bridge.ReplyRenewal(reply)
}

func (a *RemoteCacheAdapter) StartLookups() {
	if a.stopped.Load() {
		return
	}
	a.bridge.StartRemoteLookups()
}

func (a *RemoteCacheAdapter) StopLookups() {
	a.bridge.StopRemoteLookups()
}

func (a *RemoteCacheAdapter) TakeLookupMisses(ctx context.Context, limit int, linger time.Duration) ([]dagql.RemoteMiss, uint64, error) {
	if a.stopped.Load() {
		return nil, 0, ErrRemoteCacheAdapterClosed
	}
	misses, dropped, err := a.bridge.TakeRemoteMisses(ctx, limit, linger)
	if errors.Is(err, dagql.ErrRemoteCacheBridgeClosed) {
		err = fmt.Errorf("%w: %w", ErrRemoteCacheAdapterClosed, err)
	}
	return misses, dropped, err
}

// inProgress counts operations in progress, and lets others wait until none
// is.
type inProgress struct {
	mu      sync.Mutex
	running int
	// idle closes when running drops to zero.
	idle chan struct{}
	// closed refuses later operations, once closeWhenIdle saw none running.
	closed bool
}

// tryBegin counts one more operation in progress, unless closeWhenIdle has
// closed p.
func (p *inProgress) tryBegin() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.beginLocked()
	return true
}

func (p *inProgress) begin() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.beginLocked()
}

func (p *inProgress) beginLocked() {
	if p.running == 0 {
		p.idle = make(chan struct{})
	}
	p.running++
}

// count returns how many operations are in progress.
func (p *inProgress) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running
}

func (p *inProgress) end() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running--
	if p.running == 0 {
		close(p.idle)
	}
}

// wait returns once no operation is in progress, or ctx ends.
func (p *inProgress) wait(ctx context.Context) error {
	p.mu.Lock()
	if p.running == 0 {
		p.mu.Unlock()
		return nil
	}
	idle := p.idle
	p.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// closeWhenIdle waits until no operation is in progress and, in the same
// step, refuses later ones, or returns ctx's cause first. An operation that
// begins while it waits is waited for too.
func (p *inProgress) closeWhenIdle(ctx context.Context) error {
	for {
		p.mu.Lock()
		if p.running == 0 {
			p.closed = true
			p.mu.Unlock()
			return nil
		}
		idle := p.idle
		p.mu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// close refuses later control calls, detaches this adapter's bridge and
// cancels Run. It does not wait for Run.
func (a *RemoteCacheAdapter) close(cause error) {
	// The stop closes the adapter, and so does Run's return: the first cause
	// stays.
	a.closedBy.CompareAndSwap(nil, &cause)
	a.stopped.Store(true)
	a.uncounted.Store(max(a.uncounted.Load(), a.cache.TrimmedRemoteMisses()))
	a.cache.DetachRemoteCacheBridge(a.bridge)
	if a.ledger != nil {
		a.ledger.detachRemote()
	}
	a.cancel(cause)
}

// Stop cancels the cache volume fills, lets the exports in progress finish,
// then closes the adapter and joins Run within ctx, the deadline engine
// shutdown already passes. Lookups stop at once. The exports get until ctx's
// deadline less stopReserve; the service may still start exports meanwhile,
// and Stop waits for those too. Without a deadline they get as long as ctx
// lasts. It is idempotent and keeps the first result. A Run that ignores
// cancellation is reported, not terminated.
func (a *RemoteCacheAdapter) Stop(ctx context.Context) error {
	a.stopOnce.Do(func() {
		// At a stop no session mounts a volume that is being filled, so the
		// fills are cancelled first: they would compete for the disk with the
		// saves the exports' drain waits for, and would have only what is left
		// of ctx to unwind in.
		if a.fills != nil {
			a.fills.abort(errServerShuttingDown)
		}
		a.exportsCut = !a.drainExports(ctx)
		logPartPrefetchCounts(a.cache.PartPrefetchCounts())
		a.close(errServerShuttingDown)
		// The cache volume directory can't be given up before the fills have
		// ended.
		if a.fills != nil {
			if err := a.fills.stop(ctx); err != nil {
				a.stopErr = fmt.Errorf("cache volume fills did not stop: %w", err)
			}
		}
		// A Run that has already returned has stopped, whatever ctx says.
		select {
		case <-a.runDone:
			return
		default:
		}
		select {
		case <-a.runDone:
		case <-ctx.Done():
			a.stopErr = errors.Join(a.stopErr, fmt.Errorf("remote cache integration did not stop: %w", context.Cause(ctx)))
		}
	})
	return a.stopErr
}

// logPartPrefetchCounts logs, as the engine stops, what fetching parts ahead
// of use did over its life: the bytes it downloaded, the part an install then
// used, the part released unread and the part still held unread, and the
// bytes installs downloaded themselves (demand), with or without prefetching.
// Its jobs by outcome follow; the jobs of outcome "held" found every blob of
// their lane held already.
//
// used / (used + demand) is an estimate of the share of the bytes installs
// needed that prefetching had brought, for two reasons. A blob an install
// downloads and a planned job then joins can count in both demand and used.
// And demand counts the bytes the provider read, which for a pack is the
// pack's, while used counts the blobs' sizes.
func logPartPrefetchCounts(counts dagql.PartPrefetchCounts) {
	args := []any{"fetched", counts.Fetched, "used", counts.Used, "unread", counts.Unread, "held", counts.Held,
		"demand", counts.Demand}
	for _, outcome := range slices.Sorted(maps.Keys(counts.Jobs)) {
		args = append(args, "jobs_"+outcome, counts.Jobs[outcome])
	}
	slog.Info("remote cache part prefetch summary", args...)
}

// drainExports stops lookups and waits until no export is in progress, then
// refuses later ones; or it gives up at ctx's deadline less stopReserve. It
// reports whether the exports finished.
func (a *RemoteCacheAdapter) drainExports(ctx context.Context) bool {
	a.StopLookups()
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-a.stopReserve))
		defer cancel()
	}
	start := time.Now()
	if err := a.exports.closeWhenIdle(ctx); err != nil {
		a.paused.giveUp()
		slog.Warn("remote cache exports did not finish before the engine stopped", "waited", time.Since(start), "error", err)
		return false
	}
	slog.Info("remote cache exports finished before the engine stopped", "waited", time.Since(start))
	return true
}

// startRemoteCacheIntegration attaches the bridge and starts Run for a newly
// created attachment. A nil config allocates nothing.
func (srv *Server) startRemoteCacheIntegration(cfg *RemoteCacheIntegrationConfig) error {
	if cfg == nil {
		return nil
	}
	bridge, created, err := srv.engineCache.AttachRemoteCacheBridge()
	if err != nil {
		return fmt.Errorf("attach remote cache integration: %w", err)
	}
	if !created {
		return nil
	}
	adapter := newRemoteCacheAdapter(srv.engineCache, bridge)
	if srv.stateDiscarded {
		adapter.stopReserve = DiscardedStateStopReserve
	}
	adapter.ledger = &srv.sessionLedger
	adapter.restoresIdle = srv.memoryReturner.freeLater
	srv.sessionLedger.attachRemote(adapter.exports.count, adapter.paused.pause, adapter.paused.resume)
	// The graceful stop's start cancels shutdownCtx; Stop cancels Run once the
	// exports in progress finish.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(srv.shutdownCtx))
	adapter.cancel = cancel
	if srv.cacheVolumeDir != nil {
		// Volumes are named by the same platform, saved and filled.
		platform := platforms.Format(srv.defaultPlatform)
		adapter.fills = newVolumeFiller(ctx, srv.cacheVolumeDir, platform, volumecopy.NewPool(volumecopy.PoolOptions{}))
		adapter.saver = newVolumeSaver(ctx, srv.cacheVolumeDir, platform, adapter)
	}
	srv.remoteCacheAdapter = adapter
	go func() {
		defer close(adapter.runDone)
		err := cfg.Run(ctx, adapter)
		if err != nil && ctx.Err() == nil {
			slog.Error("remote cache integration exited", "error", err)
		}
		// The engine keeps serving; pending exchanges complete as unavailable.
		adapter.close(errRemoteCacheIntegrationExited)
	}()
	return nil
}

func (srv *Server) stopRemoteCacheIntegration(ctx context.Context) error {
	if srv.remoteCacheAdapter == nil {
		return nil
	}
	return srv.remoteCacheAdapter.Stop(ctx)
}

// remoteCacheExportsCut reports whether the integration's stop cut exports
// off at its drain's deadline.
func (srv *Server) remoteCacheExportsCut() bool {
	return srv.remoteCacheAdapter != nil && srv.remoteCacheAdapter.exportsCut
}

func validateRemoteCacheIntegration(cfg *RemoteCacheIntegrationConfig) error {
	if cfg != nil && cfg.Run == nil {
		return errors.New("remote cache integration requires Run")
	}
	return nil
}
