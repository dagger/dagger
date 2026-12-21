//go:build darwin

package mac

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const sharedContainerAuthorizedKeys = "/private/var/db/dagger-mac-ssh"

type sharedWorkerAccountInfo struct {
	name     string
	uid, gid int
}

func lookupSharedWorkerAccount(ctx context.Context, slot string) (sharedWorkerAccountInfo, error) {
	user := sharedWorkerAccount(slot)
	readID := func(flag string) (int, error) {
		data, err := exec.CommandContext(ctx, "/usr/bin/id", flag, user).Output()
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(strings.TrimSpace(string(data)))
	}
	uid, err := readID("-u")
	if err != nil || uid < 100000 {
		return sharedWorkerAccountInfo{}, errors.New("invalid shared Mac runner account")
	}
	gid, err := readID("-g")
	if err != nil || gid != 20 {
		return sharedWorkerAccountInfo{}, errors.New("invalid shared Mac runner primary group")
	}
	return sharedWorkerAccountInfo{name: user, uid: uid, gid: gid}, nil
}

func (g *sharedWorkerGate) open(ctx context.Context, req sharedWorkerControl) (_ string, rerr error) {
	if !ValidContainerRoot(req.Workspace) {
		return "", errors.New("invalid shared Mac runner workspace")
	}
	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(req.PublicKey))
	if err != nil || key.Type() != ssh.KeyAlgoED25519 || len(options) != 0 || len(rest) != 0 {
		return "", errors.New("invalid shared Mac runner SSH key")
	}
	g.mu.Lock()
	if g.failed {
		g.mu.Unlock()
		return "", errors.New("shared Mac runner is quarantined")
	}
	if _, revoked := g.revoked[req.ID]; revoked {
		g.mu.Unlock()
		return "", errors.New("shared Mac runner lease access has been revoked")
	}
	first := -1
	for i, l := range g.slots {
		switch {
		case l == nil && first < 0:
			first = i
		case l != nil && l.id == req.ID:
			g.mu.Unlock()
			return "", errors.New("shared Mac runner lease already exists")
		}
	}
	if first < 0 {
		g.mu.Unlock()
		return "", errors.New("all shared Mac runner slots are occupied")
	}
	slot := strconv.Itoa(first)
	account := g.accounts[first]
	leaseCtx, cancel := context.WithCancel(ctx)
	l := &sharedWorkerLease{
		gate: g, id: req.ID, user: account.name, dir: filepath.Join(g.root, "clients", req.ID),
		leaseDir: "/private/tmp/dagger-mac-" + req.ID, workspace: req.Workspace,
		slot: slot, uid: account.uid, gid: account.gid, ctx: leaseCtx, cancel: cancel,
		backend: filepath.Join(g.root, "clients", req.ID, "run", "r"),
	}
	l.controlMu.Lock()
	g.slots[first] = l
	g.mu.Unlock()

	defer l.controlMu.Unlock()
	defer func() {
		if rerr != nil {
			g.quarantine()
		}
	}()
	if err := l.prepareDirectories(); err != nil {
		return "", err
	}
	if err := l.start(); err != nil {
		return "", err
	}
	if err := l.authorize(key); err != nil {
		return "", err
	}
	return slot, nil
}

func (l *sharedWorkerLease) prepareDirectories() error {
	for i, dir := range []string{l.leaseDir, filepath.Dir(l.workspace)} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		l.ownedDirs[i] = dir
		if err := os.Chown(dir, l.uid, l.gid); err != nil {
			return err
		}
	}
	for _, name := range []string{"home", "tmp"} {
		dir := filepath.Join(l.leaseDir, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		if err := os.Chown(dir, l.uid, l.gid); err != nil {
			return err
		}
	}
	// Programs that consult Directory Service use a stable name for this
	// account's home. Only the gate can change the link between leases.
	homeLink := filepath.Join(l.gate.slotDir(l.slot), "home")
	if err := os.Symlink(filepath.Join(l.leaseDir, "home"), homeLink); err != nil {
		return err
	}
	l.homeLink = homeLink
	return nil
}

func (l *sharedWorkerLease) authorize(key ssh.PublicKey) error {
	if err := os.WriteFile(filepath.Join(l.dir, "active"), nil, 0644); err != nil {
		return err
	}
	// The forced command also fences old authenticated sessions. An SSH
	// channel that arrives after revocation cannot start a lease command.
	home, temp := filepath.Join(l.leaseDir, "home"), filepath.Join(l.leaseDir, "tmp")
	command := "test -f " + quote(filepath.Join(l.dir, "active")) + " || exit 75; " +
		"cd " + quote(home) + " || exit 75; export HOME=" + quote(home) +
		" TMPDIR=" + quote(temp) + "; exec /bin/sh -c \"$SSH_ORIGINAL_COMMAND\""
	entry := fmt.Sprintf("no-agent-forwarding,no-X11-forwarding,no-pty,no-user-rc,command=%q %s", command, ssh.MarshalAuthorizedKey(key))
	keyPath := filepath.Join(sharedContainerAuthorizedKeys, l.user)
	f, err := os.OpenFile(keyPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	l.keyPath = keyPath
	_, err = f.WriteString(entry)
	return errors.Join(err, f.Close())
}

func removeSharedWorkerPath(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (l *sharedWorkerLease) drain(ctx context.Context) error {
	l.mu.Lock()
	l.closing = true
	l.mu.Unlock()
	var err error
	if l.keyPath != "" {
		err = removeSharedWorkerPath(l.keyPath)
	}
	err = errors.Join(err, removeSharedWorkerPath(filepath.Join(l.dir, "active")))
	if l.homeLink != "" {
		err = errors.Join(err, removeSharedWorkerPath(l.homeLink))
	}
	l.cancel()
	if l.runner != nil {
		if killErr := l.runner.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			err = errors.Join(err, killErr)
		} else {
			select {
			case <-l.runnerDone:
			case <-ctx.Done():
				err = errors.Join(err, ctx.Err())
			}
		}
	}
	const stop = "set -eu\n" + sharedContainerStopProcesses + `
stop_lease_processes "$1"
# A per-user domain can exist without a login session or account processes.
# Boot it out again after all processes are gone to unload its jobs.
/bin/launchctl bootout "user/$1" 2>/dev/null || :
if /bin/launchctl print "gui/$1" >/dev/null 2>&1; then
  echo "Mac slot account still has a GUI launch domain" >&2
  exit 1
fi
`
	out, stopErr := exec.CommandContext(ctx, "/bin/sh", "-c", stop, "mac-slot-cleanup", strconv.Itoa(l.uid)).CombinedOutput()
	if stopErr != nil {
		err = errors.Join(err, fmt.Errorf("stop shared Mac slot account processes: %w: %s", stopErr, out))
	}
	l.drained = err == nil
	return err
}

func (l *sharedWorkerLease) release(ctx context.Context) error {
	l.mu.Lock()
	closing, actionDir := l.closing, l.actionDir
	l.mu.Unlock()
	if !closing || !l.drained {
		return errors.New("cannot release an active shared Mac runner slot")
	}
	if actionDir != "" {
		// Only bb_worker removes its build directory. Wait for it to finish
		// uploading outputs or discarding the interrupted action.
		for {
			_, err := os.Lstat(actionDir)
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("wait for shared Mac action cleanup: %w", ctx.Err())
			case <-time.After(25 * time.Millisecond):
			}
		}
	}
	if l.grantedSearch {
		if out, err := exec.CommandContext(ctx, "/bin/chmod", "-N", l.buildDir()).CombinedOutput(); err != nil {
			return fmt.Errorf("revoke shared Mac action access: %w: %s", err, out)
		}
	}
	for _, dir := range l.ownedDirs {
		if dir == "" {
			continue
		}
		fi, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		uid := fi.Sys().(*syscall.Stat_t).Uid
		if !fi.IsDir() || (uid != 0 && uid != uint32(l.uid)) {
			return fmt.Errorf("invalid shared Mac lease directory: %s", dir)
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(l.dir); err != nil {
		return err
	}
	l.released = true
	return nil
}

func (g *sharedWorkerGate) ready(ctx context.Context) error {
	for i := range g.slots {
		slot := strconv.Itoa(i)
		platform := &repb.Platform{Properties: []*repb.Platform_Property{
			{Name: SharedWorkerSlotProperty, Value: slot}, {Name: "dagger.mac.state", Value: g.state},
		}}
		data, err := proto.Marshal(platform)
		if err != nil {
			return err
		}
		// ListWorkersRequest.filter.all.platform_queue_name.platform.
		queue := sharedAppendField(nil, 1, sharedAppendField(nil, 2, data))
		filter := sharedAppendField(nil, 1, queue)
		req := sharedAppendField(nil, 1, filter)
		req = protowire.AppendVarint(protowire.AppendTag(req, 3, protowire.VarintType), 1)
		var response []byte
		if err := g.scheduler.Invoke(ctx, "/buildbarn.buildqueuestate.BuildQueueState/ListWorkers", &req, &response); err != nil {
			return fmt.Errorf("check shared Mac worker slot %s: %w", slot, err)
		}
		workers, err := sharedBytesField(response, 1)
		if err != nil {
			return err
		}
		if len(workers) != 1 {
			return fmt.Errorf("shared Mac worker slot %s has no registered worker", slot)
		}
	}
	return nil
}

func (g *sharedWorkerGate) control(ctx context.Context, request sharedWorkerControl) (string, error) {
	if request.Action == "ready" {
		readyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		for {
			err := g.ready(readyCtx)
			if err == nil {
				return "", nil
			}
			select {
			case <-readyCtx.Done():
				return "", err
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	if !affinityID.MatchString(request.ID) {
		return "", errors.New("invalid shared Mac runner lease ID")
	}
	if request.Action == "open" {
		return g.open(ctx, request)
	}
	if request.Action != "drain" && request.Action != "release" {
		return "", errors.New("unknown shared Mac runner control action")
	}

	g.mu.Lock()
	if request.Action == "drain" && request.Retire {
		g.failed = true
	}
	var lease *sharedWorkerLease
	index := 0
	for i, l := range g.slots {
		if l != nil && l.id == request.ID {
			lease, index = l, i
			break
		}
	}
	if lease == nil && request.Action == "drain" {
		// An open request canceled before the gate handled it can still
		// arrive. Known leases already have their only open request.
		g.revoked[request.ID] = struct{}{}
	}
	g.mu.Unlock()
	if lease == nil {
		return "", nil
	}

	lease.controlMu.Lock()
	defer lease.controlMu.Unlock()
	if lease.released {
		return "", nil
	}
	if request.Action == "drain" {
		drainCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		if err := lease.drain(drainCtx); err != nil {
			g.quarantine()
			return "", err
		}
		return "", nil
	}
	releaseCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := lease.release(releaseCtx); err != nil {
		g.quarantine()
		return "", err
	}
	g.mu.Lock()
	g.slots[index] = nil
	g.mu.Unlock()
	return "", nil
}

func (g *sharedWorkerGate) quarantine() {
	g.mu.Lock()
	g.failed = true
	g.mu.Unlock()
}
