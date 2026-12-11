package mac

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	dagtel "github.com/dagger/otel-go"
	"golang.org/x/crypto/ssh"
)

const sharedContainerWorkerDir = "/private/var/db/dagger-mac-worker-v1"
const sharedContainerUsersLock = "/private/var/db/dagger-mac-users.lock"
const sharedContainerAuthorizedKeys = "/private/var/db/dagger-mac-ssh"

type sharedContainerUser struct {
	name             string
	providerEndpoint string
	root             string
	workerOpened     bool
	workerReady      bool
	workerBusy       bool
	retire           bool
	workerSlot       string
	identityDir      string
	publicKey        string
}

func (g *guest) providerEndpoint() string {
	if g.sharedContainer != nil {
		return g.sharedContainer.providerEndpoint
	}
	return g.endpoint
}

func (g *guest) scopedCuaPassword() (string, error) {
	dir := filepath.Dir(g.config.IdentityFile)
	if g.cuaAllocation != nil {
		dir = g.cuaAllocation.keyDir
	}
	password, err := readBootstrapFile(dir, "password")
	return password, macVMError(err)
}

func (g *guest) runSharedContainerSetup(ctx context.Context, args []string) (string, error) {
	password, err := g.scopedCuaPassword()
	if err != nil {
		return "", err
	}
	command := argv(append([]string{"/usr/bin/sudo", "-S", "-k", "-p", "", "--"}, args...))
	// The sudo prompt consumes the first line. Directory Service setup
	// authenticates to the node with the second line.
	return g.runAt(ctx, g.providerEndpoint(), command, strings.NewReader(password+password))
}

func (g *guest) installSharedContainerWorker(ctx context.Context) error {
	const script = `
set -eu
/usr/bin/sandbox-exec -p '(version 1) (allow default)' /usr/bin/true
/usr/bin/install -d -o root -g wheel -m 0755 "$1"
for name in bb_runner bb_storage bb_scheduler bb_worker; do
  /usr/bin/install -o root -g wheel -m 0555 "$2/$name" "$1/$name"
done
/usr/bin/install -d -o root -g wheel -m 0755 /private/var/db/dagger-mac-ssh
config=$(/usr/bin/mktemp /etc/ssh/dagger-config.XXXXXX)
trap '/bin/rm -f "$config"' EXIT
/usr/bin/sed 's/^AllowUsers dagger$/AllowUsers dagger dgl-*/' /etc/ssh/sshd_config > "$config"
cat >> "$config" <<'SSHD'
Match User dgl-*
  AuthorizedKeysFile /private/var/db/dagger-mac-ssh/%u
  PermitTTY no
SSHD
/usr/sbin/sshd -t -f "$config"
/bin/mv -f "$config" /etc/ssh/sshd_config
`
	_, err := g.runSharedContainerSetup(ctx, []string{"/bin/sh", "-c", script, "mac-worker",
		sharedContainerWorkerDir, "/Users/" + cuaGuestUser + "/Library/Caches/dagger/mac-worker-v1"})
	if err != nil {
		return fmt.Errorf("prepare shared Mac worker: %w", err)
	}
	return nil
}

const sharedContainerDirectory = `
set -eu
umask 077
step='read provider credentials'
trap 'result=$?; if [ "$result" -ne 0 ]; then printf "Mac account setup failed: %s\n" "$step" >&2; fi' EXIT
IFS= read -r provider_password
directory_write() {
  # Authenticate the node even when sudo has already set the UID to zero.
  # Keep both passwords on stdin and suppress Directory Service diagnostics
  # that could repeat a command.
  output=$({
    printf 'auth dagger %s\n' "$provider_password"
    printf '%s\n' "$@"
    printf 'quit\n'
  } | /usr/bin/dscl -q . 2>&1) || return 1
  case "$output" in
    *'DS Error:'*|*'failed.'*) return 1 ;;
  esac
}
`

const sharedContainerAccountSetup = `
create_account() {
  user=$1
  home=$2
  record=/Users/$user

  step='allocate an unused user ID'
  users=$(/usr/bin/dscl . -list /Users UniqueID)
  while :; do
    uid=$(( 100000 + 0x$(/usr/bin/openssl rand -hex 3) ))
    if ! printf '%s\n' "$users" | /usr/bin/awk -v uid="$uid" '$2 == uid { found=1 } END { exit !found }'; then break; fi
  done
  step='create the local user record'
  if /usr/bin/dscl . -read "$record" >/dev/null 2>&1; then exit 1; fi
  directory_write "create $record"
  step='configure the local user record'
  directory_write "create $record NFSHomeDirectory $home" "create $record UniqueID $uid" \
    "create $record PrimaryGroupID 20" "create $record UserShell /bin/sh" "create $record IsHidden 1"
  step='set the local account password'
  # Keep the local password out of the process list. SSH uses the provider's key.
  password=$(/usr/bin/openssl rand -hex 32)
  directory_write "append $record AuthenticationAuthority ;DisabledTags;SecureToken" \
    "passwd $record $password" "authonly $user $password"
  unset password
  step='verify the local user record'
  test "$(/usr/bin/id -u "$user")" = "$uid"
  test "$(/usr/bin/dscl . -read "$record" NFSHomeDirectory)" = "NFSHomeDirectory: $home"
  /usr/bin/dscl . -read "$record" AuthenticationAuthority | /usr/bin/grep -q ShadowHash
  step='configure SSH access'
  if /usr/sbin/dseditgroup -o read com.apple.access_ssh >/dev/null 2>&1; then
    /usr/sbin/dseditgroup -o edit -a "$user" -t user com.apple.access_ssh
  fi
}
`

const createSharedContainerUser = sharedContainerDirectory + sharedContainerAccountSetup + `
dir=$2
workspace_parent=$3
create_account "$1" "$dir/home"
step='create the lease directories'
/bin/mkdir "$dir"
/bin/mkdir "$workspace_parent"
/bin/mkdir "$dir/home" "$dir/tmp"
/usr/sbin/chown "$uid":20 "$dir/home" "$dir/tmp" "$dir" "$workspace_parent"
/usr/bin/install -o root -g wheel -m 0644 /Users/dagger/.ssh/authorized_keys /private/var/db/dagger-mac-ssh/"$user"
`

const createSharedWorkerAccounts = sharedContainerDirectory + sharedContainerAccountSetup + `
for slot in $(/usr/bin/seq 0 "$(($1 - 1))"); do
  create_account "dgl-slot-$slot" "$2/$slot/home"
  step='verify the slot account has no sudo access'
  /usr/bin/sudo -n -u "$user" -- /bin/sh -ec '
    test "$(/usr/bin/id -un)" = "$1"
    ! /usr/bin/sudo -n -- /usr/bin/true >/dev/null 2>&1
  ' mac-slot-user "$user"
done
`

func sharedWorkerAccount(slot string) string { return "dgl-slot-" + slot }

func (g *guest) prepareSharedContainer(ctx context.Context, root string) (rerr error) {
	ctx, span := startSpan(ctx, "Prepare Mac command user", dagtel.Internal())
	defer endSpan(span, &rerr)
	if !ValidContainerRoot(root) {
		return errors.New("invalid shared Mac workspace")
	}
	_, address, ok := strings.Cut(g.endpoint, "@")
	if !ok || address == "" {
		return errors.New("invalid shared Mac VM SSH endpoint")
	}
	g.sharedContainer = &sharedContainerUser{providerEndpoint: g.endpoint, root: root}
	if g.config.sharedWorker && g.parent != nil {
		return g.prepareSharedWorkerIdentity()
	}
	user := "dgl-" + strings.ToLower(g.id)
	g.sharedContainer.name = user
	args := []string{"/usr/bin/lockf", "-k", sharedContainerUsersLock, "/bin/sh", "-c",
		createSharedContainerUser, "mac-lease", user, g.dir, path.Dir(root)}
	if _, err := g.runSharedContainerSetup(ctx, args); err != nil {
		return fmt.Errorf("create shared Mac user: %w", err)
	}
	g.endpoint = "ssh://" + user + "@" + address
	const verify = `
set -eu
test "$(/usr/bin/id -un)" = "$1"
test "$(/usr/bin/id -u)" -ge 100000
test "$HOME" = "$2"
! /usr/bin/sudo -n -- /usr/bin/true >/dev/null 2>&1
`
	if _, err := g.runOnLease(ctx, argv([]string{"/bin/sh", "-c", verify, "mac-lease", user, g.dir + "/home"}), nil); err != nil {
		return fmt.Errorf("verify the shared Mac user: %w", err)
	}
	return nil
}

func (g *guest) prepareSharedWorkerIdentity() error {
	signer, key, err := generateCuaSSHKey()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "dagger-mac-key-")
	if err != nil {
		return err
	}
	g.sharedContainer.identityDir = dir
	g.sharedContainer.publicKey = string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
	return os.WriteFile(filepath.Join(dir, "key"), key, 0600)
}

const sharedContainerStopProcesses = `
stop_lease_processes() {
  uid=$1
  test "$uid" -ge 100000
  /bin/launchctl bootout "gui/$uid" 2>/dev/null || :
  /bin/launchctl bootout "user/$uid" 2>/dev/null || :
  signal_processes() {
    /usr/bin/pkill "$1" -u "$uid" . || :
    /usr/bin/pkill "$1" -U "$uid" . || :
  }
  has_processes() {
    for id_type in -u -U; do
      result=0
      /usr/bin/pgrep "$id_type" "$uid" . >/dev/null || result=$?
      case "$result" in
        0) return 0 ;;
        1) ;;
        *) exit "$result" ;;
      esac
    done
    return 1
  }
  signal_processes -TERM
  for i in $(/usr/bin/seq 1 20); do
    if ! has_processes; then break; fi
    signal_processes -KILL
    /bin/sleep 0.1
  done
  if has_processes; then exit 1; fi
}
`

const removeSharedContainerUser = sharedContainerDirectory + sharedContainerStopProcesses + `
user=$1
dir=$2
workspace_parent=$3
record=/Users/$user
step='verify the lease user'
if ! /usr/bin/dscl . -read "$record" >/dev/null 2>&1; then exit 0; fi
test "$(/usr/bin/dscl . -read "$record" NFSHomeDirectory)" = "NFSHomeDirectory: $dir/home"
step='remove SSH access'
/bin/rm -f -- "/private/var/db/dagger-mac-ssh/$user"
if /usr/sbin/dseditgroup -o read com.apple.access_ssh >/dev/null 2>&1; then
  if /usr/sbin/dseditgroup -o checkmember -m "$user" com.apple.access_ssh | /usr/bin/grep -q '^yes'; then
    /usr/sbin/dseditgroup -o edit -d "$user" -t user com.apple.access_ssh
  fi
fi
step='stop the lease user processes'
uid=$(/usr/bin/id -u "$user")
stop_lease_processes "$uid"
step='remove the lease directories'
for owned_dir in "$dir" "$workspace_parent"; do
  if [ -e "$owned_dir" ] || [ -L "$owned_dir" ]; then
    [ -d "$owned_dir" ] && [ ! -L "$owned_dir" ] || exit 1
    case "$(/usr/bin/stat -f '%u' "$owned_dir")" in
      0|"$uid") /bin/rm -rf -- "$owned_dir" ;;
      *) exit 1 ;;
    esac
  fi
done
step='delete the local user record'
directory_write "delete $record"
if /usr/bin/dscl . -read "$record" >/dev/null 2>&1; then exit 1; fi
`

func (g *guest) cleanupSharedContainer(parent context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 30*time.Second)
	defer cancel()
	if g.config.sharedWorker && g.parent != nil {
		var err error
		if g.sharedContainer.identityDir != "" {
			err = os.RemoveAll(g.sharedContainer.identityDir)
			if err != nil {
				g.sharedContainer.retire = true
			}
		}
		if !g.sharedContainer.workerOpened || g.sharedContainer.workerBusy {
			return err
		}
		_, drainErr := g.sharedWorkerControl(ctx, "drain")
		if drainErr != nil {
			return errors.Join(err, fmt.Errorf("drain the shared Mac runner: %w", drainErr))
		}
		if _, releaseErr := g.sharedWorkerControl(ctx, "release"); releaseErr != nil {
			return errors.Join(err, fmt.Errorf("release the shared Mac runner slot: %w", releaseErr))
		}
		return err
	}
	_, err := g.runSharedContainerSetup(ctx, []string{"/usr/bin/lockf", "-k", sharedContainerUsersLock,
		"/bin/sh", "-c", removeSharedContainerUser, "mac-lease", g.sharedContainer.name, g.dir, path.Dir(g.sharedContainer.root)})
	if err != nil {
		return fmt.Errorf("remove the shared Mac user: %w", err)
	}
	return nil
}

func (g *guest) runOnProviderLease(ctx context.Context, script string, input io.Reader) (string, error) {
	return g.runAt(ctx, g.providerEndpoint(), g.leaseScript(script), input)
}
