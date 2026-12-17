package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sync/errgroup"

	"github.com/dagger/dagger/engine/slog"
	bkcache "github.com/dagger/dagger/engine/snapshots"
)

const (
	// envExecSeedRemoteURL configures an optional remote Merkle CAS server for
	// Tier-2 volatile exec seeds (best-effort hydrate on local miss + async delta
	// publish on exit 0).
	envExecSeedRemoteURL = "DAGGER_EXEC_SEED_REMOTE_URL"

	// envExecSeedRemoteTimeout overrides the bounded hydrate timeout (e.g. "5s").
	envExecSeedRemoteTimeout = "DAGGER_EXEC_SEED_REMOTE_TIMEOUT"

	// envExecSeedBlobCacheDir overrides the local CAS blob cache dir used to
	// avoid re-downloading unchanged blobs across runs/keys on the same runner.
	envExecSeedBlobCacheDir = "DAGGER_EXEC_SEED_BLOB_CACHE_DIR"

	defaultExecSeedRemoteTimeout  = 10 * time.Second
	defaultExecSeedPublishTimeout = 60 * time.Second
	execSeedTransferConcurrency   = 16
	execSeedUploadConcurrency     = 2
	execSeedPublishSlots          = 1
)

// ExecSeedManifest is the tiny content-addressed Merkle directory manifest
// stored under seedKey on the remote cache service. Individual file payloads
// live in the content-addressed blob store keyed by SHA256.
type ExecSeedManifest struct {
	Version  int                    `json:"version"`
	SeedKey  string                 `json:"seedKey"`
	Files    []ExecSeedManifestFile `json:"files"`
	Symlinks []ExecSeedManifestLink `json:"symlinks,omitempty"`
	Dirs     []string               `json:"dirs,omitempty"`
}

type ExecSeedManifestFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size"`
}

type ExecSeedManifestLink struct {
	Path   string `json:"path"`
	Target string `json:"target"`
}

// execSeedRemoteClient speaks the Merkle seed CAS protocol over HTTP:
//   - GET  /seeds/<escapedKey>   -> ExecSeedManifest JSON (404 on miss)
//   - PUT  /seeds/<escapedKey>   <- ExecSeedManifest JSON
//   - POST /blobs/missing        <- []string (sha256s) -> []string (missing sha256s)
//   - GET  /blobs/<sha256>       -> zstd-compressed file bytes
//   - PUT  /blobs/<sha256>       <- zstd-compressed file bytes
type execSeedRemoteClient struct {
	baseURL        string
	httpClient     *http.Client
	hydrateTimeout time.Duration
	publishTimeout time.Duration
	blobCacheDir   string
	publishSem     chan struct{}
}

func newExecSeedRemoteFromEnv() *execSeedRemoteClient {
	rawURL := strings.TrimSpace(os.Getenv(envExecSeedRemoteURL))
	if rawURL == "" {
		return nil
	}
	timeout := defaultExecSeedRemoteTimeout
	if rawTimeout := strings.TrimSpace(os.Getenv(envExecSeedRemoteTimeout)); rawTimeout != "" {
		if parsed, err := time.ParseDuration(rawTimeout); err == nil && parsed > 0 {
			timeout = parsed
		}
	}
	blobDir := strings.TrimSpace(os.Getenv(envExecSeedBlobCacheDir))
	if blobDir == "" {
		blobDir = "/var/lib/dagger/exec-seed-blobs"
	}
	return newExecSeedRemoteClient(rawURL, timeout, blobDir)
}

func newExecSeedRemoteClient(baseURL string, hydrateTimeout time.Duration, blobCacheDir string) *execSeedRemoteClient {
	transport := &http.Transport{
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}
	if hydrateTimeout <= 0 {
		hydrateTimeout = defaultExecSeedRemoteTimeout
	}
	return &execSeedRemoteClient{
		baseURL:        strings.TrimRight(baseURL, "/"),
		httpClient:     &http.Client{Transport: transport},
		hydrateTimeout: hydrateTimeout,
		publishTimeout: defaultExecSeedPublishTimeout,
		blobCacheDir:   blobCacheDir,
		publishSem:     make(chan struct{}, execSeedPublishSlots),
	}
}

func (c *execSeedRemoteClient) seedEndpoint(key string) string {
	return c.baseURL + "/seeds/" + url.PathEscape(key)
}

func (c *execSeedRemoteClient) blobEndpoint(digestHex string) string {
	return c.baseURL + "/blobs/" + digestHex
}

func (c *execSeedRemoteClient) fetchManifest(ctx context.Context, key string) (*ExecSeedManifest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.seedEndpoint(key), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch manifest %q: status %d", key, resp.StatusCode)
	}
	var manifest ExecSeedManifest
	if err := json.NewDecoder(resp.Body).Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode manifest %q: %w", key, err)
	}
	return &manifest, nil
}

func (c *execSeedRemoteClient) blobCachePath(digestHex string) string {
	if c.blobCacheDir == "" || len(digestHex) < 4 {
		return ""
	}
	return filepath.Join(c.blobCacheDir, digestHex[:2], digestHex)
}

func (c *execSeedRemoteClient) ensureLocalBlob(ctx context.Context, digestHex string) (string, bool, int64, error) {
	cachePath := c.blobCachePath(digestHex)
	if cachePath != "" {
		if st, err := os.Stat(cachePath); err == nil && st.Mode().IsRegular() {
			return cachePath, true, 0, nil
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.blobEndpoint(digestHex), nil)
	if err != nil {
		return "", false, 0, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", false, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false, 0, fmt.Errorf("get blob %s: status %d", digestHex, resp.StatusCode)
	}
	var compressedBytes int64
	counted := &execSeedCountingReader{r: resp.Body, n: &compressedBytes}
	zr, err := zstd.NewReader(counted)
	if err != nil {
		return "", false, 0, fmt.Errorf("zstd reader %s: %w", digestHex, err)
	}
	defer zr.Close()

	if cachePath == "" {
		// No persistent blob cache dir configured; stream into a temp file.
		tmp, err := os.CreateTemp("", "exec-seed-blob-*")
		if err != nil {
			return "", false, 0, err
		}
		h := sha256.New()
		if _, err := io.Copy(io.MultiWriter(tmp, h), zr); err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
			return "", false, 0, err
		}
		if err := tmp.Close(); err != nil {
			os.Remove(tmp.Name())
			return "", false, 0, err
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != digestHex {
			os.Remove(tmp.Name())
			return "", false, 0, fmt.Errorf("blob digest mismatch: got %s want %s", got, digestHex)
		}
		return tmp.Name(), false, compressedBytes, nil
	}

	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return "", false, 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(cachePath), ".tmp-*")
	if err != nil {
		return "", false, 0, err
	}
	tmpName := tmp.Name()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), zr); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", false, 0, err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", false, 0, err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != digestHex {
		os.Remove(tmpName)
		return "", false, 0, fmt.Errorf("blob digest mismatch: got %s want %s", got, digestHex)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		os.Remove(tmpName)
		return "", false, 0, err
	}
	if err := os.Rename(tmpName, cachePath); err != nil {
		os.Remove(tmpName)
		// Another concurrent worker may have placed the identical blob.
		if st, stErr := os.Stat(cachePath); stErr == nil && st.Mode().IsRegular() {
			return cachePath, false, compressedBytes, nil
		}
		return "", false, 0, err
	}
	return cachePath, false, compressedBytes, nil
}

// storeCompressedBlob verifies, zstd-decompresses, and atomically installs a
// single blob into blobCacheDir (with 0444 read-only permissions so snapshots
// can safely hardlink it zero-copy). Returns the local path.
func (c *execSeedRemoteClient) storeCompressedBlob(digestHex string, zstdData []byte) (string, error) {
	zr, err := zstd.NewReader(bytes.NewReader(zstdData))
	if err != nil {
		return "", fmt.Errorf("zstd reader %s: %w", digestHex, err)
	}
	defer zr.Close()

	cachePath := c.blobCachePath(digestHex)
	var tmp *os.File
	if cachePath == "" {
		tmp, err = os.CreateTemp("", "exec-seed-blob-*")
		if err != nil {
			return "", err
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
			return "", err
		}
		tmp, err = os.CreateTemp(filepath.Dir(cachePath), ".tmp-*")
		if err != nil {
			return "", err
		}
	}
	tmpName := tmp.Name()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), zr); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != digestHex {
		os.Remove(tmpName)
		return "", fmt.Errorf("blob digest mismatch: got %s want %s", got, digestHex)
	}
	if cachePath == "" {
		return tmpName, nil
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, cachePath); err != nil {
		os.Remove(tmpName)
		if st, stErr := os.Stat(cachePath); stErr == nil && st.Mode().IsRegular() {
			return cachePath, nil
		}
		return "", err
	}
	return cachePath, nil
}

// fetchBlobPack fetches all missing digests in a single batched POST /blobs/pack
// stream ([32-byte raw sha256][8-byte big-endian zstd_len][zstd_bytes]...) and
// decompresses them in parallel across 8 workers. Returns (false, nil) if the
// server does not support /blobs/pack so callers can fall back to individual GETs.
func (c *execSeedRemoteClient) fetchBlobPack(
	ctx context.Context,
	digests []string,
	onBlob func(digestHex, localPath string, zstdLen int64),
) (bool, error) {
	if len(digests) == 0 {
		return true, nil
	}
	body, err := json.Marshal(digests)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/blobs/pack", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("post /blobs/pack: status %d", resp.StatusCode)
	}

	type packItem struct {
		digestHex string
		zstdData  []byte
	}
	items := make(chan packItem, 16)
	eg, egCtx := errgroup.WithContext(ctx)
	for range 8 {
		eg.Go(func() error {
			for item := range items {
				if err := egCtx.Err(); err != nil {
					return err
				}
				p, err := c.storeCompressedBlob(item.digestHex, item.zstdData)
				if err != nil {
					return err
				}
				onBlob(item.digestHex, p, int64(len(item.zstdData)))
			}
			return nil
		})
	}

	br := bufio.NewReaderSize(resp.Body, 256*1024)
	var hdr [40]byte
	var readErr error
	received := 0
	for {
		if egCtx.Err() != nil {
			break
		}
		_, err := io.ReadFull(br, hdr[:])
		if err == io.EOF {
			break
		}
		if err != nil {
			readErr = fmt.Errorf("read pack header: %w", err)
			break
		}
		digestHex := hex.EncodeToString(hdr[:32])
		zlen := binary.BigEndian.Uint64(hdr[32:40])
		if zlen > 512<<20 {
			readErr = fmt.Errorf("pack blob %s exceeds 512 MiB limit (%d)", digestHex, zlen)
			break
		}
		buf := make([]byte, zlen)
		if _, err := io.ReadFull(br, buf); err != nil {
			readErr = fmt.Errorf("read pack blob %s: %w", digestHex, err)
			break
		}
		received++
		select {
		case items <- packItem{digestHex: digestHex, zstdData: buf}:
		case <-egCtx.Done():
			readErr = egCtx.Err()
		}
		if readErr != nil {
			break
		}
	}
	close(items)
	if err := eg.Wait(); err != nil {
		return true, err
	}
	if readErr != nil {
		return true, readErr
	}
	if received < len(digests) {
		return true, fmt.Errorf("pack truncated: got %d of %d blobs", received, len(digests))
	}
	return true, nil
}

// hydrateDir materializes the manifest for key into destRoot using local CAS
// hardlinks plus a single batched POST /blobs/pack fetch (falling back to
// 16-way parallel GETs if the server does not support /blobs/pack).
func (c *execSeedRemoteClient) hydrateDir(ctx context.Context, key string, destRoot string) (bool, error) {
	start := time.Now()
	hctx, cancel := context.WithTimeout(ctx, c.hydrateTimeout)
	defer cancel()

	manifest, err := c.fetchManifest(hctx, key)
	if err != nil {
		return false, err
	}
	if manifest == nil {
		return false, nil
	}

	uniqueDigests, err := prepareHydrateDirs(destRoot, manifest)
	if err != nil {
		return false, err
	}

	var mu sync.Mutex
	localPaths := make(map[string]string, len(uniqueDigests))
	var tempCleanups []string
	defer func() {
		for _, p := range tempCleanups {
			_ = os.Remove(p)
		}
	}()
	var localHits atomic.Int64
	var remoteFetches atomic.Int64
	var remoteBytes atomic.Int64

	missingDigests := c.resolveCachedBlobs(uniqueDigests, localPaths, &localHits)
	if len(missingDigests) > 0 {
		err := c.fetchMissingBlobs(hctx, missingDigests, func(digestHex, p string, hit bool, nBytes int64) {
			if hit {
				localHits.Add(1)
			} else {
				remoteFetches.Add(1)
				remoteBytes.Add(nBytes)
			}
			mu.Lock()
			localPaths[digestHex] = p
			if c.blobCacheDir == "" {
				tempCleanups = append(tempCleanups, p)
			}
			mu.Unlock()
		})
		if err != nil {
			return false, err
		}
	}

	if err := materializeHydrateTree(hctx, destRoot, manifest, localPaths); err != nil {
		return false, err
	}

	slog.Info("exec seed hydrated from remote Merkle CAS",
		"seedKey", key,
		"files", len(manifest.Files),
		"localBlobHits", localHits.Load(),
		"remoteBlobsFetched", remoteFetches.Load(),
		"remoteBytesZstd", remoteBytes.Load(),
		"elapsedMs", time.Since(start).Milliseconds(),
	)
	return true, nil
}

func prepareHydrateDirs(destRoot string, manifest *ExecSeedManifest) ([]string, error) {
	for _, d := range manifest.Dirs {
		clean, err := safeRelPath(d)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Join(destRoot, clean), 0o755); err != nil {
			return nil, err
		}
	}
	uniqueDigests := make([]string, 0, len(manifest.Files))
	seenDigests := make(map[string]struct{}, len(manifest.Files))
	for _, f := range manifest.Files {
		clean, err := safeRelPath(f.Path)
		if err != nil {
			return nil, err
		}
		if dir := filepath.Dir(clean); dir != "." {
			if err := os.MkdirAll(filepath.Join(destRoot, dir), 0o755); err != nil {
				return nil, err
			}
		}
		if _, ok := seenDigests[f.SHA256]; !ok {
			seenDigests[f.SHA256] = struct{}{}
			uniqueDigests = append(uniqueDigests, f.SHA256)
		}
	}
	return uniqueDigests, nil
}

func (c *execSeedRemoteClient) resolveCachedBlobs(uniqueDigests []string, localPaths map[string]string, localHits *atomic.Int64) []string {
	missingDigests := make([]string, 0, len(uniqueDigests))
	for _, digestHex := range uniqueDigests {
		if cachePath := c.blobCachePath(digestHex); cachePath != "" {
			if st, err := os.Stat(cachePath); err == nil && st.Mode().IsRegular() {
				localPaths[digestHex] = cachePath
				localHits.Add(1)
				continue
			}
		}
		missingDigests = append(missingDigests, digestHex)
	}
	return missingDigests
}

func (c *execSeedRemoteClient) fetchMissingBlobs(ctx context.Context, missingDigests []string, onBlob func(digestHex, p string, hit bool, nBytes int64)) error {
	usedPack, err := c.fetchBlobPack(ctx, missingDigests, func(digestHex, p string, nBytes int64) {
		onBlob(digestHex, p, false, nBytes)
	})
	if err != nil || usedPack {
		return err
	}
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(execSeedTransferConcurrency)
	for _, digestHex := range missingDigests {
		eg.Go(func() error {
			p, hit, nBytes, err := c.ensureLocalBlob(egCtx, digestHex)
			if err != nil {
				return err
			}
			onBlob(digestHex, p, hit, nBytes)
			return nil
		})
	}
	return eg.Wait()
}

func materializeHydrateTree(ctx context.Context, destRoot string, manifest *ExecSeedManifest, localPaths map[string]string) error {
	// Materialize files into destRoot in parallel (zero-copy hardlink for
	// immutable >=4KB blobs on the same filesystem; copy for .lock/tiny files).
	matGroup, matCtx := errgroup.WithContext(ctx)
	matGroup.SetLimit(8)
	for _, f := range manifest.Files {
		matGroup.Go(func() error {
			if err := matCtx.Err(); err != nil {
				return err
			}
			clean, _ := safeRelPath(f.Path)
			dst := filepath.Join(destRoot, clean)
			src := localPaths[f.SHA256]
			return materializeBlobFile(src, dst, f.Path, f.Size, fs.FileMode(f.Mode))
		})
	}
	if err := matGroup.Wait(); err != nil {
		return err
	}
	for _, l := range manifest.Symlinks {
		clean, err := safeRelPath(l.Path)
		if err != nil {
			return err
		}
		dst := filepath.Join(destRoot, clean)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.Symlink(l.Target, dst); err != nil {
			return err
		}
	}
	return nil
}

// publishDir walks srcRoot, deduplicates file blobs against the remote CAS via
// one batch /blobs/missing check, uploads only missing blobs 16-way parallel
// with zstd, and atomically updates the remote seedKey manifest pointer.
func (c *execSeedRemoteClient) publishDir(ctx context.Context, key string, srcRoot string) error {
	start := time.Now()
	pctx, cancel := context.WithTimeout(ctx, c.publishTimeout)
	defer cancel()

	type scannedFile struct {
		rel  string
		abs  string
		mode uint32
		size int64
	}
	var scanned []scannedFile
	var symlinks []ExecSeedManifestLink
	var dirs []string

	err := filepath.WalkDir(srcRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == srcRoot {
			return nil
		}
		rel, err := filepath.Rel(srcRoot, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		typ := d.Type()
		if typ.IsDir() {
			dirs = append(dirs, rel)
			return nil
		}
		if typ&fs.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			symlinks = append(symlinks, ExecSeedManifestLink{Path: rel, Target: target})
			return nil
		}
		if typ.IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			scanned = append(scanned, scannedFile{
				rel:  rel,
				abs:  p,
				mode: uint32(info.Mode().Perm()),
				size: info.Size(),
			})
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Hash all files in parallel.
	files := make([]ExecSeedManifestFile, len(scanned))
	absByDigest := make(map[string]string, len(scanned))
	sizeByDigest := make(map[string]int64, len(scanned))
	var hashMu sync.Mutex

	hashGroup, hashCtx := errgroup.WithContext(pctx)
	hashGroup.SetLimit(execSeedUploadConcurrency)
	for i, sf := range scanned {
		hashGroup.Go(func() error {
			if err := hashCtx.Err(); err != nil {
				return err
			}
			digestHex, err := sha256File(sf.abs)
			if err != nil {
				return err
			}
			files[i] = ExecSeedManifestFile{
				Path:   sf.rel,
				SHA256: digestHex,
				Mode:   sf.mode,
				Size:   sf.size,
			}
			hashMu.Lock()
			if _, ok := absByDigest[digestHex]; !ok {
				absByDigest[digestHex] = sf.abs
				sizeByDigest[digestHex] = sf.size
			}
			hashMu.Unlock()
			return nil
		})
	}
	if err := hashGroup.Wait(); err != nil {
		return err
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	sort.Slice(symlinks, func(i, j int) bool { return symlinks[i].Path < symlinks[j].Path })
	sort.Strings(dirs)

	uniqueDigests := make([]string, 0, len(absByDigest))
	for d := range absByDigest {
		uniqueDigests = append(uniqueDigests, d)
	}
	sort.Strings(uniqueDigests)

	missing, err := c.checkMissingBlobs(pctx, uniqueDigests)
	if err != nil {
		return err
	}

	var uploadedBytesZstd atomic.Int64
	var uploadedBytesRaw atomic.Int64
	upGroup, upCtx := errgroup.WithContext(pctx)
	upGroup.SetLimit(execSeedUploadConcurrency)
	for _, digestHex := range missing {
		upGroup.Go(func() error {
			nZstd, err := c.uploadBlob(upCtx, digestHex, absByDigest[digestHex], sizeByDigest[digestHex])
			if err != nil {
				return err
			}
			uploadedBytesZstd.Add(nZstd)
			uploadedBytesRaw.Add(sizeByDigest[digestHex])
			return nil
		})
	}
	if err := upGroup.Wait(); err != nil {
		return err
	}

	manifest := ExecSeedManifest{
		Version:  1,
		SeedKey:  key,
		Files:    files,
		Symlinks: symlinks,
		Dirs:     dirs,
	}
	payload, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(pctx, http.MethodPut, c.seedEndpoint(key), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("put manifest %q: status %d", key, resp.StatusCode)
	}

	dedupCount := len(uniqueDigests) - len(missing)
	slog.Info("exec seed published to remote Merkle CAS",
		"seedKey", key,
		"totalFiles", len(files),
		"uniqueBlobs", len(uniqueDigests),
		"dedupedBlobs", dedupCount,
		"uploadedBlobs", len(missing),
		"uploadedBytesRaw", uploadedBytesRaw.Load(),
		"uploadedBytesZstd", uploadedBytesZstd.Load(),
		"manifestBytes", len(payload),
		"elapsedMs", time.Since(start).Milliseconds(),
	)
	return nil
}

func (c *execSeedRemoteClient) checkMissingBlobs(ctx context.Context, digests []string) ([]string, error) {
	if len(digests) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(digests)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/blobs/missing", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("check missing blobs: status %d", resp.StatusCode)
	}
	var missing []string
	if err := json.NewDecoder(resp.Body).Decode(&missing); err != nil {
		return nil, err
	}
	return missing, nil
}

func (c *execSeedRemoteClient) uploadBlob(ctx context.Context, digestHex, filePath string, rawSize int64) (int64, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return 0, err
	}
	if _, err := io.Copy(zw, f); err != nil {
		zw.Close()
		return 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}

	zstdLen := int64(buf.Len())
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.blobEndpoint(digestHex), bytes.NewReader(buf.Bytes()))
	if err != nil {
		return 0, err
	}
	req.ContentLength = zstdLen
	req.Header.Set("Content-Type", "application/zstd")
	req.Header.Set("X-Raw-Size", strconv.FormatInt(rawSize, 10))
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return 0, fmt.Errorf("put blob %s: status %d", digestHex, resp.StatusCode)
	}
	return zstdLen, nil
}

func (s *execSeedStore) hydrateFromRemote(
	ctx context.Context,
	cache bkcache.SnapshotManager,
	seedKey string,
	desc string,
) (bkcache.MutableRef, error) {
	remote := s.remoteClient()
	if remote == nil || cache == nil || seedKey == "" {
		return nil, nil
	}
	m, err := cache.New(ctx, nil, bkcache.WithDescription(desc))
	if err != nil {
		return nil, err
	}
	var hit bool
	mountErr := MountRef(ctx, m, func(destRoot string, _ *mount.Mount) error {
		var err error
		hit, err = remote.hydrateDir(ctx, seedKey, destRoot)
		return err
	})
	if mountErr != nil || !hit {
		_ = m.Release(context.WithoutCancel(ctx))
		return nil, mountErr
	}
	return m, nil
}

func (s *execSeedStore) publishRemoteAsync(cache bkcache.SnapshotManager, key string, snapshotID string) {
	remote := s.remoteClient()
	if remote == nil || cache == nil || key == "" || snapshotID == "" {
		return
	}
	// Hold a short-lived ref before spawning so GC cannot remove the snapshot
	// before the background goroutine starts mounting it.
	bgCtx := context.Background()
	ref, err := cache.GetBySnapshotID(bgCtx, snapshotID, bkcache.NoUpdateLastUsed)
	if err != nil {
		return
	}
	go func() {
		defer func() {
			_ = ref.Release(bgCtx)
		}()
		remote.publishSem <- struct{}{}
		defer func() { <-remote.publishSem }()
		err := MountRef(bgCtx, ref, func(srcRoot string, _ *mount.Mount) error {
			return remote.publishDir(bgCtx, key, srcRoot)
		}, mountRefAsReadOnly)
		if err != nil {
			slog.Warn("exec seed remote publish failed", "seedKey", key, "error", err)
		}
	}()
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func safeRelPath(rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || filepath.IsAbs(clean) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe manifest path %q", rel)
	}
	return clean, nil
}

func materializeBlobFile(src, dst, relPath string, size int64, mode fs.FileMode) error {
	if mode == 0 {
		mode = 0o644
	}
	// Hardlink immutable >=4KB non-lock blobs directly from the 0644 local blob
	// cache into the fresh snapshot (O(1) zero-copy, halves cold disk I/O and
	// avoids any byte writes on semi-warm hits). Fall back to copy for .lock/tiny
	// files or across filesystems (EXDEV).
	if size >= 4096 && !strings.HasSuffix(relPath, ".lock") {
		if err := os.Link(src, dst); err == nil {
			return nil
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

type execSeedCountingReader struct {
	r io.Reader
	n *int64
}

func (c *execSeedCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += int64(n)
	return n, err
}

var _ = errors.New
