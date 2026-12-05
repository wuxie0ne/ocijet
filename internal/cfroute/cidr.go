package cfroute

import (
	"encoding/binary"
	"math/rand"
	"net/netip"
)

// DefaultIPv4CIDRs are Cloudflare's official public IPv4 Anycast ranges.
var DefaultIPv4CIDRs = []string{
	"173.245.48.0/20",
	"103.21.244.0/22",
	"103.22.200.0/22",
	"103.31.4.0/22",
	"141.101.64.0/18",
	"108.162.192.0/18",
	"190.93.240.0/20",
	"188.114.96.0/20",
	"197.234.240.0/22",
	"198.41.128.0/17",
	"162.158.0.0/15",
	"104.16.0.0/13",
	"104.24.0.0/14",
	"172.64.0.0/13",
	"131.0.72.0/22",
}

var parsedDefaultPrefixes []netip.Prefix

func init() {
	for _, s := range DefaultIPv4CIDRs {
		if p, err := netip.ParsePrefix(s); err == nil {
			parsedDefaultPrefixes = append(parsedDefaultPrefixes, p)
		}
	}
}

// IsCloudflareIP reports whether ip belongs to Cloudflare's official IPv4 CIDR ranges.
func IsCloudflareIP(ip netip.Addr) bool {
	if !ip.Is4() {
		return false
	}
	for _, p := range parsedDefaultPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// SampleIPs randomly samples up to count unique IPv4 addresses across the given CIDRs.
func SampleIPs(cidrs []string, count int, rng *rand.Rand) []string {
	if count <= 0 {
		return nil
	}
	var prefixes []netip.Prefix
	if len(cidrs) == 0 {
		prefixes = parsedDefaultPrefixes
	} else {
		for _, c := range cidrs {
			if p, err := netip.ParsePrefix(c); err == nil && p.Addr().Is4() {
				prefixes = append(prefixes, p)
			}
		}
		if len(prefixes) == 0 {
			prefixes = parsedDefaultPrefixes
		}
	}

	seen := make(map[string]struct{}, count)
	out := make([]string, 0, count)
	maxAttempts := count * 6

	for attempts := 0; len(out) < count && attempts < maxAttempts; attempts++ {
		p := prefixes[rng.Intn(len(prefixes))]
		ip := randomIPInPrefix(p, rng)
		s := ip.String()
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func randomIPInPrefix(p netip.Prefix, rng *rand.Rand) netip.Addr {
	p = p.Masked()
	base4 := p.Addr().As4()
	base := binary.BigEndian.Uint32(base4[:])
	hostBits := 32 - p.Bits()
	if hostBits <= 0 {
		return p.Addr()
	}
	var offset uint32
	if hostBits >= 32 {
		offset = rng.Uint32()
	} else {
		span := uint32(1) << hostBits
		if span > 2 {
			// Avoid network (.0) and broadcast (.255) addresses
			offset = 1 + uint32(rng.Int63n(int64(span-2)))
		} else {
			offset = uint32(rng.Intn(int(span)))
		}
	}
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], base+offset)
	return netip.AddrFrom4(b)
}
