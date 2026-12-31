package remotecache

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/remotecache/protocol"
)

// noLog is the logger of a test that reads none.
var noLog = slog.New(slog.DiscardHandler)

const (
	// The shortened timeouts a test means an upload to trip.
	testUploadIdle     = 200 * time.Millisecond
	testUploadResponse = 200 * time.Millisecond
	// testUploadPatient is a timeout an upload must not trip: many times the
	// waits it makes, so that a loaded machine's scheduling delays don't cut
	// it off. With 200 ms, such an upload was cut off as stalled when a
	// 16-core machine ran four test suites at once.
	testUploadPatient = time.Second
	// testUploadGuard is how long a test waits before it calls an upload
	// hung.
	testUploadGuard = 10 * time.Second
)

// stallingBlobStore is a blob store that stalls every upload: it reads none of
// the body, or all of it, and then never answers. Its address carries a
// signature.
func stallingBlobStore(t *testing.T, readBody bool) string {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if readBody {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv.URL + "/put?X-Amz-Signature=secret"
}

// zeros is an endless body of zero bytes.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// slowBody yields size bytes in pieces of at most 1 KiB, pausing before each.
type slowBody struct {
	remaining int
	pause     time.Duration
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.remaining == 0 {
		return 0, io.EOF
	}
	time.Sleep(b.pause)
	n := min(len(p), b.remaining, 1<<10)
	clear(p[:n])
	b.remaining -= n
	return n, nil
}

// putWithin runs put, and fails the test if it hasn't returned within
// testUploadGuard.
func putWithin(t *testing.T, put func(context.Context, string, uploadSource) (string, error), address string, body io.Reader, size int64) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := put(t.Context(), address, once(body, size))
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(testUploadGuard):
		t.Fatal("the upload hangs")
		return nil
	}
}

// An upload stalls when the blob store stops reading its body, or reads it
// all and never answers. Either way the upload fails within the timeouts,
// and its error doesn't name the signed address.
func TestStalledUploadFails(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readBody bool
		// size fills the connection's buffers when the store reads nothing.
		size int64
		// put has the short timeout of the stall the case makes, and the
		// patient one for the phase that must go through.
		put   func(context.Context, string, uploadSource) (string, error)
		check func(*testing.T, error)
	}{
		{name: "the blob store reads none of the body", readBody: false, size: 64 << 20, put: httpPut(uploadClient(testUploadPatient), uploadConnectTimeout, testUploadIdle, noLog), check: func(t *testing.T, err error) {
			require.ErrorIs(t, err, errUploadStalled)
		}},
		{name: "the blob store reads the body and never answers", readBody: true, size: 1 << 20, put: httpPut(uploadClient(testUploadResponse), uploadConnectTimeout, testUploadPatient, noLog), check: func(t *testing.T, err error) {
			require.ErrorContains(t, err, "timeout awaiting response headers")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			address := stallingBlobStore(t, tc.readBody)
			err := putWithin(t, tc.put, address, io.LimitReader(zeros{}, tc.size), tc.size)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "secret")
			tc.check(t, err)
		})
	}
}

// An upload that keeps progressing is not cut off, however long it takes in
// all.
func TestSlowUploadIsNotCutOff(t *testing.T) {
	var received atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Store(n)
	}))
	t.Cleanup(srv.Close)
	put := httpPut(uploadClient(testUploadPatient), uploadConnectTimeout, testUploadPatient, noLog)
	// 12 pieces 100 ms apart: longer than the idle timeout in all, with every
	// pause a tenth of it.
	const size = 12 << 10
	start := time.Now()
	require.NoError(t, putWithin(t, put, srv.URL, &slowBody{remaining: size, pause: testUploadPatient / 10}, size))
	require.Greater(t, time.Since(start), testUploadPatient, "the upload took longer than the idle timeout in all")
	require.Equal(t, int64(size), received.Load())
}

// An upload whose connection is slow to set up is not cut off as stalled:
// its idle time counts from when it has the connection.
func TestSlowHandshakeIsNotAStall(t *testing.T) {
	var received atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Store(n)
	}))
	// The TLS handshake takes twice the idle timeout.
	srv.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		time.Sleep(2 * testUploadIdle)
		return nil, nil
	}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := uploadClient(testUploadPatient)
	transport := client.Transport.(*http.Transport)
	cfg := transport.TLSClientConfig.Clone()
	cfg.RootCAs = x509.NewCertPool()
	cfg.RootCAs.AddCert(srv.Certificate())
	transport.TLSClientConfig = cfg
	t.Cleanup(transport.CloseIdleConnections)
	const size = 64 << 10
	require.NoError(t, putWithin(t, httpPut(client, uploadConnectTimeout, testUploadIdle, noLog), srv.URL, io.LimitReader(zeros{}, size), size))
	require.Equal(t, int64(size), received.Load())
}

// An upload that gets no connection fails within its connect timeout. Here
// a SOCKS5 proxy takes the TCP connection and never answers the greeting, a
// wait the transport doesn't bound.
func TestUploadWithoutAConnectionFails(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
	})
	greeted := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Version, one method, the method.
		if _, err := io.ReadFull(conn, make([]byte, 3)); err == nil {
			close(greeted)
		}
		<-done
	}()
	client := uploadClient(testUploadPatient)
	client.Transport.(*http.Transport).Proxy = http.ProxyURL(&url.URL{Scheme: "socks5", Host: ln.Addr().String()})
	const size = 1 << 10
	err = putWithin(t, httpPut(client, testUploadIdle, testUploadPatient, noLog), "https://127.0.0.1:1/put?X-Amz-Signature=secret", io.LimitReader(zeros{}, size), size)
	require.ErrorIs(t, err, errUploadNoConnection)
	require.NotContains(t, err.Error(), "secret")
	select {
	case <-greeted:
	case <-time.After(testUploadGuard):
		t.Fatal("the upload never greeted the proxy")
	}
}

// A stalled upload fails and frees its slot: with a single slot, the next
// upload runs.
func TestStalledUploadFreesItsSlot(t *testing.T) {
	stalled, good := digest.FromString("stalled blob"), digest.FromString("good blob")
	adapter := newFakeAdapter()
	adapter.export = func(ctx context.Context, _ protocol.Export, consume func(context.Context, Export) error) error {
		return consume(ctx, Export{Bundle: testBundle(), Blobs: blobs{stalled: "stalled blob", good: "good blob"}})
	}
	s, conn := testSession(t, adapter)
	// The good upload must finish; the stalled one still fails, at the
	// response timeout.
	s.cfg.put = httpPut(uploadClient(testUploadPatient), uploadConnectTimeout, testUploadPatient, noLog)
	s.uploadSlots = make(chan struct{}, 1)
	store := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	t.Cleanup(store.Close)

	upload := func(id uint64, dgst digest.Digest, address string) protocol.Uploaded {
		t.Helper()
		s.dispatch(request(t, id, protocol.TypeExport, protocol.Export{Roots: []uint64{12}}))
		exported := decode[protocol.Exported[dagql.PersistedRecord]](t, conn.next(t))
		s.dispatch(request(t, id+1, protocol.TypeUpload, protocol.Upload{ExportID: exported.ExportID, URLs: map[digest.Digest]string{dgst: address}}))
		reply := conn.next(t)
		require.Equal(t, protocol.TypeUploaded, reply.Type)
		return decode[protocol.Uploaded](t, reply)
	}
	first := upload(7, stalled, stallingBlobStore(t, true))
	require.Empty(t, first.Done)
	require.Len(t, first.Failed, 1)
	require.Equal(t, stalled, first.Failed[0].Digest)
	require.NotContains(t, first.Failed[0].Message, "secret")

	second := upload(9, good, store.URL)
	require.Equal(t, []digest.Digest{good}, second.Done)
	require.Empty(t, second.Failed)
}
