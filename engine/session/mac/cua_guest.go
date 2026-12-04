package mac

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const cuaImageSSHUser = "lume"
const cuaImageSSHPassword = "lume"

// The initial credentials are part of the public image. Only use them over
// the private gateway socket for this allocation. Before opening the regular
// worker transport, replace the credentials and pin the new SSH server key.
func (g *guest) prepareCuaGuest(ctx context.Context, host *cuaBootstrap) (rerr error) {
	ctx, span := startSpan(ctx, "Prepare Cua Mac SSH")
	defer endSpan(span, &rerr)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	a := g.cuaAllocation
	a.keyDir = filepath.Join(a.fleet.dir, a.name)
	if err := os.Mkdir(a.keyDir, 0700); err != nil {
		return err
	}
	share := filepath.Join(host.setupDir(a.name), "dagger-ssh")
	if err := os.Mkdir(share, 0755); err != nil {
		return fmt.Errorf("stage Cua Mac SSH keys in the VM setup share: %w", err)
	}
	defer func() { rerr = errors.Join(rerr, os.RemoveAll(share)) }()

	clientKey, clientPrivate, err := generateCuaSSHKey()
	if err != nil {
		return err
	}
	hostKey, hostPrivate, err := generateCuaSSHKey()
	if err != nil {
		return err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	initialPassword := hex.EncodeToString(random[:])
	nonce := rand.Text()
	for name, data := range map[string][]byte{
		"authorized_keys": ssh.MarshalAuthorizedKey(clientKey.PublicKey()),
		"ssh_host_key":    hostPrivate,
		"password":        []byte(initialPassword + "\n"),
		"nonce":           []byte(nonce + "\n"),
	} {
		// The parent of the share is private on the host. The guest can
		// read these even when its user has a different numerical UID.
		if err := os.WriteFile(filepath.Join(share, name), data, 0644); err != nil {
			return err
		}
	}
	m := &g.config
	if err := os.WriteFile(filepath.Join(a.keyDir, "id_ed25519"), clientPrivate, 0600); err != nil {
		return err
	}
	hostEntry := append([]byte(knownhosts.Normalize(a.name)+" "), ssh.MarshalAuthorizedKey(hostKey.PublicKey())...)
	if err := os.WriteFile(filepath.Join(a.keyDir, "known_hosts"), hostEntry, 0600); err != nil {
		return err
	}
	dial := cuaSSHDialer(a.fleet.dir, a.name)
	client, err := waitForCuaSSH(ctx, dial, &ssh.ClientConfig{
		User: cuaImageSSHUser,
		Auth: []ssh.AuthMethod{ssh.Password(cuaImageSSHPassword)},
		// The gateway socket is owned by this VM and is inaccessible to
		// other VMs. The upstream image's static key proves no identity.
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), //nolint:gosec // The private Unix gateway binds this bootstrap connection to the VM.
	})
	if err != nil {
		return fmt.Errorf("reach the Cua Mac through its private gateway: %w", err)
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	session.Stdin = strings.NewReader(cuaImageSSHPassword + "\n")
	result, err := session.Output(argv([]string{
		"/usr/bin/sudo", "-S", "-k", "-p", "", "/bin/sh", "-c",
		configureCuaSSH, "--", fmt.Sprint(m.AllowRoot), cuaImageSSHPassword,
	}))
	if err != nil {
		stage := strings.TrimSpace(string(result))
		switch stage {
		case "find setup share", "install SSH keys", "check SSH settings", "change guest password", "configure sudo":
			return fmt.Errorf("%s in the Cua Mac: %w", stage, err)
		default:
			return fmt.Errorf("run the SSH setup script in the Cua Mac: %w", err)
		}
	}
	if strings.TrimSpace(string(result)) != nonce {
		return errCuaSSHSetup
	}
	if err := os.RemoveAll(share); err != nil {
		return err
	}
	pinned := &ssh.ClientConfig{
		User:            cuaImageSSHUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientKey)},
		HostKeyCallback: ssh.FixedHostKey(hostKey.PublicKey()),
	}
	verified, err := waitForCuaSSH(ctx, dial, pinned)
	if err != nil {
		return fmt.Errorf("verify new Cua Mac SSH credentials: %w", err)
	}
	_ = verified.Close()
	return nil
}

func cuaSSHDialer(dir, name string) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		return dialCUAGuestSSH(ctx, filepath.Join(dir, "home"), name)
	}
}

func (g *guest) connectCuaSSH(dir, name string) error {
	keyDir := filepath.Join(dir, name)
	m := &g.config
	m.HostKeyAlias = name
	m.IdentityFile = filepath.Join(keyDir, "id_ed25519")
	m.KnownHostsFile = filepath.Join(keyDir, "known_hosts")
	var err error
	m.RegistrationPin, err = pinDefaultMacKeys(*m, name)
	if err != nil {
		return err
	}
	g.cuaSSH, err = startCuaSSHProxy(cuaSSHDialer(dir, name))
	if err != nil {
		return err
	}
	g.endpoint = "ssh://" + cuaImageSSHUser + "@" + g.cuaSSH.listener.Addr().String()
	m.Endpoints = []string{g.endpoint}
	return nil
}

var errCuaSSHSetup = errors.New("guest did not confirm Cua SSH setup")

const configureCuaSSH = `
set -eu
umask 077
export LC_ALL=C
allow_root=$1
bootstrap_password=$2
stage='find setup share'
trap 'rc=$?; if [ "$rc" -ne 0 ]; then printf "%s\n" "$stage"; fi; exit "$rc"' EXIT
for _ in $(/usr/bin/seq 1 60); do
  for share in '/Volumes/My Shared Files/setup/dagger-ssh' '/Volumes/My Shared Files/dagger-ssh'; do
    if [ -f "$share/nonce" ]; then break 2; fi
  done
  /bin/sleep 1
done
test -s "$share/nonce"
stage='install SSH keys'
home=/Users/lume
/usr/bin/install -d -o lume -g staff -m 0700 "$home/.ssh"
/usr/bin/install -o lume -g staff -m 0600 "$share/authorized_keys" "$home/.ssh/authorized_keys"
/usr/bin/install -o root -g wheel -m 0600 "$share/ssh_host_key" /etc/ssh/dagger_host_ed25519_key
cat > /etc/ssh/sshd_config <<'SSHD'
HostKey /etc/ssh/dagger_host_ed25519_key
AllowUsers lume
PermitRootLogin no
AuthenticationMethods publickey
AuthorizedKeysFile .ssh/authorized_keys
PasswordAuthentication no
KbdInteractiveAuthentication no
AllowAgentForwarding no
AllowTcpForwarding local
AllowStreamLocalForwarding local
X11Forwarding no
SSHD
stage='check SSH settings'
/usr/sbin/sshd -t
stage='change guest password'
password=$(/bin/cat "$share/password")
/usr/bin/dscl . -passwd /Users/lume "$bootstrap_password" "$password" >/dev/null
/usr/bin/dscl . -authonly lume "$password" >/dev/null
if [ "$allow_root" = true ]; then
  stage='configure sudo'
  /usr/bin/install -d -o root -g wheel -m 0755 /private/etc/sudoers.d
  printf '%s\n' 'lume ALL=(ALL) NOPASSWD: ALL' > /private/etc/sudoers.d/dagger-mac
  /bin/chmod 0440 /private/etc/sudoers.d/dagger-mac
  /usr/sbin/visudo -c >/dev/null
fi
/bin/cat "$share/nonce"
`

func generateCuaSSHKey() (ssh.Signer, []byte, error) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	key, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		return nil, nil, err
	}
	signer, err := ssh.NewSignerFromKey(private)
	return signer, pem.EncodeToMemory(key), err
}

func waitForCuaSSH(ctx context.Context, dial func(context.Context) (net.Conn, error), conf *ssh.ClientConfig) (*ssh.Client, error) {
	var last error
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := dial(attempt)
		if err == nil {
			stop := context.AfterFunc(attempt, func() { _ = conn.Close() })
			deadline, _ := attempt.Deadline()
			_ = conn.SetDeadline(deadline)
			c, chans, reqs, err := ssh.NewClientConn(conn, "cua-guest:22", conf)
			stop()
			if err == nil {
				deadline, _ := ctx.Deadline()
				_ = conn.SetDeadline(deadline)
				cancel()
				return ssh.NewClient(c, chans, reqs), nil
			}
			_ = conn.Close()
			last = err
		} else {
			last = err
		}
		cancel()
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nil, errors.Join(ctx.Err(), last)
}

type cuaSSHProxy struct {
	listener  *net.TCPListener
	shutdown  context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
}

func startCuaSSHProxy(dial func(context.Context) (net.Conn, error)) (*cuaSSHProxy, error) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &cuaSSHProxy{listener: listener, shutdown: cancel, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		var connections sync.WaitGroup
		defer connections.Wait()
		for {
			conn, err := listener.AcceptTCP()
			if err != nil {
				return
			}
			connections.Go(func() { bridgeCuaSSH(ctx, conn, dial) })
		}
	}()
	return p, nil
}

func bridgeCuaSSH(ctx context.Context, conn *net.TCPConn, dial func(context.Context) (net.Conn, error)) {
	defer conn.Close()
	connect, cancel := context.WithTimeout(ctx, 5*time.Second)
	peer, err := dial(connect)
	cancel()
	if err != nil {
		return
	}
	defer peer.Close()
	stop := context.AfterFunc(ctx, func() {
		_ = conn.Close()
		_ = peer.Close()
	})
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(peer, conn)
		if writer, ok := peer.(interface{ CloseWrite() error }); ok {
			_ = writer.CloseWrite()
		}
	}()
	_, _ = io.Copy(conn, peer)
	_ = conn.CloseWrite()
	<-done
}

func (p *cuaSSHProxy) close() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		p.shutdown()
		_ = p.listener.Close()
		<-p.done
	})
}
