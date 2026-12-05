package cfroute

import (
	"math/rand"
	"net/netip"
	"testing"
)

func TestSampleIPsAndIsCloudflareIP(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	ips := SampleIPs(nil, 50, rng)
	if len(ips) != 50 {
		t.Fatalf("SampleIPs returned %d IPs, want 50", len(ips))
	}
	for _, s := range ips {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			t.Fatalf("invalid IP %q: %v", s, err)
		}
		if !IsCloudflareIP(addr) {
			t.Fatalf("sampled IP %s not recognized as Cloudflare IP", s)
		}
	}

	if IsCloudflareIP(netip.MustParseAddr("8.8.8.8")) {
		t.Fatalf("8.8.8.8 should not be a Cloudflare IP")
	}
}
