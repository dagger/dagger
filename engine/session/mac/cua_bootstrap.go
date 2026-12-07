package mac

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/dagger/dagger/engine/snapshots"
	"github.com/gofrs/flock"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	cuaVersion     = "0.31.13"
	cuaDownloadURL = "https://github.com/trycua/cua/releases/download/cua-sdk-v" + cuaVersion + "/cua-cli-" + cuaVersion + "-darwin-arm64.tar.gz"
)

type cuaRelease struct {
	url, archiveSHA256, executableSHA256 string
	size, executableSize                 int64
}

// The release SHA-256 is from the GitHub release asset metadata. The binary
// SHA-256 verifies the extracted cache entry before each daemon start.
var cuaDarwinRelease = cuaRelease{
	url:              cuaDownloadURL,
	archiveSHA256:    "fec29c975aeb408eb20417f3cddcb9dddb3a32d1c45bae620c5927d4bd673280",
	executableSHA256: "3dd7123ded05eca2e645c9295a46f8ac21c532e3d184d8deed3cda3b1d9d741c",
	size:             84743254,
	executableSize:   174585648,
}

var errCuaSocketPermissions = errors.New("the Mac VM runtime requires a private user-owned Unix socket")

type cuaBootstrap struct {
	stateDir string
	start    func(context.Context) (*cuaTransport, error)

	mu      sync.Mutex
	client  *cuaTransport
	attempt *cuaBootstrapAttempt
	closed  bool
}

type cuaBootstrapAttempt struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

func newCuaBootstrap(stateDir string) *cuaBootstrap {
	return &cuaBootstrap{
		stateDir: stateDir,
		start: func(ctx context.Context) (*cuaTransport, error) {
			return startCuaDaemon(ctx, stateDir)
		},
	}
}

func (b *cuaBootstrap) setupDir(name string) string {
	return filepath.Join(b.stateDir, "home", "vmm", "lume", name, "setup")
}

func (b *cuaBootstrap) Connect(ctx context.Context) (*cuaTransport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, net.ErrClosed
	}
	if b.client != nil {
		if b.client.pid == 0 || !sharedGatewayExited(b.client.pid) {
			client := b.client
			b.mu.Unlock()
			return client, nil
		}
		b.client.conn.Close()
		b.client = nil
	}
	attempt := b.attempt
	if attempt == nil {
		// Startup is shared. Canceling one caller does not stop initialization
		// for other callers. Close cancels and waits for local startup work.
		startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		attempt = &cuaBootstrapAttempt{cancel: cancel, done: make(chan struct{})}
		b.attempt = attempt
		go func() {
			client, err := b.start(startCtx)
			cancel()
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.closed {
				if client != nil && client.conn != nil {
					client.conn.Close()
				}
				err = net.ErrClosed
			} else {
				b.client = client
			}
			attempt.err = err
			b.attempt = nil
			close(attempt.done)
		}()
	}
	b.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-attempt.done:
		if attempt.err != nil {
			return nil, attempt.err
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.closed || b.client == nil {
			return nil, net.ErrClosed
		}
		return b.client, nil
	}
}

func (b *cuaBootstrap) Close() error {
	b.mu.Lock()
	b.closed = true
	attempt, client := b.attempt, b.client
	b.client = nil
	b.mu.Unlock()
	if attempt != nil {
		attempt.cancel()
		<-attempt.done
	}
	if client != nil && client.conn != nil {
		return client.conn.Close()
	}
	// The managed daemon can have other CLI clients. It outlives this connection.
	return nil
}

func startCuaDaemon(ctx context.Context, stateDir string) (_ *cuaTransport, rerr error) {
	ctx, span := startSpan(ctx, "Start Mac VM daemon")
	defer endSpan(span, &rerr)
	defer sanitizeMacVMError(&rerr)
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return nil, errors.New("the Mac VM runtime requires an Apple silicon Mac")
	}
	if !filepath.IsAbs(stateDir) {
		return nil, errors.New("use an absolute path for Mac VM state")
	}
	if err := makePrivateCuaDir(stateDir); err != nil {
		return nil, err
	}
	stateDir, err := filepath.EvalSymlinks(stateDir)
	if err != nil {
		return nil, err
	}
	if err := checkCuaStateParents(stateDir); err != nil {
		return nil, err
	}
	// AF_UNIX limits the whole path to 103 bytes on macOS. A stable short
	// private directory lets independent CLI processes use the same socket.
	key := sha256.Sum256([]byte(stateDir))
	socketDir := filepath.Join("/tmp", fmt.Sprintf("dagger-cua-%d-%x", os.Geteuid(), key[:12]))
	if err := makePrivateCuaDir(socketDir); err != nil {
		return nil, err
	}
	socket := filepath.Join(socketDir, "cua.sock")
	binDir := filepath.Join(stateDir, "bin-"+cuaVersion)
	executable := filepath.Join(binDir, "cua")

	lock, err := lockCua(ctx, filepath.Join(stateDir, "daemon.lock"))
	if err != nil {
		return nil, fmt.Errorf("lock the Mac VM runtime for startup: %w", err)
	}
	defer lock.Close()

	client, err := existingCuaDaemon(ctx, socket, stateDir, executable)
	if err != nil {
		return nil, err
	}
	if client != nil {
		if !validCuaExecutable(executable, cuaDarwinRelease.executableSHA256) {
			client.conn.Close()
			return nil, errors.New("the Mac VM runtime executable failed SHA-256 verification")
		}
		if err := refreshCUAGateway(ctx, stateDir); err != nil {
			client.conn.Close()
			return nil, fmt.Errorf("refresh the Mac VM network gateway: %w", err)
		}
		return client, nil
	}
	if err := checkCuaHost(ctx); err != nil {
		return nil, err
	}
	for _, dir := range []string{binDir, filepath.Join(stateDir, "home"), filepath.Join(stateDir, "lume")} {
		if err := makePrivateCuaDir(dir); err != nil {
			return nil, err
		}
	}
	if err := installCuaExecutable(ctx, executable, cuaDarwinRelease); err != nil {
		return nil, err
	}
	gateway, err := prepareCUAGateway(ctx, stateDir)
	if err != nil {
		return nil, fmt.Errorf("prepare the Mac VM network gateway: %w", err)
	}
	return spawnCuaDaemon(ctx, stateDir, socket, executable, gateway)
}

func checkCuaHost(ctx context.Context) error {
	// Reject hosts that cannot run Lume before downloading Cua.
	version, err := exec.CommandContext(ctx, "/usr/bin/sw_vers", "-productVersion").Output()
	if err != nil {
		return fmt.Errorf("read macOS version: %w", err)
	}
	if !supportsCUARuntimeVersion(strings.TrimSpace(string(version))) {
		return fmt.Errorf("the Mac VM runtime requires macOS %s or later", cuaMinimumRuntimeHostVersion)
	}
	hypervisor, err := exec.CommandContext(ctx, "/usr/sbin/sysctl", "-n", "kern.hv_support").Output()
	if err != nil {
		return fmt.Errorf("check macOS virtualization support: %w", err)
	}
	if strings.TrimSpace(string(hypervisor)) != "1" {
		return errors.New("the Mac VM runtime requires macOS virtualization support on a physical Mac")
	}
	return nil
}

func spawnCuaDaemon(ctx context.Context, stateDir, socket, executable, gateway string) (_ *cuaTransport, rerr error) {
	// Lume exposes its REST API over loopback TCP. Use an available port
	// instead of Cua's default, which can belong to the user's own Lume.
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("select the private Lume port: %w", err)
	}
	lumeAPI := "http://" + listener.Addr().String()
	listener.Close()

	logPath := filepath.Join(stateDir, "daemon.log")
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return nil, fmt.Errorf("open the Mac VM runtime log: %w", err)
	}
	defer log.Close()
	cmd := exec.Command(executable, "daemon", "start", "--foreground", "--socket", socket, "--loopback", "off")
	cmd.Dir = stateDir
	cmd.Env = cuaDaemonEnvironment(stateDir, filepath.Dir(socket), lumeAPI, gateway)
	cmd.Stdout, cmd.Stderr = log, log
	if err := detachSharedGateway(cmd); err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start the Mac VM runtime: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer func() {
		if rerr != nil {
			_ = cmd.Process.Kill()
		}
	}()
	trace.SpanFromContext(ctx).AddEvent("Mac VM daemon started")

	readyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		client, err := existingCuaDaemon(readyCtx, socket, stateDir, executable)
		if errors.Is(err, errCuaSocketPermissions) {
			// Cua binds the socket and then restricts its mode.
			err = nil
		}
		if err != nil {
			return nil, err
		}
		if client != nil {
			if client.pid != cmd.Process.Pid {
				client.conn.Close()
				return nil, errors.New("unexpected process on the Mac VM runtime socket")
			}
			if err := client.checkRuntime(ctx); err != nil {
				client.conn.Close()
				return nil, err
			}
			return client, nil
		}
		select {
		case <-readyCtx.Done():
			return nil, fmt.Errorf("wait for the Mac VM runtime (see daemon.log in the Mac VM state directory): %w", readyCtx.Err())
		case err := <-exited:
			if err == nil {
				return nil, errors.New("the Mac VM runtime exited during startup (see daemon.log in the Mac VM state directory)")
			}
			return nil, fmt.Errorf("the Mac VM runtime exited during startup (see daemon.log in the Mac VM state directory): %w", err)
		case <-ticker.C:
		}
	}
}

func lockCua(ctx context.Context, path string) (*flock.Flock, error) {
	lock := flock.New(path)
	locked, err := lock.TryLockContext(ctx, 100*time.Millisecond)
	if !locked {
		return nil, errors.Join(errors.New("could not lock Mac VM state"), err, lock.Close())
	}
	return lock, err
}

func makePrivateCuaDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return fmt.Errorf("create a private Mac VM directory: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	uid, known := defaultMacOwner(info)
	if !known || uid != os.Geteuid() || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("use a private user-owned directory for the Mac VM runtime: %s", path)
	}
	return nil
}

func checkCuaStateParents(path string) error {
	for parent := filepath.Dir(path); ; parent = filepath.Dir(parent) {
		info, err := os.Lstat(parent)
		if err != nil {
			return err
		}
		uid, known := defaultMacOwner(info)
		mode := info.Mode()
		if !known || !mode.IsDir() || (uid != os.Geteuid() && uid != 0) ||
			(mode.Perm()&0022 != 0 && (uid != 0 || mode&os.ModeSticky == 0)) {
			return fmt.Errorf("the Mac VM state directory has an unsafe parent: %s", parent)
		}
		if filepath.Dir(parent) == parent {
			return nil
		}
	}
}

func cuaDaemonEnvironment(stateDir, socketDir, lumeAPI, gateway string) []string {
	return []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"TMPDIR=" + socketDir,
		"CUA_CHANNEL=local",
		"CUA_DAEMON_NO_RELAY=1",
		"CUA_HOME=" + filepath.Join(stateDir, "home"),
		"CUA_NETGW=" + gateway,
		"CUA_POOL_AUTO=0",
		"CUA_RUNTIME_VM=builtin",
		"CUA_RUNTIME_LUME_VNC=disabled",
		"CUA_SECURE_DEFAULT=1",
		"CUA_TELEMETRY=0",
		// Cua's default warm pool starts a Linux Space and prepares coding tools.
		"CUA_WARM_START=0",
		"LUME_HOME=" + filepath.Join(stateDir, "lume"),
		"LUME_API=" + lumeAPI,
		"LUME_TELEMETRY_ENABLED=false",
	}
}

func existingCuaDaemon(ctx context.Context, socket, stateDir, executable string) (*cuaTransport, error) {
	info, err := os.Lstat(socket)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	uid, known := defaultMacOwner(info)
	if !known || uid != os.Geteuid() || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm()&0077 != 0 {
		return nil, errCuaSocketPermissions
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	probe, err := (&net.Dialer{}).DialContext(probeCtx, "unix", socket)
	if err != nil {
		// Cua clears the stale socket when it starts.
		return nil, nil
	}
	probe.Close()
	client, err := dialCua(socket, stateDir)
	if err != nil {
		return nil, err
	}
	identity, err := client.daemonInfo(probeCtx)
	if err == nil && (identity.Version != cuaVersion || identity.SocketPath != socket || identity.LoopbackUrl != "" || identity.Executable != executable || identity.Pid == 0) {
		err = errors.New("the Mac VM runtime socket is in use by a different daemon")
	}
	if err != nil {
		client.conn.Close()
		return nil, fmt.Errorf("check the Mac VM runtime identity: %w", err)
	}
	client.pid = int(identity.Pid)
	return client, nil
}

func installCuaExecutable(ctx context.Context, executable string, release cuaRelease) (rerr error) {
	if validCuaExecutable(executable, release.executableSHA256) {
		return nil
	}
	ctx, span := startSpan(ctx, "Download Mac VM daemon")
	defer endSpan(span, &rerr)
	defer sanitizeMacVMError(&rerr)

	archive, err := os.CreateTemp(filepath.Dir(executable), ".download-")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, release.url, nil)
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Errorf("download the Mac VM runtime: %w", macVMDownloadError(err))
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download the Mac VM runtime: %s", response.Status)
	}
	hash := sha256.New()
	response.Body = snapshots.NewProgressReader(ctx, "Mac VM runtime", release.size, response.Body)
	size, err := io.Copy(io.MultiWriter(archive, hash), io.LimitReader(response.Body, release.size+1))
	if err != nil {
		return err
	}
	if size != release.size || hex.EncodeToString(hash.Sum(nil)) != release.archiveSHA256 {
		return errors.New("the Mac VM runtime archive failed SHA-256 verification")
	}
	span.AddEvent("Verified Mac VM daemon release", trace.WithAttributes(attribute.Int64("bytes_downloaded", size)))
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	unzipped, err := gzip.NewReader(archive)
	if err != nil {
		return err
	}
	defer unzipped.Close()
	// The release puts cua first. Allow space for its tar headers and
	// bound the decompression to that executable.
	tarball := tar.NewReader(io.LimitReader(unzipped, release.executableSize+64*1024))
	header, err := tarball.Next()
	if err != nil {
		return fmt.Errorf("read the verified Mac VM runtime archive: %w", err)
	}
	if header.Name != "cua" || header.Typeflag != tar.TypeReg || header.Size != release.executableSize {
		return errors.New("the verified Mac VM runtime archive contains an invalid executable entry")
	}
	bin, err := os.CreateTemp(filepath.Dir(executable), ".cua-")
	if err != nil {
		return err
	}
	defer os.Remove(bin.Name())
	defer bin.Close()
	hash.Reset()
	if _, err := io.CopyN(io.MultiWriter(bin, hash), tarball, release.executableSize); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != release.executableSHA256 {
		return errors.New("the Mac VM runtime executable failed SHA-256 verification")
	}
	if err := bin.Chmod(0700); err != nil {
		return err
	}
	if err := bin.Close(); err != nil {
		return err
	}
	return os.Rename(bin.Name(), executable)
}

func validCuaExecutable(path, expected string) bool {
	info, err := os.Lstat(path)
	if err != nil || !safeBootstrapFile(info, "id_ed25519") || info.Mode().Perm() != 0700 {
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
	hash := sha256.New()
	_, err = io.Copy(hash, f)
	return err == nil && hex.EncodeToString(hash.Sum(nil)) == expected
}
