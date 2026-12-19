package egress

import (
	"net/netip"
	"testing"
)

func TestEgressAddressPolicy(t *testing.T) {
	for _, raw := range []string{
		"0.0.0.0",
		"127.0.0.1",
		"10.1.2.3",
		"172.16.0.1",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"198.18.0.1",
		"224.1.1.1",
		"255.255.255.255",
		"::",
		"::1",
		"::ffff:8.8.8.8",
		"fe80::1",
		"fe80::1%eth0",
		"fc00::1",
		"ff02::1",
	} {
		if publicIP(netip.MustParseAddr(raw)) {
			t.Errorf("private address allowed: %s", raw)
		}
	}

	for _, raw := range []string{
		"1.1.1.1",
		"8.8.8.8",
		"2606:4700:4700::1111",
	} {
		if !publicIP(netip.MustParseAddr(raw)) {
			t.Errorf("public address blocked: %s", raw)
		}
	}
}

// Keep an independent list of blocked prefixes to check that egressd denies
// every address in these ranges. Its checks for translated IPv6 are stricter.
var egressPolicyPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("::ffff:0:0/96"),
	netip.MustParsePrefix("ff00::/8"),
}

func prefixPolicy(ip netip.Addr) bool {
	for _, prefix := range egressPolicyPrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}

	return ip.IsValid()
}

func TestEgressPreservesExistingDenials(t *testing.T) {
	check := func(ip netip.Addr) {
		t.Helper()

		if got, want := publicIP(ip), prefixPolicy(ip); got && !want {
			t.Fatalf(
				"policy for %s: got %t, want %t",
				ip,
				got,
				want,
			)
		}
	}
	check(netip.Addr{})

	// Every first/second-octet combination covers both sides of all IPv4 masks.
	// Vary the remaining bits to check exact IPv6 loopback and mapped prefixes.
	for high := range 1 << 16 {
		for _, low := range []uint16{
			0,
			1,
			2,
			0xffff,
		} {
			check(
				netip.AddrFrom4(
					[4]byte{
						byte(high >> 8),
						byte(high),
						byte(low >> 8),
						byte(low),
					},
				),
			)
			b := [16]byte{
				byte(high >> 8),
				byte(high),
			}
			b[14], b[15] = byte(low>>8), byte(low)
			check(netip.AddrFrom16(b))
		}
	}

	for _, raw := range []string{
		"::fffe:ffff:ffff",
		"::ffff:0:0",
		"::ffff:255.255.255.255",
		"::1:0:0:0",
		"fe7f:ffff:ffff:ffff:ffff:ffff:ffff:ffff",
		"fe80::",
		"febf:ffff:ffff:ffff:ffff:ffff:ffff:ffff",
		"fec0::",
		"fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff",
		"fe00::",
	} {
		check(netip.MustParseAddr(raw))
	}
}

var benchmarkAllowed bool

func BenchmarkEgressPolicy(b *testing.B) {
	ips := []netip.Addr{
		netip.MustParseAddr("8.8.8.8"),
		netip.MustParseAddr("172.31.255.255"),
		netip.MustParseAddr("2606:4700:4700::1111"),
		netip.MustParseAddr("fe80::1"),
	}

	for _, implementation := range []struct {
		name  string
		check func(netip.Addr) bool
	}{
		{
			"bits",
			publicIP,
		},
		{
			"prefixes",
			prefixPolicy,
		},
	} {
		b.Run(
			implementation.name,
			func(b *testing.B) {
				for b.Loop() {
					for _, ip := range ips {
						benchmarkAllowed = implementation.check(ip)
					}
				}
			},
		)
	}
}

func TestTranslatedPrivateDestinationsDenied(t *testing.T) {
	for _, raw := range []string{
		"64:ff9b::a00:1",
		"64:ff9b:1::c0a8:1",
		"2002:7f00:1::1",
		"2001::1",
	} {
		if publicIP(netip.MustParseAddr(raw)) {
			t.Errorf("translated destination allowed: %s", raw)
		}
	}
}
