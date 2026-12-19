package cfroute

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"ocijet/internal/atomicfile"
	"ocijet/internal/buildinfo"
	"ocijet/internal/config"
)

// Candidate represents a probed Cloudflare edge IP and its measured metrics.
type Candidate struct {
	IP          string    `json:"ip"`
	RTTMs       int64     `json:"rtt_ms"`
	SpeedBPS    int64     `json:"speed_bps"`
	Failures    int       `json:"failures"`
	CheckedAt   time.Time `json:"checked_at"`
	DemotedTill time.Time `json:"-"`
}

type cacheFile struct {
	UpdatedAt  time.Time   `json:"updated_at"`
	Candidates []Candidate `json:"candidates"`
}

// Router manages Cloudflare Anycast IP selection, caching, and passive demotion.
type Router struct {
	cfg       config.CFRouteConfig
	cachePath string
	logf      func(format string, args ...any)

	mu         sync.RWMutex
	candidates []Candidate
	rrIdx      int
	probing    bool
}

// NewRouter creates a Cloudflare IP router and loads any fresh cached IPs.
func NewRouter(cfg config.CFRouteConfig, cacheDir string, logf func(string, ...any)) *Router {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	r := &Router{
		cfg:       cfg,
		cachePath: filepath.Join(cacheDir, "cf_ips.json"),
		logf:      logf,
	}
	r.loadCache()
	return r
}

// Enabled reports whether CF IP routing is active.
func (r *Router) Enabled() bool {
	return r != nil && r.cfg.Enabled
}

// Candidates returns a snapshot of current active candidates.
func (r *Router) Candidates() []Candidate {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Candidate, len(r.candidates))
	copy(out, r.candidates)
	return out
}

// EnsureReady makes sure we have at least one fresh optimized IP, probing if cache is empty/stale.
func (r *Router) EnsureReady(ctx context.Context, probeHost, testURL string) error {
	if !r.Enabled() {
		return nil
	}
	if r.PickIP() != "" {
		return nil
	}
	_, err := r.Probe(ctx, probeHost, testURL)
	return err
}

// PickIP selects an active, non-demoted Cloudflare IP using round-robin over Top-K.
func (r *Router) PickIP() string {
	if !r.Enabled() {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.candidates) == 0 {
		return ""
	}
	now := time.Now()
	for i := 0; i < len(r.candidates); i++ {
		idx := (r.rrIdx + i) % len(r.candidates)
		c := r.candidates[idx]
		if c.DemotedTill.IsZero() || now.After(c.DemotedTill) {
			r.rrIdx = (idx + 1) % len(r.candidates)
			return c.IP
		}
	}
	return ""
}

// ReportFailure records a transport error for an IP and demotes it temporarily after repeated errors.
func (r *Router) ReportFailure(ip string) {
	if !r.Enabled() || ip == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.candidates {
		if r.candidates[i].IP == ip {
			r.candidates[i].Failures++
			if r.candidates[i].Failures >= 2 {
				r.candidates[i].DemotedTill = time.Now().Add(2 * time.Minute)
			}
			return
		}
	}
}

// ReportSpeed updates passive speed observation for an IP; demotes severely degraded IPs.
func (r *Router) ReportSpeed(ip string, speedBPS int64) {
	if !r.Enabled() || ip == "" || speedBPS <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.candidates {
		if r.candidates[i].IP == ip {
			if r.candidates[i].SpeedBPS == 0 {
				r.candidates[i].SpeedBPS = speedBPS
			} else {
				// EWMA smoothing
				r.candidates[i].SpeedBPS = (r.candidates[i].SpeedBPS*3 + speedBPS) / 4
			}
			r.candidates[i].Failures = 0
			return
		}
	}
}

// Probe executes a two-stage Cloudflare IP optimization:
// Stage 1: sample IPs from Cloudflare CIDRs and measure concurrent TCP+TLS RTT.
// Stage 2: verify top RTT candidates with an actual HTTPS download/trace request.
func (r *Router) Probe(ctx context.Context, probeHost, testURL string) ([]Candidate, error) {
	if !r.Enabled() {
		return nil, nil
	}

	r.mu.Lock()
	if r.probing {
		r.mu.Unlock()
		return r.Candidates(), nil
	}
	r.probing = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.probing = false
		r.mu.Unlock()
	}()

	if testURL == "" {
		testURL = r.cfg.TestURL
	}
	if testURL == "" {
		testURL = "https://speed.cloudflare.com/__down?bytes=524288"
	}
	if probeHost == "" {
		if u, err := url.Parse(testURL); err == nil && u.Hostname() != "" {
			probeHost = u.Hostname()
		} else {
			probeHost = "speed.cloudflare.com"
		}
	}

	sampleCount := r.cfg.SampleCount
	if sampleCount <= 0 {
		sampleCount = 40
	}
	concurrency := r.cfg.ProbeConcurrency
	if concurrency <= 0 {
		concurrency = 20
	}
	dialTimeout := time.Duration(r.cfg.DialTimeoutMs) * time.Millisecond
	if dialTimeout <= 0 {
		dialTimeout = 1500 * time.Millisecond
	}
	topK := r.cfg.TopK
	if topK <= 0 {
		topK = 3
	}

	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	ips := SampleIPs(r.cfg.CustomCIDRs, sampleCount, rng)
	r.logf("[cfroute] stage 1: probing %d sampled Cloudflare IPs (SNI=%s)...", len(ips), probeHost)

	// Stage 1: TCP + TLS handshake RTT
	type rttResult struct {
		ip  string
		rtt time.Duration
	}
	sem := make(chan struct{}, concurrency)
	resCh := make(chan rttResult, len(ips))
	var wg sync.WaitGroup

	for _, ip := range ips {
		wg.Add(1)
		go func(targetIP string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			rtt, err := probeTLSRTT(ctx, targetIP, probeHost, dialTimeout)
			if err == nil {
				resCh <- rttResult{ip: targetIP, rtt: rtt}
			}
		}(ip)
	}
	wg.Wait()
	close(resCh)

	var stage1 []rttResult
	for res := range resCh {
		stage1 = append(stage1, res)
	}
	if len(stage1) == 0 {
		return nil, fmt.Errorf("cfroute: no reachable Cloudflare IPs found")
	}

	sort.Slice(stage1, func(i, j int) bool {
		return stage1[i].rtt < stage1[j].rtt
	})

	stage2Count := topK * 2
	if stage2Count > len(stage1) {
		stage2Count = len(stage1)
	}
	if stage2Count > 6 {
		stage2Count = 6
	}

	r.logf("[cfroute] stage 2: benchmarking top %d low-RTT IPs...", stage2Count)

	// Stage 2: real HTTPS throughput verification
	var stage2 []Candidate
	var s2Mu sync.Mutex
	var wg2 sync.WaitGroup

	for i := 0; i < stage2Count; i++ {
		item := stage1[i]
		wg2.Add(1)
		go func(ip string, rtt time.Duration) {
			defer wg2.Done()
			bps, err := probeThroughput(ctx, ip, testURL, 5*time.Second)
			if err != nil {
				// Still keep with 0 throughput only if nothing better succeeds
				return
			}
			s2Mu.Lock()
			stage2 = append(stage2, Candidate{
				IP:        ip,
				RTTMs:     rtt.Milliseconds(),
				SpeedBPS:  bps,
				CheckedAt: time.Now(),
			})
			s2Mu.Unlock()
		}(item.ip, item.rtt)
	}
	wg2.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if len(stage2) == 0 {
		// Fallback to stage 1 lowest-RTT IPs if speed endpoint was unreachable
		for i := 0; i < stage2Count && i < topK; i++ {
			stage2 = append(stage2, Candidate{
				IP:        stage1[i].ip,
				RTTMs:     stage1[i].rtt.Milliseconds(),
				CheckedAt: time.Now(),
			})
		}
	} else {
		// Rank by throughput descending, tie-break by RTT ascending
		sort.Slice(stage2, func(i, j int) bool {
			if stage2[i].SpeedBPS != stage2[j].SpeedBPS {
				return stage2[i].SpeedBPS > stage2[j].SpeedBPS
			}
			return stage2[i].RTTMs < stage2[j].RTTMs
		})
		if len(stage2) > topK {
			stage2 = stage2[:topK]
		}
	}

	r.mu.Lock()
	r.candidates = append([]Candidate(nil), stage2...)
	r.rrIdx = 0
	r.mu.Unlock()

	r.saveCache(stage2)
	return stage2, nil
}

func probeTLSRTT(ctx context.Context, ip, sni string, timeout time.Duration) (time.Duration, error) {
	dialer := &net.Dialer{Timeout: timeout}
	start := time.Now()
	rawConn, err := dialer.DialContext(ctx, "tcp4", net.JoinHostPort(ip, "443"))
	if err != nil {
		return 0, err
	}
	defer func() { _ = rawConn.Close() }()
	_ = rawConn.SetDeadline(time.Now().Add(timeout))

	// Fragment TLS ClientHello (64B + 30ms) so ISP SNI resets don't break CF probing
	fragConn := &probeFragConn{Conn: rawConn, split: 64, delay: 30 * time.Millisecond}
	tlsConn := tls.Client(fragConn, &tls.Config{
		ServerName: sni,
		MinVersion: tls.VersionTLS12,
	})
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func probeThroughput(ctx context.Context, ip, testURL string, timeout time.Duration) (int64, error) {
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	tr := &http.Transport{
		DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				port = "443"
			}
			c, err := dialer.DialContext(dctx, "tcp4", net.JoinHostPort(ip, port))
			if err != nil {
				return nil, err
			}
			if port == "443" {
				return &probeFragConn{Conn: c, split: 64, delay: 30 * time.Millisecond}, nil
			}
			return c, nil
		},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr, Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, testURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", buildinfo.UserAgent)

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	// Read up to 1MB to measure real throughput
	n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if err != nil && n == 0 {
		return 0, err
	}
	elapsed := time.Since(start)
	if elapsed <= 0 {
		elapsed = time.Millisecond
	}
	return int64(float64(n) / elapsed.Seconds()), nil
}

func (r *Router) loadCache() {
	if r.cachePath == "" {
		return
	}
	raw, err := os.ReadFile(r.cachePath)
	if err != nil {
		return
	}
	var cf cacheFile
	if err := json.Unmarshal(raw, &cf); err != nil {
		return
	}
	ttl := time.Duration(r.cfg.CacheTTLMinutes) * time.Minute
	if ttl <= 0 {
		ttl = 120 * time.Minute
	}
	if time.Since(cf.UpdatedAt) > ttl || len(cf.Candidates) == 0 {
		return
	}
	r.candidates = cf.Candidates
}

func (r *Router) saveCache(candidates []Candidate) {
	if r.cachePath == "" || len(candidates) == 0 {
		return
	}
	_ = os.MkdirAll(filepath.Dir(r.cachePath), 0o700)
	cf := cacheFile{
		UpdatedAt:  time.Now(),
		Candidates: candidates,
	}
	raw, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return
	}
	_ = atomicfile.WriteBytes(r.cachePath, raw)
}

type probeFragConn struct {
	net.Conn
	sent  bool
	split int
	delay time.Duration
}

func (f *probeFragConn) Write(p []byte) (int, error) {
	if f.sent || len(p) <= f.split {
		f.sent = true
		return f.Conn.Write(p)
	}
	f.sent = true
	n1, err := f.Conn.Write(p[:f.split])
	if err != nil {
		return n1, err
	}
	time.Sleep(f.delay)
	n2, err := f.Conn.Write(p[f.split:])
	return n1 + n2, err
}
