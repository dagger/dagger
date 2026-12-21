package mac

import (
	"context"
	"crypto/sha1" //nolint:gosec // Compare the published archive identifier. The guest verifies the Apple signature.
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	dagtel "github.com/dagger/otel-go"
	"github.com/gofrs/flock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (c *cuaMachines) downloadXcode(ctx context.Context, version string) (*xcodeSetup, error) {
	release, ok := managedXcodeReleases[version]
	if !ok {
		return nil, fmt.Errorf("unsupported Xcode version %q", version)
	}
	dir, err := openPrivateMacDirectory("mac-xcode")
	if err != nil {
		return nil, err
	}
	// Two VM recipes can need the same installer. Only one asks the user.
	dest := filepath.Join(dir, "accepted-"+release.build)
	lock := flock.New(dest + ".lock")
	defer lock.Close()
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return nil, err
	}
	if setup, err := cachedXcode(ctx, dest); err != nil || setup != nil {
		return setup, err
	}
	hint := fmt.Sprintf("On the Mac that provides VMs, open a terminal and run dagger --progress=tty mac setup --xcode %s", version)
	if c.confirmXcode == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "Xcode %s needs initial setup. %s", version, hint)
	}
	declined := status.Error(codes.PermissionDenied, "Xcode license acceptance declined")
	if _, ok := c.declinedXcode.Load(release.build); ok {
		return nil, declined
	}
	accepted, err := c.confirmXcode(ctx, version)
	if err != nil {
		return nil, fmt.Errorf("confirm Xcode setup: %w. %s", err, hint)
	}
	if !accepted {
		c.declinedXcode.Store(release.build, true)
		return nil, declined
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	sources, err := release.waitForArchives(ctx, version, filepath.Join(home, "Downloads"), time.Second, func(page string) error {
		return exec.CommandContext(ctx, "/usr/bin/open", page).Run()
	})
	if err != nil {
		return nil, err
	}
	return release.importArchive(ctx, sources, dest)
}

// The browser owns sign-in and download. Only inspect the expected release
// names. Safari and Chrome rename completed downloads. Firefox can also
// create an empty placeholder next to a .part file.
func (r xcodeRelease) waitForArchives(ctx context.Context, version, downloads string, interval time.Duration, open func(string) error) (_ []string, rerr error) {
	names := slices.Sorted(maps.Keys(r.archives))
	ctx, span := startSpan(ctx, "Wait for "+strings.Join(names, " or ")+" in ~/Downloads", dagtel.Reveal())
	defer endSpan(span, &rerr)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	previous := make(map[string]fs.FileInfo)
	opened := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var ready []string
		found := false
		for _, name := range names {
			path := filepath.Join(downloads, name)
			file, err := os.Lstat(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("check ~/Downloads/%s on the VM host: %w", name, err)
			}
			if !file.Mode().IsRegular() {
				return nil, fmt.Errorf("expected a regular file at ~/Downloads/%s", name)
			}
			found = true
			if file.Size() == 0 {
				continue
			}
			if _, err := os.Lstat(path + ".part"); err == nil {
				continue
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			prior := previous[name]
			previous[name] = file
			if prior != nil && os.SameFile(file, prior) && file.Size() == prior.Size() && file.ModTime().Equal(prior.ModTime()) {
				ready = append(ready, path)
			}
		}
		if len(ready) > 0 {
			return ready, nil
		}
		if !found && !opened {
			page := "https://developer.apple.com/download/all/?q=Xcode%20" + url.PathEscape(version)
			stdio := dagtel.SpanStdio(ctx, instrumentationLibrary)
			fmt.Fprintf(stdio.Stderr, "On Apple Developer, find Xcode %s with the hammer icon. Select View Details.\nSave %s in ~/Downloads. Leave the file unopened. Dagger continues automatically.\n", version, strings.Join(names, " or "))
			stdio.Close()
			if err := open(page); err != nil {
				return nil, fmt.Errorf("open Apple Developer: %w. Download Xcode %s from %s to ~/Downloads and retry", err, version, page)
			}
			opened = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// Either the Apple silicon or Universal archive can satisfy a release.
func (r xcodeRelease) importArchive(ctx context.Context, sources []string, dest string) (*xcodeSetup, error) {
	var failures error
	for _, src := range sources {
		setup, err := importXcode(ctx, src, r.archives[filepath.Base(src)], dest)
		if err == nil {
			return setup, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		failures = errors.Join(failures, err)
	}
	return nil, failures
}

// Preserve the user's original file. Publish the private copy only after the
// release matches. xip and codesign check the Apple signature in the VM.
func importXcode(ctx context.Context, source, expected, dest string) (_ *xcodeSetup, rerr error) {
	ctx, span := startSpan(ctx, "Verify "+filepath.Base(source), dagtel.Reveal())
	defer endSpan(span, &rerr)
	info, err := os.Lstat(source)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular Xcode archive")
	}
	in, err := os.Open(source)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.New("the Xcode archive changed while opening it")
	}
	stage, err := os.MkdirTemp(filepath.Dir(dest), ".import-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stage)
	tmp := filepath.Join(stage, "archive")
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	release, digest := sha1.New(), sha256.New() //nolint:gosec // Compare the published archive identifier. The guest verifies the Apple signature.
	stop := context.AfterFunc(ctx, func() { _ = in.Close() })
	defer stop()
	n, err := io.Copy(io.MultiWriter(out, release, digest), in)
	if err := errors.Join(ctx.Err(), err, out.Close()); err != nil {
		return nil, err
	}
	if n == 0 || n != info.Size() || fmt.Sprintf("%x", release.Sum(nil)) != expected {
		return nil, fmt.Errorf("%s does not match the requested Xcode release. Replace the file in Downloads with the complete release from Apple and retry", filepath.Base(source))
	}
	hash := fmt.Sprintf("%x", digest.Sum(nil))
	if err := os.Rename(tmp, filepath.Join(stage, hash+".xip")); err != nil {
		return nil, err
	}
	if err := os.Rename(stage, dest); err != nil {
		return nil, err
	}
	return approvedXcode(dest, hash), nil
}

func approvedXcode(dir, digest string) *xcodeSetup {
	return &xcodeSetup{Archive: filepath.Join(dir, digest+".xip"), ArchiveSHA256: digest, LicenseAccepted: true}
}

func cachedXcode(ctx context.Context, dir string) (*xcodeSetup, error) {
	files, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(files) == 1 && files[0].Type().IsRegular() {
		expected, ok := strings.CutSuffix(files[0].Name(), ".xip")
		if ok && validMacFileDigest(expected) {
			x := approvedXcode(dir, expected)
			digest, err := xcodeArchiveDigest(ctx, x.Archive)
			if err != nil {
				return nil, err
			}
			if digest == expected {
				return x, nil
			}
		}
	}
	// Only the provider writes this per-build cache. Repair a partial or
	// corrupt download before allowing a new one under the same lock.
	return nil, os.RemoveAll(dir)
}

func xcodeArchiveDigest(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	stop := context.AfterFunc(ctx, func() { _ = f.Close() })
	defer stop()
	hash := sha256.New()
	n, err := io.Copy(hash, f)
	if err != nil || n == 0 {
		return "", errors.Join(ctx.Err(), err)
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), ctx.Err()
}
