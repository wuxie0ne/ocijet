package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"ocijet/internal/buildinfo"
	"ocijet/internal/cfroute"
	"ocijet/internal/config"
	"ocijet/internal/digest"
	"ocijet/internal/transport"
)

// RateLimitError indicates upstream returned HTTP 429 Too Many Requests.
type RateLimitError struct {
	Mirror     string
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("mirror %s rate limited (429), retry after %s", e.Mirror, e.RetryAfter)
}

type redirectEntry struct {
	targetURL string
	expiresAt time.Time
}

// Client is a Docker Registry V2 client bound to a single mirror.
type Client struct {
	Mirror        config.MirrorConfig
	httpClient    *http.Client
	noRedirClient *http.Client
	tokens        *authCache
	basic         string

	redirMu   sync.RWMutex
	redirects map[string]redirectEntry
}

// NewClient creates a Registry V2 client for a mirror, wired with CF routing and optional TLS frag.
func NewClient(mirror config.MirrorConfig, cfRouter *cfroute.Router) *Client {
	hc := transport.NewMirrorHTTPClient(mirror, cfRouter)
	// Shallow clone with CheckRedirect disabled so we can capture and cache 302 CDN URLs
	noRedir := *hc
	noRedir.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}

	return &Client{
		Mirror:        mirror,
		httpClient:    hc,
		noRedirClient: &noRedir,
		tokens:        newAuthCache(),
		redirects:     make(map[string]redirectEntry),
	}
}

// Ping checks /v2/ responsiveness and returns latency.
func (c *Client) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Mirror.URL+"/v2/", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", buildinfo.UserAgent)
	resp, err := doHTTP(c.httpClient, req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	// Both 200 and 401 (auth required) mean the registry V2 endpoint is alive
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusUnauthorized {
		return time.Since(start), nil
	}
	return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
}

// FetchManifest fetches an image manifest, automatically resolving multi-arch Manifest Lists / OCI Indexes.
func (c *Client) FetchManifest(ctx context.Context, repo, ref, targetOS, targetArch, targetVariant string) (*ImageManifest, error) {
	body, ct, err := c.fetchManifestRaw(ctx, repo, ref)
	if err != nil {
		return nil, err
	}

	// Detect if response is a multi-arch index/list
	isList := strings.Contains(ct, "manifest.list") || strings.Contains(ct, "image.index")
	if !isList {
		var probe struct {
			Manifests []json.RawMessage `json:"manifests"`
		}
		if json.Unmarshal(body, &probe) == nil && len(probe.Manifests) > 0 {
			isList = true
		}
	}

	var selected *Platform
	if isList {
		var list ManifestList
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, fmt.Errorf("parse manifest list: %w", err)
		}
		desc, err := SelectPlatform(list, targetOS, targetArch, targetVariant)
		if err != nil {
			return nil, err
		}
		if _, err := digest.Hex(desc.Digest); err != nil {
			return nil, err
		}
		selected = desc.Platform
		body, _, err = c.fetchManifestRaw(ctx, repo, desc.Digest)
		if err != nil {
			return nil, fmt.Errorf("fetch platform manifest %s: %w", desc.Digest, err)
		}
		if desc.Size != int64(len(body)) {
			return nil, fmt.Errorf("platform manifest size mismatch")
		}
	}
	var manifest ImageManifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return nil, fmt.Errorf("parse image manifest: %w", err)
	}
	if err := manifest.validate(); err != nil {
		return nil, err
	}
	manifest.Raw, manifest.Digest, manifest.Selected = body, digest.Sum(body), selected
	return &manifest, nil
}

func (c *Client) fetchManifestRaw(ctx context.Context, repo, ref string) ([]byte, string, error) {
	u := fmt.Sprintf("%s/v2/%s/manifests/%s", c.Mirror.URL, repo, ref)
	resp, err := c.doAuthRequest(ctx, c.httpClient, http.MethodGet, u, repo, map[string]string{
		"Accept": AcceptManifestHeader,
	})
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, "", parseRateLimit(c.Mirror.Name, resp)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("manifest HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, (10<<20)+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > 10<<20 {
		return nil, "", fmt.Errorf("manifest exceeds 10 MiB")
	}
	for _, expected := range []string{ref, resp.Header.Get("Docker-Content-Digest")} {
		if strings.HasPrefix(expected, "sha256:") {
			if err := digest.Verify(data, expected); err != nil {
				return nil, "", fmt.Errorf("manifest: %w", err)
			}
		}
	}
	return data, resp.Header.Get("Content-Type"), nil
}

// FetchBlobBytes downloads a small blob (such as image config JSON) into memory.
func (c *Client) FetchBlobBytes(ctx context.Context, repo, expected string, maxBytes int64) ([]byte, error) {
	resp, err := c.OpenBlobDirect(ctx, repo, expected)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if maxBytes <= 0 {
		maxBytes = 10 << 20
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("blob exceeds %d bytes", maxBytes)
	}
	if err := digest.Verify(data, expected); err != nil {
		return nil, err
	}
	return data, nil
}

// OpenBlobDirect opens a full streaming GET for a blob (no Range header).
func (c *Client) OpenBlobDirect(ctx context.Context, repo, digest string) (*http.Response, error) {
	u := fmt.Sprintf("%s/v2/%s/blobs/%s", c.Mirror.URL, repo, digest)
	resp, err := c.doAuthRequest(ctx, c.httpClient, http.MethodGet, u, repo, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		_ = resp.Body.Close()
		return nil, parseRateLimit(c.Mirror.Name, resp)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("blob direct HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

// OpenBlobRange opens a byte-range GET [start, end] inclusive.
// It caches 302/307 CDN redirect URLs so subsequent range requests hit the CDN directly.
func (c *Client) OpenBlobRange(ctx context.Context, repo, digest string, start, end int64) (*http.Response, error) {
	rangeHeader := fmt.Sprintf("bytes=%d-%d", start, end)
	cacheKey := repo + "|" + digest

	// 1. Try cached CDN redirect URL directly (no registry auth needed)
	if target := c.getRedirect(cacheKey); target != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err == nil {
			req.Header.Set("Range", rangeHeader)
			req.Header.Set("User-Agent", buildinfo.UserAgent)
			resp, derr := doHTTP(c.httpClient, req)
			if derr == nil {
				if resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusOK {
					return resp, nil
				}
				if resp.StatusCode == http.StatusTooManyRequests {
					_ = resp.Body.Close()
					return nil, parseRateLimit(c.Mirror.Name, resp)
				}
				_ = resp.Body.Close()
			}
			// Cached redirect expired or failed; invalidate and re-fetch via registry
			c.deleteRedirect(cacheKey)
		}
	}

	// 2. Request via registry endpoint without auto-redirect to capture 302 target
	u := fmt.Sprintf("%s/v2/%s/blobs/%s", c.Mirror.URL, repo, digest)
	resp, err := c.doAuthRequest(ctx, c.noRedirClient, http.MethodGet, u, repo, map[string]string{
		"Range": rangeHeader,
	})
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		_ = resp.Body.Close()
		return nil, parseRateLimit(c.Mirror.Name, resp)
	}

	// Capture 301/302/303/307/308 redirect
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		_ = resp.Body.Close()
		if loc == "" {
			return nil, fmt.Errorf("redirect %d with empty Location", resp.StatusCode)
		}
		resolved, err := resp.Request.URL.Parse(loc)
		if err != nil || resolved.User != nil || (resolved.Scheme != "https" && resp.Request.URL.Scheme == "https") {
			return nil, fmt.Errorf("invalid blob redirect")
		}
		loc = resolved.String()
		c.setRedirect(cacheKey, loc, 4*time.Minute)

		req2, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
		if err != nil {
			return nil, err
		}
		req2.Header.Set("Range", rangeHeader)
		req2.Header.Set("User-Agent", buildinfo.UserAgent)
		resp2, err := doHTTP(c.httpClient, req2)
		if err != nil {
			c.deleteRedirect(cacheKey)
			return nil, err
		}
		if resp2.StatusCode == http.StatusTooManyRequests {
			_ = resp2.Body.Close()
			return nil, parseRateLimit(c.Mirror.Name, resp2)
		}
		if resp2.StatusCode != http.StatusPartialContent && resp2.StatusCode != http.StatusOK {
			_ = resp2.Body.Close()
			return nil, fmt.Errorf("redirected blob HTTP %d", resp2.StatusCode)
		}
		return resp2, nil
	}

	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("blob range HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

func (c *Client) doAuthRequest(ctx context.Context, hc *http.Client, method, targetURL, repo string, headers map[string]string) (*http.Response, error) {
	scopeKey := "repo:" + repo
	tok := c.tokens.get(scopeKey)

	resp, err := c.doOnce(ctx, hc, method, targetURL, tok, headers)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}

	wwwAuth := resp.Header.Get("WWW-Authenticate")
	_ = resp.Body.Close()

	if wwwAuth == "" {
		return nil, fmt.Errorf("HTTP 401 without WWW-Authenticate")
	}

	if strings.HasPrefix(strings.ToLower(wwwAuth), "basic ") && c.basic != "" {
		c.tokens.set(scopeKey, c.basic, time.Hour)
		return c.doOnce(ctx, hc, method, targetURL, c.basic, headers)
	}
	ch, err := parseBearerChallenge(wwwAuth)
	if err != nil {
		return nil, err
	}
	auth, err := c.tokenAuth(ch.realm)
	if err != nil {
		return nil, err
	}
	if auth != "" || ch.scope == "" {
		ch.scope = "repository:" + repo + ":pull"
	}
	tokenCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	newTok, ttl, err := fetchBearerToken(tokenCtx, c.noRedirClient, ch, auth)
	if err != nil {
		return nil, fmt.Errorf("bearer auth failed: %w", err)
	}
	newTok = "Bearer " + newTok
	c.tokens.set(scopeKey, newTok, ttl)

	return c.doOnce(ctx, hc, method, targetURL, newTok, headers)
}

func (c *Client) doOnce(ctx context.Context, hc *http.Client, method, targetURL, token string, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", buildinfo.UserAgent)
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return doHTTP(hc, req)
}

func (c *Client) getRedirect(key string) string {
	c.redirMu.RLock()
	defer c.redirMu.RUnlock()
	e, ok := c.redirects[key]
	if !ok || time.Now().After(e.expiresAt) {
		return ""
	}
	return e.targetURL
}

func (c *Client) setRedirect(key, target string, ttl time.Duration) {
	c.redirMu.Lock()
	c.redirects[key] = redirectEntry{
		targetURL: target,
		expiresAt: time.Now().Add(ttl),
	}
	c.redirMu.Unlock()
}

func (c *Client) deleteRedirect(key string) {
	c.redirMu.Lock()
	delete(c.redirects, key)
	c.redirMu.Unlock()
}

func parseRateLimit(mirror string, resp *http.Response) error {
	d := 30 * time.Second
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && secs > 0 {
			d = time.Duration(min(secs, 86400)) * time.Second
		} else if until, err := http.ParseTime(ra); err == nil && time.Until(until) > 0 {
			d = time.Until(until)
		}
	}
	return &RateLimitError{Mirror: mirror, RetryAfter: d}
}

// Close releases keep-alive connections shared by both redirect policies.
func (c *Client) Close() { c.httpClient.CloseIdleConnections() }

// Keep signed CDN URLs and token query strings out of diagnostics.
func doHTTP(hc *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := hc.Do(req)
	if e, ok := err.(*url.Error); ok {
		if strings.Contains(e.Err.Error(), "?") {
			return resp, fmt.Errorf("%s %s: invalid response or redirect", req.Method, req.URL.Host)
		}
		return resp, fmt.Errorf("%s %s: %w", req.Method, req.URL.Host, e.Err)
	}
	return resp, err
}
