package mac

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func captureCuaActionState(ctx context.Context, g *guest, environment string) (_ *State, rerr error) {
	defer sanitizeMacVMError(&rerr)
	a := g.cuaAllocation
	if err := g.shutdownForSnapshot(ctx, func(ctx context.Context) (bool, error) {
		var response CuaRPCSandboxResponse
		if err := a.api.conn.Invoke(ctx, cuaSandboxRPC+"GetSandbox", &CuaRPCSandboxRequest{Name: "local:" + a.name}, &response); err != nil {
			return false, err
		}
		vm, err := unpackCuaSandbox(a.name, response.Sandbox)
		return vm.State == 3, err // SANDBOX_STATE_STOPPED
	}); err != nil {
		return nil, err
	}
	c, err := openActionStateCatalog("cua")
	if err != nil {
		return nil, err
	}
	collectActionStates(ctx, "cua", c, a.api.deleteActionCheckpoint)
	state := durableState{ID: durableVMNamePrefix + strings.ToLower(rand.Text()), Environment: environment, RequiresRoot: g.config.actionStateRoot}
	ref := actionStateRef{catalog: c}
	lock := ref.lock(state.ID)
	if err := lockSnapshot(ctx, lock, false); err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	defer ref.closeAfterCapture(lock, state.ID)
	keyDir := filepath.Join(string(c), state.ID)
	if err := os.Mkdir(keyDir, 0700); err != nil {
		return nil, err
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, os.RemoveAll(keyDir))
		}
	}()
	credentials, err := readCuaActionCredentials(a.keyDir)
	if err != nil {
		return nil, err
	}
	if err := credentials.write(keyDir); err != nil {
		return nil, err
	}
	if err := c.write(state.ID, state); err != nil {
		return nil, err
	}
	defer func() {
		if rerr == nil {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cuaCleanupTimeout)
		defer cancel()
		err := a.api.deleteActionCheckpoint(cleanup, state.ID)
		if err == nil {
			err = os.Remove(c.path(state.ID))
		}
		rerr = errors.Join(rerr, err)
	}()
	var response CuaRPCCheckpointResponse
	request := &CuaRPCCheckpointRequest{Name: "local:" + a.name, Checkpoint: state.ID, Pin: true}
	if err := a.api.conn.Invoke(ctx, cuaSandboxRPC+"CheckpointSandbox", request, &response); err != nil {
		return nil, err
	}
	checkpoint := response.Checkpoint
	if checkpoint == nil || checkpoint.Name != state.ID || checkpoint.RuntimeType != "lume" || !checkpoint.Pinned ||
		(checkpoint.Source != a.name && checkpoint.Source != request.Name) {
		return nil, errors.New("the Mac VM runtime did not return the requested checkpoint")
	}
	state.Ready = true
	if err := c.write(state.ID, state); err != nil {
		return nil, err
	}
	return &State{Id: state.ID, Persistent: true}, nil
}

func (c *cuaMachines) bootFromActionState(ctx context.Context, m machine, state string, catalog snapshotCatalog) (*guest, error) {
	if state == "" {
		return c.boot(ctx, m)
	}
	return c.acquireWhenAvailable(ctx, func(ctx context.Context) (*guest, error) {
		return c.forkActionState(ctx, m, state, cuaGuestPrefix+strings.ToLower(rand.Text()), catalog, true)
	})
}

func (c *cuaMachines) forkActionState(ctx context.Context, m machine, state, name string, catalog snapshotCatalog, dedicated bool) (_ *guest, rerr error) {
	defer sanitizeMacVMError(&rerr)
	host, dir, err := c.init()
	if err != nil {
		return nil, err
	}
	api, err := host.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if dedicated {
		c.reap(ctx, api, dir)
		c.reapShared(ctx, false)
	}
	g := newGuest(m)
	g.vm = name
	a := &cuaAllocation{fleet: c, name: name, api: api}
	g.cuaAllocation = a
	if dedicated {
		if err := a.claim(ctx, dir); err != nil {
			return nil, err
		}
		var cancel context.CancelFunc
		ctx, cancel = a.lease.watchBoot(ctx)
		defer cancel()
	}
	defer func() {
		if rerr != nil {
			rerr = errors.Join(rerr, a.dispose(ctx))
		}
	}()
	var response CuaRPCSandboxResponse
	request := &CuaRPCForkRequest{Source: state, Name: name}
	started := time.Now()
	terminalProvisioningStage(ctx, "Restoring the Mac VM from its saved state")
	if err := api.conn.Invoke(ctx, cuaSandboxRPC+"ForkSandbox", request, &response); err != nil {
		return nil, c.bootFailure(dir, name, started, err)
	}
	c.trackRunning(name)
	if _, err := unpackCuaSandbox(name, response.Sandbox); err != nil {
		return nil, err
	}
	keyDir := filepath.Join(dir, name)
	if err := os.Mkdir(keyDir, 0700); err != nil {
		return nil, err
	}
	a.keyDir = keyDir
	source := filepath.Join(string(catalog), state)
	if err := rotateCuaActionIdentity(ctx, dir, name, source); err != nil {
		return nil, err
	}
	if err := g.connectCuaSSH(dir, name); err != nil {
		return nil, err
	}
	a.proxy = g.cuaSSH
	if err := g.verify(ctx); err != nil {
		return nil, err
	}
	if err := g.installCuaWorker(ctx, host); err != nil {
		return nil, err
	}
	if m.sharedContainer {
		if err := g.installSharedContainerWorker(ctx); err != nil {
			return nil, err
		}
	}
	if dedicated {
		if err := a.lease.ready(ctx); err != nil {
			return nil, err
		}
	}
	return g, nil
}

type cuaActionCredentials struct {
	hostKey    ssh.PublicKey
	privateKey string
	signer     ssh.Signer
	password   string
}

func (c cuaActionCredentials) write(dir string) error {
	hostEntry := knownhosts.Normalize(filepath.Base(dir)) + " " + string(ssh.MarshalAuthorizedKey(c.hostKey))
	for file, content := range map[string]string{
		"known_hosts": hostEntry,
		"id_ed25519":  c.privateKey,
		"username":    cuaGuestUser + "\n",
		"password":    c.password,
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0600); err != nil {
			return err
		}
	}
	return nil
}

func readCuaActionCredentials(keyDir string) (cuaActionCredentials, error) {
	var credentials cuaActionCredentials
	hosts, err := readCuaCheckpointFile(keyDir, "known_hosts")
	if err != nil {
		return credentials, err
	}
	marker, names, key, _, extra, err := ssh.ParseKnownHosts([]byte(hosts))
	if err != nil || marker != "" || len(names) != 1 || names[0] != knownhosts.Normalize(filepath.Base(keyDir)) ||
		len(extra) != 0 || key.Type() != ssh.KeyAlgoED25519 {
		return credentials, actionStateUnavailable()
	}
	credentials.hostKey = key
	credentials.privateKey, err = readCuaCheckpointFile(keyDir, "id_ed25519")
	if err != nil {
		return credentials, err
	}
	credentials.signer, err = ssh.ParsePrivateKey([]byte(credentials.privateKey))
	if err != nil || credentials.signer.PublicKey().Type() != ssh.KeyAlgoED25519 {
		return credentials, actionStateUnavailable()
	}
	username, err := readCuaCheckpointFile(keyDir, "username")
	if err != nil {
		return credentials, err
	}
	if strings.TrimSuffix(username, "\n") != cuaGuestUser {
		return credentials, actionStateUnavailable()
	}
	credentials.password, err = readCuaCheckpointFile(keyDir, "password")
	if err != nil {
		return credentials, err
	}
	password, hasNewline := strings.CutSuffix(credentials.password, "\n")
	if decoded, err := hex.DecodeString(password); err != nil || len(decoded) != 16 || !hasNewline {
		return credentials, actionStateUnavailable()
	}
	return credentials, nil
}

func readCuaCheckpointFile(dir, name string) (string, error) {
	raw, err := readBootstrapFile(dir, name)
	var invalid invalidBootstrapFileError
	if errors.As(err, &invalid) {
		return "", actionStateUnavailable()
	}
	return raw, err
}

func rotateCuaActionIdentity(ctx context.Context, dir, name, source string) (rerr error) {
	ctx, span := startSpan(ctx, "Prepare Mac SSH")
	defer endSpan(span, &rerr)
	ctx, cancel := context.WithTimeoutCause(ctx, cuaSSHSetupTimeout, errCuaSSHSetupTimeout)
	defer cancel()
	credentials, err := readCuaActionCredentials(source)
	if err != nil {
		return err
	}
	key, private, err := generateCuaSSHKey()
	if err != nil {
		return err
	}
	conf := &ssh.ClientConfig{
		User:            cuaGuestUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(credentials.signer)},
		HostKeyCallback: ssh.FixedHostKey(credentials.hostKey),
	}
	// A restored VM can have an IP address before its SSH server starts.
	dial := cuaSSHDialer(dir, name)
	client, err := waitForCuaSSH(ctx, dial, conf)
	if err != nil {
		return fmt.Errorf("connect to the restored Mac VM over SSH: %w", err)
	}
	const replaceKey = `set -eu
umask 077
test -d "$HOME/.ssh" && test ! -L "$HOME/.ssh"
keyfile=$(/usr/bin/mktemp "$HOME/.ssh/dagger-key.XXXXXX")
trap '/bin/rm -f "$keyfile"' EXIT
/bin/cat > "$keyfile"
/bin/mv -f "$keyfile" "$HOME/.ssh/authorized_keys"
`
	if _, err := runCuaSSHSetup(ctx, client, replaceKey, strings.NewReader(string(ssh.MarshalAuthorizedKey(key.PublicKey())))); err != nil {
		return cuaSSHSetupCommandError(ctx, "replace the SSH client key", err)
	}
	conf.Auth = []ssh.AuthMethod{ssh.PublicKeys(key)}
	if err := verifyCuaSSH(ctx, dial, conf); err != nil {
		return err
	}
	credentials.privateKey = string(private)
	return credentials.write(filepath.Join(dir, name))
}

func (t *cuaTransport) deleteActionCheckpoint(ctx context.Context, id string) error {
	// Dagger owns checkpoint retention. Keep Cua's independent prune command
	// from removing a checkpoint before Dagger can take its catalog lock.
	var response CuaRPCCheckpointResponse
	err := t.conn.Invoke(ctx, cuaSandboxRPC+"PinCheckpoint", &CuaRPCPinCheckpointRequest{Name: id}, &response)
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return err
	}
	err = t.conn.Invoke(ctx, cuaSandboxRPC+"DeleteCheckpoint", &CuaRPCSandboxRequest{Name: id}, &emptypb.Empty{})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	return err
}

func checkCuaActionCheckpoint(catalog snapshotCatalog, id string) error {
	// These paths belong to the pinned managed Cua and Lume versions. Read
	// both the fork record and its VM files so a hit needs no daemon startup.
	stateDir := filepath.Dir(string(catalog))
	recordDir := filepath.Join(stateDir, "home", "sandboxes", ".checkpoints")
	raw, err := readCuaCheckpointFile(recordDir, id+".json")
	if err != nil {
		return err
	}
	var record struct {
		Name    string
		Runtime string `json:"runtime_type"`
		Pinned  bool
	}
	if err := json.Unmarshal([]byte(raw), &record); err != nil || record.Name != id || record.Runtime != "lume" || !record.Pinned {
		return actionStateUnavailable()
	}
	vmDir := filepath.Join(stateDir, "lume", id)
	raw, err = readCuaCheckpointFile(vmDir, "config.json")
	if err != nil {
		return err
	}
	var config struct {
		OS       string
		CPUCount int
	}
	if err := json.Unmarshal([]byte(raw), &config); err != nil || config.OS != "macOS" || config.CPUCount <= 0 {
		return actionStateUnavailable()
	}
	for _, file := range []string{"disk.img", "nvram.bin"} {
		info, err := os.Lstat(filepath.Join(vmDir, file))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return actionStateUnavailable()
		}
	}
	if _, err := os.Lstat(filepath.Join(vmDir, "state.vzvmsave")); err == nil {
		return actionStateUnavailable()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, err = readCuaActionCredentials(filepath.Join(string(catalog), id))
	return err
}
