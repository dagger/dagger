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
	require.NoError(t, validateServiceBindings(&LeaseRequest{PrivateMachine: true, ServiceBindings: []*ServiceBinding{binding}}))
	grouped := &ServiceBinding{Alias: "Service", Names: []string{"service", "other-alias", "content-id", "content-id.scope.dagger.local"}, Ports: []uint32{80}}
	require.NoError(t, validateServiceBindings(&LeaseRequest{PrivateMachine: true, ServiceBindings: []*ServiceBinding{grouped}}))
	for _, lease := range []*LeaseRequest{
		{ServiceBindings: []*ServiceBinding{binding}},
		{PrivateMachine: true, Affinity: "tenant", ServiceBindings: []*ServiceBinding{binding}},
		{PrivateMachine: true, ServiceBindings: []*ServiceBinding{binding, {Alias: "SERVICE", Ports: []uint32{443}}}},
		{PrivateMachine: true, ServiceBindings: []*ServiceBinding{{Alias: "service", Ports: []uint32{0}}}},
		{PrivateMachine: true, ServiceBindings: []*ServiceBinding{{Alias: "service", Ports: []uint32{65536}}}},
		{PrivateMachine: true, ServiceBindings: []*ServiceBinding{{Alias: "service", Ports: []uint32{80, 80}}}},
		{PrivateMachine: true, ServiceBindings: []*ServiceBinding{{Alias: "service", Names: []string{"someone-else"}, Ports: []uint32{80}}}},
		{PrivateMachine: true, ServiceBindings: []*ServiceBinding{{Alias: "service", Names: []string{"service", "SERVICE"}, Ports: []uint32{80}}}},
		{PrivateMachine: true, ServiceBindings: []*ServiceBinding{grouped, {Alias: "CONTENT-ID.SCOPE.DAGGER.LOCAL", Ports: []uint32{443}}}},
		{PrivateMachine: true, ServiceBindings: []*ServiceBinding{{Alias: "service", Names: []string{"service", "db..internal"}, Ports: []uint32{80}}}},
	} {
		require.Equal(t, codes.InvalidArgument, status.Code(validateServiceBindings(lease)))
	}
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
		{Alias: "dagger-service-one", Names: []string{"dagger-service-one", "alternate-alias", "content-id", "content-id.scope.dagger.local"}, Ports: []uint32{80}},
		{Alias: "dagger-service-two", Ports: []uint32{80}},
	}
	relay, err := g.startServiceRelay(ctx, bindings, false, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, relay.stop()) })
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
			require.Equal(t, serviceBindingAddress(i), strings.TrimSpace(answer), name)
			if name == binding.Alias {
				answer, err = g.runOnLease(ctx, argv([]string{"/usr/bin/dig", "+tcp", "+short", "+time=2", "+tries=1", name + ".", "A"}), nil)
				require.NoError(t, err)
				require.Equal(t, serviceBindingAddress(i), strings.TrimSpace(answer), name)
			}
			result := make(chan struct {
				body string
				err  error
			}, 1)
			go func() {
				body, err := g.runOnLease(ctx, "/usr/bin/curl --noproxy '*' -fsS -m 10 http://"+name+"/", nil)
				result <- struct {
					body string
					err  error
				}{body, err}
			}()
			connection, err := events.Recv()
			require.NoError(t, err)
			require.Equal(t, binding.Alias, connection.Alias)
			require.Equal(t, uint32(80), connection.Port)
			require.NoError(t, answerMacServiceRequest(ctx, client, g.id, connection.Id, name, binding.Alias))
			got := <-result
			require.NoError(t, got.err)
			require.Equal(t, binding.Alias, got.body)
		}
	}
	held := make(chan error, 1)
	go func() {
		script := `use IO::Socket::INET;
my $socket = IO::Socket::INET->new(PeerAddr => 'dagger-service-one', PeerPort => 80) or die $!;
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
		_, err := g.runOnLease(eventsCtx, argv([]string{"/usr/bin/perl", "-e", script}), nil)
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
	require.NoError(t, g.removeServiceBindings(ctx, bindings, false))
	require.Equal(t, originalResolvers, readResolvers())
	_, err = g.runOnLease(ctx, "! /usr/bin/grep -F dagger-mac-service: /private/etc/hosts && ! /sbin/ifconfig lo0 | /usr/bin/grep -F 127.77.", nil)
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
