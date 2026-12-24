// Package remotecache connects an engine to the remote cache service. Run
// keeps one WebSocket open to the service, answers its requests through the
// engine's Adapter, and asks it for fresh download addresses when a read of
// an offered part needs one. The engine serves from its first second whether
// or not the connection is up, and Run never waits on the service to return.
package remotecache

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/wcprof"
)

// The engine side's limits.
const (
	// ExportsInFlight is how many exports that select outputs the engine
	// works on at once.
	ExportsInFlight = 4
	// RecordsExportsInFlight is how many more exports the engine works on at
	// once, beside ExportsInFlight, that select no outputs. Such an export
	// opens no chain and diffs no layer, so it never waits behind the
	// others' layer builds, and it may also take a slot of ExportsInFlight
	// that none of those holds.
	RecordsExportsInFlight = 1
	// UploadConcurrency is how many blobs the engine uploads at once, across
	// all its exports. Most blobs are small, so a PUT's time is mostly the
	// store's per-request latency, not bytes. 16 is measured: on test-base,
	// fresh engines' runs were faster with 16 than with 8 in all four blocks,
	// by 41 to 198 s over 8 runs, with no measured cost to the seeding
	// engine's check time, memory peak or exit time.
	UploadConcurrency = 16
	// LookupsInFlight is how many lookups the engine has unanswered at once.
	LookupsInFlight = 4
	// lookupLinger is how long the engine waits, after a miss, for more
	// misses to send with it.
	lookupLinger = 25 * time.Millisecond
	// lookupTimeout bounds the wait for a lookup's answer.
	lookupTimeout = 30 * time.Second

	// Reconnection backoff: from backoffMin, doubling to backoffMax, each
	// wait moved by up to backoffJitter of itself either way. The cap is
	// short because a dial to a service that is down gets a 503 and costs
	// almost nothing, while every second the engine waits after the service
	// is back is one its check runs without the service's set restore and
	// lookups.
	backoffMin    = time.Second
	backoffMax    = 3 * time.Second
	backoffJitter = 0.2

	// helloTimeout bounds the wait for welcome after dialling.
	helloTimeout = 30 * time.Second

	// A blob upload that stalls fails, and frees its slot:
	// uploadConnectTimeout bounds the wait for a connection to the blob
	// store, uploadIdleTimeout the time the blob store then goes without
	// reading any of the body, and uploadResponseTimeout the wait for its
	// response once the body is sent. The transport bounds a dial and a TLS
	// handshake itself, but not a SOCKS5 proxy's handshake.
	uploadConnectTimeout  = time.Minute
	uploadIdleTimeout     = time.Minute
	uploadResponseTimeout = time.Minute
)

// Config configures Run.
type Config struct {
	// URL is the service's base URL; Run dials protocol.EnginePath under it.
	URL string
	// Token is the engine token, sent as the Basic username.
	Token string
	// EngineVersion and EngineName are sent in hello.
	EngineVersion string
	EngineName    string
	// Logger receives the connection's warnings and errors. Nil discards.
	Logger *slog.Logger
	// Lookups asks the service for the calls the engine's cache misses. The
	// engine always sets it; a test that serves no lookups leaves it off.
	Lookups bool
}

// RefusedError is the error of a part of a set file that the cache refused
// whole, because a held row in it names a value the cache doesn't hold. A
// refusal commits nothing, and a part is a closed bundle (every row it
// references is one of its own, or a held row the cache checks against what
// it holds), so the file's other parts still merge: a later part that names
// a record of the refused part as a held row is refused on its own.
type RefusedError struct {
	Err error
}

func (e *RefusedError) Error() string { return e.Err.Error() }

func (e *RefusedError) Unwrap() error { return e.Err }

// Adapter is the engine's side of the service's requests: its cache
// operations by entry number, and the renewal mailbox.
type Adapter interface {
	// CacheIdentity returns the engine cache's identity, "<id>@<pool>"
	// (dagql.Pool), and its generation.
	CacheIdentity() (cacheID string, generation uint64)
	// ImageEntries returns the numbers of the cache's entries its engine
	// image ships, sorted (protocol.Hello's Image).
	ImageEntries() []uint64
	// Export captures the requested roots and calls consume exactly once,
	// while the captured chains stay open. The export's Bundle is nil when no
	// root survived. The chains are released when consume returns. known are
	// the rows the service merged over this connection: an export sends
	// those as held rows.
	Export(ctx context.Context, req protocol.Export, known *dagql.KnownRows, consume func(context.Context, Export) error) error
	// Merge merges a bundle of the service's values into the cache. id is
	// the service's request ID, for logs. known are the rows the service
	// merged over this connection: the rows a committed merge lands on join
	// them, since the service holds the records it sent.
	Merge(ctx context.Context, id uint64, req protocol.Merge[dagql.PersistedRecord], known *dagql.KnownRows) (protocol.Merged, error)
	// OfferParts places offered parts on the cache's entries by number.
	OfferParts(ctx context.Context, req protocol.Offer) (protocol.Offered, error)
	// TakeRenewalRequest waits for the next read that needs fresh download
	// addresses; ReplyRenewal answers it.
	TakeRenewalRequest(ctx context.Context) (*dagql.RenewalRequest, error)
	ReplyRenewal(dagql.RenewalReply) dagql.RenewalReplyDisposition
	// CheckRestorePart checks a part of a set file for its merge, by
	// everything its merge does before it reads the cache's state
	// (dagql.Cache.CheckRestoreValues), so that a restore can check a file's
	// next part while the part before it merges.
	CheckRestorePart(part dagql.ValueBundle) (*dagql.CheckedValues, error)
	// RestorePart merges one part of a set file (protocol.Restore), as
	// CheckRestorePart checked it, into the cache, through the path Merge
	// takes, with the roots in unretained given no retention edge, and
	// returns what its commit left. The commit holds every entry it lands on
	// until the reply's Release (dagql.Cache.RestoreCheckedValues). known are
	// as for Merge: the rows the part lands on join them. source names the
	// set file, for the log of a record whose payload fails at its first use.
	// It also returns how long the part's merge waited behind the merges that
	// answer lookups before it began. A part the cache refused whole, for
	// held rows it doesn't hold, committed nothing: its error is a
	// RefusedError.
	RestorePart(ctx context.Context, part dagql.ValueBundle, checked *dagql.CheckedValues, unretained []dagql.TransferOrdinal, known *dagql.KnownRows, source string) (dagql.MergeReply, time.Duration, error)
	// PlanPartFetch plans a fetch ahead of entry number's part, or the whole
	// entry when part is empty (dagql.Cache.PlanPartFetch).
	PlanPartFetch(ctx context.Context, number uint64, part dagql.PartKey)
	// Landing marks a whole set landing on the cache, from its arrival to
	// its end, until the returned func is called (dagql.Cache.Landing).
	Landing() func()
	// CacheWork returns the cache's counts a restore's window reads at its
	// start and end (RestoreWindow).
	CacheWork() CacheWork
	// LateMisses returns the cache's lookup misses on this connection before
	// before, not returned already, whose lookup now finds one of entries,
	// by the engine's numbers (dagql.Cache.LateRemoteMisses).
	LateMisses(before time.Time, entries map[uint64]struct{}) []dagql.RemoteMiss
	// Restored records what a restore did with one file, for the engine's
	// stop event.
	Restored(RestoreReport)
	// UploadKeptByResend counts, for the engine's stop event, an upload that
	// only a second send got to the blob store: connection is the one the
	// first send had (UploadConnReused, UploadConnNew or UploadConnNone).
	UploadKeptByResend(connection string)
	// RestoresIdle reports that the connection's restores went idle: the last
	// file queued ended, or was abandoned as the connection ended. The engine
	// gives back the memory the restores held. It returns at once.
	RestoresIdle()
	// StartLookups starts queuing the cache's lookup misses for this
	// connection, with nothing asked yet, and StopLookups stops it.
	StartLookups()
	StopLookups()
	// TakeLookupMisses waits for the cache's next misses, at most limit,
	// lingering up to linger after the first for more. dropped counts the
	// misses a full queue refused since the last take.
	TakeLookupMisses(ctx context.Context, limit int, linger time.Duration) (misses []dagql.RemoteMiss, dropped uint64, err error)
	// SettleState returns the engine's side of settling with the service,
	// and a channel closed when it next changes.
	SettleState() (SettleState, <-chan struct{})
	// Settled records the service's Settled for a settle of period that
	// listed sessions.
	Settled(period uint64, sessions []protocol.SettleSession)
	// TakeReadyRoots waits until some of the roots exports left out busy can
	// be captured, and returns their numbers, for Ready.
	TakeReadyRoots(ctx context.Context) ([]uint64, error)
	// FillVolumes starts filling the engine's cache volumes from the copies
	// the service sent (protocol.FillVolumes), and returns at once: the
	// fills go on in the background, as long as the engine's integration
	// does. get downloads ranges of the copies' objects.
	FillVolumes(copies []protocol.VolumeCopy, get VolumeGetter)
	// TakeVolumeSave waits for the next copy of a cache volume the engine
	// wants the service to keep. The connection sends it, and ends the save
	// with its Done.
	TakeVolumeSave(ctx context.Context) (*VolumeSave, error)
}

// SettleState is where the engine stands in settling with the service.
type SettleState struct {
	// Period is the engine's current idle period (protocol.Open).
	Period uint64
	// Live is set while a session is live.
	Live bool
	// Sessions are the ended sessions no Settled has covered.
	Sessions []protocol.SettleSession
	// Settled is set once a Settled covered Period.
	Settled bool
	// TimedOut is set once the engine gave up waiting to settle after its
	// last session ended, until a session starts again.
	TimedOut bool
	// Claims are the sessions that started under a Dagger Cloud claim,
	// sorted by session ID (protocol.Claims): those live, and those ended
	// that no Settled has covered.
	Claims []protocol.SessionClaim
	// IdleSince is when the period's last live session ended, starting the
	// engine's bound, zero while a session is live; Bound is the bound's
	// length. The settle tells the service both (protocol.Settle).
	IdleSince time.Time
	Bound     time.Duration
}

// settling reports whether the engine should ask the service to settle:
// no session is live, and it neither settled nor gave up for its period.
func (st SettleState) settling() bool {
	return !st.Live && !st.Settled && !st.TimedOut && st.Period > 0
}

// Export is one capture, as Adapter.Export hands it to its consumer.
type Export struct {
	// Bundle is nil when no root survived.
	Bundle  *dagql.ValueBundle
	Skipped []protocol.SkippedRoot
	// Blobs reads the bundle's layer blobs for upload.
	Blobs BlobSource
	// Rows are the rows the bundle carries in full and as held rows, for
	// known once the service says whether it merged them.
	Rows dagql.ExportedRows
}

// BlobSource reads a layer blob of an export's chains.
type BlobSource interface {
	ReadBlob(ctx context.Context, dgst digest.Digest) (io.ReadCloser, int64, error)
}

// settings are Run's configuration with the limits and seams tests change,
// and what outlives a connection.
type settings struct {
	Config
	dial       func(context.Context) (wsConn, error)
	put        func(ctx context.Context, url string, open uploadSource) (keptByResend string, _ error)
	getFile    func(context.Context, protocol.SetFileSegment) ([]byte, fetchTiming, error)
	getVolume  VolumeGetter
	decode     func([]byte) (dagql.ValueBundle, error)
	peakRSS    func() int64
	maxMessage int
	jitter     func() float64
	// aheadBytes is restoreAheadBytes but in tests.
	aheadBytes int
	// probeInterval and probeTimeout are protocol.ProbeInterval and
	// protocol.ProbeTimeout but in tests.
	probeInterval time.Duration
	probeTimeout  time.Duration
	// restored are the set files this engine process merged whole.
	restored restoredFiles
}

func newSettings(cfg Config) *settings {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	s := &settings{
		Config:        cfg,
		put:           httpPut(uploadClient(uploadResponseTimeout), uploadConnectTimeout, uploadIdleTimeout, cfg.Logger),
		getFile:       getSetFile(&http.Client{}, restoreIdleTimeout),
		getVolume:     getVolumeRange(volumeClient(), volumeIdleTimeout),
		decode:        decodePart,
		peakRSS:       PeakResident,
		maxMessage:    protocol.MaxMessageBytes,
		jitter:        rand.Float64,
		aheadBytes:    restoreAheadBytes,
		probeInterval: protocol.ProbeInterval,
		probeTimeout:  protocol.ProbeTimeout,
	}
	s.dial = s.dialService
	return s
}

// Run keeps the engine connected to the service until ctx is cancelled, and
// then returns nil promptly: it closes the connection without waiting for the
// service, cancels uploads, and releases the chains held for exports.
func Run(ctx context.Context, adapter Adapter, cfg Config) error {
	// Everything the integration starts is the remote cache's work unless a
	// kind of its own labels it.
	ctx, unlabel := wcprof.WithCPUKind(ctx, wcprof.CPUKindRemoteCache)
	defer unlabel()
	return newSettings(cfg).run(ctx, adapter)
}

func (s *settings) run(ctx context.Context, adapter Adapter) error {
	var b backoff
	for {
		welcomed, err := s.serve(ctx, adapter)
		select {
		case <-ctx.Done():
			// Cancellation ends Run cleanly, whatever ended the connection.
			return nil
		default:
		}
		if welcomed {
			b.reset()
		}
		wait := b.next(s.jitter())
		s.Logger.Warn("remote cache connection ended; reconnecting", "error", err, "wait", wait)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

// serve dials, says hello and serves one connection until it ends. It reports
// whether the service welcomed the engine.
func (s *settings) serve(ctx context.Context, adapter Adapter) (bool, error) {
	conn, err := s.dial(ctx)
	if err != nil {
		return false, fmt.Errorf("dial: %w", err)
	}
	sess := newSession(ctx, conn, adapter, s)
	defer sess.close()
	return sess.serve()
}

func (s *settings) dialService(ctx context.Context) (wsConn, error) {
	header := http.Header{}
	header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(s.Token+":")))
	arrived := &arrivals{}
	// The protocol compresses its own messages, before a write takes the
	// connection (protocol.EncodeMessage).
	conn, resp, err := websocket.Dial(ctx, strings.TrimSuffix(s.URL, "/")+protocol.EnginePath, &websocket.DialOptions{
		HTTPClient:      &http.Client{Transport: arrived.transport()},
		HTTPHeader:      header,
		CompressionMode: websocket.CompressionDisabled,
	})
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(protocol.MaxMessageBytes)
	return websocketConn{c: conn, arrived: arrived}, nil
}

// wsConn is the connection a session uses: coder/websocket's Conn, which may
// be written and closed from any goroutine, and read from one. Read returns
// a message's JSON, decompressed (protocol.DecodeMessage); Write writes a
// message as the protocol encoded it (protocol.EncodeMessage).
type wsConn interface {
	Read(ctx context.Context) ([]byte, error)
	Write(ctx context.Context, msg protocol.Message) error
	// Arrived returns when the last byte arrived on the connection, or the
	// zero time if none has.
	Arrived() time.Time
	CloseNow() error
}

type websocketConn struct {
	c       *websocket.Conn
	arrived *arrivals
}

func (w websocketConn) Read(ctx context.Context) ([]byte, error) {
	typ, data, err := w.c.Read(ctx)
	if err != nil {
		return nil, err
	}
	return protocol.DecodeMessage(data, typ == websocket.MessageBinary, protocol.MaxMessageBytes)
}

// Write writes a compressed message as a binary message, and a plain one as
// text.
func (w websocketConn) Write(ctx context.Context, msg protocol.Message) error {
	typ := websocket.MessageText
	if msg.Compressed {
		typ = websocket.MessageBinary
	}
	return w.c.Write(ctx, typ, msg.Data)
}

func (w websocketConn) Arrived() time.Time { return w.arrived.last() }
func (w websocketConn) CloseNow() error    { return w.c.CloseNow() }

// arrivals records when bytes last arrived on a connection, counted as they
// are read off the network, below TLS: part of a message still on its way
// counts, as does a message whole.
type arrivals struct{ at atomic.Int64 }

// transport is http.DefaultTransport, its connections recording arrivals.
func (a *arrivals) transport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	dial := t.DialContext
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return arrivalConn{Conn: conn, arrivals: a}, nil
	}
	return t
}

func (a *arrivals) last() time.Time {
	at := a.at.Load()
	if at == 0 {
		return time.Time{}
	}
	return time.Unix(0, at)
}

type arrivalConn struct {
	net.Conn
	arrivals *arrivals
}

func (c arrivalConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.arrivals.at.Store(time.Now().UnixNano())
	}
	return n, err
}

// backoff is the reconnection wait: backoffMin doubling to backoffMax, each
// wait moved by up to backoffJitter of itself either way.
type backoff struct{ attempt int }

func (b *backoff) reset() { b.attempt = 0 }

// next returns the next wait; jitter is uniform in [0, 1).
func (b *backoff) next(jitter float64) time.Duration {
	wait := backoffMin << min(b.attempt, 5)
	if wait > backoffMax {
		wait = backoffMax
	}
	b.attempt++
	return time.Duration(float64(wait) * (1 + backoffJitter*(2*jitter-1)))
}

// uploadClient is the HTTP client for blob uploads: the default transport,
// with a bound on the wait for the response once the request is sent, over
// HTTP/1.1 with a connection for each upload slot.
//
// Over HTTP/2 every upload would share one connection, and a blob store's
// flow-control window caps a connection at a window per round trip. With a
// blob store that allows 1 MiB in flight per HTTP/2 connection, about 20 ms
// away, one HTTP/2 connection carried 40 MiB/s for 1 to 16 uploads alike,
// where 16 HTTP/1.1 connections carried 0.7 to 1.7 GiB/s. A store may speak
// HTTP/2 to a client that asks for no protocol, so the client asks for
// HTTP/1.1.
func uploadClient(responseTimeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = responseTimeout
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	transport.Protocols = &protocols
	transport.TLSClientConfig = &tls.Config{NextProtos: []string{"http/1.1"}}
	transport.MaxIdleConnsPerHost = UploadConcurrency
	return &http.Client{Transport: transport}
}

// The connection the first send of an upload had, when only a second send got
// the upload to the blob store (Adapter.UploadKeptByResend).
const (
	// A connection the engine had pooled.
	UploadConnReused = "reused"
	// A connection dialled for the send.
	UploadConnNew = "new"
	// None: the dial or the TLS handshake failed.
	UploadConnNone = "no_connection"
)

// errUploadStalled is the error of an upload whose body the blob store
// stopped reading.
var errUploadStalled = errors.New("the blob store stopped reading the body")

// errUploadNoConnection is the error of an upload that got no connection to
// the blob store in time.
var errUploadNoConnection = errors.New("no connection to the blob store in time")

// An uploadSource opens a PUT's body from its start, and says its size. Each
// attempt at the PUT opens a body of its own, and closes it.
type uploadSource func() (body io.ReadCloser, size int64, err error)

// httpPut uploads a blob to a presigned URL. Its errors never include the URL,
// which carries a signature, and say what the upload's connection did
// (uploadTrace). A PUT that got no response (unanswered) is sent once more, on
// a new connection: the pooled connection it took may have been dropped without
// the engine knowing yet. When the second send kept an upload, log says so,
// and the PUT returns the first send's connection (keptByResend).
//
// Each attempt is cancelled if the transport has no connection for it within
// connect. From then until the request is written, it is cancelled once no
// bytes of the body have been read for idle: setting up the connection isn't
// the blob store reading slowly.
func httpPut(client *http.Client, connect, idle time.Duration, log *slog.Logger) func(context.Context, string, uploadSource) (keptByResend string, _ error) {
	fresh := onNewConnection(client)
	put := putOnce(connect, idle)
	return func(ctx context.Context, address string, open uploadSource) (string, error) {
		err := put(ctx, client, address, open)
		var lost unanswered
		if !errors.As(err, &lost) {
			return "", err
		}
		if again := put(ctx, fresh, address, open); again != nil {
			return "", fmt.Errorf("%w; sent again on a new connection: %w", err, again)
		}
		log.WarnContext(ctx, "remote cache upload arrived on a second send", "error", err.Error())
		return lost.connection, nil
	}
}

// unanswered is the error of a PUT that got no response, for none of the
// reasons that a second PUT would fail for too: it did not time out, the
// engine did not end it, and its body was read.
type unanswered struct {
	error
	// connection is the one the PUT had (UploadConnReused and the others).
	connection string
}

func (u unanswered) Unwrap() error { return u.error }

// onNewConnection is client with a connection of its own for every request: a
// PUT sent again must not take another pooled connection.
func onNewConnection(client *http.Client) *http.Client {
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		return client
	}
	transport = transport.Clone()
	transport.DisableKeepAlives = true
	fresh := *client
	fresh.Transport = transport
	return &fresh
}

// putOnce makes one attempt at a PUT.
func putOnce(connect, idle time.Duration) func(context.Context, *http.Client, string, uploadSource) error {
	return func(ctx context.Context, client *http.Client, address string, open uploadSource) error {
		body, size, err := open()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		// One timer bounds both waits, and expired is the error of the one
		// it bounds now.
		var expired atomic.Pointer[error]
		expired.Store(&errUploadNoConnection)
		stalled := time.AfterFunc(connect, func() { cancel(*expired.Load()) })
		defer stalled.Stop()
		trace := &uploadTrace{start: time.Now()}
		hooks := trace.hooks()
		gotConn := hooks.GotConn
		// GotConn comes before the transport writes any of the request,
		// for a new connection once it is set up and for an idle one it
		// reuses alike. If the timer has fired, its callback may not have
		// run yet, so the cause changes only once Stop has kept it from
		// running.
		hooks.GotConn = func(info httptrace.GotConnInfo) {
			gotConn(info)
			if stalled.Stop() {
				expired.Store(&errUploadStalled)
				stalled.Reset(idle)
			}
		}
		// The body's end isn't the request's: the transport reads the end
		// before it has sent the last bytes, which wait for the blob store.
		hooks.WroteRequest = func(httptrace.WroteRequestInfo) { stalled.Stop() }
		ctx = httptrace.WithClientTrace(ctx, hooks)
		sent := &idleBody{Reader: body, timer: stalled, idle: idle}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, address, putBody{sent, body})
		if err != nil {
			_ = body.Close()
			return errors.New("invalid upload address")
		}
		req.ContentLength = size
		failed := func(err error) error {
			return fmt.Errorf("upload: %w (%s)", err, trace.report(sent.read.Load(), size))
		}
		// One round trip: a client follows a redirect with a GET, whose
		// answer would then stand for the PUT's.
		resp, err := client.Transport.RoundTrip(req)
		if err != nil {
			if cause := context.Cause(ctx); errors.Is(cause, errUploadStalled) || errors.Is(cause, errUploadNoConnection) {
				return failed(cause)
			}
			var timeout net.Error
			if ctx.Err() != nil || sent.failed.Load() || errors.As(err, &timeout) && timeout.Timeout() {
				return failed(err)
			}
			return unanswered{failed(err), trace.connection()}
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode/100 != 2 {
			return failed(errors.New(resp.Status))
		}
		return nil
	}
}

// putBody is an attempt's request body: the transport closes it.
type putBody struct {
	*idleBody
	io.Closer
}

// idleBody is an upload's body. A read that returns bytes restarts timer with
// idle; the transport reads the body only once it has a connection.
// Once the request is written, httpPut stops the timer: from then on, the
// transport's response timeout bounds the upload.
type idleBody struct {
	io.Reader
	timer *time.Timer
	idle  time.Duration
	// read counts the bytes read; failed is set when a read failed.
	read   atomic.Int64
	failed atomic.Bool
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if n > 0 {
		b.read.Add(int64(n))
		b.timer.Reset(b.idle)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		b.failed.Store(true)
	}
	return n, err
}

// uploadTrace records how an upload's request got its connection, for the
// error of a failed upload.
type uploadTrace struct {
	start time.Time

	// The transport dials on its own goroutine.
	mu sync.Mutex
	// dialling is the stage of a dial that started and has not succeeded.
	dialling string
	conn     httptrace.GotConnInfo
	// got is when the request had its connection, zero while it has none.
	got time.Time
}

func (t *uploadTrace) hooks() *httptrace.ClientTrace {
	set := func(stage string) {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.dialling = stage
	}
	done := func(err error) {
		if err == nil {
			set("")
		}
	}
	return &httptrace.ClientTrace{
		DNSStart:          func(httptrace.DNSStartInfo) { set("DNS lookup") },
		DNSDone:           func(info httptrace.DNSDoneInfo) { done(info.Err) },
		ConnectStart:      func(string, string) { set("connect") },
		ConnectDone:       func(_, _ string, err error) { done(err) },
		TLSHandshakeStart: func() { set("TLS handshake") },
		TLSHandshakeDone:  func(_ tls.ConnectionState, err error) { done(err) },
		GotConn: func(info httptrace.GotConnInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.conn, t.got = info, time.Now()
		},
	}
}

// connection is the kind of connection the request had (UploadConnReused and
// the others).
func (t *uploadTrace) connection() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.got.IsZero():
		return UploadConnNone
	case t.conn.Reused:
		return UploadConnReused
	}
	return UploadConnNew
}

// report says which connection a failed upload had, how long the upload then
// took to fail, and how much of the body the transport had read. It names no
// address.
func (t *uploadTrace) report(read, size int64) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	after := func(since time.Time) string { return time.Since(since).Round(100 * time.Microsecond).String() }
	var conn string
	switch {
	case !t.got.IsZero():
		conn = "new connection"
		if t.conn.Reused {
			conn = "reused connection"
		}
		if t.conn.WasIdle {
			conn += ", idle " + t.conn.IdleTime.Round(time.Millisecond).String()
		}
		conn += "; failed " + after(t.got) + " after getting it"
	case t.dialling != "":
		conn = "no connection: " + t.dialling + " failed after " + after(t.start)
	default:
		conn = "no connection after " + after(t.start)
	}
	return fmt.Sprintf("%s; %d of %d body bytes read", conn, read, size)
}
