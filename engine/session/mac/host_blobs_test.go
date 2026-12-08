package mac

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bazelbuild/remote-apis-sdks/go/pkg/digest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestHostBlobStoreVerifiesAndScopesPersistentData(t *testing.T) {
	ctx := t.Context()
	store := hostBlobStore{dir: t.TempDir(), maxBytes: 1024, maxFiles: 8}
	scope, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	data := []byte("verified workspace input")
	d := digest.NewFromBlob(data)
	load := func() ([]byte, error) { return data, nil }
	wrong := func() ([]byte, error) { return []byte("unverified workspace input"), nil }
	require.Equal(t, codes.DataLoss, status.Code(store.retain(ctx, scope, d, wrong)))
	_, err := store.read(ctx, scope, d)
	require.Equal(t, codes.NotFound, status.Code(err))
	require.NoError(t, store.retain(ctx, scope, d, load))

	reopened := hostBlobStore{dir: store.dir, maxBytes: store.maxBytes, maxFiles: store.maxFiles}
	_, err = reopened.read(ctx, other, d)
	require.Equal(t, codes.NotFound, status.Code(err))
	content, err := reopened.read(ctx, scope, d)
	require.NoError(t, err)
	require.Equal(t, data, content)

	path := filepath.Join(store.dir, hostBlobFilename(scope, d))
	require.NoError(t, os.WriteFile(path, make([]byte, len(data)), 0600))
	_, err = reopened.read(ctx, scope, d)
	require.Equal(t, codes.NotFound, status.Code(err))
	require.NoFileExists(t, path)
}

func TestHostBlobStoreBoundsDiskUse(t *testing.T) {
	ctx := t.Context()
	store := hostBlobStore{dir: t.TempDir(), maxBytes: 8, maxFiles: 2}
	scope := strings.Repeat("a", 64)
	retain := func(text string) digest.Digest {
		t.Helper()
		data := []byte(text)
		d := digest.NewFromBlob(data)
		require.NoError(t, store.retain(ctx, scope, d, func() ([]byte, error) { return data, nil }))
		return d
	}
	old := retain("old!")
	oldPath := filepath.Join(store.dir, hostBlobFilename(scope, old))
	require.NoError(t, os.Chtimes(oldPath, time.Unix(1, 0), time.Unix(1, 0)))
	recent := retain("new!")
	orphan := filepath.Join(store.dir, "partial-for-test")
	require.NoError(t, os.WriteFile(orphan, []byte("incomplete"), 0600))
	latest := retain("1234")
	require.NoFileExists(t, oldPath)
	require.NoFileExists(t, orphan)
	for _, d := range []digest.Digest{recent, latest} {
		_, err := store.read(ctx, scope, d)
		require.NoError(t, err)
	}

	ctx, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, store.retain(ctx, scope, old, nil), context.Canceled)
}

func TestHostBlobLeaseRejectsNestedOutputs(t *testing.T) {
	l := &hostBlobLease{}
	d := digest.NewFromBlob([]byte("output"))
	md := metadata.Pairs(HostBlobHeader, "retain-output", HostBlobDigestHeader, d.Hash, HostBlobSizeHeader, strconv.FormatInt(d.Size, 10))
	require.Equal(t, codes.PermissionDenied, status.Code(l.transfer(t.Context(), md, nil)))
}

func TestHostBlobStoreMakesRoomOnEviction(t *testing.T) {
	for _, limit := range []struct {
		name  string
		bytes int64
		files int
	}{
		{name: "bytes", bytes: 10, files: 100},
		{name: "files", bytes: 100, files: 10},
	} {
		t.Run(limit.name, func(t *testing.T) {
			store := hostBlobStore{dir: t.TempDir(), maxBytes: limit.bytes, maxFiles: limit.files}
			scope := strings.Repeat("a", 64)
			for i := range 11 {
				data := []byte{byte(i)}
				d := digest.NewFromBlob(data)
				require.NoError(t, store.retain(t.Context(), scope, d, func() ([]byte, error) { return data, nil }))
			}
			entries, err := os.ReadDir(store.dir)
			require.NoError(t, err)
			files := 0
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), scope+"-") {
					files++
				}
			}
			require.Equal(t, 9, files)
		})
	}
}
