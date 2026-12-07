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

func openLiveSharedMac(t *testing.T) (context.Context, *dagger.Client) {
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

	return ctx, client
}

// The commands meet over VM loopback. This proves they were active on the
// same VM and needs only one free VM slot and no auxiliary service.
func TestLiveSharedMacContainer(t *testing.T) {
	ctx, client := openLiveSharedMac(t)
	root := core.NewQuery(client).Mac(core.MacOpts{MacOSVersion: "15.3.1"})
	port, token := strconv.Itoa(30000+rand.IntN(10000)), cryptorand.Text()
	opts := core.MacContainerWithExecOpts{NoCache: true, TimeoutSeconds: 90}
	roles := []string{"listen", "connect"}
	ids := make([]core.ID, len(roles))
	for i, role := range roles {
		action := root.WithExec([]string{"/usr/bin/perl", "-e", sharedMacRendezvous, "--", role, port, token}, opts)
		id, err := action.ID(ctx)
		require.NoError(t, err)
		ids[i] = id
	}

	type result struct {
		Node struct {
			Stdout   string
			WithExec struct{ Stdout string }
		}
	}
	calls := make([]result, len(roles))
	group, groupCtx := errgroup.WithContext(ctx)
	for i, id := range ids {
		group.Go(func() error {
			return client.Do(groupCtx, &dagger.Request{
				Query: `query($id: ID!) {
					node(id: $id) { ... on MacContainer {
						stdout
						withExec(
							args: ["/bin/sh", "-c", "cat \"$(cat artifact-path)\""]
							noCache: true
							timeoutSeconds: 90
						) { stdout }
					} }
				}`,
				Variables: map[string]any{"id": id},
			}, &dagger.Response{Data: &calls[i]})
		})
	}
	require.NoError(t, group.Wait())

	listener := strings.Fields(calls[0].Node.Stdout)
	connector := strings.Fields(calls[1].Node.Stdout)
	require.Len(t, listener, 3)
	require.Len(t, connector, 3)
	require.Equal(t, listener[0], connector[0], "VM hostname")
	require.NotEqual(t, listener[1], connector[1], "VM user IDs")
	require.NotEqual(t, listener[2], connector[2], "VM workspace paths")
	for i, role := range roles {
		require.Equal(t, role, calls[i].Node.WithExec.Stdout)
	}
}

// The boot session UUID identifies one running VM even if two VMs share a hostname.
func TestLiveSharedMacContainerAfterIdle(t *testing.T) {
	ctx, client := openLiveSharedMac(t)
	root := core.NewQuery(client).Mac(core.MacOpts{MacOSVersion: "15.3.1"})
	opts := core.MacContainerWithExecOpts{NoCache: true, TimeoutSeconds: 90, DisableDaggerInDagger: true}
	const command = `set -e
printf '%s\n' "$1"
/bin/hostname
/usr/sbin/sysctl -n kern.bootsessionuuid
/usr/bin/id -un
`
	run := func(marker string) []string {
		start := time.Now()
		stdout, err := root.WithExec([]string{"/bin/sh", "-c", command, "mac-idle-proof", marker}, opts).Stdout(ctx)
		require.NoError(t, err)
		fields := strings.Fields(stdout)
		require.Len(t, fields, 4)
		require.Equal(t, marker, fields[0])
		t.Logf("Mac command %s took %s", marker, time.Since(start).Round(time.Millisecond))
		return fields[1:]
	}

	first := run("first")
	timer := time.NewTimer(7 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-timer.C:
	}
	second := run("second")
	require.Equal(t, first[0], second[0], "VM hostname")
	require.Equal(t, first[1], second[1], "VM boot session UUID")
	require.NotEqual(t, first[2], second[2], "each command gets a fresh account")
}

const sharedMacRendezvous = `
use strict;
use warnings;
use Cwd qw(getcwd);
use IO::Socket::INET;
use Sys::Hostname qw(hostname);
my ($role, $port, $token) = @ARGV;
local $SIG{ALRM} = sub { die "Timed out waiting for the peer Mac command\n"; };
alarm 75;
if ($role eq "listen") {
    my $listener = IO::Socket::INET->new(LocalAddr => "127.0.0.1", LocalPort => $port, Listen => 1)
        or die "Open VM loopback listener: $!\n";
    my $peer = $listener->accept() or die "Accept peer Mac command: $!\n";
    my $received = <$peer>;
    defined($received) && $received eq "$token\n" or die "Incorrect peer token\n";
    print {$peer} "$token\n";
} else {
    my $peer;
    while (!($peer = IO::Socket::INET->new(PeerAddr => "127.0.0.1", PeerPort => $port, Timeout => 1))) {
        sleep 1;
    }
    $peer->autoflush(1);
    print {$peer} "$token\n";
    my $received = <$peer>;
    defined($received) && $received eq "$token\n" or die "Incorrect peer token\n";
}
my $cwd = getcwd();
open(my $artifact, ">", "artifact") or die "Create artifact: $!\n";
print {$artifact} $role;
close($artifact) or die "Save artifact: $!\n";
open(my $path, ">", "artifact-path") or die "Create artifact path: $!\n";
print {$path} "$cwd/artifact";
close($path) or die "Save artifact path: $!\n";
print join(" ", hostname(), $<, $cwd), "\n";
`
