package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// resolveTimeout bounds how long ADD waits for dnsmasq to resolve a new name.
const resolveTimeout = 10 * time.Second

// waitResolves queries the DNS servers, each a host:port, until name
// resolves to every address in ips, or timeout passes.
//
// dnsmasq rereads its hosts file only when its main loop reaches the event
// its SIGHUP handler queued, and it can answer a query first. So a lookup
// right after the signal can miss a name that is already in the file. The
// name can also have other addresses, such as those of a service's previous
// instance, so the wait is for the new addresses, not for any answer.
func waitResolves(ctx context.Context, servers []string, name string, ips []net.IP, timeout time.Duration) error {
	if len(servers) == 0 {
		return errors.New("no DNS server to query")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if !strings.HasSuffix(name, ".") {
		name += "."
	}
	var lastErr error
	delay := 2 * time.Millisecond
	var qtypes []dnsmessage.Type
	if slices.ContainsFunc(ips, func(ip net.IP) bool { return ip.To4() != nil }) {
		qtypes = append(qtypes, dnsmessage.TypeA)
	}
	if slices.ContainsFunc(ips, func(ip net.IP) bool { return ip.To4() == nil }) {
		qtypes = append(qtypes, dnsmessage.TypeAAAA)
	}
	for {
		for _, server := range servers {
			var got []net.IP
			var err error
			for _, qtype := range qtypes {
				var answered []net.IP
				answered, err = lookupAt(ctx, server, name, qtype)
				if err != nil {
					break
				}
				got = append(got, answered...)
			}
			if err == nil && containsAll(got, ips) {
				return nil
			}
			if err == nil {
				err = fmt.Errorf("%s resolves to %v", name, got)
			}
			lastErr = fmt.Errorf("%s: %w", server, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not resolve to %v within %s: %w", name, ips, timeout, lastErr)
		case <-time.After(delay):
		}
		delay = min(2*delay, 50*time.Millisecond)
	}
}

// lookupAt sends one query of type qtype for name to the DNS server at
// server, over UDP, and returns the addresses it answers. It reads neither
// the system's hosts file nor its resolver configuration, so the answer is
// that server's alone.
func lookupAt(ctx context.Context, server, name string, qtype dnsmessage.Type) ([]net.IP, error) {
	qname, err := dnsmessage.NewName(name)
	if err != nil {
		return nil, err
	}
	//nolint:gosec // the ID only matches dnsmasq's reply to this query, so it needs no strong randomness
	id := uint16(rand.Uint32())
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, RecursionDesired: true})
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(dnsmessage.Question{Name: qname, Type: qtype, Class: dnsmessage.ClassINET}); err != nil {
		return nil, err
	}
	query, err := b.Finish()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "udp", server)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	buf := make([]byte, 1500)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return nil, err
		}
		var p dnsmessage.Parser
		h, err := p.Start(buf[:n])
		if err != nil || h.ID != id || !h.Response {
			continue // not the answer to this query
		}
		if h.RCode != dnsmessage.RCodeSuccess {
			return nil, fmt.Errorf("%s: %s", name, h.RCode)
		}
		if err := p.SkipAllQuestions(); err != nil {
			return nil, err
		}
		var ips []net.IP
		for {
			rh, err := p.AnswerHeader()
			if errors.Is(err, dnsmessage.ErrSectionDone) {
				return ips, nil
			}
			if err != nil {
				return nil, err
			}
			switch rh.Type {
			case dnsmessage.TypeA:
				r, err := p.AResource()
				if err != nil {
					return nil, err
				}
				ips = append(ips, net.IP(r.A[:]))
			case dnsmessage.TypeAAAA:
				r, err := p.AAAAResource()
				if err != nil {
					return nil, err
				}
				ips = append(ips, net.IP(r.AAAA[:]))
			default:
				if err := p.SkipAnswer(); err != nil {
					return nil, err
				}
			}
		}
	}
}

func containsAll(got, want []net.IP) bool {
	for _, ip := range want {
		if !slices.ContainsFunc(got, ip.Equal) {
			return false
		}
	}
	return true
}
