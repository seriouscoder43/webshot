package egress

import (
	"encoding/binary"
	"net/netip"
)

// translatedIPv6 covers address forms that can route via embedded IPv4 values.
var translatedIPv6 = []netip.Prefix{
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("2001::/32"),
}

func publicIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}

	if ip.Is4() {
		b := ip.As4()

		switch b[0] {
		case 0, 10, 127:
			return false
		case 100:
			return b[1]&0xc0 != 0x40 // 100.64.0.0/10
		case 169:
			return b[1] != 254 // 169.254.0.0/16
		case 172:
			return b[1]&0xf0 != 16 // 172.16.0.0/12
		case 192:
			return b[1] != 168 // 192.168.0.0/16
		case 198:
			return b[1]&0xfe != 18 // 198.18.0.0/15
		}

		return b[0]&0xe0 != 0xe0 // 224.0.0.0/4 and 240.0.0.0/4
	}

	for _, prefix := range translatedIPv6 {
		if prefix.Contains(ip) {
			return false
		}
	}

	b := ip.As16()
	high := binary.BigEndian.Uint64(b[:8])
	low := binary.BigEndian.Uint64(b[8:])
	if high == 0 && (low <= 1 || low>>32 == 0xffff) {
		return false // Unspecified, loopback, and IPv4-mapped addresses.
	}

	return b[0]&0xfe != 0xfc && // fc00::/7
		!(b[0] == 0xfe && b[1]&0xc0 == 0x80) && // fe80::/10
		b[0] != 0xff // ff00::/8
}
