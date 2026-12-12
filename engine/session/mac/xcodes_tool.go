package mac

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/gofrs/flock"
)

const xcodesToolVersion = "2.2.1"

type xcodesToolRelease struct {
	url, archiveSHA256, executableSHA256 string
	archiveSize, executableSize          int64
}

// The executable digest includes the embedded signature of the official release.
var xcodesDarwinRelease = xcodesToolRelease{
	url:              "https://github.com/XcodesOrg/xcodes/releases/download/" + xcodesToolVersion + "/xcodes.zip",
	archiveSHA256:    "b7e60a095dcba4235a4634e6c996dbb7bbb65e3b580c79c3ed7eb5cf02e57ce3",
	executableSHA256: "a102fd8aa54dae6d92715f1c23746e11c95734aa15ce5a962181961bdfc76737",
	archiveSize:      7862824,
	executableSize:   26492880,
}

// ensureXcodesTool installs the pinned helper in an existing private cache.
func ensureXcodesTool(ctx context.Context, dir string) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", errors.New("the Xcodes helper requires macOS")
	}
	return xcodesDarwinRelease.ensure(ctx, filepath.Join(dir, "xcodes-"+xcodesToolVersion))
}

func (release xcodesToolRelease) ensure(ctx context.Context, executable string) (string, error) {
	lock := flock.New(executable + ".lock")
	defer lock.Close()
	if locked, err := lock.TryLockContext(ctx, 100*time.Millisecond); !locked || err != nil {
		return "", errors.Join(errors.New("could not lock the Xcodes helper cache"), err, ctx.Err())
	}
	if release.validExecutable(executable) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return executable, nil
	}
	if err := release.install(ctx, executable); err != nil {
		return "", fmt.Errorf("install the Xcodes helper: %w", err)
	}
	return executable, nil
}

func (release xcodesToolRelease) install(ctx context.Context, executable string) error {
	dir := filepath.Dir(executable)
	archive, err := os.CreateTemp(dir, ".xcodes-download-")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, release.url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download the Xcodes helper: %w", macVMDownloadError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download the Xcodes helper: HTTP %d", resp.StatusCode)
	}
	if err := copyVerifiedXcodesFile(archive, resp.Body, release.archiveSize, release.archiveSHA256); err != nil {
		return fmt.Errorf("verify the Xcodes helper archive: %w", err)
	}

	z, err := zip.NewReader(archive, release.archiveSize)
	if err != nil {
		return err
	}
	if len(z.File) != 1 || z.File[0].Name != "xcodes" || !z.File[0].Mode().IsRegular() ||
		z.File[0].UncompressedSize64 != uint64(release.executableSize) {
		return errors.New("the Xcodes helper archive has an invalid executable entry")
	}
	member, err := z.File[0].Open()
	if err != nil {
		return err
	}
	defer member.Close()

	bin, err := os.CreateTemp(dir, ".xcodes-executable-")
	if err != nil {
		return err
	}
	defer os.Remove(bin.Name())
	defer bin.Close()
	if err := copyVerifiedXcodesFile(bin, member, release.executableSize, release.executableSHA256); err != nil {
		return fmt.Errorf("verify the Xcodes helper executable: %w", err)
	}
	if err := bin.Chmod(0700); err != nil {
		return err
	}
	if err := bin.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(bin.Name(), executable)
}

func (release xcodesToolRelease) validExecutable(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !safeBootstrapFile(info, filepath.Base(path)) ||
		info.Mode() != 0700 || info.Size() != release.executableSize {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(opened, info) {
		return false
	}
	return copyVerifiedXcodesFile(io.Discard, f, release.executableSize, release.executableSHA256) == nil
}

func copyVerifiedXcodesFile(dst io.Writer, src io.Reader, size int64, digest string) error {
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(src, size+1))
	if err != nil {
		return err
	}
	if n != size || fmt.Sprintf("%x", hash.Sum(nil)) != digest {
		return errors.New("size or SHA-256 mismatch")
	}
	return nil
}
