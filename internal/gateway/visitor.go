package gateway

import (
	"net"
	"strings"
)

// visitorIPv6Block is the part of an IPv6 address one visitor holds whole:
// a household, an office or a rented server is given a /64 at least, and
// picks any address in it for each connection. Counting each address apart
// would give whoever holds one block 2^64 budgets of sign-in attempts, and
// spread their failed sign-ins over as many addresses in the alerts.
const visitorIPv6Block = 64

// visitorOf is who an address counts as in the per-address limits and the
// alerts: an IPv4 address itself (an IPv4 address written as IPv6 too), the
// /64 block of an IPv6 address, written as "2001:db8:1:2::/64". Anything
// that is not an address is kept as it is.
func visitorOf(address string) string {
	address = strings.TrimSpace(address)
	ip := net.ParseIP(address)
	if ip == nil {
		return address
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	block := &net.IPNet{IP: ip.Mask(net.CIDRMask(visitorIPv6Block, 128)), Mask: net.CIDRMask(visitorIPv6Block, 128)}
	return block.String()
}
