package remotecache

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
)

func TestGetVolumeRange(t *testing.T) {
	t.Parallel()
	data := bytes.Repeat([]byte("0123456789abcdef"), 1000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/object":
			http.ServeContent(w, r, "object", time.Time{}, bytes.NewReader(data))
		case "/ignores-the-range":
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)
		case "/another-range":
			w.Header().Set("Content-Range", "bytes 0-9/16000")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[:10])
		case "/stalls":
			w.Header().Set("Content-Range", "bytes 0-99/16000")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[:10])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			http.Error(w, "no", http.StatusForbidden)
		}
	}))
	defer srv.Close()
	get := getVolumeRange(volumeClient(), time.Minute)
	address := func(path string) dagql.BlobAddress {
		return dagql.BlobAddress{URL: srv.URL + path + "?X-Signature=secret"}
	}

	t.Run("a range", func(t *testing.T) {
		p := make([]byte, 500)
		require.NoError(t, get(t.Context(), address("/object"), 1234, p))
		require.Equal(t, data[1234:1734], p)
	})
	t.Run("a store that sends the whole object for the whole object", func(t *testing.T) {
		p := make([]byte, len(data))
		require.NoError(t, get(t.Context(), address("/ignores-the-range"), 0, p))
		require.Equal(t, data, p)
	})
	t.Run("a store that ignores the range", func(t *testing.T) {
		require.ErrorContains(t, get(t.Context(), address("/ignores-the-range"), 0, make([]byte, 100)), "ignored the range")
		require.ErrorContains(t, get(t.Context(), address("/ignores-the-range"), 50, make([]byte, 100)), "ignored the range")
	})
	t.Run("another range", func(t *testing.T) {
		require.ErrorContains(t, get(t.Context(), address("/another-range"), 5, make([]byte, 10)), "not the range asked for")
	})
	t.Run("a refusal, which does not give the address away", func(t *testing.T) {
		err := get(t.Context(), address("/refused"), 0, make([]byte, 10))
		require.ErrorContains(t, err, "403")
		require.NotContains(t, err.Error(), "secret")
		require.NotContains(t, err.Error(), srv.URL)
	})
	t.Run("an address that is not reachable", func(t *testing.T) {
		unreachable := httptest.NewServer(nil)
		url := unreachable.URL
		unreachable.Close()
		err := get(t.Context(), dagql.BlobAddress{URL: url + "/o?X-Signature=secret"}, 0, make([]byte, 10))
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	})
	t.Run("an address that has expired", func(t *testing.T) {
		expired := address("/object")
		expired.ExpiresAtUnix = time.Now().Add(-time.Minute).Unix()
		require.ErrorContains(t, get(t.Context(), expired, 0, make([]byte, 10)), "expired")
	})
	t.Run("a store that stops sending", func(t *testing.T) {
		start := time.Now()
		err := getVolumeRange(volumeClient(), 200*time.Millisecond)(t.Context(), address("/stalls"), 0, make([]byte, 100))
		require.ErrorIs(t, err, errFetchStalled)
		require.Less(t, time.Since(start), 5*time.Second)
	})
}
