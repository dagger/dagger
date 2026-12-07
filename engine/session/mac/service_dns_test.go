package mac

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

func testServiceDNSHelper(t *testing.T) (string, string) {
	t.Helper()
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("requires perl")
	}
	if err := exec.CommandContext(t.Context(), perl, "-MIO::Socket::IP", "-e", "1").Run(); err != nil {
		t.Skip("requires perl IO::Socket::IP")
	}
	script := filepath.Join(t.TempDir(), "service-dns.pl")
	require.NoError(t, os.WriteFile(script, []byte(serviceDNSScript), 0600))
	return perl, script
}

func TestMacServiceDNSPreservesSettings(t *testing.T) {
	perl, script := testServiceDNSHelper(t)
	const verify = `
require shift;
my $lease = '127.77.1.1';
my @original = ('192.0.2.53', '2001:db8::53');
die 'did not restore static DNS' unless "@{restored_servers($lease, \@original, undef, $lease)}" eq "@original";
die 'did not restore automatic DNS' unless @{restored_servers($lease, [], undef, $lease)} == 0;
die 'overrode a replacement DNS list' if defined restored_servers($lease, \@original, undef, '192.0.2.54');
die 'overrode automatic DNS' if defined restored_servers($lease, \@original, undef);
die 'lost a new DNS server' unless "@{restored_servers($lease, \@original, undef, $lease, '192.0.2.54')}" eq '192.0.2.54';
my $replacement = '127.77.1.2';
die 'did not switch to the remaining lease DNS' unless "@{restored_servers($lease, \@original, $replacement, $lease, '192.0.2.54')}" eq "$replacement 192.0.2.54";
die 'overrode a replacement DNS list during handoff' if defined restored_servers($lease, \@original, $replacement, '192.0.2.54');

`
	output, err := exec.CommandContext(t.Context(), perl, "-e", verify, script).CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func TestMacServiceDNSResolver(t *testing.T) {
	perl, script := testServiceDNSHelper(t)
	upstream, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upstream.Close() })
	port := upstream.Addr().(*net.TCPAddr).Port
	datagrams, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	require.NoError(t, err)
	t.Cleanup(func() { _ = datagrams.Close() })

	const start = `
require shift;
my $tcp = alias_socket('127.0.0.1', 0, Socket::SOCK_STREAM());
my $udp = alias_socket('127.0.0.1', $tcp->sockport, Socket::SOCK_DGRAM());
print $tcp->sockport, "\n";
my %aliases = map { $_ => '127.0.0.1' } qw(db db.example.test);
run_server($udp, $tcp, sub { $aliases{$_[0]} }, ['127.0.0.1'], $ARGV[0]);
`
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, perl, "-e", start, script, strconv.Itoa(port))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	servicePort, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	addr := "127.0.0.1:" + servicePort[:len(servicePort)-1]

	for _, network := range []string{"udp", "tcp"} {
		for _, name := range []string{"Db.", "db.example.test."} {
			reply := sendServiceDNSQuery(t, network, addr, dnsQuery(t, name, dnsmessage.TypeA))
			require.True(t, reply.Authoritative)
			require.Equal(t, dnsmessage.RCodeSuccess, reply.RCode)
			require.Len(t, reply.Answers, 1)
			require.Zero(t, reply.Answers[0].Header.TTL)
			require.Equal(t, &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}}, reply.Answers[0].Body)

			reply = sendServiceDNSQuery(t, network, addr, dnsQuery(t, name, dnsmessage.TypeAAAA))
			require.True(t, reply.Authoritative)
			require.Equal(t, dnsmessage.RCodeSuccess, reply.RCode)
			require.Empty(t, reply.Answers)
		}
	}

	external := dnsQuery(t, "public.example.test.", dnsmessage.TypeA)
	externalReply := external
	externalReply.Response = true
	externalReply.RecursionAvailable = true
	externalReply.RCode = dnsmessage.RCodeNameError
	requestPacket, err := external.Pack()
	require.NoError(t, err)
	replyPacket, err := externalReply.Pack()
	require.NoError(t, err)
	udpResult, tcpResult := make(chan []byte, 1), make(chan []byte, 1)
	go func() {
		buffer := make([]byte, 65535)
		n, peer, err := datagrams.ReadFrom(buffer)
		if err == nil {
			_, _ = datagrams.WriteTo(replyPacket, peer)
		}
		udpResult <- buffer[:n]
	}()
	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			tcpResult <- nil
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		request, err := readServiceDNSTCP(conn)
		if err == nil {
			_, _ = conn.Write(withServiceDNSFrame(replyPacket))
		}
		tcpResult <- request
	}()
	replies := make([]dnsmessage.Message, 0, 2)
	for _, network := range []string{"udp", "tcp"} {
		replies = append(replies, sendServiceDNSQuery(t, network, addr, external))
	}
	for _, reply := range replies {
		require.Equal(t, dnsmessage.RCodeNameError, reply.RCode)
		require.True(t, reply.RecursionAvailable)
	}
	require.Equal(t, requestPacket, <-udpResult)
	require.Equal(t, requestPacket, <-tcpResult)

	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
	query := dnsQuery(t, "db.", dnsmessage.TypeA)
	alias, err := query.Pack()
	require.NoError(t, err)
	_, err = conn.Write(withServiceDNSFrame(alias))
	require.NoError(t, err)
	_, err = readServiceDNSTCP(conn)
	require.NoError(t, err)
	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	require.NoError(t, cmd.Wait(), "%s", stderr.String())
	_, err = readServiceDNSTCP(conn)
	require.ErrorIs(t, err, io.EOF)
}

func dnsQuery(t *testing.T, name string, recordType dnsmessage.Type) dnsmessage.Message {
	t.Helper()
	qname, err := dnsmessage.NewName(name)
	require.NoError(t, err)
	return dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 53, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: qname, Type: recordType, Class: dnsmessage.ClassINET}},
	}
}

func sendServiceDNSQuery(t *testing.T, network, addr string, query dnsmessage.Message) dnsmessage.Message {
	t.Helper()
	conn, err := net.DialTimeout(network, addr, 2*time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))
	request, err := query.Pack()
	require.NoError(t, err)
	if network == "tcp" {
		request = withServiceDNSFrame(request)
	}
	_, err = conn.Write(request)
	require.NoError(t, err)

	var packet []byte
	if network == "tcp" {
		packet, err = readServiceDNSTCP(conn)
	} else {
		data := make([]byte, 65535)
		var n int
		n, err = conn.Read(data)
		packet = data[:n]
	}
	require.NoError(t, err)
	var reply dnsmessage.Message
	require.NoError(t, reply.Unpack(packet))
	require.Equal(t, query.ID, reply.ID)
	require.Equal(t, query.Questions, reply.Questions)
	require.True(t, reply.Response)
	return reply
}

func withServiceDNSFrame(packet []byte) []byte {
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...)
}

func readServiceDNSTCP(conn net.Conn) ([]byte, error) {
	var size [2]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return nil, err
	}
	packet := make([]byte, binary.BigEndian.Uint16(size[:]))
	_, err := io.ReadFull(conn, packet)
	return packet, err
}
