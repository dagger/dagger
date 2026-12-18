package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
)

func TestImportService(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	c := &Client{httpClient: &httpClient{inner: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, engine.ImportServiceEndpoint, req.URL.Path)
		var got engine.ImportServiceRequest
		require.NoError(t, json.NewDecoder(req.Body).Decode(&got))
		require.Equal(t, engine.ImportServiceRequest{Owner: "alice", Name: "preview"}, got)
		return &http.Response{StatusCode: http.StatusOK, Body: reader, Request: req}, nil
	})}}}
	want := engine.ImportedService{ServiceID: "service", Sockets: map[string]string{"web": "socket"}}
	go func() { _ = json.NewEncoder(writer).Encode(want) }()
	got, watch, err := c.ImportService(t.Context(), "alice", "preview")
	require.NoError(t, err)
	defer watch.Close()
	require.Equal(t, &want, got)
	require.NoError(t, writer.Close())
	_, err = watch.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func TestServiceShareNotProxied(t *testing.T) {
	c := &Client{closeCtx: context.Background()}
	for _, path := range []string{engine.ImportServiceEndpoint, engine.ShareServiceEndpoint} {
		w := httptest.NewRecorder()
		c.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		require.Equal(t, http.StatusForbidden, w.Code)
	}
}
