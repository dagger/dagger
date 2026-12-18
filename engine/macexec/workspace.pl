use strict;
use warnings;
use Cwd qw(getcwd);
use Errno qw(EEXIST EINTR ENOENT ENOTEMPTY);
use Fcntl qw(O_CREAT O_EXCL O_WRONLY);
use File::Path qw(remove_tree);
use POSIX qw(WNOHANG _exit setpgid);
use Time::HiRes qw(gettimeofday sleep time);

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

sub extract_input_tree {
    my ($control, @extract) = @_;
    open my $headers, "<", "$control/input-headers" or die "Read Mac input headers: $!\n";
    open my $digests, "<", "$control/input-digests" or die "Read Mac input digests: $!\n";
    open my $archive, "|-", @extract or die "Start Mac workspace extraction: $!\n";
    local $SIG{PIPE} = 'IGNORE';
    my $pax_size;
    while (my $header = read_tar_bytes($headers, 512)) {
        print {$archive} $header or die "Write Mac workspace header: $!\n";
        if ($header eq "\0" x 512) {
            my $end = read_tar_bytes($headers, 512);
            $end eq "\0" x 512 or die "Invalid Mac input archive end\n";
            print {$archive} $end or die "Finish Mac workspace archive: $!\n";
            last;
        }
        my ($kind, $size) = tar_header_entry($header);
        if ($kind eq "0" || $kind eq "\0") {
            $size = $pax_size if defined $pax_size;
            $pax_size = undef;
            my $digest = unpack("H*", read_tar_bytes($digests, 32));
            my $file = "$control/input-blobs/" . substr($digest, 0, 2) . "/$digest";
            open my $payload, "<", $file or die "Read Mac input payload $digest: $!\n";
            -s $payload == $size or die "Invalid size for Mac input payload $digest\n";
            copy_tar_bytes($payload, $archive, $size);
            print {$archive} "\0" x ((512 - $size % 512) % 512) or die "Pad Mac input payload: $!\n";
            close $payload or die "Close Mac input payload: $!\n";
        } elsif ($kind eq "x") {
            my $data = read_tar_bytes($headers, $size);
            $pax_size = tar_pax_size($data);
            my $padding = read_tar_bytes($headers, (512 - $size % 512) % 512);
            print {$archive} $data, $padding or die "Write Mac input extended records: $!\n";
        } else {
            die "Unsupported Mac workspace file type $kind\n" unless $kind =~ /^[125]$/ && $size == 0;
            $pax_size = undef;
        }
    }
    read($digests, my $end, 1) == 0 or die "Unexpected Mac input digest data\n";
    close $digests or die "Close Mac input digests: $!\n";
    close $headers or die "Close Mac input headers: $!\n";
    close $archive or die "Extract Mac workspace: $?\n";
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

sub open_command_cpu {
    my ($control, $uid, $gid) = @_;
    return unless $^O eq 'darwin';
    my $lease;
    if ($control =~ m{^(/private/tmp/dagger-mac-[A-Z2-7]{26,64})/build/[0-9]+/root$}) {
        $lease = $1;
    } elsif ($control =~ m{^/private/var/db/dagger-mac-worker-v1/shared/[0-9]+/build/[0-9]+/root$}) {
        # The shared runner gate validates this ID before dispatch.
        my $id = $ENV{_DAGGER_MAC_RUNNER_LEASE} // '';
        $lease = "/private/tmp/dagger-mac-$id" if $id =~ /^[A-Z2-7]{26,64}$/;
    }
    return unless $lease;
    open my $sysctl, '-|', '/usr/sbin/sysctl', '-n', 'hw.tbfrequency' or return;
    my $frequency = <$sysctl>;
    close $sysctl or return;
    return unless defined $frequency && $frequency =~ /^[1-9][0-9]*\n$/;
    sysopen(my $file, "$lease/command-cpu", O_WRONLY | O_CREAT | O_EXCL, 0600) or return;
    return if $> == 0 && chown($uid, $gid, $file) != 1;
    return [$file, 1_000_000 / $frequency];
}

sub command_process_usage {
    my ($pid) = @_;
    # Darwin proc_pid_rusage(pid, RUSAGE_INFO_V1, &usage).
    my $usage = "\0" x 144;
    return unless syscall(336, 9, 0 + $pid, 1, 0, $usage, 0) == 0;
    # User and system time, resident bytes, and reaped child CPU time.
    return unpack('x16QQx32Qx24QQ', $usage);
}

sub command_process_children {
    my ($parent) = @_;
    # Darwin proc_listpids(PROC_PPID_ONLY, parent, buffer, size).
    my $capacity = 1024;
    while ($capacity <= 1024 * 1024) {
        my $pids = "\0" x $capacity;
        my $size = syscall(336, 1, 6, 0 + $parent, 0, $pids, $capacity);
        return if $size < 0;
        return [unpack('i*', substr($pids, 0, $size))] if $size < $capacity;
        $capacity *= 2;
    }
    return;
}

sub command_process_status {
    my ($pid, $parent) = @_;
    # Darwin proc_pidinfo(pid, PROC_PIDTBSDINFO, ...).
    my $info = "\0" x 136;
    return unless syscall(336, 2, $pid, 3, 0, $info, length($info)) == length($info);
    my ($status, $ppid) = unpack('x4Ix8I', $info);
    return $status if $ppid == $parent;
    return;
}

sub command_timestamp {
    my ($seconds, $microseconds) = gettimeofday();
    return $seconds * 1_000_000_000 + $microseconds * 1000;
}

sub write_command_cpu {
    my ($cpu, $user, $system, $resident, $timestamp) = @_;
    my ($file, $scale) = @$cpu;
    $timestamp //= command_timestamp();
    my $line = sprintf("{\"time_unix_nano\":%d,\"user_us\":%d,\"system_us\":%d",
        $timestamp, $user * $scale, $system * $scale);
    $line .= sprintf(',"rss_bytes":%d', $resident) if defined $resident;
    syswrite($file, "$line}\n");
}

sub sample_command_cpu {
    my ($cpu, $command) = @_;
    my (undef, undef, undef, $user, $system) = command_process_usage($$);
    return unless defined $system;
    my ($resident, $live, $complete) = (0, 0, 1);
    my @pending = $command ? ([$command, $$]) : ();
    while (my $process = pop @pending) {
        my ($pid, $parent) = @$process;
        my ($own_user, $own_system, $own_resident, $child_user, $child_system) = command_process_usage($pid);
        # Verify that the PID still belongs to this parent.
        my $status = command_process_status($pid, $parent);
        if (!defined $status) {
            $complete = 0;
            next;
        }
        if (defined $child_system) {
            $user += $own_user + $child_user;
            $system += $own_system + $child_system;
        }
        next if $status == 5; # SZOMB: a process that has already exited.
        if (defined $own_resident) {
            $resident += $own_resident;
            ++$live;
        } else {
            $complete = 0;
        }
        # Read parent usage first. A child reaped between the reads can
        # be absent from this sample, but its CPU cannot be counted twice.
        my $children = command_process_children($pid);
        if (defined $children) {
            push @pending, map { [$_, $pid] } @$children;
        } else {
            $complete = 0;
        }
    }
    write_command_cpu($cpu, $user, $system, $complete && $live ? $resident : undef);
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
    my ($sampler, $sample_dest, $cpu, @args) = @_;
    my $launcher = $$;
    pipe(my $status_pipe, my $result) or die "Create Mac action status pipe: $!\n";
    my $leader = fork();
    defined $leader or die "Start shared Mac action supervisor: $!\n";
    if ($leader == 0) {
        close $status_pipe;
        defined setpgid(0, 0) or die "Set Mac action process group: $!\n";
        my $cpu_next = time() + 5;
        my $started = command_timestamp();
        write_command_cpu($cpu, 0, 0, undef, $started) if $cpu;
        my $command = fork();
        defined $command or die "Start shared Mac action: $!\n";
        if ($command == 0) {
            close $result;
            close $cpu->[0] if $cpu;
            exec_command(@args);
        }
        $SIG{PIPE} = 'IGNORE';
        my $sample_at = 0;
        while (getppid() == $launcher) {
            if ($command) {
                my $ready = waitpid($command, WNOHANG);
                my $status = $?;
                my $ended = $ready == $command ? command_timestamp() : undef;
                last if $ready == -1 && $! != EINTR;
                if ($cpu && $ready == 0 && time() >= $cpu_next) {
                    sample_command_cpu($cpu, $command);
                    $cpu_next = time() + 5;
                }
                if ($sampler && ($ready == $command || time() >= $sample_at)) {
                    DaggerMacSimulator::update($sampler, DaggerMacSimulator::sample_processes(), $command);
                    $sample_at = time() + 0.25;
                }
                if ($ready == $command) {
                    DaggerMacSimulator::write_usage($sampler, $sample_dest) if $sampler;
                    last if !(print {$result} "$status $started $ended\n") || !close $result;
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
    defined $status && $status =~ /^(\d+) (\d+) (\d+)\n$/ or die "Missing shared Mac action exit status\n";
    return (0 + $1, 0 + $2, 0 + $3);
}
return 1 if caller;

my $control = getcwd();
my $workspace = "$control/workspace";
my ($worker_uid, $worker_gid) = (stat($control))[4, 5];
my $sample_cpu = @ARGV && $ARGV[0] eq "--sample-cpu";
shift @ARGV if $sample_cpu;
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
my @extract = (@tar, "-xp", "--no-same-owner", "-C", $workspace, "-f");
if (-f "$control/input-headers") {
    extract_input_tree($control, @extract, "-");
} else {
    system(@extract, "$control/input.tar") == 0 or die "Extract Mac workspace: $?\n";
}
exit 0 if @ARGV == 1 && $ARGV[0] eq "--stage-only";
my $hold_failure = defined $container_root && @ARGV && $ARGV[0] eq "--hold-failure";
shift @ARGV if $hold_failure;

my ($workdir, $secret_file, $mode) = splice @ARGV, 0, 3;
sub directory_path {
    my ($base, $relative) = @_;
    lstat($base) && -d _ && !-l _ or die "Invalid Mac workspace directory $base\n";
    for my $part (split m{/}, $relative) {
        next if $part eq ".";
        $base .= "/$part";
        if (!lstat($base)) {
            die "Read Mac workspace directory $base: $!\n" if $! != ENOENT;
            return;
        }
        -d _ && !-l _ or die "Invalid Mac workspace directory $base\n";
    }
    return $base;
}
my $working = $container_root && $workdir =~ m{^/} ? $workdir : directory_path($workspace, $workdir);
defined $working or die "Missing Mac working directory\n";
chdir $working or die "Open Mac working directory: $!\n";

my $sample_dest = "$control/simulator-usage";
my $sampler;
if ($mode eq "1" || $mode eq "private") {
    require "$control/simulator.pl";
    my $baseline = DaggerMacSimulator::sample_processes();
    $sampler = DaggerMacSimulator::new_sampler($baseline) if $baseline;
}
my ($status, $started, $ended);
if ($mode eq "shared" || $mode eq "private") {
    my $cpu = $sample_cpu ? open_command_cpu($control, $worker_uid, $worker_gid) : undef;
    ($status, $started, $ended) = run_shared_command($sampler, $sample_dest, $cpu, $secret_file, @ARGV);
} else {
    # The watcher kills the command group if Buildbarn kills this launcher.
    my $launcher = $$;
    $started = command_timestamp();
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
        ($status, $ended) = DaggerMacSimulator::wait_command($sampler, $pid, $sample_dest, \&command_timestamp);
    } else {
        waitpid($pid, 0);
        $status = $?;
        $ended = command_timestamp();
    }
    kill 'KILL', $watcher;
    waitpid($watcher, 0);
}
publish_control_file($sample_dest) if $sampler && -f $sample_dest;
# Store command times with the workspace headers so the engine needs no
# separate request. A failed command has no workspace headers.
my $timing = pack("a8Q>Q>", "DMacTime", $started, $ended);
if ($status != 0) {
    my $exit_code = $status & 127 ? 128 + ($status & 127) : $status >> 8;
    my $report_path = "$control/command-timing";
    if (sysopen(my $report, $report_path, O_WRONLY | O_CREAT | O_EXCL, 0600)) {
        print {$report} $timing;
        chown($worker_uid, $worker_gid, $report) if $> == 0 && defined $worker_uid;
        close $report;
    }
    if ($hold_failure && open(my $marker, ">", "$control/failure-shell-exit")) {
        print {$marker} "$exit_code\n";
        close $marker;
        publish_control_file("$control/failure-shell-exit");
    }
    exit($exit_code);
}
# Keep all tar headers and extended records, but publish each regular file
# body as a separate CAS output. The engine can skip any body it already has.
sub capture_workspace_tree {
    my ($timing) = @_;
    my $blob_dir = "$control/workspace-blobs";
    my $index = "$control/workspace-headers";
    mkdir $blob_dir, 0755 or die "Create Mac workspace payload directory: $!\n";
    publish_control_file($blob_dir);
    open my $headers, ">", $index or die "Create Mac workspace headers: $!\n";
    open my $stream, "-|", @tar, "-c", "--format=pax", "-f", "-", "-C", $workspace, "."
        or die "Start Mac workspace capture: $!\n";
    my ($file, $pax_size) = (0, undef);
    while (my $header = read_tar_bytes($stream, 512)) {
        if ($header eq "\0" x 512) {
            print {$headers} $header, read_tar_bytes($stream, 512) or die "Write Mac workspace headers: $!\n";
            last;
        }
        my ($kind, $size) = tar_header_entry($header);
        print {$headers} $header or die "Write Mac workspace headers: $!\n";
        if ($kind eq "0" || $kind eq "\0") {
            $size = $pax_size if defined $pax_size;
            $pax_size = undef;
            my $name = "$blob_dir/" . $file++;
            open my $payload, ">", $name or die "Create Mac workspace payload: $!\n";
            copy_tar_bytes($stream, $payload, $size);
            close $payload or die "Close Mac workspace payload: $!\n";
            publish_control_file($name);
        } elsif ($kind eq "x") {
            my $data = read_tar_bytes($stream, $size);
            print {$headers} $data or die "Write Mac workspace headers: $!\n";
            $pax_size = tar_pax_size($data);
        } else {
            die "Unsupported Mac workspace file type $kind\n" unless $kind =~ /^[125]$/ && $size == 0;
            $pax_size = undef;
        }
        my $padding = read_tar_bytes($stream, (512 - $size % 512) % 512);
        if ($kind eq "x") {
            print {$headers} $padding or die "Write Mac workspace headers: $!\n";
        }
    }
    # Some tar versions pad the archive to their full record length.
    1 while read($stream, my $padding, 8192);
    close $stream or die "Capture Mac workspace: $?\n";
    print {$headers} $timing or die "Write Mac command timing: $!\n";
    close $headers or die "Close Mac workspace headers: $!\n";
    publish_control_file($index);
}

sub tar_header_entry {
    my ($header) = @_;
    my $kind = substr($header, 156, 1);
    my $octal_size = substr($header, 124, 12);
    my $size;
    if (ord(substr($octal_size, 0, 1)) & 0x80) {
        die "Invalid Mac workspace size\n" if substr($octal_size, 0, 4) ne "\x80\0\0\0";
        $size = unpack("Q>", substr($octal_size, 4));
        die "Invalid Mac workspace size\n" if $size > 9223372036854775296;
    } else {
        $octal_size =~ /^ *([0-7]+)[\0 ]*$/ or die "Invalid Mac workspace size\n";
        $size = oct($1);
    }
    return ($kind, $size);
}

sub tar_pax_size {
    my ($data) = @_;
    my $size;
    while (length $data) {
        $data =~ /^([1-9][0-9]*) / or die "Invalid Mac workspace PAX record\n";
        my $length = $1;
        $length > length($length) + 1 && $length <= length($data)
            or die "Invalid Mac workspace PAX record size\n";
        my $record = substr($data, 0, $length, "");
        $size = 0 + $1 if $record =~ /^[0-9]+ size=([0-9]+)\n$/;
    }
    return $size;
}

sub copy_tar_bytes {
    my ($source, $dest, $remaining) = @_;
    while ($remaining > 0) {
        my $chunk = read_tar_bytes($source, $remaining > 1048576 ? 1048576 : $remaining);
        print {$dest} $chunk or die "Write Mac workspace payload: $!\n";
        $remaining -= length $chunk;
    }
}

sub read_tar_bytes {
    my ($stream, $size) = @_;
    my $data = "";
    while (length($data) < $size) {
        my $n = read($stream, $data, $size - length($data), length($data));
        defined $n or die "Read Mac workspace capture: $!\n";
        die "Truncated Mac workspace capture\n" if !$n;
    }
    return $data;
}

lstat($workspace) && -d _ && !-l _ or die "Invalid Mac container workspace\n";
capture_workspace_tree($timing);
remove_container_workspace();
