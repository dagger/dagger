package mac

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Resolve stable releases without contacting Apple on a command cache hit.
// The VM checks both lines of xcodebuild -version before it is saved.
var managedXcodeBuilds = map[string]string{
	"16.0": "16A242d", "16.1": "16B40", "16.2": "16C5032a", "16.3": "16E140", "16.4": "16F6",
	"26.0": "17A324", "26.0.1": "17A400", "26.1": "17B55", "26.1.1": "17B100",
	"26.2": "17C52", "26.3": "17C529", "26.4": "17E192", "26.4.1": "17E202",
	"26.5": "17F42", "26.6": "17F113",
}

// Run the prompt and Xcodes in the same local terminal. No Apple account
// data goes through the engine, the VM, or a progress stream.
const xcodeDownloadScript = `
set -eu
printf 'Dagger needs Xcode %s for a Mac VM. Xcodes will download several GB and may ask you to sign in to Apple.\n' "$1"
printf 'Review the Xcode license at https://www.apple.com/legal/sla/docs/xcode.pdf\n'
printf 'Do you accept it and authorize Dagger to record acceptance in VMs for this Xcode release? Type yes to continue: '
IFS= read -r answer && [ "$answer" = yes ] || exit 77
while :; do
  "$2" download "$1" --directory "$3" --no-aria2 --no-color && exit 0
  code=$?
  printf '\nXcodes failed. Type retry to try again, or press Return to exit: '
  IFS= read -r answer && [ "$answer" = retry ] || exit "$code"
done
`

func (c *cuaMachines) downloadXcode(ctx context.Context, version string) (_ *xcodeSetup, rerr error) {
	build, ok := managedXcodeBuilds[version]
	if !ok {
		return nil, fmt.Errorf("unsupported Xcode version %q", version)
	}
	dir, err := openPrivateMacDirectory("mac-xcode")
	if err != nil {
		return nil, err
	}
	// Xcodes uses one host account and a shared download directory, even
	// when two different VM recipes request different versions.
	lock := flock.New(filepath.Join(dir, "download.lock"))
	defer lock.Close()
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return nil, err
	}
	dest := filepath.Join(dir, "accepted-"+build)
	if setup, err := cachedXcode(ctx, dest); err != nil || setup != nil {
		return setup, err
	}
	declined := status.Error(codes.PermissionDenied, "Xcode license acceptance declined. No Xcode download started")
	if _, ok := c.declinedXcode.Load(build); ok {
		return nil, declined
	}
	hint := fmt.Sprintf("Run once in an interactive terminal on the VM host: dagger --progress=tty -m core api call mac --xcode-version=%s with-exec --args=/usr/bin/xcodebuild,-version stdout", version)
	if c.hostTerminal == nil {
		return nil, status.Errorf(codes.FailedPrecondition, "Xcode %s needs initial setup. %s", version, hint)
	}
	ctx, span := startSpan(ctx, "Download Xcode "+version)
	defer endSpan(span, &rerr)
	tool, err := ensureXcodesTool(ctx, dir)
	if err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(dir, ".download-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stage)
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", xcodeDownloadScript, "xcode-setup", version, tool, stage)
	cmd.Dir = stage
	if err := c.hostTerminal(ctx, cmd); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 77 {
			c.declinedXcode.Store(build, true)
			return nil, declined
		}
		if cmd.ProcessState != nil {
			return nil, fmt.Errorf("Xcodes could not download Xcode %s (%w). The VM host terminal shows the error", version, err)
		}
		return nil, fmt.Errorf("open the VM host terminal: %w. %s", err, hint)
	}
	return publishXcode(ctx, stage, dest)
}

// Publish the archive and the host's approval together. The digest detects
// changes after download. Apple's xip verifies the signature in the VM.
func publishXcode(ctx context.Context, stage, dest string) (*xcodeSetup, error) {
	files, err := os.ReadDir(stage)
	if err != nil {
		return nil, err
	}
	if len(files) != 1 || !files[0].Type().IsRegular() || !strings.HasSuffix(files[0].Name(), ".xip") {
		return nil, errors.New("expected one Xcode .xip archive from Xcodes")
	}
	src := filepath.Join(stage, files[0].Name())
	digest, err := xcodeArchiveDigest(ctx, src)
	if err != nil {
		return nil, err
	}
	if digest == "" {
		return nil, errors.New("Xcodes returned an empty archive")
	}
	if err := os.Rename(src, filepath.Join(stage, digest+".xip")); err != nil {
		return nil, err
	}
	if err := os.Rename(stage, dest); err != nil {
		return nil, err
	}
	return approvedXcode(dest, digest), nil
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
