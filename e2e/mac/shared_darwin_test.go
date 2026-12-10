package mac_test

import (
	"context"
	cryptorand "crypto/rand"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"dagger.io/dagger/engineconn"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

func openLiveSharedMac(t *testing.T) (context.Context, *core.Query) {
	t.Helper()
	if os.Getenv("DAGGER_TEST_LIVE_SHARED_MAC") != "1" {
		t.Skip("requires a cached managed Sequoia image and one free VM slot")
	}
	require.NotEmpty(t, os.Getenv("_EXPERIMENTAL_DAGGER_CLI_BIN"), "set the path to the development CLI")
	runner := os.Getenv("_EXPERIMENTAL_DAGGER_RUNNER_HOST")
	require.NotEmpty(t, runner, "set the address of the development engine")
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	t.Cleanup(cancel)
	conn, found, err := engineconn.FromLocalCLI(ctx, &engineconn.Config{
		RunnerHost: runner, LogOutput: os.Stderr, ExtraEnv: []string{"DAGGER_ENGINE=" + runner},
	})
	require.NoError(t, err)
	require.True(t, found, "the development CLI did not start")
	client, err := dagger.Connect(ctx, dagger.WithConn(conn))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	return ctx, core.NewQuery(client)
}

// The commands meet over VM loopback. This proves they were active on the
// same VM and needs only one free VM slot and no auxiliary service.
func TestLiveSharedMacContainer(t *testing.T) {
	ctx, dag := openLiveSharedMac(t)
	root := dag.Mac(core.MacOpts{MacOSVersion: "15.3.1"})
	port, token := strconv.Itoa(30000+rand.IntN(10000)), cryptorand.Text()
	opts := core.MacContainerWithExecOpts{NoCache: true, TimeoutSeconds: 90}
	roles := [...]string{"listen", "connect"}
	var ids [len(roles)]core.ID
	group, groupCtx := errgroup.WithContext(ctx)
	for i, role := range roles {
		group.Go(func() error {
			action := root.WithExec([]string{"/usr/bin/perl", "-e", sharedMacRendezvous, "--", role, port, token}, opts)
			id, err := action.Sync().ID(groupCtx)
			ids[i] = id
			return err
		})
	}
	require.NoError(t, group.Wait())

	var identities [len(roles)][]string
	for i, role := range roles {
		// Use the result ID so the two reads reuse the same uncached run.
		result := core.Loaded[*core.MacContainer](dag, ids[i])
		stdout, err := result.Stdout(ctx)
		require.NoError(t, err)
		identities[i] = strings.Fields(stdout)
		require.Len(t, identities[i], 3)

		artifact, err := result.WithExec([]string{"/bin/sh", "-c", `cat "$(cat artifact-path)"`}, opts).Stdout(ctx)
		require.NoError(t, err)
		require.Equal(t, role, artifact)
	}
	listener, connector := identities[0], identities[1]
	require.Equal(t, listener[0], connector[0], "VM hostname")
	require.NotEqual(t, listener[1], connector[1], "VM user IDs")
	require.NotEqual(t, listener[2], connector[2], "VM workspace paths")
}

// The boot session UUID distinguishes VM instances that share a hostname.
func TestLiveSharedMacContainerAfterIdle(t *testing.T) {
	ctx, dag := openLiveSharedMac(t)
	root := dag.Mac(core.MacOpts{MacOSVersion: "15.3.1"})
	opts := core.MacContainerWithExecOpts{NoCache: true, TimeoutSeconds: 90, DisableDaggerInDagger: true}
	marker := cryptorand.Text()
	run := func(phase string, previous ...string) []string {
		t.Helper()
		start := time.Now()
		args := append([]string{"/bin/sh", "-c", sharedMacReuseProbe, "mac-idle-proof", phase, marker}, previous...)
		stdout, err := root.WithExec(args, opts).Stdout(ctx)
		require.NoError(t, err)
		t.Logf("Mac command %s took %s:\n%s", phase, time.Since(start).Round(time.Millisecond), stdout)
		return strings.Split(strings.TrimSpace(stdout), "\n")
	}

	first := run("write")
	require.Len(t, first, 12)
	require.Equal(t, "write", first[0])
	require.Regexp(t, "^dgl-slot-[0-3]$", first[2])
	require.Regexp(t, "^[1-9][0-9]*$", first[5])
	timer := time.NewTimer(7 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-timer.C:
	}
	previous := []string{first[4], first[5]}
	for _, line := range first[7:10] {
		fields := strings.Split(line, "\t")
		require.Len(t, fields, 3)
		previous = append(previous, fields[1])
	}
	second := run("check", previous...)
	require.Len(t, second, 12)
	require.Equal(t, "check", second[0])
	require.Equal(t, first[1], second[1], "VM boot session UUID")
	require.Equal(t, first[2], second[2], "slot account name")
	require.Equal(t, first[3], second[3], "slot account UID")
	require.NotEqual(t, first[4], second[4], "lease home")
	require.Regexp(t, "^SHA256:", first[10])
	require.Regexp(t, "^SHA256:", second[10])
	require.NotEqual(t, first[10], second[10], "lease public key fingerprint")
	require.Equal(t, first[11], second[11], "directory account home")
}

func TestLiveSharedMacContainerRetiresAfterCleanupFailure(t *testing.T) {
	ctx, dag := openLiveSharedMac(t)
	root := dag.Mac(core.MacOpts{MacOSVersion: "15.3.1"})
	opts := core.MacContainerWithExecOpts{NoCache: true, TimeoutSeconds: 90, DisableDaggerInDagger: true}
	bootID := func() string {
		t.Helper()
		stdout, err := root.WithExec([]string{"/usr/sbin/sysctl", "-n", "kern.bootsessionuuid"}, opts).Stdout(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, strings.TrimSpace(stdout))
		return strings.TrimSpace(stdout)
	}

	first := bootID()
	const blockCleanup = `set -eu
file="$HOME/immutable"
: > "$file"
/usr/bin/chflags uchg "$file"
if /bin/rm "$file" 2>/dev/null; then
    exit 1
fi
`
	_, err := root.WithExec([]string{"/bin/sh", "-c", blockCleanup}, opts).Stdout(ctx)
	require.ErrorContains(t, err, "release Mac")
	require.ErrorContains(t, err, "immutable")
	require.NotEqual(t, first, bootID(), "failed cleanup must retire the VM")
}

const sharedMacReuseProbe = `
set -eu
phase=$1
marker=$2
printf '%s\n' "$phase"
/usr/sbin/sysctl -n kern.bootsessionuuid
/usr/bin/id -un
/usr/bin/id -u
printf '%s\n' "$HOME"
test "$(/usr/bin/stat -f '%u' "$HOME")" = "$(/usr/bin/id -u)"
if /usr/bin/id -Gn | /usr/bin/grep -qw admin; then
    exit 1
fi
account_home=$(/usr/bin/perl -MCwd=realpath -e '
    my $home = (getpwuid($<))[7] or die "Missing account home";
    my $resolved = realpath($home) // "";
    $resolved eq $ENV{HOME} or die "Account home $home resolves to $resolved, expected $ENV{HOME}";
    print "$home\n";
')
keychain="$account_home/$marker.keychain-db"
if [ "$phase" = write ]; then
    /bin/launchctl setenv "DAGGER_SLOT_$marker" "$marker" >/dev/null 2>&1 || :
    printf '%s\n' "$marker" > "$account_home/$marker"
    test "$(/bin/cat "$HOME/$marker")" = "$marker"
    # Leave a process outside the action's process group. The lease must stop it.
    /usr/bin/perl -MPOSIX=setsid -e '
        pipe(my $read, my $ready) or die "pipe: $!";
        defined(my $child = fork()) or die "fork: $!";
        if ($child) {
            close $ready;
            defined(<$read>) or die "detached process did not start";
            print "$child\n";
            exit;
        }
        close $read;
        setsid() > 0 or die "setsid: $!";
        close STDIN;
        close STDOUT;
        close STDERR;
        print {$ready} "ready\n";
        close $ready;
        sleep 120;
    '
    if /usr/bin/security create-keychain -p "$marker" "$keychain" >/dev/null 2>&1; then
        test -f "$keychain"
        search_list=denied
        default_keychain=denied
        if /usr/bin/security list-keychains -d user -s "$keychain" >/dev/null 2>&1; then
            search_list=set
        fi
        if /usr/bin/security default-keychain -d user -s "$keychain" >/dev/null 2>&1; then
            default_keychain=set
        fi
        printf 'keychain created, search list %s, default %s\n' "$search_list" "$default_keychain"
    else
        printf 'keychain creation denied\n'
    fi
else
    test "$(/bin/launchctl getenv "DAGGER_SLOT_$marker" 2>/dev/null || :)" != "$marker"
    previous_home=$3
    previous_pid=$4
    test ! -e "$previous_home"
    test ! -e "$HOME/$marker"
    if /bin/kill -0 "$previous_pid" 2>/dev/null; then
        printf 'Detached process %s is still running\n' "$previous_pid" >&2
        exit 1
    fi
    printf 'process removed\n'
    test ! -e "$previous_home/$marker.keychain-db"
    test ! -e "$keychain"
    if {
        /usr/bin/security list-keychains -d user 2>/dev/null || :
        /usr/bin/security default-keychain -d user 2>/dev/null || :
    } | /usr/bin/grep -F "$marker"; then
        exit 1
    fi
    printf 'keychain absent\n'
    shift 4
fi
for key in DARWIN_USER_DIR DARWIN_USER_TEMP_DIR DARWIN_USER_CACHE_DIR; do
    dir=$(/usr/bin/getconf "$key" 2>/dev/null || :)
    if [ "$phase" = check ]; then
        previous_dir=$1
        shift
        if [ -n "$previous_dir" ]; then
            test ! -e "${previous_dir%/}/$marker"
        fi
    fi
    outcome=unavailable
    if [ -n "$dir" ]; then
        file="${dir%/}/$marker"
        if [ "$phase" = write ]; then
            if (printf '%s\n' "$marker" > "$file") 2>/dev/null; then
                outcome=written
            else
                outcome=denied
            fi
        else
            test ! -e "$file"
            outcome=absent
        fi
    fi
    printf '%s\t%s\t%s\n' "$key" "$dir" "$outcome"
done
account=$(/usr/bin/id -un)
fingerprint=$(/usr/bin/ssh-keygen -lf "/private/var/db/dagger-mac-ssh/$account")
printf '%s\n' "$fingerprint" | /usr/bin/awk '{print $2}'
printf '%s\n' "$account_home"
`

const sharedMacRendezvous = `
use strict;
use warnings;
use Cwd qw(getcwd);
use IO::Socket::INET;
use Sys::Hostname qw(hostname);
my ($role, $port, $token) = @ARGV;
local $SIG{ALRM} = sub { die "Timed out waiting for the peer Mac command\n"; };
alarm 75;
my $cwd = getcwd();
open(my $artifact, ">", "artifact") or die "Create artifact: $!\n";
print {$artifact} $role;
close($artifact) or die "Save artifact: $!\n";
open(my $path, ">", "artifact-path") or die "Create artifact path: $!\n";
print {$path} "$cwd/artifact";
close($path) or die "Save artifact path: $!\n";
sub check_peer {
    my ($line) = @_;
    my ($received, $peer_path) = split / /, $line // "", 2;
    defined($peer_path) && $received eq $token or die "Incorrect peer token\n";
    chomp $peer_path;
    !open(my $other, "<", $peer_path) or die "Read the peer workspace artifact\n";
    $!{EACCES} or die "Unexpected error reading the peer workspace artifact: $!\n";
}
if ($role eq "listen") {
    my $listener = IO::Socket::INET->new(LocalAddr => "127.0.0.1", LocalPort => $port, Listen => 1)
        or die "Open VM loopback listener: $!\n";
    my $peer = $listener->accept() or die "Accept peer Mac command: $!\n";
    $peer->autoflush(1);
    check_peer(scalar <$peer>);
    print {$peer} "$token $cwd/artifact\n";
    my $done = <$peer>;
    defined($done) && $done eq "$token\n" or die "Missing peer isolation check\n";
} else {
    my $peer;
    while (!($peer = IO::Socket::INET->new(PeerAddr => "127.0.0.1", PeerPort => $port, Timeout => 1))) {
        sleep 1;
    }
    $peer->autoflush(1);
    print {$peer} "$token $cwd/artifact\n";
    check_peer(scalar <$peer>);
    print {$peer} "$token\n";
}
print join(" ", hostname(), $<, $cwd), "\n";
`
