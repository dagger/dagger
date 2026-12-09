use strict;
use warnings;
use Cwd qw(getcwd);
use Errno qw(EEXIST EINTR ENOENT ENOTEMPTY);
use Fcntl qw(O_CREAT O_EXCL O_WRONLY);
use File::Path qw(remove_tree);
use POSIX qw(WNOHANG _exit setpgid);
use Time::HiRes qw(sleep time);

# Reserve each input name on the actual VM filesystem. Exclusive creation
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
        die "Mac input path collision at '$name' on the VM filesystem\n" if $! == EEXIST;
        die "Create Mac input path '$name': $!\n";
    }
    close $manifest or die "Close Mac input paths: $!\n";
}

sub exec_command {
    my ($secret_file, @args) = @_;
    if (length $secret_file) {
        exec "/bin/sh", "-c", '. "$1" || exit; shift; exec "$@"', "mac", $secret_file, @args;
    } else {
        exec { $args[0] } @args;
    }
    die "Start Mac command: $!\n";
}

sub shared_group_is_live {
    my ($leader) = @_;
    # Darwin's ps is setuid and cannot run inside a sandbox. pgrep excludes
    # zombies, including the supervisor we hold until its children are gone.
    if ($^O eq 'darwin') {
        open my $processes, "-|", "/usr/bin/pgrep", "-g", "$leader"
            or die "List Mac action processes: $!\n";
        my @members = <$processes>;
        close $processes or $? == (1 << 8) or die "List Mac action processes: $?\n";
        return scalar @members;
    }
    open my $processes, "-|", "/bin/ps", "-axo", "pgid=,stat="
        or die "List Mac action processes: $!\n";
    my $live = 0;
    while (my $line = <$processes>) {
        my ($group, $status) = split ' ', $line;
        next unless defined $status;
        $live = 1 if $group == $leader && $status !~ /^Z/;
    }
    close $processes or die "List Mac action processes: $?\n";
    return $live;
}

sub run_shared_command {
    my ($sampler, $sample_dest, @args) = @_;
    my $launcher = $$;
    pipe(my $status_pipe, my $result) or die "Create Mac action status pipe: $!\n";
    my $leader = fork();
    defined $leader or die "Start shared Mac action supervisor: $!\n";
    if ($leader == 0) {
        close $status_pipe;
        defined setpgid(0, 0) or die "Set Mac action process group: $!\n";
        my $command = fork();
        defined $command or die "Start shared Mac action: $!\n";
        if ($command == 0) {
            close $result;
            exec_command(@args);
        }
        $SIG{PIPE} = 'IGNORE';
        my $sample_at = 0;
        while (getppid() == $launcher) {
            if ($command) {
                my $ready = waitpid($command, WNOHANG);
                my $status = $?;
                last if $ready == -1 && $! != EINTR;
                if ($sampler && ($ready == $command || time() >= $sample_at)) {
                    DaggerMacSimulator::update($sampler, DaggerMacSimulator::sample_processes(), $command);
                    $sample_at = time() + 0.25;
                }
                if ($ready == $command) {
                    DaggerMacSimulator::write_usage($sampler, $sample_dest) if $sampler;
                    last if !(print {$result} "$status\n") || !close $result;
                    $command = 0;
                }
            }
            sleep 0.02;
        }
        # The launcher can be killed by Buildbarn before it reads the status.
        kill 'KILL', -$$;
        _exit(1);
    }
    setpgid($leader, $leader);
    close $result;
    my $status = <$status_pipe>;
    close $status_pipe;
    # Keep the leader unreaped until verification so its ID cannot be reused.
    kill 'KILL', -$leader;
    my $live = shared_group_is_live($leader);
    for (my $i = 0; $i < 50 && $live; ++$i) {
        sleep 0.1;
        $live = shared_group_is_live($leader);
    }
    die "Shared Mac action processes did not stop\n" if $live;
    waitpid($leader, 0) == $leader or die "Reap shared Mac action supervisor: $!\n";
    defined $status && $status =~ /^\d+\n$/ or die "Missing shared Mac action exit status\n";
    return 0 + $status;
}
return 1 if caller;

my $control = getcwd();
my $workspace = "$control/workspace";
my ($worker_uid, $worker_gid) = (stat($control))[4, 5];
my ($container_root, $container_dir);
if (@ARGV >= 2 && $ARGV[0] eq "--container-root") {
    shift @ARGV;
    $container_root = shift @ARGV;
    $container_root =~ m{^(/private/tmp/dagger-mac-container-[0-9a-f]{32})/container$}
        or die "Invalid Mac container workspace root\n";
    $container_dir = $1;
    if (mkdir($container_dir, 0700)) {
        if ($> == 0) {
            defined $worker_uid && chown($worker_uid, $worker_gid, $container_dir) == 1
                or die "Set Mac container parent owner: $!\n";
        }
    } else {
        $! == EEXIST && lstat($container_dir) && -d _ && !-l _
            or die "Create Mac container directory: $!\n";
    }
    $workspace = $container_root;
}
sub remove_container_workspace {
    return unless defined $container_root;
    chdir $control or die "Open Mac action control directory: $!\n";
    remove_tree($container_root, {error => \my $errors});
    die "Remove Mac container workspace\n" if @$errors || lstat($container_root);
    # A sibling of the workspace is part of the VM's filesystem.
    rmdir $container_dir or $! == ENOTEMPTY || $! == EEXIST || $! == ENOENT
        or die "Remove empty Mac container parent: $!\n";
}
sub publish_control_file {
    my ($file) = @_;
    if ($> == 0) {
        defined $worker_uid && chown($worker_uid, $worker_gid, $file) == 1 or die "Set Mac action output owner: $!\n";
    }
}

my @tar = ("/usr/bin/tar", "--xattrs", "--no-mac-metadata", "--no-acls", "--no-fflags");
mkdir $workspace or die "Create Mac workspace: $!\n";

reserve_input_paths("$control/input.paths", $workspace);
system(@tar, "-xp", "--no-same-owner", "-f", "$control/input.tar", "-C", $workspace) == 0
    or die "Extract Mac workspace: $?\n";
exit 0 if @ARGV == 1 && $ARGV[0] eq "--stage-only";
my $hold_failure = defined $container_root && @ARGV && $ARGV[0] eq "--hold-failure";
shift @ARGV if $hold_failure;

my ($workdir, $secret_file, $mode, $count) = splice @ARGV, 0, 4;
my $full_workspace = $count eq "all";
my @outputs = $full_workspace ? () : splice @ARGV, 0, $count;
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
my $working = $container_root && $workdir =~ m{^/} ? $workdir : directory_path($workspace, $workdir, 0);
defined $working or die "Missing Mac working directory\n";
chdir $working or die "Open Mac working directory: $!\n";

# Buildbarn normally prepares the parents of the declared outputs.
if (!$container_root) {
    for my $output (@outputs) {
        directory_path($working, $1, 1) if $output =~ m{^(.+)/[^/]+$}s;
    }
}

my $sample_dest = "$control/simulator-usage";
my $sampler;
if ($mode eq "1" || $mode eq "private") {
    require "$control/simulator.pl";
    my $baseline = DaggerMacSimulator::sample_processes();
    $sampler = DaggerMacSimulator::new_sampler($baseline) if $baseline;
}
my $status;
if ($mode eq "shared" || $mode eq "private") {
    $status = run_shared_command($sampler, $sample_dest, $secret_file, @ARGV);
} else {
    # The watcher kills the command group if Buildbarn kills this launcher.
    my $launcher = $$;
    my $pid = fork();
    defined $pid or die "Start Mac command: $!\n";
    if ($pid == 0) {
        defined setpgid(0, 0) or die "Set Mac command process group: $!\n";
        exec_command($secret_file, @ARGV);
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
    if ($sampler) {
        $status = DaggerMacSimulator::wait_command($sampler, $pid, $sample_dest);
    } else {
        waitpid($pid, 0);
        $status = $?;
    }
    kill 'KILL', $watcher;
    waitpid($watcher, 0);
}
publish_control_file($sample_dest) if $sampler && -f $sample_dest;
if ($status != 0) {
    my $exit_code = $status & 127 ? 128 + ($status & 127) : $status >> 8;
    if ($hold_failure && open(my $marker, ">", "$control/failure-shell-exit")) {
        print {$marker} "$exit_code\n";
        close $marker;
        publish_control_file("$control/failure-shell-exit");
    }
    exit($exit_code);
}
if ($full_workspace) {
    lstat($workspace) && -d _ && !-l _ or die "Invalid Mac container workspace\n";
    system(@tar, "-c", "--format=pax", "-f", "$control/outputs.tar", "-C", $workspace, ".") == 0
        or die "Capture Mac workspace: $?\n";
    publish_control_file("$control/outputs.tar");
    remove_container_workspace();
    exit 0;
}
if (!@outputs) {
    remove_container_workspace();
    exit 0;
}

# Use lstat so a dangling symlink is an output, and reject any symlink
# ancestor before asking tar to read a declared path.
chdir $control or die "Open Mac action control directory: $!\n";
lstat($workspace) && -d _ && !-l _ or die "Invalid Mac workspace\n";
my $prefix = $workdir eq "." ? "" : "$workdir/";
open my $list, ">", "$control/outputs.list" or die "Create Mac output list: $!\n";
for my $output (@outputs) {
    my $entry = "$prefix$output";
    if ($entry =~ m{^(.+)/[^/]+$}s) {
        next if !directory_path($workspace, $1, 0);
    }
    if (lstat("$workspace/$entry")) {
        -f _ || -d _ || -l _ or die "Unsupported Mac output type at $output\n";
        print {$list} "$entry\0" or die "Write Mac output list: $!\n";
    } elsif ($! != ENOENT) {
        die "Read Mac output $output: $!\n";
    }
}
close $list or die "Close Mac output list: $!\n";
system(@tar, "-c", "--format=pax", "-f", "$control/outputs.tar", "-C", $workspace, "--null", "-T", "$control/outputs.list") == 0
    or die "Capture Mac outputs: $?\n";
publish_control_file("$control/outputs.tar");
remove_container_workspace();
