package macexec

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMacCommandCPUSamplesActionTree(t *testing.T) {
	script, err := filepath.Abs("workspace.pl")
	require.NoError(t, err)

	// Keep the independently launched burner alive while sampling. Its CPU
	// must not be included even though it runs as the same user.
	const sample = `
		use POSIX qw(_exit);
		require shift @ARGV;
		open my $frequency, '-|', '/usr/sbin/sysctl', '-n', 'hw.tbfrequency' or die $!;
		my $scale = 1_000_000 / <$frequency>;
		close $frequency or die $!;
		sub burner {
			my ($nested, $budget) = @_;
			pipe(my $ready, my $notify) or die $!;
			my $pid = fork() // die $!;
			if ($pid == 0) {
				close $ready;
				my $child = $nested ? (fork() // die $!) : 0;
				if (!$child) {
					my ($start_user, $start_system) = times();
					while (1) {
						my ($user, $system) = times();
						last if $user + $system - $start_user - $start_system >= $budget;
					}
					print {$notify} "ready\n";
					close $notify;
					sleep 30;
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
		my $peer = burner(0, 1.25);
		my $command = burner(1, 0.5);
		my @children = command_cpu_children($command);
		sample_command_cpu([\*STDOUT, $scale], $command);
		kill 'KILL', @children, $command, $peer;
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
	}
	require.NoError(t, json.Unmarshal(output, &usage), string(output))
	require.InDelta(t, 500_000, usage.User+usage.System, 120_000)
}
