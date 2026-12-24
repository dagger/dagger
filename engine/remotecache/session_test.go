package remotecache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/pack"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/volumecopy"
)

// These tests drive a session's handlers directly, through dispatch, over a
// connection that records what the engine writes. No transport is involved:
// the wire itself is tested where the service lives.

type recordingConn struct {
	sent   chan protocol.Envelope
	closed atomic.Bool
	// afterWrite, when set before the session is driven, runs after each
	// message is recorded, in the writer's goroutine.
	afterWrite func(protocol.Envelope)
}

func newRecordingConn() *recordingConn {
	return &recordingConn{sent: make(chan protocol.Envelope, 64)}
}

func (c *recordingConn) Read(ctx context.Context) ([]byte, error) {
	<-ctx.Done()
	return nil, context.Cause(ctx)
}

func (c *recordingConn) Write(_ context.Context, msg protocol.Message) error {
	data, err := protocol.DecodeMessage(msg.Data, msg.Compressed, protocol.MaxMessageBytes)
	if err != nil {
		return err
	}
	var env protocol.Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return err
	}
	c.sent <- env
	if c.afterWrite != nil {
		c.afterWrite(env)
	}
	return nil
}

// Arrived is always now: these tests don't model the wire, so a probe never
// finds the connection silent.
func (c *recordingConn) Arrived() time.Time { return time.Now() }

func (c *recordingConn) CloseNow() error {
	c.closed.Store(true)
	return nil
}

// next returns the next message the engine sent.
func (c *recordingConn) next(t *testing.T) protocol.Envelope {
	t.Helper()
	select {
	case env := <-c.sent:
		return env
	case <-time.After(10 * time.Second):
		t.Fatal("the engine sent nothing")
		return protocol.Envelope{}
	}
}

// none checks the engine sent nothing more within a short wait.
func (c *recordingConn) none(t *testing.T) {
	t.Helper()
	select {
	case env := <-c.sent:
		t.Fatalf("unexpected %s", env.Type)
	case <-time.After(50 * time.Millisecond):
	}
}

// serviceConn is a recordingConn the test also writes to, as the service
// would.
type serviceConn struct {
	*recordingConn
	inbound chan []byte
}

func newServiceConn() *serviceConn {
	return &serviceConn{recordingConn: newRecordingConn(), inbound: make(chan []byte, 8)}
}

func (c *serviceConn) Read(ctx context.Context) ([]byte, error) {
	select {
	case data := <-c.inbound:
		return data, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (c *serviceConn) send(t *testing.T, env protocol.Envelope) {
	t.Helper()
	data, err := json.Marshal(env)
	require.NoError(t, err)
	c.inbound <- data
}

type fakeAdapter struct {
	export   func(context.Context, protocol.Export, func(context.Context, Export) error) error
	merge    func(context.Context, protocol.Merge[dagql.PersistedRecord]) (protocol.Merged, error)
	offer    func(context.Context, protocol.Offer) (protocol.Offered, error)
	renewals chan *dagql.RenewalRequest
	replies  chan dagql.RenewalReply
	// dones are the Done channels of the renewal requests it made, by ID, so
	// that a reply closes its request's Done as the bridge's does.
	dones  sync.Map
	doneMu sync.Mutex
	// known is the known set the last export was given, and mergeKnown the
	// one the last merge was.
	known      atomic.Pointer[dagql.KnownRows]
	mergeKnown atomic.Pointer[dagql.KnownRows]
	// misses are what TakeLookupMisses returns, and lookups receive true on
	// StartLookups and false on StopLookups.
	misses    chan []dagql.RemoteMiss
	lookups   chan bool
	takeLimit atomic.Int64
	mergeIDs  chan uint64
	// settle is what SettleState returns, settleCh closes when setSettle
	// changes it, and settled receives the Settled calls.
	settleMu sync.Mutex
	settle   SettleState
	settleCh chan struct{}
	settled  chan settledCall

	// plannedMu guards planned, the fetches a restore planned
	// (PlanPartFetch), in order.
	plannedMu sync.Mutex
	planned   []plannedFetchCall

	// restore merges a restore's part, after restoreSeen receives it; late
	// answers LateMisses, and restored receives each file's report.
	restore     func(context.Context, dagql.ValueBundle, *dagql.KnownRows) (dagql.MergeReply, error)
	late        func(time.Time, map[uint64]struct{}) []dagql.RemoteMiss
	restored    chan RestoreReport
	restoreSeen chan dagql.ValueBundle
	// check, if set, answers CheckRestorePart's error for each part it
	// checks.
	check func(dagql.ValueBundle) error
	// unretainedSeen receives each part's unretained roots, and sourceSeen
	// the first part's file name.
	unretainedSeen chan []dagql.TransferOrdinal
	sourceSeen     chan string
	// priorityWait is what RestorePart returns as its part's wait behind
	// lookup merges; landing counts the wholes marked landing now, and work
	// is what CacheWork returns.
	priorityWait time.Duration
	landing      atomic.Int64
	work         func() CacheWork
	// idles counts the RestoresIdle calls.
	idles atomic.Int64
	// image is what ImageEntries returns.
	image []uint64
	// ready are the batches TakeReadyRoots returns, in order; readyEnded
	// closes once a TakeReadyRoots ends with the connection.
	ready      chan []uint64
	readyEnded chan struct{}
	readyOnce  sync.Once
	// fillVolumes, if set, is called by FillVolumes.
	fillVolumes func([]protocol.VolumeCopy, VolumeGetter)
	// volumeSaves are the saves TakeVolumeSave returns, in order.
	volumeSaves chan *VolumeSave
	// resent receives each UploadKeptByResend's connection.
	resent chan string
}

func (a *fakeAdapter) UploadKeptByResend(connection string) { a.resent <- connection }

type settledCall struct {
	period   uint64
	sessions []protocol.SettleSession
}

func newFakeAdapter() *fakeAdapter {
	return &fakeAdapter{
		renewals: make(chan *dagql.RenewalRequest, 8),
		replies:  make(chan dagql.RenewalReply, 8),
		misses:   make(chan []dagql.RemoteMiss, 8),
		lookups:  make(chan bool, 8),
		mergeIDs: make(chan uint64, 64),
		settled:  make(chan settledCall, 8),
		ready:    make(chan []uint64, 8),

		volumeSaves: make(chan *VolumeSave, 8),
		resent:      make(chan string, 64),

		readyEnded: make(chan struct{}),

		restored:       make(chan RestoreReport, 64),
		restoreSeen:    make(chan dagql.ValueBundle, 64),
		unretainedSeen: make(chan []dagql.TransferOrdinal, 64),
		sourceSeen:     make(chan string, 1),
	}
}

func (a *fakeAdapter) CheckRestorePart(part dagql.ValueBundle) (*dagql.CheckedValues, error) {
	if a.check != nil {
		if err := a.check(part); err != nil {
			return nil, err
		}
	}
	return &dagql.CheckedValues{}, nil
}

func (a *fakeAdapter) RestorePart(ctx context.Context, part dagql.ValueBundle, _ *dagql.CheckedValues, unretained []dagql.TransferOrdinal, known *dagql.KnownRows, source string) (dagql.MergeReply, time.Duration, error) {
	a.unretainedSeen <- unretained
	select {
	case a.sourceSeen <- source:
	default:
	}
	a.restoreSeen <- part
	reply, err := a.restore(ctx, part, known)
	return reply, a.priorityWait, err
}

// plannedFetchCall is one PlanPartFetch call a fakeAdapter saw.
type plannedFetchCall struct {
	number uint64
	part   dagql.PartKey
}

func (a *fakeAdapter) PlanPartFetch(_ context.Context, number uint64, part dagql.PartKey) {
	a.plannedMu.Lock()
	defer a.plannedMu.Unlock()
	a.planned = append(a.planned, plannedFetchCall{number: number, part: part})
}

func (a *fakeAdapter) Landing() func() {
	a.landing.Add(1)
	var once sync.Once
	return func() { once.Do(func() { a.landing.Add(-1) }) }
}

func (a *fakeAdapter) CacheWork() CacheWork {
	if a.work == nil {
		return CacheWork{}
	}
	return a.work()
}

func (a *fakeAdapter) LateMisses(before time.Time, entries map[uint64]struct{}) []dagql.RemoteMiss {
	if a.late == nil {
		return nil
	}
	return a.late(before, entries)
}

func (a *fakeAdapter) Restored(report RestoreReport) { a.restored <- report }

func (a *fakeAdapter) RestoresIdle() { a.idles.Add(1) }

func (a *fakeAdapter) SettleState() (SettleState, <-chan struct{}) {
	a.settleMu.Lock()
	defer a.settleMu.Unlock()
	if a.settleCh == nil {
		a.settleCh = make(chan struct{})
	}
	state := a.settle
	state.Sessions = slices.Clone(state.Sessions)
	return state, a.settleCh
}

// setSettle changes what SettleState returns.
func (a *fakeAdapter) setSettle(state SettleState) {
	a.settleMu.Lock()
	defer a.settleMu.Unlock()
	a.settle = state
	if a.settleCh != nil {
		close(a.settleCh)
		a.settleCh = nil
	}
}

// Settled records the call and, as the server's ledger does, marks the
// period settled with the sessions covered.
func (a *fakeAdapter) Settled(period uint64, sessions []protocol.SettleSession) {
	a.settleMu.Lock()
	if a.settle.Period == period {
		a.settle.Settled, a.settle.Sessions = true, nil
		if a.settleCh != nil {
			close(a.settleCh)
			a.settleCh = nil
		}
	}
	a.settleMu.Unlock()
	a.settled <- settledCall{period: period, sessions: sessions}
}

func (a *fakeAdapter) FillVolumes(copies []protocol.VolumeCopy, get VolumeGetter) {
	if a.fillVolumes != nil {
		a.fillVolumes(copies, get)
	}
}

func (a *fakeAdapter) TakeVolumeSave(ctx context.Context) (*VolumeSave, error) {
	select {
	case save := <-a.volumeSaves:
		return save, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (a *fakeAdapter) TakeReadyRoots(ctx context.Context) ([]uint64, error) {
	select {
	case roots := <-a.ready:
		return roots, nil
	case <-ctx.Done():
		a.readyOnce.Do(func() { close(a.readyEnded) })
		return nil, context.Cause(ctx)
	}
}

func (a *fakeAdapter) CacheIdentity() (string, uint64) { return "cache-1", 3 }

func (a *fakeAdapter) ImageEntries() []uint64 { return a.image }

func (a *fakeAdapter) Export(ctx context.Context, req protocol.Export, known *dagql.KnownRows, consume func(context.Context, Export) error) error {
	a.known.Store(known)
	return a.export(ctx, req, consume)
}

func (a *fakeAdapter) Merge(ctx context.Context, id uint64, req protocol.Merge[dagql.PersistedRecord], known *dagql.KnownRows) (protocol.Merged, error) {
	a.mergeKnown.Store(known)
	a.mergeIDs <- id
	return a.merge(ctx, req)
}

func (a *fakeAdapter) OfferParts(ctx context.Context, req protocol.Offer) (protocol.Offered, error) {
	return a.offer(ctx, req)
}

func (a *fakeAdapter) TakeRenewalRequest(ctx context.Context) (*dagql.RenewalRequest, error) {
	select {
	case req := <-a.renewals:
		return req, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (a *fakeAdapter) ReplyRenewal(reply dagql.RenewalReply) dagql.RenewalReplyDisposition {
	a.closeDone(reply.ID)
	a.replies <- reply
	return dagql.RenewalReplyAccepted
}

// closeDone closes the Done of the request with id once, as the bridge does
// when it ends a request.
func (a *fakeAdapter) closeDone(id dagql.RenewalRequestID) {
	a.doneMu.Lock()
	defer a.doneMu.Unlock()
	if v, ok := a.dones.Load(id); ok {
		done := v.(chan struct{})
		select {
		case <-done:
		default:
			close(done)
		}
	}
}

func (a *fakeAdapter) StartLookups() { a.lookups <- true }
func (a *fakeAdapter) StopLookups()  { a.lookups <- false }

func (a *fakeAdapter) TakeLookupMisses(ctx context.Context, limit int, _ time.Duration) ([]dagql.RemoteMiss, uint64, error) {
	a.takeLimit.Store(int64(limit))
	select {
	case misses := <-a.misses:
		return misses, 1, nil
	case <-ctx.Done():
		return nil, 0, context.Cause(ctx)
	}
}

type blobs map[digest.Digest]string

func (b blobs) ReadBlob(_ context.Context, dgst digest.Digest) (io.ReadCloser, int64, error) {
	data, ok := b[dgst]
	if !ok {
		return nil, 0, errors.New("no such blob")
	}
	return io.NopCloser(strings.NewReader(data)), int64(len(data)), nil
}

func testSession(t *testing.T, adapter Adapter) (*session, *recordingConn) {
	t.Helper()
	conn := newRecordingConn()
	cfg := newSettings(Config{EngineVersion: "v0.20.0", EngineName: "dagger-engine"})
	s := newSession(t.Context(), conn, adapter, cfg)
	t.Cleanup(s.close)
	return s, conn
}

func request(t *testing.T, id uint64, typ protocol.Type, body any) protocol.Envelope {
	t.Helper()
	env, err := protocol.NewEnvelope(id, 0, typ, body)
	require.NoError(t, err)
	return env
}

func decode[T any](t *testing.T, env protocol.Envelope) T {
	t.Helper()
	var v T
	require.NoError(t, env.Decode(&v))
	return v
}

func testBundle() *dagql.ValueBundle {
	return &dagql.ValueBundle{Roots: []dagql.TransferredRoot{{Ordinal: 1}}, Rows: []dagql.TransferredValue{{Ordinal: 1, Number: 12}}}
}

// Reconnection waits start at a second, double to 3 seconds, move by at
// most a fifth either way, and start again after a welcome.
func TestBackoff(t *testing.T) {
	var b backoff
	var mid []time.Duration
	for range 8 {
		mid = append(mid, b.next(0.5))
	}
	require.Equal(t, []time.Duration{
		time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second,
		3 * time.Second, 3 * time.Second, 3 * time.Second, 3 * time.Second,
	}, mid)
	b.reset()
	require.Equal(t, 800*time.Millisecond, b.next(0))
	require.InDelta(t, float64(2400*time.Millisecond), float64(b.next(0.99999)), float64(time.Millisecond))
}

// The engine's first message says hello with its identity and the entries its
// image ships, numbered 1; the session is served once the service welcomes it.
func TestHello(t *testing.T) {
	adapter := newFakeAdapter()
	adapter.image = []uint64{1, 2, 3, 7}
	adapter.renewals <- adapter.renewalRequest(time.Minute)
	s, conn := testSession(t, adapter)
	served := make(chan bool, 1)
	go func() {
		welcomed, _ := s.serve()
		served <- welcomed
	}()
	hello := conn.next(t)
	require.Equal(t, protocol.TypeHello, hello.Type)
	require.Equal(t, uint64(1), hello.ID, "IDs start at 1")
	require.Equal(t, protocol.Hello{CacheID: "cache-1", Generation: 3, EngineVersion: "v0.20.0", EngineName: "dagger-engine", VolumeFormat: volumecopy.FormatVersion, Image: protocol.EntryNumbers{1, 2, 3, 7}}, decode[protocol.Hello](t, hello))
	s.dispatch(protocol.Envelope{ID: 1, Re: hello.ID, Type: protocol.TypeWelcome, Body: json.RawMessage(`{}`)})
	// Renewals start only after the welcome is consumed. Wait for one before
	// canceling so the hello reply cannot race with cancellation.
	require.Equal(t, protocol.TypeRenew, conn.next(t).Type)
	s.cancel(errors.New("done"))
	require.True(t, <-served)
}

// A service that answers hello with an error does not welcome the engine.
func TestHelloRefused(t *testing.T) {
	s, conn := testSession(t, newFakeAdapter())
	served := make(chan error, 1)
	go func() {
		_, err := s.serve()
		served <- err
	}()
	hello := conn.next(t)
	reply, err := protocol.NewEnvelope(1, hello.ID, protocol.TypeError, protocol.Error{Message: "refused"})
	require.NoError(t, err)
	s.dispatch(reply)
	require.ErrorContains(t, <-served, "refused")
}

// A message from the service that doesn't decode ends the session, with why:
// the stream it came on is broken, and what follows it can't be trusted.
// Engines have read messages cut off by their connection's end as whole
// ones, logged each, and read on.
func TestUndecodableMessageEndsSession(t *testing.T) {
	conn := newServiceConn()
	s := newSession(t.Context(), conn, newFakeAdapter(), newSettings(Config{}))
	t.Cleanup(s.close)
	served := make(chan error, 1)
	go func() {
		_, err := s.serve()
		served <- err
	}()
	hello := conn.next(t)
	conn.send(t, protocol.Envelope{ID: 1, Re: hello.ID, Type: protocol.TypeWelcome, Body: json.RawMessage(`{}`)})
	conn.inbound <- []byte(`{"id":2,"type":"merge","body":{"bundle":{"vers`)
	select {
	case err := <-served:
		require.ErrorContains(t, err, "undecodable message: unexpected end of JSON input", "why: the message, as what it is")
	case <-time.After(10 * time.Second):
		t.Fatal("the session read on past a message it couldn't decode")
	}
}

// An export whose roots are all gone or busy is answered with skipped roots
// only, and holds nothing.
func TestExportWithNoSurvivingRoot(t *testing.T) {
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		return consume(ctx, Export{Skipped: []protocol.SkippedRoot{{Number: 12, Reason: protocol.SkipGone}, {Number: 13, Reason: protocol.SkipBusy}}})
	}
	s, conn := testSession(t, adapter)
	s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12, 13}}))
	reply := conn.next(t)
	require.Equal(t, protocol.TypeExported, reply.Type)
	require.Equal(t, uint64(7), reply.Re)
	exported := decode[protocol.Exported[dagql.PersistedRecord]](t, reply)
	require.Nil(t, exported.Bundle)
	require.Empty(t, exported.ExportID)
	require.Len(t, exported.Skipped, 2)
}

// An export holds its chains until the service's upload, uploads what it
// asks for, answers with what succeeded and failed, and then releases them.
func TestExportUpload(t *testing.T) {
	d1, d2 := digest.FromString("first"), digest.FromString("second")
	released := make(chan struct{})
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		defer close(released)
		return consume(ctx, Export{Bundle: testBundle(), Blobs: blobs{d1: "first"}})
	}
	s, conn := testSession(t, adapter)
	var puts sync.Map
	s.cfg.put = sending(func(_ context.Context, address string, body io.Reader, size int64) error {
		data, err := io.ReadAll(body)
		require.NoError(t, err)
		require.Equal(t, int64(len(data)), size)
		puts.Store(address, string(data))
		return nil
	})
	s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
	exported := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t))
	require.NotEmpty(t, exported.ExportID)
	require.Equal(t, testBundle(), exported.Bundle)
	select {
	case <-released:
		t.Fatal("the chains were released before the upload")
	default:
	}

	s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{ExportID: exported.ExportID, URLs: map[digest.Digest]string{d1: "put-1", d2: "put-2"}}))
	reply := conn.next(t)
	require.Equal(t, protocol.TypeUploaded, reply.Type)
	require.Equal(t, uint64(8), reply.Re)
	uploaded := decode[protocol.Uploaded](t, reply)
	require.Equal(t, []digest.Digest{d1}, uploaded.Done)
	require.Len(t, uploaded.Failed, 1)
	require.Equal(t, d2, uploaded.Failed[0].Digest, "a blob the chains lack fails alone")
	got, ok := puts.Load("put-1")
	require.True(t, ok)
	require.Equal(t, "first", got)
	<-released
}

// A stored blob whose bytes aren't the ones its digest names, as a host
// crash can leave one, fails its upload, alone or in a pack, and the PUT
// never receives its last byte, so nothing is stored under the digest.
func TestUploadRefusesBytesThatDontMatchTheDigest(t *testing.T) {
	right, member := digest.FromString("right"), digest.FromString("member")
	good := digest.FromString("good")
	data := blobs{right: "wrong", member: "memb3r", good: "good"}
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		return consume(ctx, Export{Bundle: testBundle(), Blobs: data})
	}
	s, conn := testSession(t, adapter)
	var received sync.Map
	s.cfg.put = sending(func(_ context.Context, address string, body io.Reader, _ int64) error {
		got, err := io.ReadAll(body)
		received.Store(address, string(got))
		return err
	})
	members := []pack.Member{{Digest: good, Size: 4}, {Digest: member, Size: 6}}
	id, err := pack.ID(members)
	require.NoError(t, err)
	up := protocol.UploadPack{Pack: id, Members: members, URL: "put-pack"}

	s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
	exported := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t))
	s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{
		ExportID: exported.ExportID,
		URLs:     map[digest.Digest]string{right: "put-right"},
		Packs:    []protocol.UploadPack{up},
	}))
	uploaded := decode[protocol.Uploaded](t, conn.next(t))
	require.Empty(t, uploaded.Done)
	var failed []digest.Digest
	for _, f := range uploaded.Failed {
		failed = append(failed, f.Digest)
	}
	require.ElementsMatch(t, []digest.Digest{right, id}, failed)

	got, ok := received.Load("put-right")
	require.True(t, ok)
	require.Equal(t, "", got, "the PUT gets none of the blob's last read")
	header, err := pack.Header(members)
	require.NoError(t, err)
	got, ok = received.Load("put-pack")
	require.True(t, ok)
	require.Equal(t, string(header)+"good", got, "the PUT stops before the member's last read")
}

// An upload cut off, as when the engine gives up its remote-cache work,
// still answers with what arrived: the blob uploaded is done, and the one
// cut off in its PUT fails with the cut's cause.
func TestCutUploadAnswersWithWhatArrived(t *testing.T) {
	d1, d2 := digest.FromString("first"), digest.FromString("second")
	errCut := errors.New("the engine gave up")
	cut := make(chan struct{})
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		ctx, cancel := context.WithCancelCause(ctx)
		go func() {
			<-cut
			cancel(errCut)
		}()
		return consume(ctx, Export{Bundle: testBundle(), Blobs: blobs{d1: "first", d2: "second"}})
	}
	s, conn := testSession(t, adapter)
	put, putting := make(chan struct{}), make(chan struct{})
	s.cfg.put = sending(func(ctx context.Context, address string, body io.Reader, size int64) error {
		if address == "put-1" {
			close(put)
			return nil
		}
		close(putting)
		<-ctx.Done()
		return context.Cause(ctx)
	})
	s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
	exported := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t))

	s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{ExportID: exported.ExportID, URLs: map[digest.Digest]string{d1: "put-1", d2: "put-2"}}))
	<-put
	<-putting
	close(cut)
	reply := conn.next(t)
	require.Equal(t, protocol.TypeUploaded, reply.Type)
	require.Equal(t, uint64(8), reply.Re)
	uploaded := decode[protocol.Uploaded](t, reply)
	require.Equal(t, []digest.Digest{d1}, uploaded.Done)
	require.Len(t, uploaded.Failed, 1)
	require.Equal(t, d2, uploaded.Failed[0].Digest)
}

// An upload cut off while a blob waits for a slot answers too: a blob
// never PUT fails with the cut's cause, and one cut off in its PUT with its
// PUT's error.
func TestCutUploadAnswersForBlobsWaitingForASlot(t *testing.T) {
	d1, d2 := digest.FromString("first"), digest.FromString("second")
	errCut := errors.New("the engine gave up")
	errPut := errors.New("the PUT was cut off")
	cut := make(chan struct{})
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		ctx, cancel := context.WithCancelCause(ctx)
		go func() {
			<-cut
			cancel(errCut)
		}()
		return consume(ctx, Export{Bundle: testBundle(), Blobs: blobs{d1: "first", d2: "second"}})
	}
	s, conn := testSession(t, adapter)
	putting := make(chan string, 2)
	s.cfg.put = sending(func(ctx context.Context, address string, body io.Reader, size int64) error {
		putting <- address
		<-ctx.Done()
		return errPut
	})
	// Every slot but one is taken, as by other exports' PUTs: the first
	// blob PUTs, and the second waits.
	for range UploadConcurrency - 1 {
		s.uploadSlots <- struct{}{}
	}
	s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
	exported := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t))

	s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{ExportID: exported.ExportID, URLs: map[digest.Digest]string{d1: "put-1", d2: "put-2"}}))
	put := <-putting
	close(cut)
	reply := conn.next(t)
	require.Equal(t, protocol.TypeUploaded, reply.Type)
	require.Equal(t, uint64(8), reply.Re)
	uploaded := decode[protocol.Uploaded](t, reply)
	require.Empty(t, uploaded.Done)
	require.Len(t, uploaded.Failed, 2)
	put1, waited := d1, d2
	if put == "put-2" {
		put1, waited = d2, d1
	}
	failed := map[digest.Digest]string{}
	for _, f := range uploaded.Failed {
		failed[f.Digest] = f.Message
	}
	require.Contains(t, failed[put1], errPut.Error())
	select {
	case <-putting:
		// The first PUT's slot freed as the cut came, and the waiting
		// blob took it: its PUT, cut off too, failed.
		require.Contains(t, failed[waited], errPut.Error())
	default:
		require.Equal(t, errCut.Error(), failed[waited])
	}
}

// A pack is uploaded as one PUT of its header and its members, and answered
// done or failed whole: a pack whose members don't make its ID, or one of
// whose members the chains lack or hold at another size, fails without
// being stored.
func TestExportUploadPack(t *testing.T) {
	d1, d2, d3 := digest.FromString("first"), digest.FromString("second"), digest.FromString("third")
	data := blobs{d1: "first", d2: "second", d3: "third"}
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		return consume(ctx, Export{Bundle: testBundle(), Blobs: data})
	}
	s, conn := testSession(t, adapter)
	var puts, attempts sync.Map
	s.cfg.put = sending(func(_ context.Context, address string, body io.Reader, size int64) error {
		attempts.Store(address, true)
		got, err := io.ReadAll(body)
		if err != nil {
			return err
		}
		require.Equal(t, int64(len(got)), size)
		puts.Store(address, string(got))
		return nil
	})
	packOf := func(members ...pack.Member) protocol.UploadPack {
		id, err := pack.ID(members)
		require.NoError(t, err)
		return protocol.UploadPack{Pack: id, Members: members}
	}
	good := packOf(pack.Member{Digest: d1, Size: 5}, pack.Member{Digest: d2, Size: 6})
	good.URL = "put-pack"
	wrongID := packOf(pack.Member{Digest: d1, Size: 5}, pack.Member{Digest: d3, Size: 5})
	wrongID.Pack, wrongID.URL = digest.FromString("not this pack"), "put-wrong-id"
	missing := packOf(pack.Member{Digest: d3, Size: 5}, pack.Member{Digest: digest.FromString("gone"), Size: 4})
	missing.URL = "put-missing"
	resized := packOf(pack.Member{Digest: d2, Size: 7}, pack.Member{Digest: d3, Size: 5})
	resized.URL = "put-resized"

	s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
	exported := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t))
	s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{
		ExportID: exported.ExportID,
		URLs:     map[digest.Digest]string{d3: "put-3"},
		Packs:    []protocol.UploadPack{good, wrongID, missing, resized},
	}))
	uploaded := decode[protocol.Uploaded](t, conn.next(t))
	require.ElementsMatch(t, []digest.Digest{d3, good.Pack}, uploaded.Done)
	var failed []digest.Digest
	for _, f := range uploaded.Failed {
		failed = append(failed, f.Digest)
	}
	require.ElementsMatch(t, []digest.Digest{wrongID.Pack, missing.Pack, resized.Pack}, failed)

	header, err := pack.Header(good.Members)
	require.NoError(t, err)
	got, ok := puts.Load("put-pack")
	require.True(t, ok)
	require.Equal(t, string(header)+"first"+"second", got)
	for _, address := range []string{"put-wrong-id", "put-missing", "put-resized"} {
		_, ok = attempts.Load(address)
		require.False(t, ok, "%s: a pack that can't be uploaded whole is never PUT", address)
	}
	got, ok = puts.Load("put-3")
	require.True(t, ok)
	require.Equal(t, "third", got)
}

// At most UploadConcurrency PUTs run at once across all the exports, not
// per export, so exports do not starve the engine's own pulls; the queued
// ones proceed as slots open.
func TestUploadConcurrencyIsPerEngine(t *testing.T) {
	const perExport = UploadConcurrency
	adapter := newFakeAdapter()
	var mu sync.Mutex
	exportBlobs := map[uint64]blobs{}
	for root := uint64(1); root <= ExportsInFlight; root++ {
		b := blobs{}
		for i := range perExport {
			v := fmt.Sprintf("%d-%d", root, i)
			b[digest.FromString(v)] = v
		}
		exportBlobs[root] = b
	}
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		mu.Lock()
		b := exportBlobs[req.Roots[0]]
		mu.Unlock()
		return consume(ctx, Export{Bundle: testBundle(), Blobs: b})
	}
	s, conn := testSession(t, adapter)
	var (
		running, peak atomic.Int64
		release       = make(chan struct{})
		reached       = make(chan struct{})
		once          sync.Once
		releaseOnce   sync.Once
	)
	// Release the held PUTs however the test ends, before the session's
	// cleanup waits for them.
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseAll)
	s.cfg.put = sending(func(context.Context, string, io.Reader, int64) error {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		if n == UploadConcurrency {
			once.Do(func() { close(reached) })
		}
		<-release
		return nil
	})
	var exportIDs []string
	for root := uint64(1); root <= ExportsInFlight; root++ {
		s.dispatch(request(t, root, protocol.TypeExport, outputsExport(root)))
		exportIDs = append(exportIDs, decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t)).ExportID)
	}
	for i, exportID := range exportIDs {
		urls := map[digest.Digest]string{}
		for dgst := range exportBlobs[uint64(i+1)] {
			urls[dgst] = "put-" + dgst.String()
		}
		s.dispatch(request(t, uint64(10+i), protocol.TypeUpload, protocol.Upload{ExportID: exportID, URLs: urls}))
	}
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the uploads never reached the limit")
	}
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int64(UploadConcurrency), peak.Load(), "no more than the limit at once, across exports")
	releaseAll()
	for range exportIDs {
		reply := conn.next(t)
		require.Equal(t, protocol.TypeUploaded, reply.Type)
		require.Len(t, decode[protocol.Uploaded](t, reply).Done, perExport)
	}
}

// uploadLogs captures a session's JSON log lines.
type uploadLogs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *uploadLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *uploadLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// lines returns the decoded lines with msg.
func (l *uploadLogs) lines(t *testing.T, msg string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	dec := json.NewDecoder(strings.NewReader(l.String()))
	dec.UseNumber()
	for dec.More() {
		var line map[string]any
		require.NoError(t, dec.Decode(&line))
		if line["msg"] == msg {
			lines = append(lines, line)
		}
	}
	return lines
}

func logDuration(t *testing.T, line map[string]any, key string) time.Duration {
	t.Helper()
	n, ok := line[key].(json.Number)
	require.True(t, ok, "%s is a JSON number: %v", key, line[key])
	v, err := n.Int64()
	require.NoError(t, err)
	return time.Duration(v)
}

// loggedSession is a session whose JSON log is captured.
func loggedSession(t *testing.T, adapter Adapter) (*session, *recordingConn, *uploadLogs) {
	t.Helper()
	s, conn := testSession(t, adapter)
	logs := &uploadLogs{}
	s.cfg.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	return s, conn, logs
}

// waitLines waits for n lines with msg, and returns them.
func (l *uploadLogs) waitLines(t *testing.T, msg string, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		lines := l.lines(t, msg)
		if len(lines) >= n {
			require.Len(t, lines, n)
			return lines
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d %q lines, want %d", len(lines), msg, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// uploadSession is a session whose JSON log is captured, with one export of
// data held for upload. It returns the export's ID.
func uploadSession(t *testing.T, data blobs) (*session, *recordingConn, *uploadLogs, string) {
	t.Helper()
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		return consume(ctx, Export{Bundle: testBundle(), Blobs: data})
	}
	s, conn, logs := loggedSession(t, adapter)
	s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
	exportID := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t)).ExportID
	require.NotEmpty(t, exportID)
	return s, conn, logs, exportID
}

// Each uploaded blob is logged once, at info level, with its export, digest
// and size, how long it queued for a slot and how long its upload took.
func TestUploadLogged(t *testing.T) {
	data := blobs{}
	urls := map[digest.Digest]string{}
	for i := range 3 {
		value := strings.Repeat("x", i+1)
		dgst := digest.FromString(value)
		data[dgst] = value
		urls[dgst] = "put-" + dgst.String()
	}
	s, conn, logs, exportID := uploadSession(t, data)
	s.cfg.put = sending(func(_ context.Context, _ string, body io.Reader, _ int64) error {
		_, err := io.Copy(io.Discard, body)
		return err
	})
	s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{ExportID: exportID, URLs: urls}))
	require.Len(t, decode[protocol.Uploaded](t, conn.next(t)).Done, len(data))
	lines := logs.lines(t, "remote cache blob uploaded")
	require.Len(t, lines, len(data))
	seen := map[digest.Digest]bool{}
	for _, line := range lines {
		require.Equal(t, "INFO", line["level"])
		require.Equal(t, exportID, line["export"])
		dgst := digest.Digest(line["digest"].(string))
		value, ok := data[dgst]
		require.True(t, ok, "a requested digest: %s", dgst)
		require.False(t, seen[dgst], "one line per blob")
		seen[dgst] = true
		require.Equal(t, json.Number(fmt.Sprint(len(value))), line["bytes"])
		require.Equal(t, "ok", line["outcome"])
		require.GreaterOrEqual(t, logDuration(t, line, "queued"), time.Duration(0))
		require.GreaterOrEqual(t, logDuration(t, line, "duration"), time.Duration(0))
		require.NotContains(t, line, "error")
	}
}

// A blob that waits for an upload slot logs the wait: with every slot held,
// the blobs past UploadConcurrency queue until the held uploads end, and the
// others do not. The bounds are the observed intervals: a free slot is taken
// before the slots fill, and a held one after the release.
func TestUploadLoggedQueued(t *testing.T) {
	const hold = 200 * time.Millisecond
	data := blobs{}
	urls := map[digest.Digest]string{}
	for i := range UploadConcurrency + 2 {
		dgst := digest.FromString(fmt.Sprint(i))
		data[dgst] = fmt.Sprint(i)
		urls[dgst] = "put-" + dgst.String()
	}
	s, conn, logs, exportID := uploadSession(t, data)
	var (
		running     atomic.Int64
		release     = make(chan struct{})
		reached     = make(chan struct{})
		once        sync.Once
		releaseOnce sync.Once
	)
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseAll)
	s.cfg.put = sending(func(context.Context, string, io.Reader, int64) error {
		if running.Add(1) == UploadConcurrency {
			once.Do(func() { close(reached) })
		}
		<-release
		return nil
	})
	dispatched := time.Now()
	s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{ExportID: exportID, URLs: urls}))
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the uploads never filled the slots")
	}
	filled := time.Since(dispatched)
	time.Sleep(hold)
	releaseAll()
	require.Len(t, decode[protocol.Uploaded](t, conn.next(t)).Done, len(data))
	lines := logs.lines(t, "remote cache blob uploaded")
	require.Len(t, lines, len(data))
	var queued []time.Duration
	for _, line := range lines {
		queued = append(queued, logDuration(t, line, "queued"))
	}
	slices.Sort(queued)
	for _, q := range queued[:UploadConcurrency] {
		require.LessOrEqual(t, q, filled, "a free slot is taken before the slots fill")
	}
	for _, q := range queued[UploadConcurrency:] {
		require.GreaterOrEqual(t, q, hold, "the extra blobs waited for the held slots")
	}
}

// A failed upload is logged at warn level with its error, which never names
// the signed address.
func TestUploadLoggedFailure(t *testing.T) {
	dgst := digest.FromString("one")
	s, conn, logs, exportID := uploadSession(t, blobs{dgst: "one"})
	s.cfg.put = httpPut(&http.Client{Transport: failingTransport{}}, time.Minute, time.Minute, noLog)
	address := "https://blobs.example/put?X-Amz-Signature=secret"
	s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{ExportID: exportID, URLs: map[digest.Digest]string{dgst: address}}))
	require.Len(t, decode[protocol.Uploaded](t, conn.next(t)).Failed, 1)
	lines := logs.lines(t, "remote cache blob uploaded")
	require.Len(t, lines, 1)
	line := lines[0]
	require.Equal(t, "WARN", line["level"])
	require.Equal(t, "error", line["outcome"])
	require.Equal(t, dgst.String(), line["digest"])
	require.Equal(t, json.Number("3"), line["bytes"])
	require.Contains(t, line["error"], "connection refused")
	require.NotContains(t, logs.String(), "X-Amz-Signature=secret")
	require.NotContains(t, logs.String(), "blobs.example")
}

// Each export logs one line when its chains are released: what it waited
// for, what it uploaded and how it ended. The waits are a slot, then the
// service's upload after the bundle is sent; the chains are held over both
// and the upload.
func TestExportEndedLogged(t *testing.T) {
	d1, d2 := digest.FromString("first"), digest.FromString("second")
	exportOf := func(data blobs) func(context.Context, protocol.Export, func(context.Context, Export) error) error {
		return func(ctx context.Context, _ protocol.Export, consume func(context.Context, Export) error) error {
			return consume(ctx, Export{Bundle: testBundle(), Blobs: data})
		}
	}
	okPut := func(_ context.Context, _ string, body io.Reader, _ int64) error {
		_, err := io.Copy(io.Discard, body)
		return err
	}
	t.Run("uploaded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const wait = 200 * time.Millisecond
			adapter := newFakeAdapter()
			adapter.export = exportOf(blobs{d1: "first", d2: "second"})
			s, conn, logs := loggedSession(t, adapter)
			s.cfg.put = sending(okPut)
			requested := time.Now()
			s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12, 13}}))
			exportID := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t)).ExportID
			// Once the session waits for the upload, the wait has started.
			synctest.Wait()
			time.Sleep(wait)
			s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{ExportID: exportID, URLs: map[digest.Digest]string{d1: "put-1", d2: "put-2"}}))
			require.Equal(t, protocol.TypeUploaded, conn.next(t).Type)
			answered := time.Since(requested)
			line := logs.waitLines(t, "remote cache export ended", 1)[0]
			require.Equal(t, "INFO", line["level"])
			require.Equal(t, "uploaded", line["outcome"])
			require.Equal(t, exportID, line["export"])
			require.Equal(t, json.Number("7"), line["request"], "the service's request, which its record of the export carries from its start")
			require.Equal(t, json.Number("2"), line["roots"])
			require.Equal(t, json.Number("2"), line["blobs"])
			require.Equal(t, json.Number("0"), line["failed"])
			require.Equal(t, json.Number(fmt.Sprint(len("first")+len("second"))), line["bytes"])
			require.GreaterOrEqual(t, logDuration(t, line, "slot_wait"), time.Duration(0))
			require.GreaterOrEqual(t, logDuration(t, line, "upload_wait"), wait)
			require.LessOrEqual(t, logDuration(t, line, "upload_wait"), answered)
			require.GreaterOrEqual(t, logDuration(t, line, "held"), logDuration(t, line, "upload_wait")+logDuration(t, line, "upload"))
			require.NotContains(t, line, "error")
		})
	})
	t.Run("no bundle", func(t *testing.T) {
		adapter := newFakeAdapter()
		adapter.export = func(ctx context.Context, _ protocol.Export, consume func(context.Context, Export) error) error {
			return consume(ctx, Export{Skipped: []protocol.SkippedRoot{{Number: 12, Reason: protocol.SkipGone}}})
		}
		s, conn, logs := loggedSession(t, adapter)
		s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
		require.Empty(t, decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t)).ExportID)
		line := logs.waitLines(t, "remote cache export ended", 1)[0]
		require.Equal(t, "no_bundle", line["outcome"])
		require.Equal(t, "", line["export"])
		require.Zero(t, logDuration(t, line, "upload_wait"))
		require.Equal(t, json.Number("0"), line["blobs"])
	})
	t.Run("empty", func(t *testing.T) {
		adapter := newFakeAdapter()
		adapter.export = exportOf(blobs{d1: "first"})
		s, conn, logs := loggedSession(t, adapter)
		s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
		exportID := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t)).ExportID
		s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{ExportID: exportID, URLs: map[digest.Digest]string{}}))
		require.Equal(t, protocol.TypeUploaded, conn.next(t).Type)
		line := logs.waitLines(t, "remote cache export ended", 1)[0]
		require.Equal(t, "empty", line["outcome"], "the service asked for no blobs")
		require.Equal(t, json.Number("0"), line["blobs"])
	})
	t.Run("connection dropped", func(t *testing.T) {
		adapter := newFakeAdapter()
		adapter.export = exportOf(blobs{})
		s, conn, logs := loggedSession(t, adapter)
		s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
		exportID := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t)).ExportID
		s.cancel(errors.New("connection dropped"))
		line := logs.waitLines(t, "remote cache export ended", 1)[0]
		require.Equal(t, "INFO", line["level"])
		require.Equal(t, "canceled", line["outcome"])
		require.Equal(t, exportID, line["export"])
		require.Equal(t, "connection dropped", line["error"])
	})
	t.Run("uploaded, then the session ended", func(t *testing.T) {
		adapter := newFakeAdapter()
		adapter.export = func(ctx context.Context, _ protocol.Export, consume func(context.Context, Export) error) error {
			err := consume(ctx, Export{Bundle: testBundle(), Blobs: blobs{d1: "first"}})
			// The chains are released after the session ends.
			<-ctx.Done()
			return err
		}
		s, conn, logs := loggedSession(t, adapter)
		s.cfg.put = sending(okPut)
		s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
		exportID := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t)).ExportID
		s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{ExportID: exportID, URLs: map[digest.Digest]string{d1: "put-1"}}))
		require.Equal(t, protocol.TypeUploaded, conn.next(t).Type)
		s.cancel(errors.New("session ended"))
		line := logs.waitLines(t, "remote cache export ended", 1)[0]
		require.Equal(t, "uploaded", line["outcome"], "an export that succeeded is not canceled by a later end")
		require.NotContains(t, line, "error")
	})
	t.Run("uploaded, then the session ended at once", func(t *testing.T) {
		// The session ends as the upload is answered, before the export
		// has returned: it still uploaded.
		adapter := newFakeAdapter()
		adapter.export = func(ctx context.Context, _ protocol.Export, consume func(context.Context, Export) error) error {
			err := consume(ctx, Export{Bundle: testBundle(), Blobs: blobs{d1: "first"}})
			<-ctx.Done()
			return err
		}
		s, conn, logs := loggedSession(t, adapter)
		s.cfg.put = sending(okPut)
		conn.afterWrite = func(env protocol.Envelope) {
			if env.Type == protocol.TypeUploaded {
				s.cancel(errors.New("session ended"))
			}
		}
		s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
		exportID := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t)).ExportID
		s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{ExportID: exportID, URLs: map[digest.Digest]string{d1: "put-1"}}))
		require.Equal(t, protocol.TypeUploaded, conn.next(t).Type)
		line := logs.waitLines(t, "remote cache export ended", 1)[0]
		require.Equal(t, "uploaded", line["outcome"], "an export whose upload was answered is not canceled by an end that follows at once")
		require.NotContains(t, line, "error")
	})
	t.Run("failed put", func(t *testing.T) {
		adapter := newFakeAdapter()
		adapter.export = exportOf(blobs{d1: "first"})
		s, conn, logs := loggedSession(t, adapter)
		s.cfg.put = httpPut(&http.Client{Transport: failingTransport{}}, time.Minute, time.Minute, noLog)
		s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
		exportID := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t)).ExportID
		s.dispatch(request(t, 8, protocol.TypeUpload, protocol.Upload{ExportID: exportID, URLs: map[digest.Digest]string{d1: "https://blobs.example/put?X-Amz-Signature=secret"}}))
		require.Equal(t, protocol.TypeUploaded, conn.next(t).Type)
		line := logs.waitLines(t, "remote cache export ended", 1)[0]
		require.Equal(t, "uploaded", line["outcome"], "a blob's failure is counted, not the export's")
		require.Equal(t, json.Number("1"), line["blobs"])
		require.Equal(t, json.Number("1"), line["failed"])
		require.Equal(t, json.Number("0"), line["bytes"])
		require.NotContains(t, logs.String(), "X-Amz-Signature=secret")
		require.NotContains(t, logs.String(), "blobs.example")
	})
}

// An export that waits for a slot logs the wait. The exports that find a
// free slot take it before the slots fill.
func TestExportEndedLoggedSlotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const hold = 200 * time.Millisecond
		entered := make(chan struct{}, 8)
		finish := make(chan struct{})
		adapter := newFakeAdapter()
		adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
			entered <- struct{}{}
			<-finish
			return consume(ctx, Export{Skipped: []protocol.SkippedRoot{{Number: req.Roots[0], Reason: protocol.SkipGone}}})
		}
		s, conn, logs := loggedSession(t, adapter)
		dispatched := time.Now()
		for i := range ExportsInFlight + 1 {
			s.dispatch(request(t, uint64(i+1), protocol.TypeExport, outputsExport(uint64(i+1))))
		}
		for range ExportsInFlight {
			<-entered
		}
		filled := time.Since(dispatched)
		// Once the fifth handler waits for a slot, its wait has started.
		synctest.Wait()
		time.Sleep(hold)
		close(finish)
		<-entered
		for range ExportsInFlight + 1 {
			require.Equal(t, protocol.TypeExported, conn.next(t).Type)
		}
		lines := logs.waitLines(t, "remote cache export ended", ExportsInFlight+1)
		var waits []time.Duration
		for _, line := range lines {
			waits = append(waits, logDuration(t, line, "slot_wait"))
		}
		slices.Sort(waits)
		for _, w := range waits[:ExportsInFlight] {
			require.LessOrEqual(t, w, filled, "a free slot is taken before the slots fill")
		}
		require.GreaterOrEqual(t, waits[ExportsInFlight], hold, "the fifth export waited for a slot")
	})
}

// An exported reply over the message limit is not sent: the export is
// answered "too large", its chains are released, and the connection lives.
func TestExportTooLarge(t *testing.T) {
	released := make(chan error, 1)
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		err := consume(ctx, Export{Bundle: testBundle(), Blobs: blobs{}})
		released <- err
		return err
	}
	s, conn := testSession(t, adapter)
	s.cfg.maxMessage = 64
	s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
	reply := conn.next(t)
	require.Equal(t, protocol.TypeError, reply.Type)
	require.Equal(t, uint64(7), reply.Re)
	require.Equal(t, protocol.TooLargeMessage, decode[protocol.Error](t, reply).Message)
	require.ErrorIs(t, <-released, errTooLarge)
	conn.none(t)
	require.NoError(t, s.ctx.Err(), "the connection survives")
}

// When the connection drops, an export waiting for its upload releases its
// chains at once.
func TestExportReleasedWhenTheConnectionDrops(t *testing.T) {
	released := make(chan struct{})
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		defer close(released)
		return consume(ctx, Export{Bundle: testBundle(), Blobs: blobs{}})
	}
	s, conn := testSession(t, adapter)
	s.dispatch(request(t, 7, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
	conn.next(t)
	s.cancel(errors.New("connection dropped"))
	select {
	case <-released:
	case <-time.After(10 * time.Second):
		t.Fatal("the chains were not released")
	}
}

// At most ExportsInFlight exports run at once; the next waits for a slot.
func TestExportsInFlight(t *testing.T) {
	entered := make(chan struct{}, 8)
	finish := make(chan struct{})
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		entered <- struct{}{}
		<-finish
		return consume(ctx, Export{Skipped: []protocol.SkippedRoot{{Number: req.Roots[0], Reason: protocol.SkipGone}}})
	}
	s, conn := testSession(t, adapter)
	for i := range ExportsInFlight + 1 {
		s.dispatch(request(t, uint64(i+1), protocol.TypeExport, outputsExport(uint64(i+1))))
	}
	for range ExportsInFlight {
		<-entered
	}
	select {
	case <-entered:
		t.Fatal("an export beyond the limit started")
	case <-time.After(50 * time.Millisecond):
	}
	close(finish)
	<-entered
	for range ExportsInFlight + 1 {
		require.Equal(t, protocol.TypeExported, conn.next(t).Type)
	}
}

// outputsExport asks for root and one of its outputs.
func outputsExport(root uint64) protocol.Export {
	return protocol.Export{Roots: []uint64{root}, Outputs: []protocol.ExportOutput{{Number: root}}}
}

// An export that selects no outputs doesn't wait for the slots the exports
// that select outputs hold; while they hold them all, at most
// RecordsExportsInFlight such exports run at once.
func TestRecordsExportHasItsOwnSlots(t *testing.T) {
	entered := make(chan uint64, 8)
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		entered <- req.Roots[0]
		if len(req.Outputs) > 0 || req.Roots[0] == 20 {
			<-finish
		}
		return consume(ctx, Export{Skipped: []protocol.SkippedRoot{{Number: req.Roots[0], Reason: protocol.SkipGone}}})
	}
	s, conn := testSession(t, adapter)
	// Release the held exports however the test ends, before the session's
	// cleanup waits for them.
	t.Cleanup(release)
	for i := range ExportsInFlight {
		s.dispatch(request(t, uint64(i+1), protocol.TypeExport, outputsExport(uint64(i+1))))
	}
	for range ExportsInFlight {
		<-entered
	}
	// Every slot for exports that select outputs is held: one that selects
	// none still runs.
	s.dispatch(request(t, 10, protocol.TypeExport, protocol.Export{Roots: []uint64{10}}))
	select {
	case root := <-entered:
		require.Equal(t, uint64(10), root)
	case <-time.After(10 * time.Second):
		t.Fatal("an export that selects no outputs waited for the other exports' slots")
	}
	require.Equal(t, uint64(10), decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t)).Skipped[0].Number)

	// One that holds its slot makes the next that selects none wait.
	s.dispatch(request(t, 20, protocol.TypeExport, protocol.Export{Roots: []uint64{20}}))
	require.Equal(t, uint64(20), <-entered)
	s.dispatch(request(t, 21, protocol.TypeExport, protocol.Export{Roots: []uint64{21}}))
	select {
	case root := <-entered:
		t.Fatalf("export %d ran beyond RecordsExportsInFlight", root)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	require.Equal(t, uint64(21), <-entered)
	for range ExportsInFlight + 2 {
		require.Equal(t, protocol.TypeExported, conn.next(t).Type)
	}
}

// With its own slots taken, an export that selects no outputs takes a free
// slot of the exports that select outputs, within the protocol's bounds:
// the engine runs at once as many exports as those bounds allow.
func TestRecordsExportTakesAFreeSlot(t *testing.T) {
	const slots = RecordsExportsInFlight + ExportsInFlight
	entered := make(chan uint64, slots+1)
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		entered <- req.Roots[0]
		<-finish
		return consume(ctx, Export{Skipped: []protocol.SkippedRoot{{Number: req.Roots[0], Reason: protocol.SkipGone}}})
	}
	s, conn := testSession(t, adapter)
	t.Cleanup(release)
	for i := range slots {
		s.dispatch(request(t, uint64(i+1), protocol.TypeExport, protocol.Export{Roots: []uint64{uint64(i + 1)}}))
	}
	for range slots {
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("an export that selects no outputs waited with a slot free")
		}
	}
	// Every slot is held: the next export waits, whatever it selects.
	s.dispatch(request(t, slots+1, protocol.TypeExport, outputsExport(slots+1)))
	select {
	case root := <-entered:
		t.Fatalf("export %d ran beyond the engine's slots", root)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	require.Equal(t, uint64(slots+1), <-entered)
	for range slots + 1 {
		require.Equal(t, protocol.TypeExported, conn.next(t).Type)
	}
}

// The engine runs at once every export the protocol's bounds allow, whatever
// order they end in: at most ExportsInFlight that select outputs, and
// RecordsExportsInFlight more that select none.
func TestExportSlotsKeepTheProtocolBounds(t *testing.T) {
	entered := make(chan uint64, 8)
	var mu sync.Mutex
	finish := map[uint64]chan struct{}{}
	held := func(root uint64) chan struct{} {
		mu.Lock()
		defer mu.Unlock()
		if finish[root] == nil {
			finish[root] = make(chan struct{})
		}
		return finish[root]
	}
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, req protocol.Export, consume func(context.Context, Export) error) error {
		entered <- req.Roots[0]
		<-held(req.Roots[0])
		return consume(ctx, Export{Skipped: []protocol.SkippedRoot{{Number: req.Roots[0], Reason: protocol.SkipGone}}})
	}
	s, conn := testSession(t, adapter)
	t.Cleanup(func() {
		for root := uint64(1); root <= 6; root++ {
			select {
			case <-held(root):
			default:
				close(held(root))
			}
		}
	})
	enter := func(root uint64) {
		t.Helper()
		select {
		case got := <-entered:
			require.Equal(t, root, got)
		case <-time.After(10 * time.Second):
			t.Fatalf("export %d waited for a free slot", root)
		}
	}
	// Records only, on one of the ExportsInFlight slots; three that select
	// outputs; records only, on the slot for records.
	s.dispatch(request(t, 1, protocol.TypeExport, protocol.Export{Roots: []uint64{1}}))
	enter(1)
	for root := uint64(2); root <= 4; root++ {
		s.dispatch(request(t, root, protocol.TypeExport, outputsExport(root)))
		enter(root)
	}
	s.dispatch(request(t, 5, protocol.TypeExport, protocol.Export{Roots: []uint64{5}}))
	enter(5)
	// The first ends: the service sends another that selects outputs.
	close(held(1))
	require.Equal(t, uint64(1), decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t)).Skipped[0].Number)
	s.dispatch(request(t, 6, protocol.TypeExport, outputsExport(6)))
	enter(6)
}

// A merge is answered merged, or with an error reply when it fails.
func TestMerge(t *testing.T) {
	adapter := newFakeAdapter()
	adapter.merge = func(_ context.Context, req protocol.Merge[dagql.PersistedRecord]) (protocol.Merged, error) {
		if len(req.Bundle.Roots) == 0 {
			return protocol.Merged{}, errors.New("empty bundle")
		}
		return protocol.Merged{Generation: 3, EngineTime: 42, Values: []protocol.MergedValue{{Ordinal: 1, Number: 40}}, Retained: []protocol.RetainedRoot{{Ordinal: 1}}}, nil
	}
	s, conn := testSession(t, adapter)
	s.dispatch(request(t, 7, protocol.TypeMerge, protocol.Merge[dagql.PersistedRecord]{Bundle: *testBundle()}))
	reply := conn.next(t)
	require.Equal(t, protocol.TypeMerged, reply.Type)
	require.Equal(t, uint64(7), reply.Re)
	require.Equal(t, uint64(40), decode[protocol.Merged](t, reply).Values[0].Number)

	s.dispatch(request(t, 8, protocol.TypeMerge, protocol.Merge[dagql.PersistedRecord]{}))
	reply = conn.next(t)
	require.Equal(t, protocol.TypeError, reply.Type)
	require.Equal(t, uint64(8), reply.Re)
	require.Equal(t, "empty bundle", decode[protocol.Error](t, reply).Message)
}

// An offer is answered offered, or with an error reply when it fails.
func TestOffer(t *testing.T) {
	adapter := newFakeAdapter()
	adapter.offer = func(_ context.Context, req protocol.Offer) (protocol.Offered, error) {
		if len(req.Items) == 0 {
			return protocol.Offered{}, errors.New("no items")
		}
		return protocol.Offered{Items: []protocol.OfferedItem{{Number: req.Items[0].Number, Gone: true}}}, nil
	}
	s, conn := testSession(t, adapter)
	s.dispatch(request(t, 7, protocol.TypeOffer, protocol.Offer{Items: []protocol.OfferItem{{Number: 40}}}))
	reply := conn.next(t)
	require.Equal(t, protocol.TypeOffered, reply.Type)
	require.True(t, decode[protocol.Offered](t, reply).Items[0].Gone)

	s.dispatch(request(t, 8, protocol.TypeOffer, protocol.Offer{}))
	reply = conn.next(t)
	require.Equal(t, protocol.TypeError, reply.Type)
	require.Equal(t, "no items", decode[protocol.Error](t, reply).Message)
}

// The copies of the cache volumes the service sends go to the adapter, with the
// session's downloader, and the engine answers at once.
func TestFillVolumes(t *testing.T) {
	adapter := newFakeAdapter()
	got := make(chan []protocol.VolumeCopy, 1)
	adapter.fillVolumes = func(copies []protocol.VolumeCopy, get VolumeGetter) {
		require.NotNil(t, get)
		got <- copies
	}
	s, conn := testSession(t, adapter)
	copies := []protocol.VolumeCopy{{
		Volume:  protocol.VolumeName{Namespace: "ns", Key: "go-build", Sharing: "SHARED", Platform: "linux/amd64"},
		Objects: []protocol.VolumeObject{{Digest: digest.FromString("manifest"), Size: 30, Address: &dagql.BlobAddress{URL: "https://store.example/manifest"}}},
		From:    "a run",
	}}
	s.dispatch(request(t, 7, protocol.TypeFillVolumes, protocol.FillVolumes{Copies: copies}))
	reply := conn.next(t)
	require.Equal(t, protocol.TypeFillingVolumes, reply.Type)
	require.Equal(t, uint64(7), reply.Re)
	require.Equal(t, copies, <-got)

	s.dispatch(protocol.Envelope{ID: 8, Type: protocol.TypeFillVolumes, Body: json.RawMessage(`{"copies": 3}`)})
	reply = conn.next(t)
	require.Equal(t, protocol.TypeError, reply.Type, "a request the engine can't read is answered with an error")
}

// A request the engine does not serve is answered with an error reply.
func TestUnexpectedRequest(t *testing.T) {
	s, conn := testSession(t, newFakeAdapter())
	s.dispatch(request(t, 7, protocol.TypeRenew, protocol.Renew{}))
	reply := conn.next(t)
	require.Equal(t, protocol.TypeError, reply.Type)
	require.Equal(t, uint64(7), reply.Re)
}

func (a *fakeAdapter) renewalRequest(deadline time.Duration) *dagql.RenewalRequest {
	done := make(chan struct{})
	a.dones.Store(dagql.RenewalRequestID{Sequence: 1}, done)
	return &dagql.RenewalRequest{
		ID:         dagql.RenewalRequestID{Sequence: 1},
		Chain:      digest.FromString("chain"),
		RenewalKey: "12/fs",
		NeededBlob: digest.FromString("blob"),
		Packs:      map[digest.Digest]digest.Digest{digest.FromString("blob"): digest.FromString("pack")},
		Deadline:   time.Now().Add(deadline),
		Done:       done,
	}
}

// A read that needs fresh addresses gets the service's, or unavailable when
// the service has none, errs, or does not answer within the read's deadline.
// The request that failed is logged, with the renewal key and the blob the
// read needed and nothing else; an answer that the service has none is not.
func TestRenewal(t *testing.T) {
	blob := digest.FromString("blob")
	for _, tc := range []struct {
		name     string
		deadline time.Duration
		answer   func(t *testing.T, renew protocol.Envelope) *protocol.Envelope
		want     dagql.RenewalReply
		failedAs string
	}{
		{
			name:     "renewed",
			deadline: 10 * time.Second,
			answer: func(t *testing.T, renew protocol.Envelope) *protocol.Envelope {
				env, err := protocol.NewEnvelope(1, renew.ID, protocol.TypeRenewed, protocol.Renewed{Addresses: map[digest.Digest]dagql.BlobAddress{blob: {URL: "get", ExpiresAtUnix: 9}}})
				require.NoError(t, err)
				return &env
			},
			want: dagql.RenewalReply{Addresses: map[digest.Digest]dagql.BlobAddress{blob: {URL: "get", ExpiresAtUnix: 9}}},
		},
		{
			name:     "unavailable",
			deadline: 10 * time.Second,
			answer: func(t *testing.T, renew protocol.Envelope) *protocol.Envelope {
				env, err := protocol.NewEnvelope(1, renew.ID, protocol.TypeRenewed, protocol.Renewed{Unavailable: true})
				require.NoError(t, err)
				return &env
			},
			want: dagql.RenewalReply{Unavailable: true},
		},
		{
			name:     "error",
			deadline: 10 * time.Second,
			answer: func(t *testing.T, renew protocol.Envelope) *protocol.Envelope {
				env, err := protocol.NewEnvelope(1, renew.ID, protocol.TypeError, protocol.Error{Message: "no"})
				require.NoError(t, err)
				return &env
			},
			want:     dagql.RenewalReply{Unavailable: true},
			failedAs: "renew: no",
		},
		{
			name:     "wrong reply type",
			deadline: 10 * time.Second,
			answer: func(t *testing.T, renew protocol.Envelope) *protocol.Envelope {
				env, err := protocol.NewEnvelope(1, renew.ID, protocol.TypeMerged, protocol.Merged{})
				require.NoError(t, err)
				return &env
			},
			want:     dagql.RenewalReply{Unavailable: true},
			failedAs: "unexpected reply type",
		},
		{
			name:     "deadline",
			deadline: 20 * time.Millisecond,
			answer:   func(*testing.T, protocol.Envelope) *protocol.Envelope { return nil },
			want:     dagql.RenewalReply{Unavailable: true},
			failedAs: "deadline exceeded",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := newFakeAdapter()
			s, conn, logs := loggedSession(t, adapter)
			s.go_(s.renewals)
			req := adapter.renewalRequest(tc.deadline)
			adapter.renewals <- req
			renew := conn.next(t)
			require.Equal(t, protocol.TypeRenew, renew.Type)
			require.Equal(t, protocol.Renew{RenewalKey: "12/fs", NeededBlob: req.NeededBlob, Packs: req.Packs}, decode[protocol.Renew](t, renew))
			if env := tc.answer(t, renew); env != nil {
				s.dispatch(*env)
			}
			reply := <-adapter.replies
			tc.want.ID, tc.want.Chain = req.ID, req.Chain
			require.Equal(t, tc.want, reply)

			// The line follows the reply: closing the session waits for it.
			s.close()
			failed := logs.lines(t, "remote cache: renew failed")
			if tc.failedAs == "" {
				require.Empty(t, failed)
				return
			}
			require.Len(t, failed, 1)
			line := failed[0]
			require.Equal(t, "WARN", line["level"])
			require.Equal(t, "12/fs", line["renewal_key"])
			require.Equal(t, req.NeededBlob.String(), line["needed_blob"])
			require.Contains(t, line["error"], tc.failedAs)
			var keys []string
			for key := range line {
				keys = append(keys, key)
			}
			require.ElementsMatch(t, []string{"time", "level", "msg", "renewal_key", "needed_blob", "error"}, keys, "the line holds no address")
		})
	}
}

// queuedWriterConn has one writer at a time, and a writer waiting for it can
// give up on its own context without touching the connection, as
// coder/websocket's writer lock does.
type queuedWriterConn struct {
	*recordingConn
	writeSlot chan struct{}
}

func (c *queuedWriterConn) Write(ctx context.Context, msg protocol.Message) error {
	select {
	case c.writeSlot <- struct{}{}:
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	defer func() { <-c.writeSlot }()
	return c.recordingConn.Write(ctx, msg)
}

// A renewal whose read gives up while another message holds the writer fails
// alone: the read gets "unavailable", and the connection and its other
// requests go on.
func TestRenewalTimingOutBehindTheWriterKeepsTheSession(t *testing.T) {
	adapter := newFakeAdapter()
	adapter.merge = func(context.Context, protocol.Merge[dagql.PersistedRecord]) (protocol.Merged, error) {
		return protocol.Merged{Generation: 3}, nil
	}
	conn := &queuedWriterConn{recordingConn: newRecordingConn(), writeSlot: make(chan struct{}, 1)}
	s := newSession(t.Context(), conn, adapter, newSettings(Config{}))
	t.Cleanup(s.close)
	// A large reply has the connection's writer.
	conn.writeSlot <- struct{}{}
	s.go_(s.renewals)
	adapter.renewals <- adapter.renewalRequest(20 * time.Millisecond)
	select {
	case reply := <-adapter.replies:
		require.True(t, reply.Unavailable)
	case <-time.After(10 * time.Second):
		t.Fatal("the renewal did not give up")
	}
	<-conn.writeSlot
	require.NoError(t, s.ctx.Err(), "the connection survives the renewal's timeout")
	s.dispatch(request(t, 7, protocol.TypeMerge, protocol.Merge[dagql.PersistedRecord]{Bundle: *testBundle()}))
	reply := conn.next(t)
	require.Equal(t, protocol.TypeMerged, reply.Type, "other requests go on")
}

// When the connection drops, the engine's requests in flight fail at once.
func TestRequestsFailWhenTheConnectionDrops(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn, logs := loggedSession(t, adapter)
	s.go_(s.renewals)
	adapter.renewals <- adapter.renewalRequest(time.Minute)
	conn.next(t)
	s.cancel(errors.New("connection dropped"))
	select {
	case reply := <-adapter.replies:
		require.True(t, reply.Unavailable)
	case <-time.After(10 * time.Second):
		t.Fatal("the renewal did not fail")
	}
	s.close()
	require.Empty(t, logs.lines(t, "remote cache: renew failed"), "a session that ended is not logged as the service failing")
}

// A read that gives up before its deadline, as one does when the value it
// reads is no longer needed, leaves no log line: the service did not fail.
func TestRenewalGivenUpByTheReadIsNotLogged(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn, logs := loggedSession(t, adapter)
	s.go_(s.renewals)
	req := adapter.renewalRequest(time.Minute)
	adapter.renewals <- req
	conn.next(t)
	adapter.closeDone(req.ID)
	select {
	case reply := <-adapter.replies:
		require.True(t, reply.Unavailable)
	case <-time.After(10 * time.Second):
		t.Fatal("the renewal did not give up")
	}
	s.close()
	require.Empty(t, logs.lines(t, "remote cache: renew failed"))
}

// A read whose timer ends it at its deadline, which can be before the
// request's own context times out, is a deadline that passed: the line is
// logged, as a timeout and not as a cancellation.
func TestRenewalEndedByTheReadAtItsDeadlineIsLogged(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn, logs := loggedSession(t, adapter)
	s.go_(s.renewals)
	req := adapter.renewalRequest(100 * time.Millisecond)
	time.AfterFunc(time.Until(req.Deadline), func() { adapter.closeDone(req.ID) })
	adapter.renewals <- req
	conn.next(t)
	select {
	case reply := <-adapter.replies:
		require.True(t, reply.Unavailable)
	case <-time.After(10 * time.Second):
		t.Fatal("the renewal did not end")
	}
	s.close()
	lines := logs.lines(t, "remote cache: renew failed")
	require.Len(t, lines, 1)
	require.Contains(t, lines[0]["error"], "deadline exceeded")
}

// What a failed renewal logs is the service's failure: not a session that
// ended, and not a read that left before its deadline.
func TestRenewFailureToLog(t *testing.T) {
	failure := errors.New("renew: no")
	for _, tc := range []struct {
		name         string
		deadline     time.Duration // from now, negative once it has passed
		doneClosed   bool
		sessionEnded bool
		err          error
		want         error // nil when nothing is logged
	}{
		{name: "the service failed", deadline: time.Minute, err: failure, want: failure},
		{name: "the request timed out", deadline: -time.Millisecond, err: context.DeadlineExceeded, want: context.DeadlineExceeded},
		{name: "the read left before its deadline", deadline: time.Minute, doneClosed: true, err: context.Canceled},
		{name: "the read's timer ended the request at its deadline", deadline: -time.Millisecond, doneClosed: true, err: context.Canceled, want: context.DeadlineExceeded},
		{name: "the service failed as the deadline passed", deadline: -time.Millisecond, doneClosed: true, err: failure, want: failure},
		{name: "the session ended", deadline: time.Minute, sessionEnded: true, err: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := newFakeAdapter()
			s, _ := testSession(t, adapter)
			req := adapter.renewalRequest(tc.deadline)
			if tc.doneClosed {
				adapter.closeDone(req.ID)
			}
			if tc.sessionEnded {
				s.cancel(errConnectionClosed)
			}
			require.Equal(t, tc.want, s.renewFailureToLog(req, tc.err))
		})
	}
}

// blockingHandler holds every record in Handle until release closes, as the
// engine's log holds a warning until it is written.
type blockingHandler struct {
	slog.Handler
	entered chan struct{}
	release chan struct{}
}

func (h *blockingHandler) Handle(ctx context.Context, r slog.Record) error {
	h.entered <- struct{}{}
	<-h.release
	return h.Handler.Handle(ctx, r)
}

// The line for a failed renewal is logged after the read has its reply: the
// engine's log waits for a warning to be written, and the read waits for the
// reply, which a log that is slow to write must not hold up.
func TestRenewalReplyDoesNotWaitForItsLogLine(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn := testSession(t, adapter)
	logs := &uploadLogs{}
	handler := &blockingHandler{Handler: slog.NewJSONHandler(logs, nil), entered: make(chan struct{}, 1), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(handler.release) })
	t.Cleanup(release)
	s.cfg.Logger = slog.New(handler)
	s.go_(s.renewals)
	adapter.renewals <- adapter.renewalRequest(time.Minute)
	renew := conn.next(t)
	env, err := protocol.NewEnvelope(1, renew.ID, protocol.TypeError, protocol.Error{Message: "no"})
	require.NoError(t, err)
	s.dispatch(env)
	select {
	case reply := <-adapter.replies:
		require.True(t, reply.Unavailable)
	case <-time.After(10 * time.Second):
		t.Fatal("the reply waited for the log line")
	}
	<-handler.entered
	release()
	logs.waitLines(t, "remote cache: renew failed", 1)
}

// Run returns promptly when cancelled, while it waits to reconnect and while
// it serves a connection, and closes the connection without waiting.
func TestRunReturnsWhenCancelled(t *testing.T) {
	t.Run("reconnecting", func(t *testing.T) {
		cfg := newSettings(Config{})
		dials := make(chan struct{}, 8)
		cfg.dial = func(context.Context) (wsConn, error) {
			dials <- struct{}{}
			return nil, errors.New("refused")
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- cfg.run(ctx, newFakeAdapter()) }()
		<-dials
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return")
		}
	})
	t.Run("serving", func(t *testing.T) {
		cfg := newSettings(Config{})
		conn := newRecordingConn()
		cfg.dial = func(context.Context) (wsConn, error) { return conn, nil }
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- cfg.run(ctx, newFakeAdapter()) }()
		conn.next(t)
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return")
		}
		require.True(t, conn.closed.Load())
	})
	// Run cancels the adapter's operations in flight and returns once they
	// do, however long the service would have taken.
	serving := func(t *testing.T, adapter *fakeAdapter, req protocol.Envelope, entered <-chan struct{}) {
		t.Helper()
		cfg := newSettings(Config{})
		conn := newServiceConn()
		cfg.dial = func(context.Context) (wsConn, error) { return conn, nil }
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- cfg.run(ctx, adapter) }()
		hello := conn.next(t)
		conn.send(t, protocol.Envelope{ID: 1, Re: hello.ID, Type: protocol.TypeWelcome, Body: json.RawMessage(`{}`)})
		conn.send(t, req)
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the request never reached the adapter")
		}
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return")
		}
	}
	t.Run("mid-merge", func(t *testing.T) {
		adapter := newFakeAdapter()
		entered, returned := make(chan struct{}), make(chan error, 1)
		adapter.merge = func(ctx context.Context, _ protocol.Merge[dagql.PersistedRecord]) (protocol.Merged, error) {
			close(entered)
			<-ctx.Done()
			returned <- context.Cause(ctx)
			return protocol.Merged{}, context.Cause(ctx)
		}
		serving(t, adapter, request(t, 2, protocol.TypeMerge, protocol.Merge[dagql.PersistedRecord]{}), entered)
		require.Error(t, <-returned, "the merge's context was cancelled")
	})
	t.Run("mid-export", func(t *testing.T) {
		adapter := newFakeAdapter()
		entered, returned := make(chan struct{}), make(chan error, 1)
		adapter.export = func(ctx context.Context, _ protocol.Export, consume func(context.Context, Export) error) error {
			close(entered)
			// consume sends exported and waits for the service's upload.
			err := consume(ctx, Export{Bundle: testBundle(), Blobs: blobs{}})
			returned <- err
			return err
		}
		serving(t, adapter, request(t, 2, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}), entered)
		require.Error(t, <-returned, "the wait for the upload ended, and the chains were released")
	})
}

// sending is s.cfg.put for a fake that takes the body.
func sending(fake func(context.Context, string, io.Reader, int64) error) func(context.Context, string, uploadSource) (string, error) {
	return func(ctx context.Context, address string, open uploadSource) (string, error) {
		body, size, err := open()
		if err != nil {
			return "", err
		}
		defer body.Close()
		return "", fake(ctx, address, body, size)
	}
}

// once is an uploadSource over body, for a PUT with one attempt.
func once(body io.Reader, size int64) uploadSource {
	return func() (io.ReadCloser, int64, error) {
		return io.NopCloser(body), size, nil
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection refused")
}

// An upload's error names the blob's failure, never the signed address.
func TestHTTPPutHidesTheAddress(t *testing.T) {
	put := httpPut(&http.Client{Transport: failingTransport{}}, time.Minute, time.Minute, noLog)
	_, err := put(t.Context(), "https://blobs.example/put?X-Amz-Signature=secret", once(bytes.NewReader(nil), 0))
	require.Error(t, err)
	require.NotContains(t, err.Error(), "secret")
}

// lookupSession is a session that serves lookups, with its lookup loop
// started.
func lookupSession(t *testing.T, adapter *fakeAdapter) (*session, *recordingConn) {
	t.Helper()
	conn := newRecordingConn()
	return lookupSessionOn(t, adapter, conn), conn
}

func lookupSessionOn(t *testing.T, adapter *fakeAdapter, conn wsConn) *session {
	t.Helper()
	cfg := newSettings(Config{Lookups: true})
	s := newSession(t.Context(), conn, adapter, cfg)
	t.Cleanup(s.close)
	s.go_(s.lookups)
	require.True(t, within(t, adapter.lookups), "the session starts lookups")
	return s
}

func within[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting")
		panic("unreachable")
	}
}

func lookupMisses(n int) []dagql.RemoteMiss {
	misses := make([]dagql.RemoteMiss, n)
	for i := range misses {
		misses[i] = dagql.RemoteMiss{Recipe: digest.FromString(fmt.Sprint("recipe", i)), Field: "withExec"}
	}
	misses[0].Extra = []digest.Digest{digest.FromString("extra")}
	return misses
}

// answerLookup answers the next lookup the engine sends.
func answerLookup(t *testing.T, s *session, conn *recordingConn, answer protocol.LookedUp) protocol.Lookup {
	t.Helper()
	env := conn.next(t)
	require.Equal(t, protocol.TypeLookup, env.Type)
	reply, err := protocol.NewEnvelope(900+env.ID, env.ID, protocol.TypeLookedUp, answer)
	require.NoError(t, err)
	s.dispatch(reply)
	return decode[protocol.Lookup](t, env)
}

// The engine sends its cache's misses as a lookup, by recipe, extra digests
// and field, at most LookupMisses at once, and stops lookups when its
// session ends.
func TestLookup(t *testing.T) {
	adapter := newFakeAdapter()
	s, conn := lookupSession(t, adapter)
	misses := lookupMisses(6)
	adapter.misses <- misses
	sent := answerLookup(t, s, conn, protocol.LookedUp{Misses: []protocol.LookedUpMiss{
		{Status: protocol.LookupDeferred},
		{Status: protocol.LookupDeferred},
		{Status: protocol.LookupDeferred},
		{Status: protocol.LookupDeferred},
		{Status: protocol.LookupNotStored},
		{Status: protocol.LookupUnknown},
	}})
	require.Equal(t, int64(protocol.LookupMisses), adapter.takeLimit.Load())
	require.Len(t, sent.Misses, 6)
	require.Equal(t, protocol.LookupMiss{Key: misses[0].Recipe, Extra: misses[0].Extra, Field: "withExec"}, sent.Misses[0])
	require.Equal(t, misses[5].Recipe, sent.Misses[5].Key)

	s.close()
	require.False(t, within(t, adapter.lookups), "the session stops lookups when it ends")
}

// liveConn is a recordingConn that writes no message whose context has
// ended.
type liveConn struct {
	*recordingConn
}

func (c liveConn) Write(ctx context.Context, msg protocol.Message) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return c.recordingConn.Write(ctx, msg)
}

// A lookup the service answers with an error has failed, and the next miss
// is asked all the same; an engine with lookups off sends none.
func TestLookupAnsweredWithAnError(t *testing.T) {
	adapter := newFakeAdapter()
	conn := liveConn{newRecordingConn()}
	s := lookupSessionOn(t, adapter, conn)
	adapter.misses <- lookupMisses(1)
	env := conn.next(t)
	require.Equal(t, protocol.TypeLookup, env.Type)
	// The lookup holds its slot until it has handled its answer, and the
	// loop holds another while it waits for the next miss.
	require.Eventually(t, func() bool { return len(s.lookupSlots) == 2 }, 10*time.Second, time.Millisecond)
	s.dispatch(protocol.Envelope{ID: 3, Re: env.ID, Type: protocol.TypeError, Body: json.RawMessage(`{"message": "too large"}`)})
	require.Eventually(t, func() bool { return len(s.lookupSlots) < 2 }, 10*time.Second, time.Millisecond, "the lookup handles its error")
	adapter.misses <- lookupMisses(1)
	require.Equal(t, protocol.TypeLookup, conn.next(t).Type, "the next miss is asked")
	require.NoError(t, s.ctx.Err(), "the connection survives")

	off := newFakeAdapter()
	s, _ = testSession(t, off)
	s.lookups()
	select {
	case <-off.lookups:
		t.Fatal("an engine with lookups off started them")
	default:
	}
}

// A merge read from the connection reaches the adapter whole, with its
// envelope's ID: one whose body comes last, as the service writes it, which
// the session decodes in one pass, and one whose body comes first, which it
// reads with json.Unmarshal and decodes as it handles the merge.
func TestMergeReadFromTheConnection(t *testing.T) {
	for _, bodyFirst := range []bool{false, true} {
		t.Run(fmt.Sprint("bodyFirst=", bodyFirst), func(t *testing.T) {
			adapter := newFakeAdapter()
			got := make(chan protocol.Merge[dagql.PersistedRecord], 1)
			adapter.merge = func(_ context.Context, req protocol.Merge[dagql.PersistedRecord]) (protocol.Merged, error) {
				got <- req
				return protocol.Merged{Generation: 3}, nil
			}
			conn := newServiceConn()
			s := newSession(t.Context(), conn, adapter, newSettings(Config{}))
			t.Cleanup(s.close)
			s.go_(s.read)
			sent := protocol.Merge[dagql.PersistedRecord]{Bundle: *testBundle(), Lookup: 5}
			env := request(t, 21, protocol.TypeMerge, sent)
			if bodyFirst {
				conn.inbound <- fmt.Appendf(nil, `{"body":%s,"id":%d,"type":%q}`, env.Body, env.ID, env.Type)
			} else {
				conn.send(t, env)
			}
			require.Equal(t, sent, within(t, got))
			require.Equal(t, uint64(21), within(t, adapter.mergeIDs))
			reply := conn.next(t)
			require.Equal(t, protocol.TypeMerged, reply.Type)
			require.Equal(t, uint64(21), reply.Re)
		})
	}
}
