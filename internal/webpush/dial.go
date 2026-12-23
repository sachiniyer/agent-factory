package webpush

import (
	"errors"
	"net"
	"net/netip"
	"syscall"
)

// errRefusedAddress is what a refused dial reports. It never names the address.
var errRefusedAddress = errors.New("webpush: refused address")

var refusedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT, and Tailscale's tailnet addresses
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// publicAddress reports whether a push may be sent to addr.
//
// IPv4: not loopback, private, link-local, unspecified, multicast or one of
// refusedPrefixes (CGNAT and the tailnet among them).
//
// IPv6: only global unicast, 2000::/3, minus refusedV6 — an allowlist, so
// site-local fec0::/10, ULA (the tailnet's fd7a:115c:a1e0::/48), SIIT
// ::ffff:0:0:0/96, local-use NAT64 64:ff9b:1::/48 and IPv4-compatible forms
// all fall outside it. Two forms that embed an IPv4 address are judged by
// that address: IPv4-mapped and the well-known NAT64 prefix 64:ff9b::/96 (an
// IPv6-only network reaches IPv4 push services through it), and 6to4.
func publicAddress(addr netip.Addr) bool {
	addr = addr.WithZone("")
	if addr.Is4In6() || nat64.Contains(addr) {
		v4, _ := embeddedIPv4(addr)
		return publicIPv4(v4)
	}
	if addr.Is4() {
		return publicIPv4(addr)
	}
	if !addr.IsValid() || !globalUnicast6.Contains(addr) {
		return false
	}
	for _, p := range refusedV6 {
		if p.Contains(addr) {
			return false
		}
	}
	if sixTo4.Contains(addr) {
		v4, _ := embeddedIPv4(addr)
		return publicIPv4(v4)
	}
	return true
}

func publicIPv4(addr netip.Addr) bool {
	if !addr.Is4() || addr.IsLoopback() || addr.IsPrivate() || addr.IsUnspecified() ||
		addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return false
	}
	for _, p := range refusedPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

var (
	nat64          = netip.MustParsePrefix("64:ff9b::/96")
	sixTo4         = netip.MustParsePrefix("2002::/16")
	globalUnicast6 = netip.MustParsePrefix("2000::/3")
	refusedV6      = []netip.Prefix{
		netip.MustParsePrefix("2001::/32"),     // Teredo: an IPv4 address in disguise
		netip.MustParsePrefix("2001:db8::/32"), // documentation
		netip.MustParsePrefix("2001:10::/28"),  // ORCHID
		netip.MustParsePrefix("2001:20::/28"),  // ORCHIDv2
	}
)

func embeddedIPv4(addr netip.Addr) (netip.Addr, bool) {
	if addr.Is4In6() {
		return addr.Unmap(), true
	}
	b := addr.As16()
	switch {
	case nat64.Contains(addr):
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
	case sixTo4.Contains(addr):
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), true
	}
	return netip.Addr{}, false
}

// guardDial is a net.Dialer Control: it judges the address actually being
// dialled, after DNS, so a name that resolves inward is refused too.
func guardDial(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errRefusedAddress
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !publicAddress(addr) {
		return errRefusedAddress
	}
	return nil
}
