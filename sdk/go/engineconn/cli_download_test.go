package engineconn

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adrg/xdg"
	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
)

const (
	// The environment variables that make TestCLIDownloaderChild the helper
	// process of TestCLIDownloaderConcurrentProcesses.
	downloadChildEnv    = "_DAGGER_TEST_CLI_DOWNLOAD_CHILD"
	downloadArchiveEnv  = "_DAGGER_TEST_CLI_DOWNLOAD_ARCHIVE_URL"
	downloadChecksumEnv = "_DAGGER_TEST_CLI_DOWNLOAD_CHECKSUMS_URL"

	downloadTestRef = "1.2.3"

	// How long the tests that download wait for a download. They take less
	// than a second, so only a lock that is never released reaches it.
	downloadTestTimeout = 30 * time.Second
)

// Several dagger processes that need the same CLI release at the same time
// download it once, and all of them use the file the first one renamed into
// place.
//
// The processes are separate because the lock exists for them: a fix that held
// only an in-process mutex would pass a test made of goroutines.
func TestCLIDownloaderConcurrentProcesses(t *testing.T) {
	t.Parallel()

	const processes = 8
	cli := []byte("#!/bin/sh\necho fake dagger\n")
	archive := fakeCLIArchive(t, cli)
	archiveName := cliArchiveName("v" + downloadTestRef)

	var checksumRequests, archiveRequests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		checksumRequests.Add(1)
		fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(archive), archiveName)
	})
	mux.HandleFunc("/"+archiveName, func(w http.ResponseWriter, r *http.Request) {
		archiveRequests.Add(1)
		// Long enough that every process is waiting for the first one's
		// download when it ends.
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(archive)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	exe, err := os.Executable()
	require.NoError(t, err)
	cacheHome := t.TempDir()
	// A child that does not end, such as one that waits for a lock that is
	// never released, is killed, which closes its pipes.
	ctx, cancel := context.WithTimeout(context.Background(), downloadTestTimeout)
	t.Cleanup(cancel)
	env := append(os.Environ(),
		"XDG_CACHE_HOME="+cacheHome,
		downloadChildEnv+"=1",
		downloadArchiveEnv+"="+server.URL+"/"+archiveName,
		downloadChecksumEnv+"="+server.URL+"/checksums.txt",
	)

	type child struct {
		cmd    *exec.Cmd
		stdin  io.WriteCloser
		stdout *bufio.Scanner
		stderr *bytes.Buffer
	}
	children := make([]*child, processes)
	for i := range children {
		c := &child{
			cmd:    exec.CommandContext(ctx, exe, "-test.run=^TestCLIDownloaderChild$", "-test.count=1"),
			stderr: new(bytes.Buffer),
		}
		c.cmd.Env = env
		c.cmd.Stderr = c.stderr
		c.stdin, err = c.cmd.StdinPipe()
		require.NoError(t, err)
		stdout, err := c.cmd.StdoutPipe()
		require.NoError(t, err)
		c.stdout = bufio.NewScanner(stdout)
		require.NoError(t, c.cmd.Start())
		children[i] = c
	}

	// Release the processes together, once every one of them is running.
	for i, c := range children {
		require.True(t, scanUntil(c.stdout, "ready"), "child %d did not start: %s", i, c.stderr)
	}
	for _, c := range children {
		require.NoError(t, c.stdin.Close())
	}

	paths := map[string]bool{}
	for i, c := range children {
		var path string
		for c.stdout.Scan() {
			if p, ok := strings.CutPrefix(c.stdout.Text(), "path: "); ok {
				path = p
			}
		}
		require.NoError(t, c.cmd.Wait(), "child %d: %s", i, c.stderr)
		require.NotEmpty(t, path, "child %d printed no path: %s", i, c.stderr)
		paths[path] = true
	}

	binName := daggerCLIBinPrefix + downloadTestRef
	if runtime.GOOS == windowsPlatform {
		binName += ".exe"
	}
	require.Equal(t, map[string]bool{filepath.Join(cacheHome, "dagger", binName): true}, paths)
	require.Equal(t, int32(1), checksumRequests.Load(), "checksums downloaded once")
	require.Equal(t, int32(1), archiveRequests.Load(), "archive downloaded once")

	got, err := os.ReadFile(filepath.Join(cacheHome, "dagger", binName))
	require.NoError(t, err)
	require.Equal(t, cli, got)
	if runtime.GOOS != windowsPlatform {
		info, err := os.Stat(filepath.Join(cacheHome, "dagger", binName))
		require.NoError(t, err)
		require.NotZero(t, info.Mode().Perm()&0o100, "CLI is executable")
	}
}

// The helper process of TestCLIDownloaderConcurrentProcesses: it says it is
// ready, waits for its stdin to close, downloads the CLI and prints where it is.
func TestCLIDownloaderChild(t *testing.T) {
	if os.Getenv(downloadChildEnv) != "1" {
		t.Skip("helper process of TestCLIDownloaderConcurrentProcesses")
	}
	OverrideCLIArchiveURL = os.Getenv(downloadArchiveEnv)
	OverrideChecksumsURL = os.Getenv(downloadChecksumEnv)

	fmt.Println("ready")
	_, err := io.Copy(io.Discard, os.Stdin)
	require.NoError(t, err)

	path, err := (CLIDownloader{Ref: downloadTestRef, Release: true}).Download(context.Background())
	require.NoError(t, err)
	fmt.Println("path: " + path)
}

// A process that waits for another process's download stops waiting when its
// context ends, and does not download the CLI itself.
func TestCLIDownloaderWaitHonorsContext(t *testing.T) {
	cacheHome := useCLICacheHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL)
	}))
	t.Cleanup(server.Close)
	overrideCLIURLs(t, server.URL+"/"+cliArchiveName("v"+downloadTestRef), server.URL+"/checksums.txt")

	// Another process is downloading the CLI.
	other := flock.New(cliLockPath(cacheHome))
	locked, err := other.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	t.Cleanup(func() { _ = other.Unlock() })

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	var logs syncBuffer
	start := time.Now()
	_, err = (CLIDownloader{Ref: downloadTestRef, Release: true, LogOutput: &logs}).Download(ctx)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 5*time.Second)
	require.Contains(t, logs.String(), "Waiting for another process to download CLI... ")
}

// When the download that holds the lock fails, a process that waits for it
// downloads the CLI itself, instead of failing with the first one's error or
// waiting for ever.
func TestCLIDownloaderFailedDownloadReleasesLock(t *testing.T) {
	cacheHome := useCLICacheHome(t)
	cli := []byte("#!/bin/sh\necho fake dagger\n")
	archive := fakeCLIArchive(t, cli)
	archiveName := cliArchiveName("v" + downloadTestRef)

	var archiveRequests atomic.Int32
	failFirst := make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(failFirst) })
	mux := http.NewServeMux()
	mux.HandleFunc("/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(archive), archiveName)
	})
	mux.HandleFunc("/"+archiveName, func(w http.ResponseWriter, r *http.Request) {
		if archiveRequests.Add(1) == 1 {
			// The first download fails once the other process waits for it.
			<-failFirst
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(archive)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	// Registered after server.Close, so that a failed test does not leave the
	// server waiting for the first request.
	t.Cleanup(releaseFirst)
	overrideCLIURLs(t, server.URL+"/"+archiveName, server.URL+"/checksums.txt")

	type result struct {
		path string
		err  error
	}
	ctx, cancel := context.WithTimeout(context.Background(), downloadTestTimeout)
	t.Cleanup(cancel)
	download := func(logs io.Writer) <-chan result {
		done := make(chan result, 1)
		go func() {
			path, err := (CLIDownloader{Ref: downloadTestRef, Release: true, LogOutput: logs}).Download(ctx)
			done <- result{path, err}
		}()
		return done
	}

	first := download(nil)
	require.Eventually(t, func() bool { return archiveRequests.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	var waiterLogs syncBuffer
	second := download(&waiterLogs)
	require.Eventually(t, func() bool {
		return strings.Contains(waiterLogs.String(), "Waiting for another process to download CLI... ")
	}, 5*time.Second, 10*time.Millisecond)
	releaseFirst()

	firstResult := <-first
	require.ErrorContains(t, firstResult.err, "503 Service Unavailable")
	secondResult := <-second
	require.NoError(t, secondResult.err)

	binName := daggerCLIBinPrefix + downloadTestRef
	if runtime.GOOS == windowsPlatform {
		binName += ".exe"
	}
	require.Equal(t, filepath.Join(cacheHome, "dagger", binName), secondResult.path)
	got, err := os.ReadFile(secondResult.path)
	require.NoError(t, err)
	require.Equal(t, cli, got)
	require.Equal(t, int32(2), archiveRequests.Load())
	require.Contains(t, waiterLogs.String(), "Waiting for another process to download CLI... OK!\nDownloading CLI... OK!\n")
}

// useCLICacheHome makes the CLI cache of this test an empty directory.
func useCLICacheHome(t *testing.T) string {
	t.Helper()
	cacheHome := t.TempDir()
	// Registered first, so that it runs after t.Setenv put the old value back.
	t.Cleanup(xdg.Reload)
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	xdg.Reload()
	require.NoError(t, os.MkdirAll(filepath.Join(cacheHome, "dagger"), 0o700))
	return cacheHome
}

func overrideCLIURLs(t *testing.T, archiveURL, checksumsURL string) {
	t.Helper()
	previousArchive, previousChecksums := OverrideCLIArchiveURL, OverrideChecksumsURL
	OverrideCLIArchiveURL, OverrideChecksumsURL = archiveURL, checksumsURL
	t.Cleanup(func() { OverrideCLIArchiveURL, OverrideChecksumsURL = previousArchive, previousChecksums })
}

// cliLockPath is the lock file of the CLI that the tests of this file download.
func cliLockPath(cacheHome string) string {
	binName := daggerCLIBinPrefix + downloadTestRef
	if runtime.GOOS == windowsPlatform {
		binName += ".exe"
	}
	return filepath.Join(cacheHome, "dagger", "lock-"+binName)
}

// syncBuffer is a bytes.Buffer that a test can read while a download writes it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func scanUntil(scanner *bufio.Scanner, line string) bool {
	for scanner.Scan() {
		if scanner.Text() == line {
			return true
		}
	}
	return false
}

// fakeCLIArchive is an archive of a release for this platform, as
// extractTarCLI or extractZip unpack it, with cli as the CLI binary.
func fakeCLIArchive(t *testing.T, cli []byte) []byte {
	t.Helper()
	var archive bytes.Buffer
	if runtime.GOOS == windowsPlatform {
		zw := zip.NewWriter(&archive)
		w, err := zw.Create("dagger.exe")
		require.NoError(t, err)
		_, err = w.Write(cli)
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		return archive.Bytes()
	}
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "dagger", Mode: 0o755, Size: int64(len(cli))}))
	_, err := tw.Write(cli)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return archive.Bytes()
}
