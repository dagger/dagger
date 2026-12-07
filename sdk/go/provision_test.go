package dagger

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"dagger.io/dagger/engineconn"
	"github.com/adrg/xdg"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

func TestProvision(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmpdir := t.TempDir()
	t.Cleanup(xdg.Reload)
	t.Setenv("XDG_CACHE_HOME", tmpdir)
	xdg.Reload()
	cacheDir := filepath.Join(tmpdir, "dagger")

	// ignore DAGGER_SESSION_PORT
	origSessionPort, sessionPortSet := os.LookupEnv("DAGGER_SESSION_PORT")
	if sessionPortSet {
		defer os.Setenv("DAGGER_SESSION_PORT", origSessionPort)
	}
	os.Unsetenv("DAGGER_SESSION_PORT")

	binPath, binPathSet := os.LookupEnv("_EXPERIMENTAL_DAGGER_CLI_BIN")
	if binPathSet {
		defer os.Setenv("_EXPERIMENTAL_DAGGER_CLI_BIN", binPath)
		require.NoError(t, os.Unsetenv("_EXPERIMENTAL_DAGGER_CLI_BIN"))
	}

	if cliURL := os.Getenv("_INTERNAL_DAGGER_TEST_CLI_URL"); cliURL != "" {
		// If explicitly requested to test against a certain URL, use that
		checksumsURL := os.Getenv("_INTERNAL_DAGGER_TEST_CLI_CHECKSUMS_URL")
		require.NotEmpty(t, checksumsURL, "a CLI archive URL requires a checksums URL")
		engineconn.OverrideCLIArchiveURL = cliURL
		engineconn.OverrideChecksumsURL = checksumsURL
		defer func() {
			engineconn.OverrideCLIArchiveURL = ""
			engineconn.OverrideChecksumsURL = ""
		}()
	} else if binPathSet {
		// Otherwise if _EXPERIMENTAL_DAGGER_CLI_BIN is set, create a mock http server for it
		archiveName := fmt.Sprintf("dagger_v%s_%s_%s.tar.gz", engineconn.CLIVersion, runtime.GOOS, runtime.GOARCH)

		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer l.Close()

		engineconn.OverrideCLIArchiveURL = fmt.Sprintf("http://%s/dagger/releases/%s/%s", l.Addr().String(), engineconn.CLIVersion, archiveName)
		engineconn.OverrideChecksumsURL = fmt.Sprintf("http://%s/dagger/releases/%s/checksums.txt", l.Addr().String(), engineconn.CLIVersion)
		defer func() {
			engineconn.OverrideCLIArchiveURL = ""
			engineconn.OverrideChecksumsURL = ""
		}()

		basePath := fmt.Sprintf("dagger/releases/%s/", engineconn.CLIVersion)

		archiveBytes := createCLIArchive(t, binPath)
		archivePath := path.Join(basePath, archiveName)

		checksum := sha256.Sum256(archiveBytes.Bytes())
		checksumFileContents := fmt.Sprintf("%x  %s\n", checksum, archiveName)
		checksumPath := path.Join(basePath, "checksums.txt")

		go http.Serve(l, http.FileServer(http.FS(fstest.MapFS{
			checksumPath: &fstest.MapFile{
				Data:    []byte(checksumFileContents),
				Mode:    0o644,
				ModTime: time.Now(),
			},
			archivePath: &fstest.MapFile{
				Data:    archiveBytes.Bytes(),
				Mode:    0o755,
				ModTime: time.Now(),
			},
		})))
	}

	// Put an old CLI in the cache to check that provisioning removes it.
	err := os.MkdirAll(cacheDir, 0700)
	require.NoError(t, err)
	oldCLIPath := filepath.Join(cacheDir, "dagger-0.0.0")
	require.NoError(t, os.WriteFile(oldCLIPath, nil, 0o600))

	binName := "dagger-" + engineconn.CLIVersion
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	cachedCLIPath := filepath.Join(cacheDir, binName)

	run := func() error {
		c, err := Connect(ctx, WithLogOutput(os.Stderr))
		if err != nil {
			return fmt.Errorf("failed to connect: %w", err)
		}
		defer c.Close()
		// do a trivial query to ensure the engine is actually there
		err = c.Do(ctx, &Request{Query: "{ defaultPlatform }"}, &Response{})
		if err != nil {
			return fmt.Errorf("failed to query: %w", err)
		}
		return nil
	}

	// force 1 first to avoid parallel downloads
	require.NoError(t, run())
	require.FileExists(t, cachedCLIPath, "provisioning did not cache the requested CLI")
	require.NoFileExists(t, oldCLIPath, "provisioning did not remove the old CLI")

	parallelism := runtime.NumCPU()
	start := make(chan struct{})
	var eg errgroup.Group
	for i := 0; i < parallelism; i++ {
		eg.Go(func() error {
			<-start
			return run()
		})
	}
	close(start)
	require.NoError(t, eg.Wait())

	entries, err := os.ReadDir(cacheDir)
	require.NoError(t, err)

	daggers := []string{}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "dagger-") {
			daggers = append(daggers, ent.Name())
		}
	}
	require.Equal(t, []string{binName}, daggers)
}

func createCLIArchive(t *testing.T, binPath string) *bytes.Buffer {
	t.Helper()

	buf := bytes.NewBuffer(nil)
	gzw := gzip.NewWriter(buf)
	defer gzw.Close()
	tw := tar.NewWriter(gzw)
	defer tw.Close()

	f, err := os.Open(binPath)
	require.NoError(t, err)
	defer f.Close()
	stat, err := f.Stat()
	require.NoError(t, err)
	hdr, err := tar.FileInfoHeader(stat, "")
	require.NoError(t, err)
	hdr.Name = "dagger"
	require.NoError(t, tw.WriteHeader(hdr))
	_, err = io.Copy(tw, f)
	require.NoError(t, err)

	return buf
}
