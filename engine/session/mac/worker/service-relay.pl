use strict;
use warnings;
use Errno qw(EAGAIN EINTR);
use Fcntl qw(O_NOFOLLOW O_RDONLY LOCK_EX);
use File::Basename qw(dirname);
use File::Temp qw(tempfile);
use IO::Select;
use IO::Socket::INET;
use IO::Socket::UNIX;
use POSIX qw(setgid setuid);
use Socket qw(SOCK_STREAM SHUT_WR);

sub update_hosts {
    my ($path, $operation, $marker, $bindings) = @_;
    sysopen(my $original, $path, O_RDONLY | O_NOFOLLOW) or die "open guest hosts file: $!\n";
    my @info = stat($original);
    die "invalid guest hosts file\n" unless -f _ && $info[4] == $> && $info[3] == 1;
    my @lines = <$original>;
    close($original) or die "close guest hosts file: $!\n";
    if ($operation eq 'start') {
        my %aliases = map { $_ => 1 } map { @{$_->[0]} } @$bindings;
        for my $line (@lines) {
            my ($entry, $comment) = split /#/, $line, 2;
            my ($address, @names) = split ' ', $entry // '';
            next if ($address // '') eq '127.0.0.1' && ($comment // '') =~ /\A dagger-mac-service:[A-Z2-7]+(?::no-newline)?\s*\z/;
            die "service alias already exists in the guest hosts file\n" if grep { $aliases{lc $_} } @names;
        }
        my $suffix = @lines && $lines[-1] !~ /\n\z/ ? ':no-newline' : '';
        for my $binding (@$bindings) {
            my ($names, $address) = @$binding;
            push @lines, join("\t", $address, @$names, "$marker$suffix") . "\n";
            $suffix = '';
        }
    } else {
        my (@kept, $missing_newline);
        for my $line (@lines) {
            if ($line =~ /\t\Q$marker\E(:no-newline)?\s*\z/) {
                $missing_newline = scalar @kept if $1;
            } else {
                push @kept, $line;
            }
        }
        return if @kept == @lines;
        if ($missing_newline) {
            if ($missing_newline == @kept) {
                chomp $kept[-1];
            } else {
                # The next lease now owns the newline before this group.
                $kept[$missing_newline] =~ s/(\t# dagger-mac-service:[A-Z2-7]+)\n\z/$1:no-newline\n/;
            }
        }
        @lines = @kept;
    }
    my ($next, $name) = tempfile('dagger-hosts-XXXXXXXX', DIR => dirname($path), UNLINK => 1);
    close($next) or die "close replacement guest hosts file: $!\n";
    # Keep the file's ACL and extended attributes when replacing its contents.
    system('/bin/cp', '-p', $path, $name) == 0 or die "copy guest hosts file metadata\n";
    open($next, '>', $name) or die "open replacement guest hosts file: $!\n";
    for my $index (0 .. $#lines) {
        print {$next} $lines[$index] or die "write guest hosts file: $!\n";
        print {$next} "\n" or die "write guest hosts file: $!\n" if $index < $#lines && $lines[$index] !~ /\n\z/;
    }
    close($next) or die "close updated guest hosts file: $!\n";
    # Keep the current times so a command's own edits keep their timestamp.
    system('/usr/bin/touch', '-r', $path, $name) == 0 or die "preserve guest hosts file times\n";
    rename($name, $path) or die "replace guest hosts file: $!\n";
}

sub listen_on_available_port {
    my ($address, $excluded) = @_;
    my @rejected;
    while (1) {
        my $socket = IO::Socket::INET->new(LocalAddr => $address, LocalPort => 0, Proto => 'tcp')
            or die "bind a guest service socket on $address: $!\n";
        my $port = $socket->sockport();
        if ($excluded->{$port}) {
            # Hold the bind without listening so the kernel cannot offer it again.
            push @rejected, $socket;
            next;
        }
        $socket->listen(32) or die "listen on guest service port $port: $!\n";
        $excluded->{$port} = 1;
        return $socket;
    }
}

# Allow these functions to be tested without a guest or root access.
return 1 if caller;

my ($operation, $dir, @arguments) = @ARGV;
die "invalid service relay directory\n" unless $dir =~ m{\A/private/tmp/dagger-mac-[A-Z2-7]+\z};
die "invalid service relay operation\n" unless $operation =~ /\A(?:start|listen|add|remove)\z/;
my $nested = @arguments && $arguments[0] eq '--nested';
shift @arguments if $nested;
die "invalid service bindings\n" unless ($nested || @arguments) && @arguments <= 192 && @arguments % 3 == 0;
my $marker = "# dagger-mac-service:" . substr($dir, length('/private/tmp/dagger-mac-'));
my $socket = "$dir/service";

my (%aliases, %excluded_ports, @bindings);
while (@arguments) {
    my ($address, $names, $ports) = splice(@arguments, 0, 3);
    die "invalid service address\n" unless $address eq '127.0.0.1';
    my @names = split /,/, $names;
    die "invalid service name\n" unless @names &&
        !grep { $_ !~ /\A[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?\z/ || $aliases{$_}++ } @names;
    my @ports = split /,/, $ports;
    die "invalid service port\n" unless @ports && !grep { $_ !~ /\A[0-9]{1,5}\z/ || $_ < 1 || $_ > 65535 } @ports;
    $excluded_ports{$_} = 1 for @ports;
    push @bindings, [\@names, $address, \@ports];
}
my $hosts = '/private/etc/hosts';

sub update_lease_hosts {
    sysopen(my $lock, '/private/var/db', O_RDONLY | O_NOFOLLOW)
        or die "open Mac service hosts lock: $!\n";
    my @info = stat($lock);
    die "invalid Mac service hosts lock\n" unless -d _ && $info[4] == 0 && !($info[2] & 022);
    flock($lock, LOCK_EX) or die "lock Mac service hosts: $!\n";
    update_hosts($hosts, $operation eq 'remove' ? 'remove' : 'start', $marker, \@bindings);
}

if ($operation eq 'add' || $operation eq 'remove') {
    update_lease_hosts();
    exit 0;
}

my (@listeners, %routes);
sub listen_on_loopback {
    my ($address) = @_;
    my $listener = listen_on_available_port($address, \%excluded_ports);
    $routes{fileno($listener)} = scalar @listeners;
    push @listeners, $listener;
    return $listener->sockport();
}
my @frontend_ports;
if (@bindings) {
    for my $binding (@bindings) {
        my (undef, $address, $ports) = @$binding;
        push @frontend_ports, listen_on_loopback($address) for @$ports;
    }
    if ($operation eq 'start') {
        update_lease_hosts();

        my ($uid, $gid) = @ENV{qw(SUDO_UID SUDO_GID)};
        die "the Mac service relay requires a non-root guest account\n"
            unless defined($uid) && $uid =~ /\A[1-9][0-9]*\z/ && defined($gid) && $gid =~ /\A[1-9][0-9]*\z/;
        # Do not accept a connection until this process drops root.
        $) = "$gid $gid";
        setgid($gid) == 0 && setuid($uid) == 0 && $> == $uid && $< == $uid or die "drop service relay privileges: $!\n";
    }
}
my $nested_port = $nested ? listen_on_loopback('127.0.0.1') : 0;
umask 0077;
my $bridge = IO::Socket::UNIX->new(Type => SOCK_STREAM, Local => $socket, Listen => 32)
    or die "open guest service bridge: $!\n";
my $readable = IO::Select->new(\*STDIN, $bridge, @listeners);
my $writable = IO::Select->new();
my (%pending, %handshakes, %active);
my $limit = 128;
my $sequence = 0;
$SIG{PIPE} = 'IGNORE';
$| = 1;
print join(' ', 'READY', $nested_port, @frontend_ports), "\n";

sub close_pair {
    my ($side, $peer) = @_;
    for my $entry ($side, $peer) {
        my $socket = $entry->{socket};
        delete $active{fileno($socket)};
        $readable->remove($socket);
        $writable->remove($socket);
        close $socket;
    }
}

sub pair_connections {
    my ($client, $upstream) = @_;
    return if keys(%active) >= $limit * 2;
    for my $socket ($client, $upstream) {
        $socket->blocking(0);
        my $peer = $socket == $client ? $upstream : $client;
        $active{fileno($socket)} = {socket => $socket, peer => fileno($peer), eof => 0, data => ''};
        $readable->add($socket);
    }
}

sub read_connection {
    my ($side) = @_;
    my $peer = $active{$side->{peer}};
    my $count = sysread($side->{socket}, my $data, 32768);
    if (!defined($count)) {
        close_pair($side, $peer) unless $! == EAGAIN || $! == EINTR;
        return;
    }
    $readable->remove($side->{socket});
    if ($count) {
        $peer->{data} = $data;
        $writable->add($peer->{socket});
    } else {
        $side->{eof} = 1;
        shutdown($peer->{socket}, SHUT_WR);
        close_pair($side, $peer) if $peer->{eof} && $side->{data} eq '';
    }
}

sub write_connection {
    my ($side) = @_;
    my $peer = $active{$side->{peer}};
    my $count = syswrite($side->{socket}, $side->{data});
    if (!defined($count)) {
        close_pair($side, $peer) unless $! == EAGAIN || $! == EINTR;
        return;
    }
    substr($side->{data}, 0, $count, '');
    if ($side->{data} eq '') {
        $writable->remove($side->{socket});
        $readable->add($peer->{socket});
    }
}

while (1) {
    my ($read, $write) = IO::Select->select($readable, $writable, undef, 1);
    for my $ready (@{$read // []}) {
        my $fd = fileno($ready);
        next unless defined($fd);
        if ($fd == fileno(STDIN)) {
            if (!sysread(STDIN, my $unused, 1)) {
                unlink($socket) or die "remove guest service socket: $!\n";
                exit 0;
            }
        } elsif ($fd == fileno($bridge)) {
            my $incoming = $bridge->accept();
            next unless $incoming && keys(%handshakes) < $limit;
            $handshakes{fileno($incoming)} = [$incoming, time(), ''];
            $readable->add($incoming);
        } elsif (exists $routes{$fd}) {
            my $client = $ready->accept();
            next unless $client && keys(%pending) < $limit && keys(%active) < $limit * 2;
            my $id = sprintf('%016x', ++$sequence);
            $pending{$id} = [$client, time()];
            print "$routes{$fd} $id\n";
        } elsif (my $side = $active{$fd}) {
            read_connection($side);
        } else {
            my $handshake = $handshakes{$fd};
            my $size = sysread($ready, my $bytes, 16 - length($handshake->[2]));
            $handshake->[2] .= $bytes if $size;
            next if $size && length($handshake->[2]) < 16;
            $readable->remove($ready);
            delete $handshakes{$fd};
            my $guest = delete $pending{$handshake->[2]};
            pair_connections($guest->[0], $ready) if $guest;
        }
    }
    for my $ready (@{$write // []}) {
        my $fd = fileno($ready);
        write_connection($active{$fd}) if defined($fd) && exists($active{$fd});
    }
    my $expired = time() - 15;
    for my $id (keys %pending) {
        delete $pending{$id} if $pending{$id}[1] < $expired;
    }
    for my $fd (keys %handshakes) {
        next unless $handshakes{$fd}[1] < $expired;
        $readable->remove($handshakes{$fd}[0]);
        delete $handshakes{$fd};
    }
}
