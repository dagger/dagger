package network

import (
	"fmt"
	"net"
)

// A Subnet is an address on one of this host's interfaces, with its mask.
type Subnet struct {
	Interface string
	Addr      *net.IPNet
}

// AttachedSubnets returns the subnets on this host's interfaces, but loopback
// and bridge, the engine's own.
func AttachedSubnets(bridge string) ([]Subnet, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list interfaces: %w", err)
	}
	var attached []Subnet
	for _, iface := range ifaces {
		if iface.Name == bridge || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, fmt.Errorf("addresses of %s: %w", iface.Name, err)
		}
		for _, addr := range addrs {
			if ipNet, ok := addr.(*net.IPNet); ok {
				attached = append(attached, Subnet{Interface: iface.Name, Addr: ipNet})
			}
		}
	}
	return attached, nil
}

// Overlap returns the first of attached that overlaps n, and false when none
// does.
func Overlap(n *net.IPNet, attached []Subnet) (Subnet, bool) {
	for _, s := range attached {
		if n.Contains(s.Addr.IP) || s.Addr.Contains(n.IP) {
			return s, true
		}
	}
	return Subnet{}, false
}

// privateBlocks are IPv4's private address blocks (RFC 1918).
var privateBlocks = []*net.IPNet{
	{IP: net.IPv4(10, 0, 0, 0).To4(), Mask: net.CIDRMask(8, 32)},
	{IP: net.IPv4(172, 16, 0, 0).To4(), Mask: net.CIDRMask(12, 32)},
	{IP: net.IPv4(192, 168, 0, 0).To4(), Mask: net.CIDRMask(16, 32)},
}

// FreeCIDR returns the first range of want's size that overlaps none of
// attached, starting at want and wrapping round inside the private block that
// holds it. It returns false when every such range overlaps one, or want is in
// no private block.
func FreeCIDR(want *net.IPNet, attached []Subnet) (*net.IPNet, bool) {
	ip4 := want.IP.To4()
	if ip4 == nil {
		return nil, false
	}
	var block *net.IPNet
	for _, b := range privateBlocks {
		if b.Contains(ip4) && maskSize(want) >= maskSize(b) {
			block = b
			break
		}
	}
	if block == nil {
		return nil, false
	}
	size := uint32(1) << (32 - maskSize(want))
	first := toUint32(block.IP)
	count := uint32(1) << (maskSize(want) - maskSize(block))
	start := (toUint32(ip4) - first) / size
	for i := range count {
		base := first + (start+i)%count*size
		candidate := &net.IPNet{
			IP:   net.IPv4(byte(base>>24), byte(base>>16), byte(base>>8), byte(base)).To4(),
			Mask: want.Mask,
		}
		if _, overlaps := Overlap(candidate, attached); !overlaps {
			return candidate, true
		}
	}
	return nil, false
}

func maskSize(n *net.IPNet) int {
	ones, _ := n.Mask.Size()
	return ones
}

func toUint32(ip net.IP) uint32 {
	ip4 := ip.To4()
	return uint32(ip4[0])<<24 | uint32(ip4[1])<<16 | uint32(ip4[2])<<8 | uint32(ip4[3])
}
