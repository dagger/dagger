use strict;
use warnings;
use IO::Select;
use IO::Socket::IP;
use IPC::Open2 qw(open2);
use POSIX qw(WNOHANG setgid setuid);
use Socket qw(AF_INET AF_INET6 SOCK_DGRAM SOCK_STREAM inet_aton inet_pton);

$| = 1;

sub read_command {
    my ($input, @command) = @_;
    my $pid = open2(my $reader, my $writer, @command);
    print {$writer} $input if defined $input;
    close($writer);
    local $/;
    my $output = <$reader> // "";
    close($reader);
    waitpid($pid, 0) == $pid && $? == 0 or die "$command[0] failed: $output\n";
    return $output;
}

sub primary_service_id {
    my $global = read_command("show State:/Network/Global/IPv4\nshow State:/Network/Global/IPv6\n", '/usr/sbin/scutil');
    my ($id) = $global =~ /^\s*PrimaryService\s*:\s*([a-fA-F0-9-]+)\s*$/m;
    defined $id or die "cannot find the primary Mac guest network service\n";
    return $id;
}

sub service_name {
    my ($id) = @_;
    my $setup = read_command("show Setup:/Network/Service/$id\n", '/usr/sbin/scutil');
    my ($name) = $setup =~ /^\s*UserDefinedName\s*:\s*(.+)$/m;
    return $name;
}

sub resolvers {
    my $file;
    if (!open($file, '<', '/etc/resolv.conf')) {
        return () if $!{ENOENT};
        die "read guest DNS resolver list: $!\n";
    }
    my @servers;
    while (<$file>) {
        push @servers, $1 if /^\s*nameserver\s+(\S+)/;
    }
    close($file) or die "close guest DNS resolver list: $!\n";
    return @servers;
}

sub configured_servers {
    my ($service) = @_;
    my $value = read_command(undef, '/usr/sbin/networksetup', '-getdnsservers', $service);
    return () if $value =~ /^There aren't any DNS Servers set on /;
    my @servers = split /\n/, $value;
    for my $address (@servers) {
        my ($ip) = split /%/, $address, 2;
        inet_pton(AF_INET, $ip) || inet_pton(AF_INET6, $ip)
            or die "cannot read the configured Mac guest DNS servers\n";
    }
    return @servers;
}

sub configure_servers {
    my ($service, @servers) = @_;
    my $result = read_command(undef, '/usr/sbin/networksetup', '-setdnsservers', $service, @servers ? @servers : 'Empty');
    $result =~ /\S/ and die "cannot set Mac guest DNS servers: $result\n";
}

sub verify_resolver {
    my ($address, $expected) = @_;
    # configd updates resolv.conf asynchronously after networksetup returns.
    for (1 .. 40) {
        my @active = resolvers();
        return if $expected ? @active && $active[0] eq $address : !grep { $_ eq $address } @active;
        select(undef, undef, undef, 0.1);
    }
    die "Mac guest resolver did not apply service DNS configuration\n";
}

sub restored_servers {
    my ($lease_address, $original, @current) = @_;
    return unless grep { $_ eq $lease_address } @current;
    # Restore the original servers if the action left the lease setting alone.
    # Otherwise keep the action's servers and remove only the lease address.
    return [@$original] if @current == 1;
    return [grep { $_ ne $lease_address } @current];
}

sub loopback_addresses {
    my $output = read_command(undef, '/sbin/ifconfig', 'lo0', 'inet');
    return map { $_ => 1 } ($output =~ /^\s*inet\s+(\S+)/mg);
}

sub alias_socket {
    my ($host, $port, $type) = @_;
    my %listen = $type == SOCK_STREAM ? (Listen => 32) : ();
    my $socket = IO::Socket::IP->new(LocalHost => $host, LocalPort => $port, Type => $type, %listen)
        or die "bind Mac service DNS on $host:$port: $!\n";
    return $socket;
}

sub read_bytes {
    my ($socket, $size) = @_;
    my $data = "";
    while (length($data) < $size) {
        my $n = sysread($socket, $data, $size - length($data), length($data));
        return unless $n;
    }
    return $data;
}

sub write_bytes {
    my ($socket, $data) = @_;
    my $offset = 0;
    while ($offset < length($data)) {
        my $n = syswrite($socket, $data, length($data) - $offset, $offset);
        return unless $n;
        $offset += $n;
    }
    return 1;
}

sub reply_header {
    my ($id, $flags, $questions, $answers) = @_;
    return pack('n6', $id, $flags, $questions, $answers, 0, 0);
}

sub question {
    my ($packet, $address_by_name) = @_;
    return if length($packet) < 12;
    my ($id, $flags, $count) = unpack('n3', $packet);
    return if ($flags & 0x8000) || ($flags & 0x7800) || $count != 1;
    my $offset = 12;
    my @labels;
    while ($offset < length($packet)) {
        my $size = ord(substr($packet, $offset++, 1));
        last if $size == 0;
        # A single question cannot point back to another domain name.
        return if $size > 63 || $offset + $size >= length($packet) || $offset + $size >= 267;
        push @labels, substr($packet, $offset, $size);
        $offset += $size;
    }
    return if $offset + 4 > length($packet) || substr($packet, $offset - 1, 1) ne "\0";
    my ($type, $class) = unpack('n2', substr($packet, $offset, 4));
    my $query = substr($packet, 12, $offset + 4 - 12);
    my $response_flags = 0x8080 | ($flags & 0x0110); # QR, RA, and the client's RD/CD
    return [$id, $response_flags, $query, undef]
        if grep { index($_, '.') >= 0 } @labels;
    my $address = $address_by_name->{lc(join('.', @labels))};
    my $answer;
    if (defined($address) && $class == 1) {
        my $has_address = $type == 1 || $type == 255;
        $answer = reply_header($id, $response_flags | 0x0400, 1, $has_address ? 1 : 0) . $query;
        # A records only. An authoritative empty AAAA response avoids lookups
        # of lease names on the upstream DNS servers.
        $answer .= pack('n3Nn', 0xc00c, 1, 1, 0, 4) . inet_aton($address) if $has_address;
    }
    return [$id, $response_flags, $query, $answer];
}

sub matching_response {
    my ($request, $reply) = @_;
    return defined($reply) && length($reply) >= 12 &&
        substr($reply, 0, 2) eq substr($request, 0, 2) && (ord(substr($reply, 2, 1)) & 0x80);
}

sub forward_request {
    my ($packet, $question, $tcp, $upstreams, $port) = @_;
    my $upstream_error;
    for my $address (@$upstreams) {
        my $upstream = IO::Socket::IP->new(PeerHost => $address, PeerPort => $port,
            Type => $tcp ? SOCK_STREAM : SOCK_DGRAM, Timeout => 1);
        next unless $upstream;
        my $reply;
        if ($tcp) {
            next unless write_bytes($upstream, pack('n', length($packet)) . $packet);
            next unless IO::Select->new($upstream)->can_read(1);
            my $size = read_bytes($upstream, 2);
            $reply = read_bytes($upstream, unpack('n', $size)) if defined $size;
        } else {
            next unless defined send($upstream, $packet, 0);
            next unless IO::Select->new($upstream)->can_read(1);
            recv($upstream, $reply, 65535, 0);
        }
        next unless matching_response($packet, $reply);
        my $rcode = ord(substr($reply, 3, 1)) & 15;
        return $reply unless $rcode == 2 || $rcode == 4 || $rcode == 5;
        $upstream_error //= $reply;
    }
    return $upstream_error // (reply_header($question->[0], $question->[1] | 2, 1, 0) . $question->[2]);
}

sub run_server {
    my ($udp, $tcp, $address_by_name, $upstreams, $upstream_port) = @_;
    my $quit = 0;
    local $SIG{TERM} = sub { $quit = 1 };
    local $SIG{INT} = $SIG{TERM};
    local $SIG{HUP} = $SIG{TERM};
    local $SIG{PIPE} = 'IGNORE';
    my %children;
    my $poll = IO::Select->new($udp, $tcp);
    while (!$quit) {
        while ((my $exited = waitpid(-1, WNOHANG)) > 0) {
            delete $children{$exited};
        }
        for my $listener ($poll->can_read(0.25)) {
            my $from_tcp = $listener == $tcp;
            my ($client, $packet, $sender, $query);
            if ($from_tcp) {
                $client = $tcp->accept();
                next unless $client;
            } else {
                $sender = recv($udp, $packet, 65535, 0);
                next unless defined $sender;
                $query = question($packet, $address_by_name);
                next unless $query;
                if (defined $query->[3]) {
                    send($udp, $query->[3], 0, $sender);
                    next;
                }
            }
            next if keys(%children) >= 32;
            my $child = fork();
            next unless defined $child;
            if ($child > 0) {
                $children{$child} = 1;
                next;
            }
            $SIG{TERM} = 'DEFAULT';
            $SIG{INT} = 'DEFAULT';
            $SIG{HUP} = 'DEFAULT';
            alarm(5);
            close($tcp);
            if ($from_tcp) {
                close($udp);
                while (defined(my $size = read_bytes($client, 2))) {
                    $packet = read_bytes($client, unpack('n', $size));
                    last unless defined $packet;
                    $query = question($packet, $address_by_name);
                    last unless $query;
                    my $reply = $query->[3] // forward_request($packet, $query, 1, $upstreams, $upstream_port);
                    last unless write_bytes($client, pack('n', length($reply)) . $reply);
                }
            } else {
                my $reply = forward_request($packet, $query, 0, $upstreams, $upstream_port);
                send($udp, $reply, 0, $sender);
            }
            POSIX::_exit(0);
        }
    }
    kill('TERM', keys %children) if %children;
    waitpid($_, 0) for keys %children;
}

sub drop_privileges {
    my $uid = $ENV{SUDO_UID} // 0;
    my $gid = $ENV{SUDO_GID} // 0;
    if (!$uid) {
        my @nobody = getpwnam('nobody');
        @nobody or die "cannot find the unprivileged Mac guest DNS account\n";
        ($uid, $gid) = @nobody[2, 3];
    }
    $) = "$gid $gid";
    setgid($gid) == 0 && setuid($uid) == 0 && $> == $uid
        or die "drop Mac service DNS privileges: $!\n";
}

sub run_lease {
    my @args = @_;
    my %address_by_name;
    while (@args) {
        my ($address, $names) = splice(@args, 0, 2);
        $address_by_name{$_} = $address for split(/,/, $names);
    }
    $ENV{LC_ALL} = 'C';
    my @upstreams = resolvers();
    my $service_id = primary_service_id();
    my $service = service_name($service_id);
    defined $service or die "cannot find the name of the primary Mac guest network service\n";
    my @original = configured_servers($service);
    my %occupied = loopback_addresses();
    $occupied{$_} = 1 for (@upstreams, @original);
    my ($address) = grep { !$occupied{$_} } map { "127.77.1.$_" } 1 .. 16;
    defined $address or die "cannot find a free Mac service DNS loopback address\n";

    my ($worker, $added, $configured, $failure);
    local $SIG{PIPE} = 'IGNORE';
    local $SIG{TERM} = sub { die "Mac service DNS stopped by TERM\n" };
    local $SIG{HUP} = sub { die "Mac service DNS stopped by HUP\n" };
    eval {
        system('/sbin/ifconfig', 'lo0', 'inet', $address, 'netmask', '255.255.255.255', 'alias') == 0
            or die "add Mac service DNS loopback address\n";
        $added = 1;
        my $udp = alias_socket($address, 53, SOCK_DGRAM);
        my $tcp = alias_socket($address, 53, SOCK_STREAM);
        $worker = fork();
        defined $worker or die "start Mac service DNS worker: $!\n";
        if ($worker == 0) {
            $SIG{TERM} = 'DEFAULT';
            $SIG{HUP} = 'DEFAULT';
            close(STDIN);
            close(STDOUT);
            eval {
                drop_privileges();
                run_server($udp, $tcp, \%address_by_name, \@upstreams, 53);
                1;
            } or do {
                print STDERR $@;
                POSIX::_exit(1);
            };
            POSIX::_exit(0);
        }
        close($tcp);
        close($udp);
        $configured = 1;
        configure_servers($service, $address);
        verify_resolver($address, 1);
        my $stdin = IO::Select->new(\*STDIN);
        my $ready = 0;
        for (;;) {
            if (waitpid($worker, WNOHANG) != 0) {
                undef $worker;
                die "Mac service DNS worker exited\n";
            }
            if (!$ready) {
                print("READY\n") or die "send Mac service DNS readiness: $!\n";
                $ready = 1;
            }
            last if $stdin->can_read(0.25) && !sysread(STDIN, my $discard, 1024);
        }
        1;
    } or $failure = $@;

    if ($configured) {
        eval {
            my $current_name = service_name($service_id);
            if (defined $current_name) {
                my $restored = restored_servers($address, \@original, configured_servers($current_name));
                if (defined $restored) {
                    configure_servers($current_name, @$restored);
                    join("\n", configured_servers($current_name)) eq join("\n", @$restored)
                        or die "could not verify Mac guest DNS settings after cleanup\n";
                }
            }
            verify_resolver($address, 0);
            1;
        } or $failure .= $@;
    }
    if (defined $worker) {
        kill('TERM', $worker);
        waitpid($worker, 0);
        $? == 0 or $failure .= "Mac service DNS worker did not stop cleanly\n";
    }
    if ($added) {
        eval {
            my %remaining = loopback_addresses();
            if ($remaining{$address}) {
                system('/sbin/ifconfig', 'lo0', 'inet', $address, '-alias') == 0
                    or die "remove Mac service DNS loopback address\n";
            }
            1;
        } or $failure .= $@;
    }
    die $failure if $failure;
}

run_lease(@ARGV) unless caller;
1;
