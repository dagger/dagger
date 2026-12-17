package core

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type mockMerkleCAS struct {
	mu            sync.Mutex
	blobs         map[string][]byte
	manifests     map[string][]byte
	blobsUploaded int
	blobsDeduped  int
	blobsFetched  int
	packsFetched  int
	disablePack   bool
	delay         time.Duration
}

func newMockMerkleCAS(t *testing.T) (*mockMerkleCAS, *httptest.Server) {
	t.Helper()
	cas := &mockMerkleCAS{
		blobs:     map[string][]byte{},
		manifests: map[string][]byte{},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cas.delay > 0 {
			time.Sleep(cas.delay)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/blobs/pack":
			if cas.disablePack {
				http.NotFound(w, r)
				return
			}
			var digests []string
			if err := json.NewDecoder(r.Body).Decode(&digests); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			var hdr [40]byte
			cas.mu.Lock()
			cas.packsFetched++
			items := make([][2][]byte, 0, len(digests))
			for _, d := range digests {
				body, ok := cas.blobs[d]
				if !ok {
					cas.mu.Unlock()
					http.NotFound(w, r)
					return
				}
				rawHex, err := hex.DecodeString(d)
				if err != nil || len(rawHex) != 32 {
					cas.mu.Unlock()
					http.Error(w, "bad digest", http.StatusBadRequest)
					return
				}
				cas.blobsFetched++
				items = append(items, [2][]byte{rawHex, body})
			}
			cas.mu.Unlock()
			for _, it := range items {
				copy(hdr[:32], it[0])
				binary.BigEndian.PutUint64(hdr[32:40], uint64(len(it[1])))
				_, _ = w.Write(hdr[:])
				_, _ = w.Write(it[1])
			}
		case r.Method == http.MethodPost && r.URL.Path == "/blobs/missing":
			var req []string
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			cas.mu.Lock()
			var missing []string
			for _, d := range req {
				if _, ok := cas.blobs[d]; ok {
					cas.blobsDeduped++
				} else {
					missing = append(missing, d)
				}
			}
			cas.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(missing)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/blobs/"):
			digest := strings.TrimPrefix(r.URL.Path, "/blobs/")
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			cas.mu.Lock()
			cas.blobs[digest] = body
			cas.blobsUploaded++
			cas.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/blobs/"):
			digest := strings.TrimPrefix(r.URL.Path, "/blobs/")
			cas.mu.Lock()
			body, ok := cas.blobs[digest]
			if ok {
				cas.blobsFetched++
			}
			cas.mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(body)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/seeds/"):
			key, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/seeds/"))
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			cas.mu.Lock()
			cas.manifests[key] = body
			cas.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/seeds/"):
			key, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/seeds/"))
			cas.mu.Lock()
			body, ok := cas.manifests[key]
			cas.mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return cas, srv
}

func TestExecSeedRemoteMerkleDedupAndHydrate(t *testing.T) {
	ctx := context.Background()
	cas, srv := newMockMerkleCAS(t)

	// Engine A publishes Commit 1 with 10 files (simulating dep-graph + 9 CGU .o files).
	engineADir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(engineADir, "crate-1", "s-001"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(engineADir, "crate-1", "s-001", "dep-graph.bin"), []byte("graph-v1"), 0o644))
	for i := 0; i < 9; i++ {
		name := filepath.Join(engineADir, "crate-1", "s-001", "cgu-"+string(rune('0'+i))+".o")
		require.NoError(t, os.WriteFile(name, []byte("obj-content-"+string(rune('0'+i))), 0o644))
	}
	clientA := newExecSeedRemoteClient(srv.URL, 5*time.Second, t.TempDir())
	require.NoError(t, clientA.publishDir(ctx, "rust-inc:demo:1", engineADir))
	require.Equal(t, 10, cas.blobsUploaded)
	require.Equal(t, 0, cas.blobsDeduped)

	// Commit 2: new session dir, 8 of 9 .o files byte-identical, only dep-graph.bin + cgu-0.o changed!
	engineADir2 := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(engineADir2, "crate-1", "s-002"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(engineADir2, "crate-1", "s-002", "dep-graph.bin"), []byte("graph-v2"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(engineADir2, "crate-1", "s-002", "cgu-0.o"), []byte("obj-content-0-MODIFIED"), 0o644))
	for i := 1; i < 9; i++ {
		name := filepath.Join(engineADir2, "crate-1", "s-002", "cgu-"+string(rune('0'+i))+".o")
		require.NoError(t, os.WriteFile(name, []byte("obj-content-"+string(rune('0'+i))), 0o644))
	}
	require.NoError(t, clientA.publishDir(ctx, "rust-inc:demo:1", engineADir2))
	// Only 2 new blobs uploaded (dep-graph.bin + cgu-0.o); 8 unchanged .o blobs deduped!
	require.Equal(t, 12, cas.blobsUploaded)
	require.Equal(t, 8, cas.blobsDeduped)

	// Brand-new Engine B (empty disk) hydrates Commit 2!
	blobCacheB := t.TempDir()
	clientB := newExecSeedRemoteClient(srv.URL, 5*time.Second, blobCacheB)
	destB1 := t.TempDir()
	hit, err := clientB.hydrateDir(ctx, "rust-inc:demo:1", destB1)
	require.NoError(t, err)
	require.True(t, hit)
	gotGraph, err := os.ReadFile(filepath.Join(destB1, "crate-1", "s-002", "dep-graph.bin"))
	require.NoError(t, err)
	require.Equal(t, "graph-v2", string(gotGraph))
	gotObj0, err := os.ReadFile(filepath.Join(destB1, "crate-1", "s-002", "cgu-0.o"))
	require.NoError(t, err)
	require.Equal(t, "obj-content-0-MODIFIED", string(gotObj0))
	require.Equal(t, 10, cas.blobsFetched)
	require.Equal(t, 1, cas.packsFetched)

	// Second hydrate on Engine B (semi-warm runner): 0 remote blob fetches (10/10 from local blob cache)!
	destB2 := t.TempDir()
	hit, err = clientB.hydrateDir(ctx, "rust-inc:demo:1", destB2)
	require.NoError(t, err)
	require.True(t, hit)
	require.Equal(t, 10, cas.blobsFetched)
	require.Equal(t, 1, cas.packsFetched)

	// Fallback when /blobs/pack is disabled: individual GETs still hydrate cleanly.
	cas.disablePack = true
	clientFallback := newExecSeedRemoteClient(srv.URL, 5*time.Second, t.TempDir())
	destB3 := t.TempDir()
	hit, err = clientFallback.hydrateDir(ctx, "rust-inc:demo:1", destB3)
	require.NoError(t, err)
	require.True(t, hit)
	require.Equal(t, 20, cas.blobsFetched)
	cas.disablePack = false

	// Timeout fallback: slow server returns error cleanly within bounded timeout.
	cas.delay = 250 * time.Millisecond
	clientSlow := newExecSeedRemoteClient(srv.URL, 50*time.Millisecond, t.TempDir())
	hit, err = clientSlow.hydrateDir(ctx, "rust-inc:demo:1", t.TempDir())
	require.Error(t, err)
	require.False(t, hit)
}
