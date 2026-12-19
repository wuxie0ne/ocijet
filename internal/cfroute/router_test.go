package cfroute

import (
	"math/rand"
	"net/netip"
	"testing"

	"ocijet/internal/config"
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

func TestCachedCandidatesAndDemotion(t *testing.T) {
	dir := t.TempDir()
	cfg := config.CFRouteConfig{Enabled: true, CacheTTLMinutes: 10}
	r := NewRouter(cfg, dir, nil)
	r.saveCache([]Candidate{{IP: "192.0.2.1", SpeedBPS: 100}, {IP: "192.0.2.2", SpeedBPS: 200}})
	cached := NewRouter(cfg, dir, nil)
	if cached.PickIP() != "192.0.2.1" {
		t.Fatal("failed to read cached candidates")
	}
	cached.ReportFailure("192.0.2.1")
	cached.ReportFailure("192.0.2.1")
	for range 3 {
		if cached.PickIP() != "192.0.2.2" {
			t.Fatal("kept demoted IP")
		}
	}
	cached.ReportSpeed("192.0.2.2", 600)
	if got := cached.Candidates()[1].SpeedBPS; got != 300 {
		t.Fatalf("speed=%d", got)
	}
	if err := cached.EnsureReady(t.Context(), "", ""); err != nil {
		t.Fatal(err)
	}
	cfg.Enabled = false
	if NewRouter(cfg, dir, nil).PickIP() != "" {
		t.Fatal("used route when disabled")
	}
}
