//go:build unix

package mac

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
)

func TestXcodesToolCache(t *testing.T) {
	payload := []byte("test xcodes executable")
	archive, release := testXcodesToolRelease(t, "xcodes", payload)
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if downloads.Add(1) == 1 {
			_, _ = w.Write(bytes.Repeat([]byte{'X'}, len(archive)))
			return
		}
		_, _ = w.Write(archive)
	}))
	defer server.Close()
	release.url = server.URL
	dir := t.TempDir()
	executable := filepath.Join(dir, "xcodes-test")

	_, err := release.ensure(t.Context(), executable)
	require.ErrorContains(t, err, "verify the Xcodes helper archive")
	require.NoFileExists(t, executable)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "xcodes-test.lock", entries[0].Name())

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	results := make(chan error, 2)
	for range 2 {
		go func() {
			path, err := release.ensure(ctx, executable)
			if err == nil && path != executable {
				err = fmt.Errorf("got executable path %q, want %q", path, executable)
			}
			results <- err
		}()
	}
	for range 2 {
		require.NoError(t, <-results)
	}
	require.True(t, release.validExecutable(executable))
	require.Equal(t, int32(2), downloads.Load())

	// Replace the cached bytes with different data of the same length.
	require.NoError(t, os.WriteFile(executable, bytes.Repeat([]byte{'X'}, len(payload)), 0700))
	_, err = release.ensure(t.Context(), executable)
	require.NoError(t, err)
	require.True(t, release.validExecutable(executable))
	require.Equal(t, int32(3), downloads.Load())

	// A symlink to a valid executable must still be rejected and replaced.
	target := filepath.Join(dir, "target")
	require.NoError(t, os.Rename(executable, target))
	require.NoError(t, os.Symlink(target, executable))
	_, err = release.ensure(t.Context(), executable)
	require.NoError(t, err)
	require.True(t, release.validExecutable(executable))
	require.True(t, release.validExecutable(target))
	require.Equal(t, int32(4), downloads.Load())
}

func TestXcodesToolRejectsInvalidExecutable(t *testing.T) {
	for _, test := range []struct {
		name   string
		member string
		alter  func(*xcodesToolRelease)
		want   string
	}{
		{name: "unexpected member", member: "other", want: "invalid executable entry"},
		{name: "wrong digest", member: "xcodes", alter: func(r *xcodesToolRelease) {
			r.executableSHA256 = r.archiveSHA256
		}, want: "verify the Xcodes helper executable"},
		{name: "oversized member", member: "xcodes", alter: func(r *xcodesToolRelease) {
			r.executableSize--
		}, want: "invalid executable entry"},
	} {
		t.Run(test.name, func(t *testing.T) {
			archive, release := testXcodesToolRelease(t, test.member, []byte("test xcodes executable"))
			if test.alter != nil {
				test.alter(&release)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(archive)
			}))
			defer server.Close()
			release.url = server.URL
			executable := filepath.Join(t.TempDir(), "xcodes-test")
			_, err := release.ensure(t.Context(), executable)
			require.ErrorContains(t, err, test.want)
			require.NoFileExists(t, executable)
		})
	}
}

func TestXcodesToolLockCancellation(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "xcodes-test")
	lock := flock.New(executable + ".lock")
	require.NoError(t, lock.Lock())
	defer lock.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := (xcodesToolRelease{}).ensure(ctx, executable)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoFileExists(t, executable)
}

func testXcodesToolRelease(t *testing.T, member string, payload []byte) ([]byte, xcodesToolRelease) {
	t.Helper()
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	f, err := z.Create(member)
	require.NoError(t, err)
	_, err = f.Write(payload)
	require.NoError(t, err)
	require.NoError(t, z.Close())
	return archive.Bytes(), xcodesToolRelease{
		archiveSize:      int64(archive.Len()),
		archiveSHA256:    fmt.Sprintf("%x", sha256.Sum256(archive.Bytes())),
		executableSize:   int64(len(payload)),
		executableSHA256: fmt.Sprintf("%x", sha256.Sum256(payload)),
	}
}
