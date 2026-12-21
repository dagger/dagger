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
const cuaGuestUser = "dagger"
const cuaSSHSetupTimeout = 3 * time.Minute

// The initial credentials are part of the public image. Only use them over
// the private gateway socket for this allocation. Before opening the regular
// worker transport, replace the credentials and pin the new SSH server key.
func (g *guest) prepareCuaGuest(ctx context.Context, host *cuaBootstrap) (rerr error) {
	ctx, span := startSpan(ctx, "Prepare Mac SSH")
	defer endSpan(span, &rerr)
	ctx, cancel := context.WithTimeoutCause(ctx, cuaSSHSetupTimeout, errCuaSSHSetupTimeout)
	defer cancel()
	a := g.cuaAllocation
	a.keyDir = filepath.Join(a.fleet.dir, a.name)
	if err := os.Mkdir(a.keyDir, 0700); err != nil {
		return err
	}
	share := filepath.Join(host.setupDir(a.name), "dagger-ssh")
	if err := os.Mkdir(share, 0755); err != nil {
		return fmt.Errorf("stage Mac VM SSH keys in the VM setup share: %w", err)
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
		// The parent of the share is private on the host. The VM can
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
		return fmt.Errorf("reach the Mac VM through its private gateway: %w", err)
	}
	result, err := runCuaSSHSetup(ctx, client, argv([]string{
		"/usr/bin/sudo", "-S", "-k", "-p", "", "/bin/sh", "-c",
		configureCuaSSH, "--", fmt.Sprint(m.AllowRoot), cuaImageSSHUser, cuaImageSSHPassword, cuaGuestUser, a.name, fmt.Sprint(m.usesScopedCuaRoot()),
	}), strings.NewReader(cuaImageSSHPassword+"\n"))
	stage, confirmation := cuaSSHSetupResult(result)
	if err != nil {
		return cuaSSHSetupCommandError(ctx, stage, err)
	}
	if confirmation != nonce {
		return errCuaSSHSetup
	}
	if err := os.RemoveAll(share); err != nil {
		return err
	}
	pinned := &ssh.ClientConfig{
		User:            cuaGuestUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientKey)},
		HostKeyCallback: ssh.FixedHostKey(hostKey.PublicKey()),
	}
	if err := verifyCuaSSH(ctx, dial, pinned); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(a.keyDir, "password"), []byte(initialPassword+"\n"), 0600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(a.keyDir, "username"), []byte(cuaGuestUser+"\n"), 0600); err != nil {
		return err
	}
	return nil
}

// Run the setup command once on the authenticated connection. A disconnect
// during key replacement leaves the installed identity uncertain.
func runCuaSSHSetup(ctx context.Context, client *ssh.Client, command string, stdin io.Reader) ([]byte, error) {
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	session, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	defer session.Close()
	session.Stdin = stdin
	return session.Output(command)
}

func verifyCuaSSH(ctx context.Context, dial func(context.Context) (net.Conn, error), conf *ssh.ClientConfig) error {
	verified, err := waitForCuaSSH(ctx, dial, conf)
	if err != nil {
		return fmt.Errorf("verify new Mac VM SSH credentials: %w", err)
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
	proxy, err := startCuaSSHProxy(cuaSSHDialer(dir, name))
	if err != nil {
		return err
	}
	if err := g.configureCuaSSH(dir, name, proxy); err != nil {
		proxy.close()
		return err
	}
	g.cuaSSH = proxy
	return nil
}

func (g *guest) configureCuaSSH(dir, name string, proxy *cuaSSHProxy) error {
	keyDir := filepath.Join(dir, name)
	user := cuaImageSSHUser
	if data, err := readBootstrapFile(keyDir, "username"); err == nil {
		user = strings.TrimSuffix(data, "\n")
		if user != cuaGuestUser {
			return fmt.Errorf("unexpected Mac VM account %q", user)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	m := &g.config
	m.HostKeyAlias = name
	m.IdentityFile = filepath.Join(keyDir, "id_ed25519")
	m.KnownHostsFile = filepath.Join(keyDir, "known_hosts")
	var err error
	m.RegistrationPin, err = pinDefaultMacKeys(*m, name)
	if err != nil {
		return err
	}
	g.endpoint = "ssh://" + user + "@" + proxy.listener.Addr().String()
	m.Endpoints = []string{g.endpoint}
	return nil
}

var errCuaSSHSetup = errors.New("the Mac VM did not confirm SSH setup")
var errCuaSSHSetupTimeout = fmt.Errorf("SSH setup timed out: %w", context.DeadlineExceeded)

func cuaSSHSetupCommandError(ctx context.Context, stage string, err error) error {
	if stage == "" {
		stage = "run the SSH setup script"
	}
	var missing *ssh.ExitMissingError
	if context.Cause(ctx) == errCuaSSHSetupTimeout && errors.As(err, &missing) {
		err = errCuaSSHSetupTimeout
	}
	return fmt.Errorf("%s in the Mac VM: %w", stage, err)
}

func cuaSSHSetupResult(result []byte) (stage, confirmation string) {
	confirmed := false
	for line := range strings.SplitSeq(strings.TrimSpace(string(result)), "\n") {
		step, ok := strings.CutPrefix(line, "dagger-ssh-step ")
		switch step {
		case "find setup share", "set VM hostname", "end image desktop session", "rename VM account",
			"update VM account groups", "install SSH keys", "check SSH settings", "change VM password",
			"configure sudo", "enable Screen Sharing":
			if ok && !confirmed {
				stage = step
				continue
			}
		}
		if confirmed {
			return stage, ""
		}
		confirmation, confirmed = line, true
	}
	return stage, confirmation
}

const configureCuaSSH = `
set -eu
umask 077
export LC_ALL=C
allow_root=$1
image_user=$2
bootstrap_password=$3
guest_user=$4
guest_hostname=$5
scoped_root=$6
exec 3>&1 1>&2
step() { printf 'dagger-ssh-step %s\n' "$1" >&3; }
step 'find setup share'
for _ in $(/usr/bin/seq 1 60); do
  for share in '/Volumes/My Shared Files/setup/dagger-ssh' '/Volumes/My Shared Files/dagger-ssh'; do
    if [ -f "$share/nonce" ]; then break 2; fi
  done
  /bin/sleep 1
done
test -s "$share/nonce"
step 'set VM hostname'
for name in ComputerName LocalHostName HostName; do
  /usr/sbin/scutil --set "$name" "$guest_hostname"
done
step 'end image desktop session'
# The image can log in automatically. End its GUI session before moving the home.
loginwindow=/Library/Preferences/com.apple.loginwindow
if /usr/bin/defaults read "$loginwindow" autoLoginUser >/dev/null 2>&1; then
  /usr/bin/defaults delete "$loginwindow" autoLoginUser
fi
/bin/rm -f /private/etc/kcpassword
uid=$(/usr/bin/id -u "$image_user")
if /bin/launchctl print "gui/$uid" >/dev/null 2>&1; then
  /bin/launchctl bootout "gui/$uid"
fi
for _ in $(/usr/bin/seq 1 30); do
  if ! /bin/launchctl print "gui/$uid" >/dev/null 2>&1; then break; fi
  /bin/sleep 1
done
if /bin/launchctl print "gui/$uid" >/dev/null 2>&1; then exit 1; fi
step 'rename VM account'
old_home=$(/usr/bin/dscl . -read "/Users/$image_user" NFSHomeDirectory)
old_home=${old_home#NFSHomeDirectory: }
home=/Users/$guest_user
test "$old_home" = "/Users/$image_user"
test ! -e "$home"
/bin/mv "$old_home" "$home"
/usr/bin/dscl . -change "/Users/$image_user" NFSHomeDirectory "$old_home" "$home"
/usr/bin/dscl . -change "/Users/$image_user" RecordName "$image_user" "$guest_user"
/usr/bin/dscl . -create "/Users/$guest_user" RealName Dagger
step 'update VM account groups'
groups=$(/usr/bin/dscl . -search /Groups GroupMembership "$image_user")
# dscl prints a header for each group followed by the members on separate lines.
printf '%s\n' "$groups" | /usr/bin/awk '/^[^[:space:]]+[[:space:]]+GroupMembership[[:space:]]*=/ {print $1}' | while read -r group; do
  /usr/bin/dscl . -merge "/Groups/$group" GroupMembership "$guest_user"
  /usr/bin/dscl . -delete "/Groups/$group" GroupMembership "$image_user"
done
/usr/bin/defaults write "$loginwindow" lastUserName -string "$guest_user"
test "$(/usr/bin/id -u "$guest_user")" = "$uid"
if /usr/bin/dscl . -read "/Users/$image_user" RecordName >/dev/null 2>&1; then exit 1; fi
step 'install SSH keys'
if /usr/sbin/dseditgroup -o read com.apple.access_ssh >/dev/null 2>&1; then
  /usr/sbin/dseditgroup -o edit -a "$guest_user" -t user com.apple.access_ssh
fi
/usr/bin/install -d -o "$guest_user" -g staff -m 0700 "$home/.ssh"
/usr/bin/install -o "$guest_user" -g staff -m 0600 "$share/authorized_keys" "$home/.ssh/authorized_keys"
/usr/bin/install -o root -g wheel -m 0600 "$share/ssh_host_key" /etc/ssh/dagger_host_ed25519_key
cat > /etc/ssh/sshd_config <<SSHD
HostKey /etc/ssh/dagger_host_ed25519_key
AllowUsers $guest_user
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
step 'check SSH settings'
/usr/sbin/sshd -t
step 'change VM password'
password=$(/bin/cat "$share/password")
/usr/bin/dscl . -passwd "/Users/$guest_user" "$bootstrap_password" "$password" >/dev/null
/usr/bin/dscl . -authonly "$guest_user" "$password" >/dev/null
step 'configure sudo'
/usr/bin/install -d -o root -g wheel -m 0755 /private/etc/sudoers.d
if [ "$allow_root" = true ] && [ "$scoped_root" = false ]; then
  printf '%s ALL=(ALL) NOPASSWD: ALL\n' "$guest_user" > /private/etc/sudoers.d/dagger-mac
else
  if [ "$scoped_root" = true ]; then
    /usr/sbin/dseditgroup -o edit -a "$guest_user" -t user admin
  else
    /usr/sbin/dseditgroup -o edit -d "$guest_user" -t user admin
  fi
  printf '%s ALL=(root) NOPASSWD: /sbin/shutdown -h now\n' "$guest_user" > /private/etc/sudoers.d/dagger-mac
fi
/bin/chmod 0440 /private/etc/sudoers.d/dagger-mac
/usr/sbin/visudo -c >/dev/null
if [ "$scoped_root" = false ]; then
  step 'enable Screen Sharing'
  ` + configureScreenSharing + `
fi
/bin/cat "$share/nonce" >&3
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
	if context.Cause(ctx) == errCuaSSHSetupTimeout {
		if last == nil {
			return nil, errCuaSSHSetupTimeout
		}
		// Keep a single cause for retry classification. A second wrapped error
		// signals that an independent failure, such as cleanup, also occurred.
		return nil, fmt.Errorf("%w: %s", errCuaSSHSetupTimeout, last.Error())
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
