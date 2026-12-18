package mac

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestMacServiceBindingValidation(t *testing.T) {
	for _, alias := range []string{"service", "EXAMPLE.internal", "db-01"} {
		require.True(t, ValidServiceAlias(alias), alias)
	}
	for _, alias := range []string{"", "localhost", "example.localhost", "broadcasthost", "why:80", "::1", "127.0.0.1", "7", "db\nother", "db..internal", "-db"} {
		require.False(t, ValidServiceAlias(alias), alias)
	}

	binding := &ServiceBinding{Alias: "service", Ports: []uint32{80}}
	require.NoError(t, validateServiceBindings(&LeaseRequest{PrivateMachine: true, ServiceEndpoints: []*ServiceBinding{binding}}))
	require.Equal(t, codes.FailedPrecondition, status.Code(validateServiceBindings(&LeaseRequest{PrivateMachine: true, ServiceBindings: []*ServiceBinding{binding}})))
	grouped := &ServiceBinding{Alias: "Service", Names: []string{"service", "other-alias", "content-id", "content-id.scope.dagger.local"}, Ports: []uint32{80}}
	require.NoError(t, validateServiceBindings(&LeaseRequest{PrivateMachine: true, ServiceEndpoints: []*ServiceBinding{grouped}}))
	for _, lease := range []*LeaseRequest{
		{ServiceEndpoints: []*ServiceBinding{binding}},
		{PrivateMachine: true, Affinity: "tenant", ServiceEndpoints: []*ServiceBinding{binding}},
		{PrivateMachine: true, ServiceEndpoints: []*ServiceBinding{binding, {Alias: "SERVICE", Ports: []uint32{443}}}},
		{PrivateMachine: true, ServiceEndpoints: []*ServiceBinding{{Alias: "service", Ports: []uint32{0}}}},
		{PrivateMachine: true, ServiceEndpoints: []*ServiceBinding{{Alias: "service", Ports: []uint32{80}, FrontendPorts: []uint32{49152}}}},
		{PrivateMachine: true, ServiceEndpoints: []*ServiceBinding{{Alias: "service", Ports: []uint32{65536}}}},
		{PrivateMachine: true, ServiceEndpoints: []*ServiceBinding{{Alias: "service", Ports: []uint32{80, 80}}}},
		{PrivateMachine: true, ServiceEndpoints: []*ServiceBinding{{Alias: "service", Names: []string{"someone-else"}, Ports: []uint32{80}}}},
		{PrivateMachine: true, ServiceEndpoints: []*ServiceBinding{{Alias: "service", Names: []string{"service", "SERVICE"}, Ports: []uint32{80}}}},
		{PrivateMachine: true, ServiceEndpoints: []*ServiceBinding{grouped, {Alias: "CONTENT-ID.SCOPE.DAGGER.LOCAL", Ports: []uint32{443}}}},
		{PrivateMachine: true, ServiceEndpoints: []*ServiceBinding{{Alias: "service", Names: []string{"service", "db..internal"}, Ports: []uint32{80}}}},
	} {
		require.Equal(t, codes.InvalidArgument, status.Code(validateServiceBindings(lease)))
	}
}

func TestMacServiceRelayReady(t *testing.T) {
	bindings := []*ServiceBinding{
		{Alias: "db", Names: []string{"db", "db.example"}, Ports: []uint32{5432, 5433}},
		{Alias: "api", Ports: []uint32{5432}},
	}
	relay := &serviceRelay{routes: []ServiceConnection{
		{Alias: "db", Port: 5432}, {Alias: "db", Port: 5433}, {Alias: "api", Port: 5432},
	}}
	for _, line := range []string{
		"READY 60000 60001",
		"READY 60000 60001 60002 60003 60004",
		"READY 60000 60001 60002 5432",
		"READY 60000 60001 60002 60002",
		"READY 60000 60001 60002 60000",
		"READY 5432 60001 60002 60003",
		"READY 0 60001 60002 60003",
	} {
		require.False(t, relay.readReady(line, true, bindings), line)
		require.Empty(t, relay.endpoints)
		require.Zero(t, relay.nestedPort)
		require.Len(t, relay.routes, 3)
	}
	require.True(t, relay.readReady("READY 60000 60001 60002 60003", true, bindings))
	require.Equal(t, uint32(60000), relay.nestedPort)
	require.Equal(t, []uint32{60001, 60002}, relay.endpoints[0].FrontendPorts)
	require.Equal(t, []uint32{60003}, relay.endpoints[1].FrontendPorts)
	require.Empty(t, bindings[0].FrontendPorts)
	require.Len(t, relay.routes, 4)
	require.Equal(t, uint32(5432), relay.routes[2].Port)
}

func TestMacServiceRelayReservesGuestPorts(t *testing.T) {
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("requires Perl")
	}
	relay := filepath.Join(t.TempDir(), "service-relay.pl")
	require.NoError(t, os.WriteFile(relay, []byte(serviceRelayScript), 0600))
	const script = `
use IO::Socket::INET;
require shift;
my $backend = IO::Socket::INET->new(LocalAddr => '0.0.0.0', LocalPort => 0, Listen => 1)
    or die "start wildcard backend: $!";
my %first = ($backend->sockport() => 1, 80 => 1);
my %second = %first;
my $one = listen_on_available_port('127.0.0.1', \%first);
my $two = listen_on_available_port('127.0.0.1', \%second);
die "allocated ports are equal" if $one->sockport() == $two->sockport();
for my $listener ($one, $two) {
    my $port = $listener->sockport();
    die "allocated a backend port" if $port == 80 || $port == $backend->sockport();
    my $client = IO::Socket::INET->new(PeerAddr => '127.0.0.1', PeerPort => $port, Timeout => 2)
        or die "connect to allocated frontend: $!";
}
`
	out, err := exec.CommandContext(t.Context(), perl, "-e", script, relay).CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestMacServiceHostsPreserveMetadataAndEdits(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires macOS file metadata tools")
	}
	dir := t.TempDir()
	hosts := filepath.Join(dir, "hosts")
	relay := filepath.Join(dir, "service-relay.pl")
	original := "127.0.0.1 localhost"
	require.NoError(t, os.WriteFile(hosts, []byte(original), 0640))
	require.NoError(t, os.WriteFile(relay, []byte(serviceRelayScript), 0600))
	command := func(program string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), program, args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
		return string(out)
	}
	update := func(operation string) {
		t.Helper()
		const script = `require shift; update_hosts($ARGV[0], $ARGV[1], '# dagger-mac-service:TEST', [[['test-service', 'override', 'content-id.scope.dagger.local'], '127.77.0.1']]);`
		command("/usr/bin/perl", "-e", script, relay, hosts, operation)
	}
	command("/usr/bin/xattr", "-w", "com.dagger.test", "before", hosts)
	command("/bin/chmod", "+a", "group:everyone allow read", hosts)
	acl := func() string {
		_, entries, _ := strings.Cut(command("/bin/ls", "-le", hosts), "\n")
		return entries
	}
	beforeACL := acl()
	require.Contains(t, beforeACL, "group:everyone allow read")
	check := func(contents, attribute string, mtime time.Time) {
		t.Helper()
		info, err := os.Stat(hosts)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0640), info.Mode().Perm())
		require.True(t, mtime.Equal(info.ModTime()), "mtime changed to %s", info.ModTime())
		require.Equal(t, beforeACL, acl())
		require.Equal(t, attribute, command("/usr/bin/xattr", "-p", "com.dagger.test", hosts))
		data, err := os.ReadFile(hosts)
		require.NoError(t, err)
		require.Equal(t, contents, string(data))
	}
	mtime := time.Unix(1700000000, 123456789)
	require.NoError(t, os.Chtimes(hosts, mtime, mtime))
	update("start")
	check(original+"\n127.77.0.1\ttest-service\toverride\tcontent-id.scope.dagger.local\t# dagger-mac-service:TEST:no-newline\n", "before\n", mtime)
	update("remove")
	check(original, "before\n", mtime)

	update("start")
	const addition = "192.0.2.1 caller-edit\n"
	f, err := os.OpenFile(hosts, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)
	_, err = f.WriteString(addition)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	command("/usr/bin/xattr", "-w", "com.dagger.test", "after", hosts)
	edited := mtime.Add(time.Hour)
	require.NoError(t, os.Chtimes(hosts, edited, edited))
	update("remove")
	check(original+"\n"+addition, "after\n", edited)

	require.NoError(t, os.WriteFile(hosts, []byte(original), 0640))
	const overlap = `
require shift;
my ($hosts, $first, $last) = @ARGV;
my $bindings = [[['same-alias'], '127.0.0.1']];
update_hosts($hosts, 'start', '# dagger-mac-service:FIRST', $bindings);
update_hosts($hosts, 'start', '# dagger-mac-service:SECOND', $bindings);
update_hosts($hosts, 'remove', "# dagger-mac-service:$first", $bindings);
open(my $file, '<', $hosts) or die $!;
my @owners = grep { /same-alias/ } <$file>;
die 'lost the remaining lease name' unless @owners == 1 && $owners[0] =~ /dagger-mac-service:$last/;
update_hosts($hosts, 'remove', "# dagger-mac-service:$last", $bindings);
`
	for _, first := range []string{"FIRST", "SECOND"} {
		last := "FIRST"
		if first == last {
			last = "SECOND"
		}
		command("/usr/bin/perl", "-e", overlap, relay, hosts, first, last)
		data, err := os.ReadFile(hosts)
		require.NoError(t, err)
		require.Equal(t, original, string(data))
	}
}

func TestLiveMacServiceBindings(t *testing.T) {
	if os.Getenv("DAGGER_TEST_LIVE_SERVICE_BINDINGS") != "1" {
		t.Skip("requires a cached Cua Sequoia image and a free VM slot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	config := filepath.Join(t.TempDir(), "machines.toml")
	require.NoError(t, os.WriteFile(config, []byte(`[[machines]]
os = "macos"
provider = "cua"
arch = "arm64"
allowRoot = false
`), 0600))
	t.Setenv("DAGGER_CONFIG", config)
	p := NewProvider(ctx, "localhost")
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	env, err := p.Resolve(ctx, &Requirements{PrivateMachine: true, MacosVersion: "15.3.1"})
	require.NoError(t, err)
	require.Equal(t, codes.PermissionDenied, status.Code(p.checkPrivateLease(&LeaseRequest{Environment: env.Id, PrivateMachine: true, Root: true})))
	g, err := p.allocateMachine(ctx, env.Id, "", nil, true, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, g.release(context.Background())) })
	require.NoError(t, g.configureActionRoot(ctx, false))
	_, err = g.runOnLease(ctx, "umask 077; /bin/mkdir "+quote(g.dir), nil)
	require.NoError(t, err)
	g.localDir, err = os.MkdirTemp("/private/tmp", "dagger-service-")
	require.NoError(t, err)
	readResolvers := func() string {
		t.Helper()
		resolvers, err := g.runOnLease(ctx, "/usr/bin/awk '/^nameserver /{print}' /etc/resolv.conf", nil)
		require.NoError(t, err)
		return resolvers
	}
	originalResolvers := readResolvers()

	bindings := []*ServiceBinding{
		{Alias: "dagger-service-one", Names: []string{"dagger-service-one", "alternate-alias", "content-id", "content-id.scope.dagger.local"}, Ports: []uint32{4242}},
		{Alias: "dagger-service-two", Ports: []uint32{4242}},
	}
	relay, err := g.startServiceRelay(ctx, bindings, false, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, relay.stop()) })
	require.NoError(t, ValidateServiceEndpoints(bindings, relay.endpoints, 0))
	p.connections[g.id] = leaseSocket{services: relay, ctx: ctx}

	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	RegisterMachinesServer(server, p)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	conn, err := grpc.NewClient("passthrough:///mac-services", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	defer conn.Close()
	client := NewMachinesClient(conn)
	eventsCtx, cancelEvents := context.WithTimeout(ctx, 30*time.Second)
	defer cancelEvents()
	events, err := client.ServiceConnections(eventsCtx, &ServiceConnectionsRequest{Lease: g.id})
	require.NoError(t, err)
	header, err := events.Header()
	require.NoError(t, err)
	require.Equal(t, []string{"1"}, header.Get(ServiceBindingHeader))

	for i, binding := range bindings {
		for _, name := range serviceBindingNames(binding) {
			answer, err := g.runOnLease(ctx, argv([]string{"/usr/bin/dig", "+short", "+time=2", "+tries=1", name + ".", "A"}), nil)
			require.NoError(t, err)
			require.Equal(t, serviceBindingAddress, strings.TrimSpace(answer), name)
			if name == binding.Alias {
				answer, err = g.runOnLease(ctx, argv([]string{"/usr/bin/dig", "+tcp", "+short", "+time=2", "+tries=1", name + ".", "A"}), nil)
				require.NoError(t, err)
				require.Equal(t, serviceBindingAddress, strings.TrimSpace(answer), name)
			}
			result := make(chan struct {
				body string
				err  error
			}, 1)
			go func() {
				body, err := g.runOnLease(ctx, fmt.Sprintf("/usr/bin/curl --noproxy '*' -fsS -m 10 http://%s:%d/", name, relay.endpoints[i].FrontendPorts[0]), nil)
				result <- struct {
					body string
					err  error
				}{body, err}
			}()
			connection, err := events.Recv()
			require.NoError(t, err)
			require.Equal(t, binding.Alias, connection.Alias)
			require.Equal(t, uint32(4242), connection.Port)
			require.NoError(t, answerMacServiceRequest(ctx, client, g.id, connection.Id, fmt.Sprintf("%s:%d", name, relay.endpoints[i].FrontendPorts[0]), binding.Alias))
			got := <-result
			require.NoError(t, got.err)
			require.Equal(t, binding.Alias, got.body)
		}
	}

	other := newGuest(g.config)
	other.endpoint, other.parent, other.cuaAllocation = g.endpoint, g, g.cuaAllocation
	_, err = other.runOnLease(ctx, "umask 077; /bin/mkdir "+quote(other.dir), nil)
	require.NoError(t, err)
	otherBindings := []*ServiceBinding{{Alias: "dagger-service-one", Ports: []uint32{4242}}}
	otherRelay, err := other.startServiceRelay(ctx, otherBindings, false, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(other.localDir)) })
	t.Cleanup(func() { require.NoError(t, otherRelay.stop()) })
	otherPort := otherRelay.endpoints[0].FrontendPorts[0]
	require.NotEqual(t, relay.endpoints[0].FrontendPorts[0], otherPort)
	p.mu.Lock()
	p.connections[other.id] = leaseSocket{services: otherRelay, ctx: ctx}
	p.mu.Unlock()
	otherEvents, err := client.ServiceConnections(ctx, &ServiceConnectionsRequest{Lease: other.id})
	require.NoError(t, err)
	_, err = otherEvents.Header()
	require.NoError(t, err)
	checkOther := func() {
		t.Helper()
		const name = "dagger-service-one"
		host := fmt.Sprintf("%s:%d", name, otherPort)
		answer, err := other.runOnLease(ctx, argv([]string{"/usr/bin/dig", "+short", "+time=2", "+tries=1", name + ".", "A"}), nil)
		require.NoError(t, err)
		require.Equal(t, serviceBindingAddress, strings.TrimSpace(answer))
		answer, err = other.runOnLease(ctx, argv([]string{"/usr/bin/dscacheutil", "-q", "host", "-a", "name", name}), nil)
		require.NoError(t, err)
		require.Contains(t, answer, "ip_address: "+serviceBindingAddress)
		type result struct {
			body string
			err  error
		}
		output := make(chan result, 1)
		go func() {
			body, err := other.runOnLease(ctx, "/usr/bin/curl --noproxy '*' -fsS -m 10 http://"+host+"/", nil)
			output <- result{body, err}
		}()
		event, err := otherEvents.Recv()
		require.NoError(t, err)
		require.Equal(t, name, event.Alias)
		require.Equal(t, uint32(4242), event.Port)
		require.NoError(t, answerMacServiceRequest(ctx, client, other.id, event.Id, host, "second lease"))
		got := <-output
		require.NoError(t, got.err)
		require.Equal(t, "second lease", got.body)
	}
	checkOther()
	_, err = other.runOnLease(ctx, "! /usr/bin/nc -z -w 2 dagger-service-one 4242", nil)
	require.NoError(t, err)
	held := make(chan error, 1)
	go func() {
		script := `use IO::Socket::INET;
my $socket = IO::Socket::INET->new(PeerAddr => 'dagger-service-one', PeerPort => $ARGV[0]) or die $!;
$SIG{PIPE} = 'IGNORE';
syswrite($socket, 'ready') == 5 or die 'write readiness';
my $size = sysread($socket, my $data, 1);
die 'expected a half-close' unless defined($size) && $size == 0;
syswrite($socket, 'half-closed') == 11 or die 'write after half-close';
for (1 .. 100) {
    exit 0 unless syswrite($socket, 'x');
    select(undef, undef, undef, 0.1);
}
die 'service relay left the guest socket open';`
		_, err := g.runOnLease(eventsCtx, argv([]string{"/usr/bin/perl", "-e", script, strconv.Itoa(int(relay.endpoints[0].FrontendPorts[0]))}), nil)
		held <- err
	}()
	event, err := events.Recv()
	require.NoError(t, err)
	stream, err := client.ServiceConnect(metadata.AppendToOutgoingContext(eventsCtx, ServiceLeaseHeader, g.id, ServiceConnectionHeader, event.Id))
	require.NoError(t, err)
	requireMacServicePrefix(t, stream, "ready")
	require.NoError(t, stream.CloseSend())
	requireMacServicePrefix(t, stream, "half-closed")
	require.NoError(t, relay.stop())
	require.NoError(t, <-held)
	cancelEvents()

	checkOther()
	answer, err := other.runOnLease(ctx, "/usr/bin/dig +short +time=2 +tries=1 content-id. A", nil)
	require.NoError(t, err)
	require.Empty(t, answer)
	require.NoError(t, otherRelay.stop())
	require.Equal(t, originalResolvers, readResolvers())
	_, err = g.runOnLease(ctx, "! /usr/bin/grep -F dagger-mac-service: /private/etc/hosts && ! /sbin/ifconfig lo0 | /usr/bin/grep -F 127.77. && ! /bin/test -e /private/var/db/dagger-service-dns.json", nil)
	require.NoError(t, err)
}

func requireMacServicePrefix(t *testing.T, stream Machines_ServiceConnectClient, prefix string) {
	t.Helper()
	var data strings.Builder
	for data.Len() < len(prefix) {
		frame, err := stream.Recv()
		require.NoError(t, err)
		require.False(t, frame.Eof)
		data.Write(frame.Data)
	}
	require.True(t, strings.HasPrefix(data.String(), prefix))
}

func answerMacServiceRequest(ctx context.Context, client MachinesClient, lease, id, name, alias string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stream, err := client.ServiceConnect(metadata.AppendToOutgoingContext(ctx, ServiceLeaseHeader, lease, ServiceConnectionHeader, id))
	if err != nil {
		return err
	}
	if _, err := stream.Header(); err != nil {
		return err
	}
	var request strings.Builder
	for !strings.Contains(request.String(), "\r\n\r\n") {
		if request.Len() > 4096 {
			return errors.New("unexpected Mac service request length")
		}
		frame, err := stream.Recv()
		if err != nil {
			return err
		}
		request.Write(frame.Data)
	}
	if !strings.Contains(request.String(), "Host: "+name+"\r\n") {
		return errors.New("unexpected Mac service host header")
	}
	response := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(alias), alias)
	if err := stream.Send(&Bytes{Data: []byte(response)}); err != nil {
		return err
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	for {
		if _, err := stream.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
