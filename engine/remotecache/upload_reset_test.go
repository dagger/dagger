package remotecache

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/pack"
	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// A storeFault is what the stand-in blob store does to a connection it
// accepts.
type storeFault int

// The zero fault serves.
const (
	_ storeFault = iota
	// Reset once the client's first handshake bytes arrive.
	storeResetsHello
	// Reset right after the server's handshake flight.
	storeResetsAfterFlight
	// Reset right after the server's side of the handshake ends.
	storeResetsAfterHandshake
	// Reset once some of a request's body has arrived.
	storeResetsInBody
	// Answer 503 with the body unread, and close.
	storeRefuses
)

// standInStore is an HTTP/1.1 blob store over TLS whose connections a test
// breaks.
type standInStore struct {
	url   string
	roots *x509.CertPool
	tls   *tls.Config

	mu sync.Mutex
	// faults are given to the next connections accepted, one each.
	faults []storeFault
	open   map[*storeConn]struct{}
	// requests counts the requests whose headers arrived; objects are the
	// bodies that arrived whole, by path.
	requests int
	objects  map[string]digest.Digest
	// Requests wait for each other while together is above zero.
	together, waiting int
	all               chan struct{}
}

type storeConn struct {
	*net.TCPConn
	tls       *tls.Conn
	resetNext atomic.Bool
}

// reset closes the connection with a reset, as a peer that dropped it
// answers.
func (c *storeConn) reset() {
	_ = c.SetLinger(0)
	_ = c.TCPConn.Close()
}

// resetAfterWrite resets its connection right after the first write, the
// server's handshake flight.
type resetAfterWrite struct{ *storeConn }

func (c resetAfterWrite) Write(p []byte) (int, error) {
	n, err := c.TCPConn.Write(p)
	c.reset()
	return n, err
}

func newStandInStore(t testing.TB) *standInStore {
	t.Helper()
	// httptest's certificate, which names 127.0.0.1.
	borrowed := httptest.NewTLSServer(nil)
	cert, leaf := borrowed.TLS.Certificates[0], borrowed.Certificate()
	borrowed.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &standInStore{
		url:     "https://" + listener.Addr().String(),
		roots:   x509.NewCertPool(),
		tls:     &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}},
		open:    map[*storeConn]struct{}{},
		objects: map[string]digest.Digest{},
	}
	s.roots.AddCert(leaf)
	var serving sync.WaitGroup
	serving.Go(func() {
		for {
			accepted, err := listener.Accept()
			if err != nil {
				return
			}
			c := &storeConn{TCPConn: accepted.(*net.TCPConn)}
			s.mu.Lock()
			var fault storeFault
			if len(s.faults) > 0 {
				fault, s.faults = s.faults[0], s.faults[1:]
			}
			s.open[c] = struct{}{}
			s.mu.Unlock()
			serving.Go(func() {
				defer func() {
					s.mu.Lock()
					delete(s.open, c)
					s.mu.Unlock()
					_ = c.TCPConn.Close()
				}()
				s.serve(c, fault)
			})
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		s.resetIdle()
		serving.Wait()
	})
	return s
}

func (s *standInStore) serve(c *storeConn, fault storeFault) {
	var wire net.Conn = c.TCPConn
	switch fault {
	case storeResetsHello:
		_, _ = c.Read(make([]byte, 1))
		c.reset()
		return
	case storeResetsAfterFlight:
		wire = resetAfterWrite{c}
	}
	conn := tls.Server(wire, s.tls)
	if err := conn.Handshake(); err != nil {
		return
	}
	s.mu.Lock()
	c.tls = conn
	s.mu.Unlock()
	if fault == storeResetsAfterHandshake {
		c.reset()
		return
	}
	requests := bufio.NewReader(conn)
	for {
		if _, err := requests.Peek(1); err != nil {
			return
		}
		if c.resetNext.Load() {
			c.reset()
			return
		}
		req, err := http.ReadRequest(requests)
		if err != nil {
			return
		}
		s.arrived()
		switch fault {
		case storeResetsInBody:
			_, _ = io.CopyN(io.Discard, req.Body, 1)
			c.reset()
			return
		case storeRefuses:
			// The connection closes with the body unread.
			_, _ = io.WriteString(conn, "HTTP/1.1 503 Slow Down\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
			return
		}
		hash := sha256.New()
		if _, err := io.Copy(hash, req.Body); err != nil {
			return
		}
		s.mu.Lock()
		s.objects[req.URL.Path] = digest.NewDigest(digest.SHA256, hash)
		s.mu.Unlock()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"); err != nil {
			return
		}
	}
}

// arrived counts a request, and holds it until the requests asked to be in
// flight together all are.
func (s *standInStore) arrived() {
	s.mu.Lock()
	s.requests++
	if s.together == 0 {
		s.mu.Unlock()
		return
	}
	s.waiting++
	all := s.all
	if s.waiting == s.together {
		s.together = 0
		close(all)
	}
	s.mu.Unlock()
	select {
	case <-all:
	case <-time.After(testUploadGuard):
	}
}

// gather holds the next n requests until all n have arrived, so that they
// take a connection each.
func (s *standInStore) gather(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.together, s.waiting, s.all = n, 0, make(chan struct{})
}

// next sets the faults of the next connections.
func (s *standInStore) next(faults ...storeFault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = faults
}

func (s *standInStore) conns() []*storeConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	var conns []*storeConn
	for c := range s.open {
		conns = append(conns, c)
	}
	return conns
}

// resetIdle resets every open connection now.
func (s *standInStore) resetIdle() {
	for _, c := range s.conns() {
		c.reset()
	}
}

// closeIdle closes every open connection, saying so first.
func (s *standInStore) closeIdle() {
	for _, c := range s.conns() {
		s.mu.Lock()
		conn := c.tls
		s.mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
	}
}

// drop forgets every open connection without a word: the next bytes on each
// are answered with a reset.
func (s *standInStore) drop() {
	for _, c := range s.conns() {
		c.resetNext.Store(true)
	}
}

func (s *standInStore) received() (int, map[string]digest.Digest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	objects := map[string]digest.Digest{}
	for path, dgst := range s.objects {
		objects[path] = dgst
	}
	return s.requests, objects
}

// heldConn is a client connection whose reads a test can hold: what arrives
// meanwhile stays unread in the kernel, as while the transport's read loop
// has not run yet.
type heldConn struct {
	net.Conn
	mu     sync.Mutex
	gate   chan struct{} // closed by release, nil while not held
	parked chan struct{} // closed once a read waits at gate
	closed chan struct{}
	once   sync.Once
}

func (c *heldConn) Read(p []byte) (int, error) {
	for {
		c.mu.Lock()
		gate, parked := c.gate, c.parked
		c.mu.Unlock()
		if gate != nil {
			close(parked)
			<-gate
			continue
		}
		n, err := c.Conn.Read(p)
		// Only hold sets a read deadline.
		if n == 0 && errors.Is(err, os.ErrDeadlineExceeded) {
			continue
		}
		return n, err
	}
}

func (c *heldConn) hold() {
	c.mu.Lock()
	c.gate, c.parked = make(chan struct{}), make(chan struct{})
	parked := c.parked
	c.mu.Unlock()
	_ = c.Conn.SetReadDeadline(time.Unix(1, 0))
	select {
	case <-parked:
	case <-c.closed:
	case <-time.After(testUploadGuard):
	}
}

func (c *heldConn) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gate == nil {
		return
	}
	_ = c.Conn.SetReadDeadline(time.Time{})
	close(c.gate)
	c.gate = nil
}

func (c *heldConn) Close() error {
	err := c.Conn.Close()
	c.release()
	c.once.Do(func() { close(c.closed) })
	return err
}

// standInClient is the engine's upload client, trusting the stand-in store.
type standInClient struct {
	*http.Client
	mu    sync.Mutex
	conns []*heldConn
}

func (s *standInStore) client(t testing.TB) *standInClient {
	t.Helper()
	client := uploadClient(testUploadPatient)
	transport := client.Transport.(*http.Transport)
	config := transport.TLSClientConfig.Clone()
	config.RootCAs = s.roots
	transport.TLSClientConfig = config
	held := &standInClient{Client: client}
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		c := &heldConn{Conn: conn, closed: make(chan struct{})}
		held.mu.Lock()
		defer held.mu.Unlock()
		held.conns = append(held.conns, c)
		return c, nil
	}
	t.Cleanup(transport.CloseIdleConnections)
	return held
}

func (c *standInClient) dialled() []*heldConn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.conns)
}

// hold holds the reads of every connection dialled, until release.
func (c *standInClient) hold() (release func()) {
	conns := c.dialled()
	for _, conn := range conns {
		conn.hold()
	}
	return func() {
		for _, conn := range conns {
			conn.release()
		}
	}
}

// sawClose waits for the client to close every connection dialled.
func (c *standInClient) sawClose(t testing.TB) {
	t.Helper()
	for _, conn := range c.dialled() {
		select {
		case <-conn.closed:
		case <-time.After(testUploadGuard):
			t.Fatal("the client did not close the connection")
		}
	}
}

const (
	smallUpload = 4 << 10
	// Larger than a loopback connection's socket buffers.
	largeUpload = 16 << 20
)

// keptBySecondSend is the warning for an upload that a second send kept.
const keptBySecondSend = "remote cache upload arrived on a second send"

// standInUploader is the engine's upload put against a stand-in store.
type standInUploader struct {
	store  *standInStore
	client *standInClient
	logs   *uploadLogs
}

func newStandInUploader(t *testing.T) standInUploader {
	t.Helper()
	store := newStandInStore(t)
	return standInUploader{store: store, client: store.client(t), logs: &uploadLogs{}}
}

// An uploadRun is what one upload came to.
type uploadRun struct {
	attempts     int
	keptByResend string
	err          error
}

// put uploads size zero bytes.
func (u standInUploader) put(ctx context.Context, size int) (run uploadRun) {
	put := httpPut(u.client.Client, testUploadPatient, testUploadPatient, slog.New(slog.NewJSONHandler(u.logs, nil)))
	run.keptByResend, run.err = put(ctx, u.store.url+"/put?X-Amz-Signature=secret", func() (io.ReadCloser, int64, error) {
		run.attempts++
		return io.NopCloser(bytes.NewReader(make([]byte, size))), int64(size), nil
	})
	return run
}

// bodyRead is how much of its body an attempt's error says was read.
var bodyRead = regexp.MustCompile(`; (\d+) of (\d+) body bytes read\)$`)

// What each way a pooled or a new connection can break costs an upload, sent
// as the engine sends it: whether it arrives, after how many attempts, and what
// is said of each broken connection, in the warning when a second send kept the
// upload and in its error when it was lost.
func TestUploadResetCases(t *testing.T) {
	t.Parallel()
	// pooled warms the pool with one connection, has fault break it, and
	// uploads once.
	pooled := func(fault func(*testing.T, standInUploader) (release func())) func(*testing.T, standInUploader, int) uploadRun {
		return func(t *testing.T, u standInUploader, size int) uploadRun {
			require.NoError(t, u.put(t.Context(), smallUpload).err)
			release := fault(t, u)
			defer release()
			return u.put(t.Context(), size)
		}
	}
	// fresh uploads on a new connection, the store treating the connections it
	// accepts as faults says, in turn.
	fresh := func(faults ...storeFault) func(*testing.T, standInUploader, int) uploadRun {
		return func(t *testing.T, u standInUploader, size int) uploadRun {
			u.store.next(faults...)
			return u.put(t.Context(), size)
		}
	}
	nothing := func() {}
	for _, tc := range []struct {
		name string
		run  func(*testing.T, standInUploader, int) uploadRun
		// attempts is how many the upload takes, or zero when the case
		// races between one and two.
		attempts int
		// lost is set when the upload must fail.
		lost bool
		// first is the connection the first attempt may have had, when a
		// second one kept the upload.
		first []string
		// says is said of each broken connection, along with how many bytes
		// of the body the attempt read: some, when midBody is set.
		says    []string
		midBody bool
	}{
		{name: "1 an idle close that the client sees", attempts: 1, run: pooled(func(t *testing.T, u standInUploader) func() {
			u.store.closeIdle()
			u.client.sawClose(t)
			return nothing
		})},
		{name: "2 a silent drop", first: []string{UploadConnReused}, attempts: 2, says: []string{"(reused connection, idle ", " after getting it"}, run: pooled(func(_ *testing.T, u standInUploader) func() {
			u.store.drop()
			return nothing
		})},
		{name: "4 a new connection reset in the body", first: []string{UploadConnNew}, attempts: 2, midBody: true, says: []string{"(new connection; failed "}, run: fresh(storeResetsInBody)},
		{name: "4 every connection reset in the body", attempts: 2, lost: true, midBody: true, says: []string{"(new connection; failed "}, run: fresh(storeResetsInBody, storeResetsInBody)},
		// The response may arrive, or the write of the body fail first.
		{name: "5 a store that answers 503 with the body unread", lost: true, says: []string{"(new connection; failed "}, run: fresh(storeRefuses, storeRefuses)},
		{name: "6 a reset that arrived and is not yet read", first: []string{UploadConnReused}, attempts: 2, says: []string{"(reused connection, idle ", "; 0 of "}, run: pooled(func(_ *testing.T, u standInUploader) func() {
			release := u.client.hold()
			u.store.resetIdle()
			return release
		})},
		{name: "8 a new connection reset after the handshake", first: []string{UploadConnNew}, attempts: 2, run: fresh(storeResetsAfterHandshake)},
		{name: "9a a new connection reset at its ClientHello", first: []string{UploadConnNone}, attempts: 2, says: []string{"(no connection: TLS handshake failed after "}, run: fresh(storeResetsHello)},
		{name: "9b a new connection reset after the server's handshake flight", first: []string{UploadConnNew, UploadConnNone}, attempts: 2, run: fresh(storeResetsAfterFlight)},
		{name: "10 a store that refuses connections", attempts: 2, lost: true, says: []string{"(no connection: connect failed after "}, run: func(t *testing.T, u standInUploader, size int) uploadRun {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			require.NoError(t, listener.Close())
			u.store.url = "https://" + listener.Addr().String()
			return u.put(t.Context(), size)
		}},
		// The second send must not take the other dead connection.
		{name: "11 two pooled connections dropped", first: []string{UploadConnReused}, attempts: 2, says: []string{"(reused connection, idle "}, run: func(t *testing.T, u standInUploader, size int) uploadRun {
			u.store.gather(2)
			warmed := make(chan error, 2)
			for range 2 {
				go func() { warmed <- u.put(t.Context(), smallUpload).err }()
			}
			require.NoError(t, <-warmed)
			require.NoError(t, <-warmed)
			u.store.drop()
			return u.put(t.Context(), size)
		}},
	} {
		for _, size := range []struct {
			name  string
			bytes int
		}{{"small", smallUpload}, {"large", largeUpload}} {
			t.Run(tc.name+", "+size.name, func(t *testing.T) {
				t.Parallel()
				u := newStandInUploader(t)
				run := tc.run(t, u, size.bytes)
				attempts, err := run.attempts, run.err
				requests, _ := u.store.received()
				t.Logf("attempts %d, store requests %d, kept by resend %q, error %v", attempts, requests, run.keptByResend, err)
				require.Equal(t, tc.lost, err != nil, "upload lost: %v", err)
				if tc.attempts > 0 {
					require.Equal(t, tc.attempts, attempts, "attempts")
				}
				require.LessOrEqual(t, attempts, 2, "attempts")
				if err == nil && attempts == 2 {
					require.Contains(t, tc.first, run.keptByResend, "the first attempt's connection")
				} else {
					require.Empty(t, run.keptByResend)
				}
				// An upload that must fail cost the store two requests at most.
				if tc.lost {
					require.LessOrEqual(t, requests, 2, "requests at the store")
				}

				warnings := u.logs.lines(t, keptBySecondSend)
				// What is said of each broken connection.
				var said []string
				switch {
				case err != nil:
					require.Empty(t, warnings)
					said = strings.Split(err.Error(), "; sent again on a new connection: ")
					require.Len(t, said, attempts)
				case attempts == 2:
					require.Len(t, warnings, 1)
					said = []string{warnings[0]["error"].(string)}
				default:
					require.Empty(t, warnings)
				}
				for _, text := range said {
					require.NotContains(t, text, "secret")
					for _, want := range tc.says {
						require.Contains(t, text, want)
					}
					read := bodyRead.FindStringSubmatch(text)
					require.NotNil(t, read, text)
					require.Equal(t, strconv.Itoa(size.bytes), read[2], "the body's size")
					// The store reset only once it had some of the body, so
					// the transport had read some of it.
					if tc.midBody {
						require.NotEqual(t, "0", read[1], "body bytes read")
					}
				}
			})
		}
	}
}

// silentListener takes TCP connections and never says a word on them.
func silentListener(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var (
		mu    sync.Mutex
		conns []net.Conn
		done  = make(chan struct{})
	)
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range conns {
			_ = conn.Close()
		}
	})
	return listener.Addr().String()
}

// An upload that a second send would not save is sent once: its export would
// only wait for it twice.
func TestUploadNotSentAgain(t *testing.T) {
	t.Parallel()
	const size = 1 << 20
	zeroBytes := func(n int64) io.Reader { return io.LimitReader(zeros{}, n) }
	for _, tc := range []struct {
		name string
		// client and the timeouts are the upload's, patient when unset.
		client        func(*testing.T) *http.Client
		connect, idle time.Duration
		address       func(t *testing.T, endSession context.CancelCauseFunc) string
		// body is zeros, unless set.
		body  func() (io.Reader, int64)
		check func(*testing.T, error)
	}{
		{
			name: "a response that times out",
			client: func(*testing.T) *http.Client {
				return uploadClient(testUploadResponse)
			},
			address: func(t *testing.T, _ context.CancelCauseFunc) string { return stallingBlobStore(t, true) },
			check: func(t *testing.T, err error) {
				require.ErrorContains(t, err, "timeout awaiting response headers")
			},
		},
		{
			name: "a TLS handshake that times out",
			client: func(*testing.T) *http.Client {
				client := uploadClient(testUploadPatient)
				client.Transport.(*http.Transport).TLSHandshakeTimeout = testUploadResponse
				return client
			},
			address: func(t *testing.T, _ context.CancelCauseFunc) string {
				return "https://" + silentListener(t) + "/put?X-Amz-Signature=secret"
			},
			check: func(t *testing.T, err error) {
				require.ErrorContains(t, err, "TLS handshake timeout")
			},
		},
		{
			// A SOCKS5 proxy that never answers the greeting.
			name: "no connection within the connect timeout",
			client: func(t *testing.T) *http.Client {
				client := uploadClient(testUploadPatient)
				client.Transport.(*http.Transport).Proxy = http.ProxyURL(&url.URL{Scheme: "socks5", Host: silentListener(t)})
				return client
			},
			connect: testUploadIdle,
			address: func(*testing.T, context.CancelCauseFunc) string {
				return "https://127.0.0.1:1/put?X-Amz-Signature=secret"
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, errUploadNoConnection)
			},
		},
		{
			name:    "a blob store that stops reading",
			idle:    testUploadIdle,
			address: func(t *testing.T, _ context.CancelCauseFunc) string { return stallingBlobStore(t, false) },
			// Fills the connection's buffers.
			body: func() (io.Reader, int64) { return zeroBytes(64 << 20), 64 << 20 },
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, errUploadStalled)
			},
		},
		{
			name: "a body that fails its digest",
			address: func(t *testing.T, _ context.CancelCauseFunc) string {
				srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
				}))
				t.Cleanup(srv.Close)
				return srv.URL + "/put?X-Amz-Signature=secret"
			},
			body: func() (io.Reader, int64) {
				return newVerifiedBlob(zeroBytes(size), digest.FromString("another blob"), size), size
			},
			check: func(t *testing.T, err error) {
				require.ErrorContains(t, err, "don't match its digest")
			},
		},
		{
			name: "a response that redirects",
			address: func(t *testing.T, _ context.CancelCauseFunc) string {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					// Nothing listens there.
					http.Redirect(w, r, "http://127.0.0.1:1/?X-Amz-Signature=secret", http.StatusFound)
				}))
				t.Cleanup(srv.Close)
				return srv.URL + "/put?X-Amz-Signature=secret"
			},
			check: func(t *testing.T, err error) {
				require.ErrorContains(t, err, "302 Found")
			},
		},
		{
			name: "a session that ends",
			address: func(t *testing.T, endSession context.CancelCauseFunc) string {
				release := make(chan struct{})
				srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					endSession(errSessionEndedInTest)
					<-release
				}))
				t.Cleanup(srv.Close)
				t.Cleanup(func() { close(release) })
				return srv.URL + "/put?X-Amz-Signature=secret"
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, errSessionEndedInTest)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := uploadClient(testUploadPatient)
			if tc.client != nil {
				client = tc.client(t)
			}
			t.Cleanup(client.Transport.(*http.Transport).CloseIdleConnections)
			connect, idle := testUploadPatient, testUploadPatient
			if tc.connect > 0 {
				connect = tc.connect
			}
			if tc.idle > 0 {
				idle = tc.idle
			}
			body := func() (io.Reader, int64) { return zeroBytes(size), size }
			if tc.body != nil {
				body = tc.body
			}
			logs := &uploadLogs{}
			put := httpPut(client, connect, idle, slog.New(slog.NewJSONHandler(logs, nil)))
			ctx, endSession := context.WithCancelCause(t.Context())
			defer endSession(nil)
			address := tc.address(t, endSession)

			attempts := 0
			done := make(chan error, 1)
			go func() {
				_, err := put(ctx, address, func() (io.ReadCloser, int64, error) {
					attempts++
					r, n := body()
					return io.NopCloser(r), n, nil
				})
				done <- err
			}()
			var err error
			select {
			case err = <-done:
			case <-time.After(testUploadGuard):
				t.Fatal("the upload hung")
			}
			require.Error(t, err)
			require.Equal(t, 1, attempts, "attempts, of an upload that failed with: %v", err)
			require.NotContains(t, err.Error(), "secret")
			require.Empty(t, logs.lines(t, keptBySecondSend))
			tc.check(t, err)
		})
	}
}

var errSessionEndedInTest = errors.New("the session ended")

// An export uploads, every connection the engine pooled dies, and the next
// export's packs and blobs, uploaded at full concurrency, all still arrive
// whole.
func TestUploadsSurviveEveryPooledConnectionDying(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		die  func(*standInClient, *standInStore) (release func())
	}{
		{name: "reset, and not yet read", die: func(c *standInClient, s *standInStore) func() {
			release := c.hold()
			s.resetIdle()
			return release
		}},
		{name: "dropped without a word", die: func(_ *standInClient, s *standInStore) func() {
			s.drop()
			return func() {}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newStandInStore(t)
			client := store.client(t)
			data := blobs{}
			// Each export uploads blobs, small and large, and packs of two.
			export := func(name string) (protocol.Upload, map[string]digest.Digest) {
				upload := protocol.Upload{URLs: map[digest.Digest]string{}}
				want := map[string]digest.Digest{}
				blob := func(i int, size int) digest.Digest {
					value := fmt.Sprintf("%s blob %d ", name, i)
					value += strings.Repeat("x", size)
					dgst := digest.FromString(value)
					data[dgst] = value
					return dgst
				}
				for i := range UploadConcurrency {
					size := smallUpload
					if i%4 == 0 {
						size = 1 << 20
					}
					dgst := blob(i, size)
					path := "/" + name + "/blob/" + dgst.Encoded()
					upload.URLs[dgst] = store.url + path
					want[path] = dgst
				}
				for i := range UploadConcurrency {
					var members []pack.Member
					for j := range 2 {
						dgst := blob(UploadConcurrency+2*i+j, smallUpload)
						members = append(members, pack.Member{Digest: dgst, Size: int64(len(data[dgst]))})
					}
					id, err := pack.ID(members)
					require.NoError(t, err)
					header, err := pack.Header(members)
					require.NoError(t, err)
					path := "/" + name + "/pack/" + id.Encoded()
					upload.Packs = append(upload.Packs, protocol.UploadPack{Pack: id, Members: members, URL: store.url + path})
					want[path] = digest.FromString(string(header) + data[members[0].Digest] + data[members[1].Digest])
				}
				return upload, want
			}
			first, firstWant := export("first")
			second, secondWant := export("second")

			adapter := newFakeAdapter()
			adapter.export = func(ctx context.Context, _ protocol.Export, consume func(context.Context, Export) error) error {
				return consume(ctx, Export{Bundle: testBundle(), Blobs: data})
			}
			s, conn := testSession(t, adapter)
			s.cfg.put = httpPut(client.Client, testUploadPatient, testUploadPatient, noLog)
			run := func(id uint64, upload protocol.Upload) protocol.Uploaded {
				s.dispatch(request(t, id, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
				upload.ExportID = decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t)).ExportID
				s.dispatch(request(t, id+1, protocol.TypeUpload, upload))
				return decode[protocol.Uploaded](t, conn.next(t))
			}

			store.gather(UploadConcurrency)
			require.Empty(t, run(7, first).Failed)
			release := tc.die(client, store)
			uploaded := run(9, second)
			release()

			t.Logf("%d connections dialled", len(client.dialled()))
			require.Empty(t, uploaded.Failed, "uploads lost")
			// The adapter hears of each upload that a second send kept, the
			// first having taken a dead pooled connection.
			require.NotEmpty(t, adapter.resent)
			for len(adapter.resent) > 0 {
				require.Equal(t, UploadConnReused, <-adapter.resent)
			}
			_, objects := store.received()
			for _, want := range []map[string]digest.Digest{firstWant, secondWant} {
				for path, dgst := range want {
					require.Equal(t, dgst, objects[path], "what the store holds at %s", path)
				}
			}
		})
	}
}
