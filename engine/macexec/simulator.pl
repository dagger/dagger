package DaggerMacSimulator;

use strict;
use warnings;
use POSIX qw(WNOHANG);
use Time::HiRes qw(sleep);

# ps reports cumulative user plus system CPU time. Parse elapsed CPU display
# rather than instantaneous percentage, which is smoothed by the kernel.
sub cpu_microseconds {
    my ($time) = @_;
    return if $time !~ /^(?:(\d+)-)?(?:(\d+):)?(\d+):(\d+)(?:\.(\d+))?$/;
    my ($days, $hours, $minutes, $seconds, $fraction) = ($1 // 0, $2 // 0, $3, $4, $5 // "");
    return (((($days * 24 + $hours) * 60 + $minutes) * 60 + $seconds) * 1_000_000)
        + substr($fraction . "000000", 0, 6);
}

sub sample_processes {
    local $ENV{LC_ALL} = "C";
    open my $ps, "-|", "/bin/ps", "-axww", "-o", "uid=,pid=,ppid=,rss=,time=,lstart=,comm="
        or return;
    my @lines = <$ps>;
    close $ps or return;
    # The same simulator may run in another macOS login session. Limit the
    # sample to the account that runs the leased command.
    return parse_sample(map { /^\s*(\d+)\s+(.*)$/ && $1 == $< ? $2 : () } @lines);
}

sub parse_sample {
    my %processes;
    for my $line (@_) {
        next if $line !~ /^\s*(\d+)\s+(\d+)\s+(\d+)\s+(\S+)\s+(\w+\s+\w+\s+\d+\s+\S+\s+\d+)\s+(.+?)\s*$/;
        my ($pid, $parent, $rss, $time, $start, $command) = ($1, $2, $3, $4, $5, $6);
        my $cpu = cpu_microseconds($time);
        next if !defined $cpu;
        # Start time and command distinguish reused process IDs on the Mac.
        # Names and process identities never leave this sampler.
        my $identity = join(":", $pid, $start, $command);
        my $service = $command =~ m{(?:^|/)(?:launchd_sim|com\.apple\.CoreSimulator\.CoreSimulatorService|CoreSimulatorService|(?:com\.apple\.CoreSimulator\.)?SimLaunchHost(?:[.-](?:arm64|x86_64))?|SimulatorTrampoline|SimulatorBridge)$};
        $processes{$pid} = { parent => $parent, rss => $rss * 1024, cpu => $cpu, identity => $identity, service => $service };
    }
    return \%processes;
}

sub new_sampler {
    my ($baseline) = @_;
    return { previous => $baseline, command_tree => {}, cpu => 0, peak_rss => 0, samples => 0 };
}

sub update {
    my ($s, $processes, $command_pid) = @_;
    return if !$processes;
    my %simulator;
    my %children;
    my @known_commands;
    my @service_roots;
    for my $pid (keys %$processes) {
        my $process = $processes->{$pid};
        push @{$children{$process->{parent}}}, $pid;
        push @known_commands, $pid if $pid == $command_pid || $s->{command_tree}{$process->{identity}};
        push @service_roots, $pid if $process->{service};
    }
    push @known_commands, @{$children{$command_pid} // []};
    my %excluded_now;
    while (@known_commands) {
        my $pid = pop @known_commands;
        my $identity = $processes->{$pid}{identity};
        # A previously seen command child remains excluded after reparenting.
        next if $excluded_now{$identity}++;
        $s->{command_tree}{$identity} = 1;
        push @known_commands, @{$children{$pid} // []};
    }
    while (@service_roots) {
        my $pid = pop @service_roots;
        next if $simulator{$pid}++;
        push @service_roots, @{$children{$pid} // []};
    }
    my $rss = 0;
    my $found = 0;
    for my $pid (keys %simulator) {
        my $process = $processes->{$pid};
        next if $s->{command_tree}{$process->{identity}};
        $found = 1;
        $rss += $process->{rss};
        my $previous = $s->{previous}{$pid};
        my $cpu = $process->{cpu};
        if ($previous && $previous->{identity} eq $process->{identity}) {
            $cpu -= $previous->{cpu};
        }
        $s->{cpu} += $cpu if $cpu > 0;
    }
    $s->{previous} = $processes;
    $s->{peak_rss} = $rss if $rss > $s->{peak_rss};
    $s->{samples}++ if $found;
}

sub write_usage {
    my ($s, $dest) = @_;
    if ($s->{samples} && open(my $out, ">", $dest)) {
        print {$out} join(" ", "$s->{cpu}", "$s->{peak_rss}", "$s->{samples}"), "\n";
        close $out;
    }
}

sub wait_command {
    my ($s, $pid, $dest, $timestamp) = @_;
    my ($status, $ended);
    while (1) {
        my $result = waitpid($pid, WNOHANG);
        ($status, $ended) = ($?, $timestamp->()) if $result != 0;
        update($s, sample_processes(), $pid);
        last if $result != 0;
        sleep 0.25;
    }
    write_usage($s, $dest);
    return ($status, $ended);
}

1;
