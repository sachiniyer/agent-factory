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

// publicAddress reports whether a push may be sent to addr: not loopback,
// private (fc00::/7 includes Tailscale's fd7a:115c:a1e0::/48), link-local,
// unspecified, multicast or one of refusedPrefixes. An IPv6 form that embeds an
// IPv4 address (mapped, compatible, NAT64 64:ff9b::/96, 6to4 2002::/16) is
// judged by the address it embeds.
func publicAddress(addr netip.Addr) bool {
	addr = addr.WithZone("")
	if v4, ok := embeddedIPv4(addr); ok {
		addr = v4
	}
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsUnspecified() ||
		addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() {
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
	nat64   = netip.MustParsePrefix("64:ff9b::/96")
	sixTo4  = netip.MustParsePrefix("2002::/16")
	compat4 = netip.MustParsePrefix("::/96")
)

func embeddedIPv4(addr netip.Addr) (netip.Addr, bool) {
	if addr.Is4In6() {
		return addr.Unmap(), true
	}
	if !addr.Is6() {
		return netip.Addr{}, false
	}
	b := addr.As16()
	switch {
	case nat64.Contains(addr), compat4.Contains(addr):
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
