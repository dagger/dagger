package main

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

// serveDNS answers A queries on a local UDP port with answer's addresses for
// the queried name, or NXDOMAIN when answer returns none. It records every
// name it is asked.
func serveDNS(t *testing.T, answer func() []net.IP) (addr string, asked func() []string) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { pc.Close() })
	var mu sync.Mutex
	var names []string
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var p dnsmessage.Parser
			h, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			mu.Lock()
			names = append(names, q.Name.String())
			mu.Unlock()
			ips := answer()
			rcode := dnsmessage.RCodeSuccess
			if len(ips) == 0 {
				rcode = dnsmessage.RCodeNameError
			}
			b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true, Authoritative: true, RCode: rcode})
			_ = b.StartQuestions()
			_ = b.Question(q)
			_ = b.StartAnswers()
			if q.Type == dnsmessage.TypeA {
				for _, ip := range ips {
					_ = b.AResource(dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET}, dnsmessage.AResource{A: [4]byte(ip.To4())})
				}
			}
			msg, err := b.Finish()
			if err != nil {
				continue
			}
			_, _ = pc.WriteTo(msg, from)
		}
	}()
	return pc.LocalAddr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), names...)
	}
}

// A server that has not loaded the new entry yet answers NXDOMAIN, as
// dnsmasq does when it answers a query before the reload its SIGHUP queued.
// The wait returns only once the server answers with the new address.
func TestWaitResolvesWaitsForReload(t *testing.T) {
	newIP := net.ParseIP("10.87.0.9")
	var loaded atomic.Bool
	addr, asked := serveDNS(t, func() []net.IP {
		if loaded.Load() {
			return []net.IP{newIP}
		}
		return nil
	})
	time.AfterFunc(200*time.Millisecond, func() { loaded.Store(true) })

	require.NoError(t, waitResolves(context.Background(), []string{addr}, "web.dagger.local", []net.IP{newIP}, 10*time.Second))
	require.True(t, loaded.Load(), "the wait returned before the server loaded the entry")
	// The name is absolute: no search domain is appended to it.
	require.Contains(t, asked(), "web.dagger.local.")
	require.NotContains(t, asked(), "web.dagger.local.dagger.local.")
}

// A restarted service's name can still have its previous instance's
// address. That answer does not end the wait; the new address does.
func TestWaitResolvesWaitsForNewAddress(t *testing.T) {
	oldIP, newIP := net.ParseIP("10.87.0.5"), net.ParseIP("10.87.0.9")
	var loaded atomic.Bool
	addr, _ := serveDNS(t, func() []net.IP {
		if loaded.Load() {
			return []net.IP{oldIP, newIP}
		}
		return []net.IP{oldIP}
	})
	time.AfterFunc(200*time.Millisecond, func() { loaded.Store(true) })

	require.NoError(t, waitResolves(context.Background(), []string{addr}, "web.dagger.local", []net.IP{newIP}, 10*time.Second))
	require.True(t, loaded.Load(), "the wait returned on the previous instance's address")
}

func TestWaitResolvesTimesOut(t *testing.T) {
	addr, _ := serveDNS(t, func() []net.IP { return nil })
	start := time.Now()
	err := waitResolves(context.Background(), []string{addr}, "web.dagger.local", []net.IP{net.ParseIP("10.87.0.9")}, 200*time.Millisecond)
	require.ErrorContains(t, err, "did not resolve")
	require.Less(t, time.Since(start), 5*time.Second)
}
