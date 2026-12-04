package mac

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCuaReleaseVerificationAndRetry(t *testing.T) {
	payload := []byte("test Cua executable")
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tarball := tar.NewWriter(gz)
	require.NoError(t, tarball.WriteHeader(&tar.Header{Name: "cua", Mode: 0755, Size: int64(len(payload))}))
	_, err := tarball.Write(payload)
	require.NoError(t, err)
	require.NoError(t, tarball.Close())
	require.NoError(t, gz.Close())

	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if downloads.Add(1) == 1 {
			_, _ = w.Write(bytes.Repeat([]byte{'X'}, archive.Len()))
			return
		}
		_, _ = w.Write(archive.Bytes())
	}))
	defer server.Close()
	executable := filepath.Join(t.TempDir(), "cua")
	release := cuaRelease{
		url: server.URL, size: int64(archive.Len()),
		archiveSHA256:    fmt.Sprintf("%x", sha256.Sum256(archive.Bytes())),
		executableSHA256: fmt.Sprintf("%x", sha256.Sum256(payload)),
		executableSize:   int64(len(payload)),
	}
	require.ErrorContains(t, installCuaExecutable(t.Context(), executable, release), "archive failed SHA-256")
	require.NoFileExists(t, executable)
	require.NoError(t, installCuaExecutable(t.Context(), executable, release))
	require.True(t, validCuaExecutable(executable, release.executableSHA256))
	require.NoError(t, installCuaExecutable(t.Context(), executable, release))
	require.Equal(t, int32(2), downloads.Load())
	require.NoError(t, os.WriteFile(executable, []byte("corrupt"), 0700))
	require.NoError(t, installCuaExecutable(t.Context(), executable, release))
	require.True(t, validCuaExecutable(executable, release.executableSHA256))
	require.Equal(t, int32(3), downloads.Load())
}

func TestCuaBootstrapSharesStartup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	boot := newCuaBootstrap(t.TempDir())
	started := make(chan struct{})
	finish := make(chan struct{})
	client := new(cuaTransport)
	var calls atomic.Int32
	boot.start = func(ctx context.Context) (*cuaTransport, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-finish:
			return client, nil
		}
	}
	t.Cleanup(func() { require.NoError(t, boot.Close()) })
	canceled, stop := context.WithCancel(ctx)
	defer stop()
	first := make(chan error, 1)
	go func() {
		_, err := boot.Connect(canceled)
		first <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop()
	require.ErrorIs(t, <-first, context.Canceled)
	close(finish)
	for range 2 {
		got, err := boot.Connect(ctx)
		require.NoError(t, err)
		require.Same(t, client, got)
	}
	require.Equal(t, int32(1), calls.Load())
	require.NoError(t, boot.Close())
	_, err := boot.Connect(ctx)
	require.ErrorIs(t, err, net.ErrClosed)
}

func TestCuaBootstrapRetriesFailedStartup(t *testing.T) {
	boot := newCuaBootstrap(t.TempDir())
	defer boot.Close()
	var calls atomic.Int32
	boot.start = func(context.Context) (*cuaTransport, error) {
		if calls.Add(1) == 1 {
			return nil, context.DeadlineExceeded
		}
		return new(cuaTransport), nil
	}
	_, err := boot.Connect(t.Context())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = boot.Connect(t.Context())
	require.NoError(t, err)
	require.Equal(t, int32(2), calls.Load())
}
