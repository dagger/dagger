package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"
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
		// Absolute, so that no search domain applies.
		name += "."
	}
	var lastErr error
	delay := 2 * time.Millisecond
	for {
		for _, server := range servers {
			got, err := lookupAt(ctx, server, name)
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

// lookupAt resolves name with the DNS server at server alone, never the
// system's resolvers.
func lookupAt(ctx context.Context, server, name string) ([]net.IP, error) {
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, server)
		},
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	addrs, err := r.LookupIPAddr(ctx, name)
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP)
	}
	return ips, nil
}

func containsAll(got, want []net.IP) bool {
	for _, ip := range want {
		if !slices.ContainsFunc(got, ip.Equal) {
			return false
		}
	}
	return true
}
