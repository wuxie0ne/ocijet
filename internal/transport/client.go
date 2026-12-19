package transport

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"ocijet/internal/cfroute"
	"ocijet/internal/config"
)

// NewMirrorHTTPClient constructs an *http.Client tailored to a mirror's network settings:
// - Injects Cloudflare optimized IP via DialContext when CFBacked is true (or target resolves to CF).
// - Wraps TCP connection with FragConn when TLSFrag is true.
// - Preserves original SNI and HTTP Host header transparently.
func NewMirrorHTTPClient(mirror config.MirrorConfig, cfRouter *cfroute.Router) *http.Client {
	mirrorHost := ""
	if u, err := url.Parse(mirror.URL); err == nil {
		mirrorHost = strings.ToLower(u.Hostname())
	}

	baseDialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return baseDialer.DialContext(ctx, network, addr)
			}

			var conn net.Conn
			useCF := cfRouter != nil && cfRouter.Enabled() && shouldUseCFIP(ctx, host, mirrorHost, mirror.CFBacked)
			if useCF {
				if bestIP := cfRouter.PickIP(); bestIP != "" {
					c, derr := baseDialer.DialContext(ctx, "tcp4", net.JoinHostPort(bestIP, port))
					if derr == nil {
						conn = c
					} else {
						cfRouter.ReportFailure(bestIP)
					}
				}
			}

			if conn == nil {
				conn, err = baseDialer.DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
			}

			if mirror.TLSFrag && port == "443" {
				conn = NewFragConn(conn, 64, 80*time.Millisecond)
			}
			return conn, nil
		},
	}

	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 || req.URL.User != nil || (via[0].URL.Scheme == "https" && req.URL.Scheme != "https") {
				return fmt.Errorf("disallowed registry redirect")
			}
			// Strip even on subdomains and port changes.
			if len(via) > 1 || req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
				req.Header.Del("Authorization")
			}
			req.Header.Del("Referer")
			return nil
		},
	}
}

func shouldUseCFIP(ctx context.Context, targetHost, mirrorHost string, mirrorCFBacked bool) bool {
	h := strings.ToLower(targetHost)
	if mirrorCFBacked && h == mirrorHost {
		return true
	}
	// Known Cloudflare-hosted container CDN endpoints (e.g., Docker Hub 302 targets, R2)
	if strings.HasSuffix(h, ".cloudflare.docker.com") || strings.HasSuffix(h, ".cloudflarestorage.com") {
		return true
	}
	// If mirror is CF-backed and redirected to another domain, check if DNS resolves to CF CIDR
	if mirrorCFBacked {
		rctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
		addrs, err := net.DefaultResolver.LookupIP(rctx, "ip4", h)
		if err == nil {
			for _, ip := range addrs {
				if addr, ok := netip.AddrFromSlice(ip.To4()); ok && cfroute.IsCloudflareIP(addr) {
					return true
				}
			}
		}
	}
	return false
}
