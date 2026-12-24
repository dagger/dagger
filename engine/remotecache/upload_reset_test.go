package remotecache

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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
	// requests counts the requests whose headers arrived.
	requests int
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
		url:   "https://" + listener.Addr().String(),
		roots: x509.NewCertPool(),
		tls:   &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}},
		open:  map[*storeConn]struct{}{},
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
		s.mu.Lock()
		s.requests++
		s.mu.Unlock()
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
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			return
		}
		if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"); err != nil {
			return
		}
	}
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

func (s *standInStore) received() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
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

var socketAddresses = regexp.MustCompile(`\d+\.\d+\.\d+\.\d+:\d+`)

// uploadTally counts what a case's uploads came to.
type uploadTally struct {
	made, lost int
	texts      map[string]int
}

func (u *uploadTally) add(err error) {
	u.made++
	if err == nil {
		return
	}
	u.lost++
	if u.texts == nil {
		u.texts = map[string]int{}
	}
	u.texts[socketAddresses.ReplaceAllString(err.Error(), "A:P")]++
}

func (u *uploadTally) String() string {
	var texts []string
	for text, n := range u.texts {
		texts = append(texts, fmt.Sprintf("%d x %q", n, text))
	}
	slices.Sort(texts)
	return fmt.Sprintf("lost %d of %d %s", u.lost, u.made, strings.Join(texts, ", "))
}

const (
	smallUpload = 4 << 10
	// Larger than a loopback connection's socket buffers.
	largeUpload = 16 << 20
)

// put1 uploads size zero bytes to the store.
func put1(ctx context.Context, client *standInClient, store *standInStore, size int) error {
	put := httpPut(client.Client, testUploadPatient, testUploadPatient)
	return put(ctx, store.url+"/put?X-Amz-Signature=secret", func() (io.ReadCloser, int64, error) {
		return io.NopCloser(bytes.NewReader(make([]byte, size))), int64(size), nil
	})
}

// bodyRead is how much of its body a failed upload's error says was read.
var bodyRead = regexp.MustCompile(`; (\d+) of (\d+) body bytes read\)$`)

// What each way a pooled or a new connection can break costs an upload, sent
// as the engine sends it, and what a failed upload's error says of its
// connection. A case's line says how many uploads were lost, what their errors
// said, and how many requests the store received.
func TestUploadResetCases(t *testing.T) {
	t.Parallel()
	// pooled warms the pool with one connection, has fault break it, and
	// uploads once.
	pooled := func(fault func(t *testing.T, c *standInClient, s *standInStore) (release func())) func(*testing.T, *standInClient, *standInStore, int) []error {
		return func(t *testing.T, client *standInClient, store *standInStore, size int) []error {
			require.NoError(t, put1(t.Context(), client, store, smallUpload))
			release := fault(t, client, store)
			defer release()
			return []error{put1(t.Context(), client, store, size)}
		}
	}
	// fresh uploads on a new connection, the store treating the connections it
	// accepts as faults says, in turn.
	fresh := func(faults ...storeFault) func(*testing.T, *standInClient, *standInStore, int) []error {
		return func(t *testing.T, client *standInClient, store *standInStore, size int) []error {
			store.next(faults...)
			return []error{put1(t.Context(), client, store, size)}
		}
	}
	nothing := func() {}
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *standInClient, *standInStore, int) []error
		// lost is set when the upload fails.
		lost bool
		// says is in the error of a lost upload, which also says how many
		// bytes of the body were read: some, when midBody is set.
		says    []string
		midBody bool
	}{
		{name: "1 an idle close that the client sees", run: pooled(func(t *testing.T, c *standInClient, s *standInStore) func() {
			s.closeIdle()
			c.sawClose(t)
			return nothing
		})},
		{name: "2 a silent drop", lost: true, says: []string{"(reused connection, idle ", " after getting it"}, run: pooled(func(_ *testing.T, _ *standInClient, s *standInStore) func() {
			s.drop()
			return nothing
		})},
		{name: "4 a new connection reset in the body", midBody: true, lost: true, says: []string{"(new connection; failed "}, run: fresh(storeResetsInBody)},
		{name: "4 every connection reset in the body", midBody: true, lost: true, says: []string{"(new connection; failed "}, run: fresh(storeResetsInBody, storeResetsInBody)},
		{name: "5 a store that answers 503 with the body unread", lost: true, says: []string{"(new connection; failed "}, run: fresh(storeRefuses, storeRefuses)},
		{name: "6 a reset that arrived and is not yet read", lost: true, says: []string{"(reused connection, idle ", "; 0 of "}, run: pooled(func(_ *testing.T, c *standInClient, s *standInStore) func() {
			release := c.hold()
			s.resetIdle()
			return release
		})},
		{name: "8 a new connection reset after the handshake", lost: true, says: []string{"(new connection; failed "}, run: fresh(storeResetsAfterHandshake)},
		{name: "9a a new connection reset at its ClientHello", lost: true, says: []string{"(no connection: TLS handshake failed after "}, run: fresh(storeResetsHello)},
		{name: "9b a new connection reset after the server's handshake flight", lost: true, run: fresh(storeResetsAfterFlight)},
		{name: "10 a store that refuses connections", lost: true, says: []string{"(no connection: connect failed after "}, run: func(t *testing.T, client *standInClient, store *standInStore, size int) []error {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			require.NoError(t, listener.Close())
			store.url = "https://" + listener.Addr().String()
			return []error{put1(t.Context(), client, store, size)}
		}},
	} {
		for _, size := range []struct {
			name  string
			bytes int
		}{{"small", smallUpload}, {"large", largeUpload}} {
			t.Run(tc.name+", "+size.name, func(t *testing.T) {
				t.Parallel()
				store := newStandInStore(t)
				client := store.client(t)
				var tally uploadTally
				for _, err := range tc.run(t, client, store, size.bytes) {
					tally.add(err)
					if err != nil {
						require.NotContains(t, err.Error(), "secret")
						for _, said := range tc.says {
							require.ErrorContains(t, err, said)
						}
						read := bodyRead.FindStringSubmatch(err.Error())
						require.NotNil(t, read, "%v", err)
						require.Equal(t, strconv.Itoa(size.bytes), read[2], "the body's size")
						// The store reset only once it had some of the
						// body, so the transport had read some of it.
						if tc.midBody {
							require.NotEqual(t, "0", read[1], "body bytes read")
						}
					}
				}
				t.Logf("%s; store requests %d", &tally, store.received())
				if tc.lost {
					require.Equal(t, tally.made, tally.lost, "uploads lost")
				} else {
					require.Zero(t, tally.lost, "uploads lost")
				}
			})
		}
	}
}
