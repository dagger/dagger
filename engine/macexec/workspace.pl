use strict;
use warnings;
use Cwd qw(getcwd);
use Errno qw(EEXIST ENOENT);
use Fcntl qw(O_CREAT O_EXCL O_WRONLY);
use POSIX qw(_exit setpgid);
use Time::HiRes qw(sleep);

# Reserve each input name on the actual guest filesystem. Exclusive creation
# detects aliases from its case and Unicode rules before tar could overwrite
# a file or merge two directories. Hard links also reserve independent names.
sub reserve_input_paths {
    my ($manifest_path, $workspace) = @_;
    open my $manifest, "<", $manifest_path or die "Read Mac input paths: $!\n";
    local $/ = "\0";
    while (my $record = <$manifest>) {
        chop $record;
        my ($kind, $name) = (substr($record, 0, 1), substr($record, 1));
        my $full_path = "$workspace/$name";
        if ($kind eq "D") {
            next if mkdir($full_path);
        } else {
            if (sysopen(my $entry, $full_path, O_WRONLY | O_CREAT | O_EXCL, 0600)) {
                close $entry or die "Close Mac input path $name: $!\n";
                next;
            }
        }
        die "Mac input path collision at '$name' on the guest filesystem\n" if $! == EEXIST;
        die "Create Mac input path '$name': $!\n";
    }
    close $manifest or die "Close Mac input paths: $!\n";
}
return 1 if caller;

my $control = getcwd();
my $workspace = "$control/workspace";
my @tar = ("/usr/bin/tar", "--xattrs", "--no-mac-metadata", "--no-acls", "--no-fflags");
mkdir $workspace or die "Create Mac workspace: $!\n";

reserve_input_paths("$control/input.paths", $workspace);
system(@tar, "-xp", "--no-same-owner", "-f", "$control/input.tar", "-C", $workspace) == 0
    or die "Extract Mac workspace: $?\n";
exit 0 if @ARGV == 1 && $ARGV[0] eq "--stage-only";

my ($workdir, $secret_file, $measure_simulator, $count) = splice @ARGV, 0, 4;
my @outputs = splice @ARGV, 0, $count;
sub directory_path {
    my ($base, $relative, $create) = @_;
    lstat($base) && -d _ && !-l _ or die "Invalid Mac workspace directory $base\n";
    for my $part (split m{/}, $relative) {
        next if $part eq ".";
        $base .= "/$part";
        if (!lstat($base)) {
            die "Read Mac workspace directory $base: $!\n" if $! != ENOENT;
            return if !$create;
            mkdir $base or die "Create Mac output directory $base: $!\n";
        } else {
            -d _ && !-l _ or die "Invalid Mac workspace directory $base\n";
        }
    }
    return $base;
}
my $working = directory_path($workspace, $workdir, 0) or die "Missing Mac working directory\n";
chdir $working or die "Open Mac working directory: $!\n";

# Buildbarn normally prepares the parents of the declared outputs.
for my $output (@outputs) {
    directory_path($working, $1, 1) if $output =~ m{^(.+)/[^/]+$}s;
}

# Run the command in its own process group. The watcher kills that group if
# Buildbarn kills this launcher, including during execution timeout.
my $sampler;
if ($measure_simulator) {
    require "$control/simulator.pl";
    my $baseline = DaggerMacSimulator::sample_processes();
    $sampler = DaggerMacSimulator::new_sampler($baseline) if $baseline;
}

my $launcher = $$;
my $pid = fork();
defined $pid or die "Start Mac command: $!\n";
if ($pid == 0) {
    defined setpgid(0, 0) or die "Set Mac command process group: $!\n";
    if (length $secret_file) {
        exec "/bin/sh", "-c", '. "$1"; shift; exec "$@"', "mac", $secret_file, @ARGV;
    } else {
        exec { $ARGV[0] } @ARGV;
    }
    die "Start Mac command: $!\n";
}
setpgid($pid, $pid);
my $watcher = fork();
if (!defined $watcher) {
    kill 'KILL', -$pid;
    waitpid($pid, 0);
    die "Start Mac command watcher: $!\n";
}
if ($watcher == 0) {
    close STDIN;
    close STDOUT;
    close STDERR;
    while (getppid() == $launcher) { sleep 0.1; }
    kill 'KILL', -$pid;
    _exit(0);
}
my $status;
if ($sampler) {
    $status = DaggerMacSimulator::wait_command($sampler, $pid, "$control/simulator-usage");
} else {
    waitpid($pid, 0);
    $status = $?;
}
kill 'KILL', $watcher;
waitpid($watcher, 0);
exit($status & 127 ? 128 + ($status & 127) : $status >> 8) if $status != 0;
exit 0 if !@outputs;

# Use lstat so a dangling symlink is an output, and reject any symlink
# ancestor before asking tar to read a declared path.
directory_path($workspace, $workdir, 0) or die "Missing Mac working directory\n";
chdir $working or die "Open Mac working directory: $!\n";
my $prefix = $workdir eq "." ? "" : "$workdir/";
open my $list, ">", "$control/outputs.list" or die "Create Mac output list: $!\n";
for my $output (@outputs) {
    if ($output =~ m{^(.+)/[^/]+$}s) {
        next if !directory_path($working, $1, 0);
    }
    if (lstat($output)) {
        -f _ || -d _ || -l _ or die "Unsupported Mac output type at $output\n";
        print {$list} "$prefix$output\0" or die "Write Mac output list: $!\n";
    } elsif ($! != ENOENT) {
        die "Read Mac output $output: $!\n";
    }
}
close $list or die "Close Mac output list: $!\n";
system(@tar, "-c", "--format=pax", "-f", "$control/outputs.tar", "-C", $workspace, "--null", "-T", "$control/outputs.list") == 0
    or die "Capture Mac outputs: $?\n";
