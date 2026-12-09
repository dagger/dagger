package network

import (
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func attachedSubnets(t *testing.T, addrs ...string) []Subnet {
	t.Helper()
	var attached []Subnet
	for i, a := range addrs {
		ip, ipNet, err := net.ParseCIDR(a)
		require.NoError(t, err)
		ipNet.IP = ip // an interface's address, not its network's
		attached = append(attached, Subnet{Interface: fmt.Sprintf("eth%d", i), Addr: ipNet})
	}
	return attached
}

func TestFreeCIDR(t *testing.T) {
	for _, tc := range []struct {
		want     string
		attached []string
		free     string // "" when there is none
	}{
		{"10.87.0.0/16", []string{"172.17.0.2/16"}, "10.87.0.0/16"},
		{"10.91.0.0/16", []string{"10.91.0.7/16"}, "10.92.0.0/16"},
		{"10.91.0.0/16", []string{"10.91.0.7/16", "10.92.3.4/24"}, "10.93.0.0/16"},
		{"10.89.3.0/24", []string{"10.89.0.5/16"}, "10.90.0.0/24"},
		{"10.89.3.0/24", []string{"10.89.3.9/24"}, "10.89.4.0/24"},
		// It wraps round to the start of its private block, and never leaves it.
		{"10.255.0.0/16", []string{"10.255.0.1/16"}, "10.0.0.0/16"},
		{"10.255.0.0/16", []string{"10.255.0.1/16", "10.0.0.1/16"}, "10.1.0.0/16"},
		{"172.31.0.0/16", []string{"172.31.0.1/16"}, "172.16.0.0/16"},
		{"192.168.255.0/24", []string{"192.168.255.1/24"}, "192.168.0.0/24"},
		{"10.0.0.0/16", []string{"10.0.0.0/8"}, ""},
		{"10.0.0.0/8", []string{"10.1.2.3/24"}, ""},
		// Outside a private block, it doesn't choose.
		{"11.0.0.0/16", []string{"11.0.0.1/16"}, ""},
		{"10.0.0.0/7", []string{"10.0.0.1/16"}, ""},
	} {
		_, want, err := net.ParseCIDR(tc.want)
		require.NoError(t, err)
		free, ok := FreeCIDR(want, attachedSubnets(t, tc.attached...))
		if tc.free == "" {
			require.False(t, ok, "%s with %v attached: %s", tc.want, tc.attached, free)
			continue
		}
		require.True(t, ok, "%s with %v attached", tc.want, tc.attached)
		require.Equal(t, tc.free, free.String(), "%s with %v attached", tc.want, tc.attached)
	}
}

func TestOverlap(t *testing.T) {
	attached := attachedSubnets(t, "172.17.0.2/16", "10.87.4.5/24")
	for cidr, iface := range map[string]string{
		"10.87.0.0/16":  "eth1", // holds the address
		"10.87.4.64/28": "eth1", // inside the subnet
		"172.0.0.0/8":   "eth0",
		"10.88.0.0/16":  "",
	} {
		_, n, err := net.ParseCIDR(cidr)
		require.NoError(t, err)
		overlap, ok := Overlap(n, attached)
		require.Equal(t, iface != "", ok, cidr)
		require.Equal(t, iface, overlap.Interface, cidr)
	}
}

func TestBridgeFromCIDR(t *testing.T) {
	for cidr, bridge := range map[string]string{
		"10.87.0.0/16":   "10.87.0.1",
		"10.89.3.0/24":   "10.89.3.1",
		"10.87.0.128/25": "10.87.0.129",
	} {
		got, err := BridgeFromCIDR(cidr)
		require.NoError(t, err)
		require.Equal(t, bridge, got.String(), cidr)
	}
}
