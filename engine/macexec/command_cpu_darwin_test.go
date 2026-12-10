package macexec

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMacCommandUsageSamplesActionTree(t *testing.T) {
	script, err := filepath.Abs("workspace.pl")
	require.NoError(t, err)

	// The peer runs under the same user and has more CPU time and resident bytes.
	const sample = `
		use POSIX qw(_exit);
		require shift @ARGV;
		open my $frequency, '-|', '/usr/sbin/sysctl', '-n', 'hw.tbfrequency' or die $!;
		my $scale = 1_000_000 / <$frequency>;
		close $frequency or die $!;
		sub burner {
			my ($nested, $budget, $bytes) = @_;
			pipe(my $ready, my $notify) or die $!;
			my $pid = fork() // die $!;
			if ($pid == 0) {
				close $ready;
				my $child = $nested ? (fork() // die $!) : 0;
				if (!$child) {
					my $memory = 'x' x $bytes;
					my ($start_user, $start_system) = times();
					while (1) {
						my ($user, $system) = times();
						last if $user + $system - $start_user - $start_system >= $budget;
					}
					print {$notify} "ready\n";
					close $notify;
					sleep 30;
					length($memory) == $bytes or die "Memory allocation changed\n";
					_exit(0);
				}
				close $notify;
				waitpid($child, 0);
				_exit(0);
			}
			close $notify;
			<$ready> eq "ready\n" or die "CPU burner did not start\n";
			return $pid;
		}
		my $peer = burner(0, 1.25, 96 * 1024 * 1024);
		my $command = burner(1, 0.5, 32 * 1024 * 1024);
		my $children = command_process_children($command) // die "Cannot list command processes\n";
		sample_command_cpu([\*STDOUT, $scale], $command);
		kill 'KILL', @$children, $command, $peer;
		waitpid($command, 0);
		waitpid($peer, 0);
	`
	const profile = "(version 1) (allow default) (deny file-write*) (allow file-write-data (literal \"/dev/null\"))"
	cmd := exec.CommandContext(t.Context(), "/usr/bin/sandbox-exec", "-p", profile, "/usr/bin/perl", "-e", sample, script)
	output, err := cmd.Output()
	require.NoError(t, err)
	var usage struct {
		User   int64 `json:"user_us"`
		System int64 `json:"system_us"`
		RSS    int64 `json:"rss_bytes"`
	}
	require.NoError(t, json.Unmarshal(output, &usage), string(output))
	require.InDelta(t, 500_000, usage.User+usage.System, 120_000)
	require.GreaterOrEqual(t, usage.RSS, int64(32<<20))
	require.Less(t, usage.RSS, int64(96<<20))
}

func TestMacCommandUsageOmitsIncompleteRSS(t *testing.T) {
	script, err := filepath.Abs("workspace.pl")
	require.NoError(t, err)

	const sample = `
		require shift @ARGV;
		my $failure = shift @ARGV;
		no warnings 'redefine';
		*command_process_usage = sub {
			my ($pid) = @_;
			return (0, 0, 1000, 1, 2) if $pid == $$;
			return if $pid == 2 && $failure eq 'usage';
			return (10, 20, 200, 1, 2);
		};
		*command_process_status = sub {
			my ($pid) = @_;
			return if $pid == 2 && $failure eq 'parent';
			return 5 if $pid == 2 && $failure eq 'zombie';
			return 2;
		};
		*command_process_children = sub {
			my ($pid) = @_;
			return [2] if $pid == 1;
			return if $failure eq 'children';
			return [];
		};
		write_command_cpu([\*STDOUT, 1], 0, 0);
		sample_command_cpu([\*STDOUT, 1], 1);
	`
	for _, tc := range []struct {
		name string
		rss  int64
	}{
		{name: "complete", rss: 400},
		{name: "zombie", rss: 200},
		{name: "usage"},
		{name: "parent"},
		{name: "children"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "/usr/bin/perl", "-e", sample, script, tc.name)
			output, err := cmd.Output()
			require.NoError(t, err)
			decoder := json.NewDecoder(bytes.NewReader(output))
			var startup, periodic struct {
				User int64  `json:"user_us"`
				RSS  *int64 `json:"rss_bytes"`
			}
			require.NoError(t, decoder.Decode(&startup))
			require.Nil(t, startup.RSS)
			require.NoError(t, decoder.Decode(&periodic))
			require.Positive(t, periodic.User)
			if tc.rss == 0 {
				require.Nil(t, periodic.RSS)
			} else {
				require.NotNil(t, periodic.RSS)
				require.Equal(t, tc.rss, *periodic.RSS)
			}
		})
	}
}
