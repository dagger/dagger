//go:build unix

package mac

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

const sharedLumeClientEnv = "DAGGER_TEST_SHARED_LUME_CLIENT"

type sharedLumeRequest struct {
	Operation string
	Name      string
	Exclusive bool
	Legacy    bool
}

type sharedLumeResult struct {
	VM, Dir, Socket string
	Error           string
	Shared          bool
}

type sharedLumeClient struct {
	cmd    *exec.Cmd
	input  *json.Encoder
	output *json.Decoder
}

func newSharedLumeClient(t *testing.T, ctx context.Context) *sharedLumeClient {
	t.Helper()
	bin, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, bin, "-test.run=^TestSharedLumeClientProcess$")
	cmd.Env = append(os.Environ(), sharedLumeClientEnv+"=1")
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})
	return &sharedLumeClient{cmd, json.NewEncoder(stdin), json.NewDecoder(stdout)}
}

func (c *sharedLumeClient) request(t *testing.T, req sharedLumeRequest) sharedLumeResult {
	t.Helper()
	require.NoError(t, c.input.Encode(req))
	return c.receive(t)
}

func (c *sharedLumeClient) receive(t *testing.T) sharedLumeResult {
	t.Helper()
	result := c.receiveRaw(t)
	require.Empty(t, result.Error)
	return result
}

func (c *sharedLumeClient) receiveRaw(t *testing.T) sharedLumeResult {
	t.Helper()
	var result sharedLumeResult
	require.NoError(t, c.output.Decode(&result))
	return result
}

// Each helper has a real provider and its own session. Only the underlying
// Lume and SSH tools are mocked. The controller holds the action handles
// open so their file locks and worker lifetime really overlap.
func TestSharedLumeClientProcess(t *testing.T) {
	if os.Getenv(sharedLumeClientEnv) != "1" {
		return
	}
	p := NewProvider(t.Context(), "test-host")
	defer func() { require.NoError(t, p.Close()) }()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	p.Register(server)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	conn, err := grpc.NewClient("passthrough:///test-lume", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}))
	require.NoError(t, err)
	defer conn.Close()
	client := NewMachinesClient(conn)
	env, err := client.Resolve(t.Context(), &Requirements{Arch: "arm64"})
	require.NoError(t, err)
	active := make(map[string]func() error)
	defer func() {
		for _, release := range active {
			require.NoError(t, release())
		}
	}()
	input := bufio.NewScanner(os.Stdin)
	output := json.NewEncoder(os.Stdout)
	for input.Scan() {
		var req sharedLumeRequest
		require.NoError(t, json.Unmarshal(input.Bytes(), &req))
		var result sharedLumeResult
		switch req.Operation {
		case "start":
			lease, release, err := startSharedLumeTestAction(t.Context(), p, client, env.Id, req)
			if err == nil {
				active[req.Name] = release
				result = lease
			} else {
				result.Error = err.Error()
			}
		case "close":
			require.Empty(t, active, "stop active actions before closing the test client")
			require.NoError(t, p.Close())
			require.NoError(t, output.Encode(result))
			return
		case "stop":
			release, exists := active[req.Name]
			if !exists {
				result.Error = "unknown action"
			} else if err := release(); err != nil {
				result.Error = err.Error()
			}
			delete(active, req.Name)
		default:
			t.Fatalf("unknown test operation %q", req.Operation)
		}
		require.NoError(t, output.Encode(result))
	}
	require.NoError(t, input.Err())
}

func startSharedLumeTestAction(parent context.Context, p *Provider, client MachinesClient, env string, req sharedLumeRequest) (_ sharedLumeResult, _ func() error, rerr error) {
	ctx, cancel := context.WithCancel(parent)
	defer func() {
		if rerr != nil {
			cancel()
		}
	}()
	if !req.Legacy {
		ctx = metadata.AppendToOutgoingContext(ctx, SafeReuseHeader, "1")
	}
	stream, err := client.Lease(ctx)
	if err != nil {
		return sharedLumeResult{}, nil, err
	}
	if err := stream.Send(&LeaseRequest{Environment: env, Exclusive: req.Exclusive}); err != nil {
		return sharedLumeResult{}, nil, err
	}
	ready, err := stream.Recv()
	if err != nil {
		return sharedLumeResult{}, nil, err
	}
	hdr, err := stream.Header()
	if err != nil {
		return sharedLumeResult{}, nil, err
	}
	p.mu.Lock()
	socket := p.connections[ready.Id].path
	p.mu.Unlock()
	log, err := os.ReadFile(filepath.Join(os.Getenv("DAGGER_TEST_SHARED_LUME_DIR"), "ssh.log"))
	if err != nil {
		return sharedLumeResult{}, nil, err
	}
	for line := range strings.SplitSeq(string(log), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 4 || fields[0] != "worker" || fields[3] != socket {
			continue
		}
		result := sharedLumeResult{
			VM: fields[2], Dir: filepath.Dir(fields[1]), Socket: socket,
			Shared: len(hdr.Get(SharedLeaseHeader)) != 0,
		}
		return result, func() error {
			defer cancel()
			if err := stream.CloseSend(); err != nil {
				return err
			}
			if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
				return fmt.Errorf("finish leased action: %w", err)
			}
			return nil
		}, nil
	}
	return sharedLumeResult{}, nil, errors.New("worker tunnel was not recorded")
}

func mockSharedLumeTools(t *testing.T, trustDomain string) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "dagger-lume-share-test-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })
	t.Setenv("PATH", root)
	t.Setenv("TMPDIR", root)
	t.Setenv("DAGGER_TEST_SHARED_LUME_DIR", root)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	config := filepath.Join(root, "machines.toml")
	t.Setenv("DAGGER_CONFIG", config)
	require.NoError(t, os.WriteFile(config, fmt.Appendf(nil, `
[[machines]]
os = "macos"
provider = "lume"
arch = "arm64"
image = "seed"
user = "builder"
macOSBuild = "24C101"
revision = "seed-v1"
trustDomain = %q
`, trustDomain), 0600))
	write := func(name, script string) {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(script), 0700))
	}
	write("lume", `#!/bin/sh
set -eu
root=$DAGGER_TEST_SHARED_LUME_DIR
case "$1" in
  ls)
    first=1
    printf '['
    for vm in "$root"/*.vm; do
      [ -f "$vm" ] || continue
      name=${vm##*/}
      if [ "$first" -eq 0 ]; then printf ','; fi
      first=0
      printf '{"name":"%s","status":"running"}' "${name%.vm}"
    done
    printf ']'
    ;;
  get)
    if [ "$2" = seed ]; then
      printf '[{"name":"seed","status":"stopped"}]'
    else
      test -f "$root/$2.vm"
      printf '[{"name":"%s","status":"running","ipAddress":"%s"}]' "$2" "$(/bin/cat "$root/$2.vm")"
    fi
    ;;
  clone)
    slot=2
    while ! /bin/mkdir "$root/slot-$slot" 2>/dev/null; do slot=$((slot + 1)); done
    (set -C; printf '127.0.0.%s' "$slot" > "$root/$3.vm")
    printf 'clone %s\n' "$3" >> "$root/lume.log"
    /bin/sleep 0.15
    ;;
  run)
    test -f "$root/$2.vm"
    if [ -f "$root/limit-one" ]; then
      for active in "$root"/*.running; do
        [ -f "$active" ] || continue
        printf 'capacity %s\n' "$2" >> "$root/lume.log"
        printf '%s\n' 'The maximum supported number of active virtual machines has been reached' >&2
        exit 1
      done
    fi
    : > "$root/$2.running"
    ;;
  stop) ;;
  delete)
    /bin/rm -f "$root/$2.vm" "$root/$2.running"
    printf 'delete %s\n' "$2" >> "$root/lume.log"
    ;;
  *) exit 2 ;;
esac
`)
	write("ssh", `#!/bin/sh
set -eu
forward=
while [ "$#" -gt 0 ]; do
    case "$1" in
      -L) forward=$2; shift ;;
      --) shift; break ;;
    esac
    shift
done
if [ -n "$forward" ]; then
    local_socket=${forward%%:*}
    remote_socket=${forward#*:}
    root=$DAGGER_TEST_SHARED_LUME_DIR
    ip=${1#*@}
    for vm in "$root"/*.vm; do
        test "$(/bin/cat "$vm")" = "$ip" || continue
        name=${vm##*/}
        printf 'worker %s %s %s\n' "$remote_socket" "${name%.vm}" "$local_socket" >> "$root/ssh.log"
        : > "$local_socket"
        break
    done
    parent=$PPID
    while kill -0 "$parent" 2>/dev/null; do /bin/sleep 0.05; done
    exit 0
fi
shift
case "$*" in
  *'/bin/sh -s'*|*"/bin/sh' '-s'"*)
    script=$(/bin/cat)
    case "$script" in
      *'signal_workers TERM'*) printf 'cleanup %s\n' "$*" >> "$DAGGER_TEST_SHARED_LUME_DIR/ssh.log" ;;
    esac
    ;;
esac
`)
	for _, kind := range []string{"mac-allocations-v1", lumeSharedStore} {
		dir, err := openLumeStoreDirectory(kind)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	}
	return root
}

func setSharedMacIdleGrace(t *testing.T, root string, grace time.Duration) {
	t.Helper()
	path := filepath.Join(root, "machines.toml")
	config, err := os.ReadFile(path)
	require.NoError(t, err)
	config = fmt.Appendf(config, "\n[mac]\nidleGracePeriod = %q\n", grace.String())
	require.NoError(t, os.WriteFile(path, config, 0600))
}

func TestLumeSharesVMWithIndependentClients(t *testing.T) {
	root := mockSharedLumeTools(t, "test-shared-lume")
	setSharedMacIdleGrace(t, root, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	first := newSharedLumeClient(t, ctx)
	second := newSharedLumeClient(t, ctx)
	require.NoError(t, first.input.Encode(sharedLumeRequest{Operation: "start", Name: "first"}))
	require.NoError(t, second.input.Encode(sharedLumeRequest{Operation: "start", Name: "second"}))
	a, b := first.receive(t), second.receive(t)
	require.NotEmpty(t, a.VM)
	require.Equal(t, a.VM, b.VM)
	require.True(t, a.Shared)
	require.True(t, b.Shared)
	require.NotEqual(t, a.Dir, b.Dir)
	require.NotEqual(t, a.Socket, b.Socket)
	require.FileExists(t, a.Socket)
	require.FileExists(t, b.Socket)

	exclusive := second.request(t, sharedLumeRequest{Operation: "start", Name: "exclusive", Exclusive: true})
	require.NotEqual(t, a.VM, exclusive.VM)
	require.False(t, exclusive.Shared)
	require.FileExists(t, filepath.Join(root, exclusive.VM+".vm"))
	second.request(t, sharedLumeRequest{Operation: "stop", Name: "exclusive"})
	require.NoFileExists(t, filepath.Join(root, exclusive.VM+".vm"))

	legacy := second.request(t, sharedLumeRequest{Operation: "start", Name: "legacy", Legacy: true})
	require.NotEqual(t, a.VM, legacy.VM)
	require.False(t, legacy.Shared)
	second.request(t, sharedLumeRequest{Operation: "stop", Name: "legacy"})
	require.NoFileExists(t, filepath.Join(root, legacy.VM+".vm"))

	first.request(t, sharedLumeRequest{Operation: "stop", Name: "first"})
	require.NoFileExists(t, a.Socket)
	require.FileExists(t, b.Socket)
	require.FileExists(t, filepath.Join(root, a.VM+".vm"))
	second.request(t, sharedLumeRequest{Operation: "stop", Name: "second"})
	require.NoFileExists(t, b.Socket)
	require.NoFileExists(t, filepath.Join(root, a.VM+".vm"))

	c := first.request(t, sharedLumeRequest{Operation: "start", Name: "next"})
	require.NotEqual(t, a.VM, c.VM)
	require.NotEqual(t, a.Dir, c.Dir)
	require.NotEqual(t, b.Dir, c.Dir)
	first.request(t, sharedLumeRequest{Operation: "stop", Name: "next"})
	first.request(t, sharedLumeRequest{Operation: "close"})
	require.NoFileExists(t, filepath.Join(root, c.VM+".vm"))
	second.request(t, sharedLumeRequest{Operation: "close"})
	require.NoFileExists(t, filepath.Join(root, a.VM+".vm"))

	workers, err := os.ReadFile(filepath.Join(root, "ssh.log"))
	require.NoError(t, err)
	for _, op := range []sharedLumeResult{a, b, c, exclusive, legacy} {
		require.Contains(t, string(workers), fmt.Sprintf("worker %s/api %s %s\n", op.Dir, op.VM, op.Socket))
	}
	require.Contains(t, string(workers), "cleanup ")
	lines := strings.Split(string(workers), "\n")
	for _, op := range []sharedLumeResult{a, b, c} {
		require.True(t, slices.ContainsFunc(lines, func(line string) bool {
			return strings.HasPrefix(line, "cleanup ") && strings.Contains(line, quote(op.Dir))
		}), "each private action workspace must be cleaned")
	}
	lume, err := os.ReadFile(filepath.Join(root, "lume.log"))
	require.NoError(t, err)
	require.Equal(t, 4, strings.Count(string(lume), "clone "))
	require.Equal(t, 4, strings.Count(string(lume), "delete "))
}

func TestLumeSharedVMReusesIdleVMByDefault(t *testing.T) {
	root := mockSharedLumeTools(t, "test-shared-lume")
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	first := newSharedLumeClient(t, ctx)
	second := newSharedLumeClient(t, ctx)
	old := first.request(t, sharedLumeRequest{Operation: "start", Name: "first"})
	first.request(t, sharedLumeRequest{Operation: "stop", Name: "first"})
	path := filepath.Join(root, old.VM+".vm")
	require.FileExists(t, path)
	require.NoFileExists(t, old.Socket)

	next := second.request(t, sharedLumeRequest{Operation: "start", Name: "second"})
	require.Equal(t, old.VM, next.VM)
	require.NotEqual(t, old.Dir, next.Dir)
	second.request(t, sharedLumeRequest{Operation: "stop", Name: "second"})
	first.request(t, sharedLumeRequest{Operation: "close"})
	require.FileExists(t, path)
	second.request(t, sharedLumeRequest{Operation: "close"})
	require.NoFileExists(t, path)
}

func TestLumeSharedVMExpiresAfterIdleGrace(t *testing.T) {
	root := mockSharedLumeTools(t, "test-shared-lume")
	setSharedMacIdleGrace(t, root, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	first := newSharedLumeClient(t, ctx)
	second := newSharedLumeClient(t, ctx)
	old := first.request(t, sharedLumeRequest{Operation: "start", Name: "first"})
	first.request(t, sharedLumeRequest{Operation: "stop", Name: "first"})
	path := filepath.Join(root, old.VM+".vm")
	require.FileExists(t, path)
	active := second.request(t, sharedLumeRequest{Operation: "start", Name: "second"})
	require.Equal(t, old.VM, active.VM)
	require.Never(t, func() bool {
		_, err := os.Stat(path)
		return errors.Is(err, os.ErrNotExist)
	}, 1200*time.Millisecond, 25*time.Millisecond, "the previous idle deadline must not stop an active VM")
	second.request(t, sharedLumeRequest{Operation: "stop", Name: "second"})
	second.request(t, sharedLumeRequest{Operation: "close"})
	require.FileExists(t, path, "the first provider still watches the VM")
	require.Eventually(t, func() bool {
		_, err := os.Stat(path)
		return errors.Is(err, os.ErrNotExist)
	}, 5*time.Second, 25*time.Millisecond, "the idle VM must stop without another acquisition")
	first.request(t, sharedLumeRequest{Operation: "close"})
}

func TestLumeSharedVMDrainsAfterAbandonedOperation(t *testing.T) {
	root := mockSharedLumeTools(t, "test-shared-lume")
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	first := newSharedLumeClient(t, ctx)
	second := newSharedLumeClient(t, ctx)
	a := first.request(t, sharedLumeRequest{Operation: "start", Name: "abandoned"})
	b := second.request(t, sharedLumeRequest{Operation: "start", Name: "survivor"})
	require.Equal(t, a.VM, b.VM)
	require.NoError(t, first.cmd.Process.Kill())
	// Wait until the kernel has released the first client's reference locks.
	require.Error(t, first.cmd.Wait())
	require.FileExists(t, b.Socket)
	require.FileExists(t, filepath.Join(root, a.VM+".vm"))

	second.request(t, sharedLumeRequest{Operation: "stop", Name: "survivor"})
	next := second.request(t, sharedLumeRequest{Operation: "start", Name: "next"})
	require.NotEqual(t, a.VM, next.VM)
	require.NoFileExists(t, filepath.Join(root, a.VM+".vm"))
	second.request(t, sharedLumeRequest{Operation: "stop", Name: "next"})
	second.request(t, sharedLumeRequest{Operation: "close"})
	require.NoFileExists(t, filepath.Join(root, next.VM+".vm"))
}

func TestLumeSharedVMReapsLastAbandonedOperation(t *testing.T) {
	root := mockSharedLumeTools(t, "test-shared-lume")
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	first := newSharedLumeClient(t, ctx)
	second := newSharedLumeClient(t, ctx)
	a := first.request(t, sharedLumeRequest{Operation: "start", Name: "abandoned"})
	b := second.request(t, sharedLumeRequest{Operation: "start", Name: "survivor"})
	require.Equal(t, a.VM, b.VM)
	second.request(t, sharedLumeRequest{Operation: "stop", Name: "survivor"})
	path := filepath.Join(root, a.VM+".vm")
	require.FileExists(t, path)
	require.NoError(t, first.cmd.Process.Kill())
	require.Error(t, first.cmd.Wait())
	require.Eventually(t, func() bool {
		_, err := os.Stat(path)
		return errors.Is(err, os.ErrNotExist)
	}, 5*time.Second, 25*time.Millisecond, "the remaining provider must reap the abandoned VM")
	second.request(t, sharedLumeRequest{Operation: "close"})
}

func TestLumeDoesNotShareAcrossClientsWithoutOptIn(t *testing.T) {
	mockSharedLumeTools(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	first := newSharedLumeClient(t, ctx)
	second := newSharedLumeClient(t, ctx)
	a := first.request(t, sharedLumeRequest{Operation: "start", Name: "action"})
	b := second.request(t, sharedLumeRequest{Operation: "start", Name: "action"})
	require.NotEmpty(t, a.VM)
	require.NotEmpty(t, b.VM)
	require.NotEqual(t, a.VM, b.VM)
	for _, client := range []*sharedLumeClient{first, second} {
		client.request(t, sharedLumeRequest{Operation: "stop", Name: "action"})
		client.request(t, sharedLumeRequest{Operation: "close"})
	}
}

func TestLumeDedicatedBootReclaimsIdleSharedVM(t *testing.T) {
	root := mockSharedLumeTools(t, "test-shared-lume")
	setSharedMacIdleGrace(t, root, time.Minute)
	require.NoError(t, os.WriteFile(filepath.Join(root, "limit-one"), nil, 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	first := newSharedLumeClient(t, ctx)
	second := newSharedLumeClient(t, ctx)
	shared := first.request(t, sharedLumeRequest{Operation: "start", Name: "shared"})
	require.True(t, shared.Shared)
	require.NoError(t, second.input.Encode(sharedLumeRequest{Operation: "start", Name: "dedicated", Exclusive: true}))
	waitForLumeCapacityFailure(t, root)
	require.FileExists(t, shared.Socket)
	require.FileExists(t, filepath.Join(root, shared.VM+".running"))

	first.request(t, sharedLumeRequest{Operation: "stop", Name: "shared"})
	dedicated := second.receive(t)
	require.False(t, dedicated.Shared)
	require.NotEqual(t, shared.VM, dedicated.VM)
	require.NoFileExists(t, filepath.Join(root, shared.VM+".vm"))
	require.FileExists(t, filepath.Join(root, dedicated.VM+".running"))
	second.request(t, sharedLumeRequest{Operation: "stop", Name: "dedicated"})

	log, err := os.ReadFile(filepath.Join(root, "lume.log"))
	require.NoError(t, err)
	require.Equal(t, strings.Count(string(log), "clone "), strings.Count(string(log), "delete "))
	first.request(t, sharedLumeRequest{Operation: "close"})
	second.request(t, sharedLumeRequest{Operation: "close"})
}

func TestLumeSharedAcquisitionCancelsWhileWaitingForCapacity(t *testing.T) {
	root := mockSharedLumeTools(t, "test-shared-lume")
	require.NoError(t, os.WriteFile(filepath.Join(root, "limit-one"), nil, 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	p := NewProvider(ctx, "test-host")
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	env, err := p.Resolve(ctx, &Requirements{Arch: "arm64"})
	require.NoError(t, err)
	active, err := p.allocate(ctx, env.Id, "", nil, true)
	require.NoError(t, err)
	t.Cleanup(func() {
		if active != nil {
			require.NoError(t, active.release(t.Context()))
		}
	})

	waitCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()
	done := make(chan error, 1)
	go func() {
		g, ref, err := p.acquireSharedLume(waitCtx, env.Id, "")
		if err == nil {
			err = errors.Join(g.release(waitCtx), ref.release(waitCtx, false))
		}
		done <- err
	}()
	waitForLumeCapacityFailure(t, root)
	cancelWait()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("shared acquisition did not stop after cancellation")
	}
	vms, err := filepath.Glob(filepath.Join(root, "*.vm"))
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join(root, active.vm+".vm")}, vms)

	require.NoError(t, os.WriteFile(filepath.Join(root, "lume.log"), nil, 0600))
	type result struct {
		guest *guest
		ref   *sharedMacPoolRef
		err   error
	}
	next := make(chan result, 1)
	go func() {
		g, ref, err := p.acquireSharedLume(ctx, env.Id, "")
		next <- result{g, ref, err}
	}()
	waitForLumeCapacityFailure(t, root)
	require.NoError(t, active.release(ctx))
	active = nil
	select {
	case r := <-next:
		require.NoError(t, r.err)
		require.NoError(t, r.guest.release(ctx))
		require.NoError(t, r.ref.release(ctx, true))
	case <-ctx.Done():
		t.Fatal("shared acquisition did not resume after the active VM stopped")
	}
}

func waitForLumeCapacityFailure(t *testing.T, root string) {
	t.Helper()
	require.Eventually(t, func() bool {
		log, err := os.ReadFile(filepath.Join(root, "lume.log"))
		return err == nil && strings.Contains(string(log), "\ncapacity ")
	}, 5*time.Second, 20*time.Millisecond, "Lume must report that the host is at capacity")
}
