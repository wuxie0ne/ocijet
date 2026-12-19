package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Config holds all runtime settings for ocijet.
type Config struct {
	CacheDir         string         `json:"cache_dir"`
	CacheMaxGB       int64          `json:"cache_max_gb"`
	ChunkSizeMB      int            `json:"chunk_size_mb"`
	MaxBulkChunks    int            `json:"max_bulk_chunks"`
	Jobs             int            `json:"jobs"`
	MaxConnections   int            `json:"max_connections"`
	WorkersPerMirror int            `json:"workers_per_mirror"`
	ReplaceMirrors   bool           `json:"replace_mirrors"`
	CFRoute          CFRouteConfig  `json:"cf_route"`
	Mirrors          []MirrorConfig `json:"mirrors"`
}

// CFRouteConfig controls Cloudflare Anycast IP selection.
type CFRouteConfig struct {
	Enabled          bool     `json:"enabled"`
	SampleCount      int      `json:"sample_count"`
	TopK             int      `json:"top_k"`
	CacheTTLMinutes  int      `json:"cache_ttl_minutes"`
	ProbeConcurrency int      `json:"probe_concurrency"`
	DialTimeoutMs    int      `json:"dial_timeout_ms"`
	CustomCIDRs      []string `json:"custom_cidrs,omitempty"`
	TestURL          string   `json:"test_url,omitempty"`
}

// MirrorConfig describes a public or user-provided registry mirror.
type MirrorConfig struct {
	Name       string   `json:"name"`
	URL        string   `json:"url"`
	Registries []string `json:"registries"`
	CFBacked   bool     `json:"cf_backed"`
	TLSFrag    bool     `json:"tls_frag"`
	Enabled    *bool    `json:"enabled,omitempty"`
	Priority   int      `json:"priority"`
}

// IsEnabled returns true unless explicitly disabled in config.
func (m MirrorConfig) IsEnabled() bool {
	if m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

// DefaultConfig returns built-in zero-config defaults with public mirrors.
func DefaultConfig() *Config {
	home, _ := os.UserHomeDir()
	cacheDir := filepath.Join(home, ".cache", "ocijet")
	if home == "" {
		cacheDir = filepath.Join(os.TempDir(), "ocijet-"+strconv.Itoa(os.Getuid()))
	}

	return &Config{
		CacheDir:         cacheDir,
		CacheMaxGB:       10,
		ChunkSizeMB:      2,
		MaxBulkChunks:    4,
		WorkersPerMirror: 2, Jobs: 3, MaxConnections: 8,
		CFRoute: CFRouteConfig{
			Enabled:          true,
			SampleCount:      40,
			TopK:             3,
			CacheTTLMinutes:  120,
			ProbeConcurrency: 20,
			DialTimeoutMs:    1500,
		},
		Mirrors: BuiltinMirrors(),
	}
}

// BuiltinMirrors returns the curated list of public mirrors + official upstream fallbacks.
func BuiltinMirrors() []MirrorConfig {
	return []MirrorConfig{
		// Docker Hub public mirrors
		{
			Name:       "1ms-docker",
			URL:        "https://docker.1ms.run",
			Registries: []string{"docker.io"},
			Priority:   100,
		},
		{
			Name:       "daocloud-docker",
			URL:        "https://docker.m.daocloud.io",
			Registries: []string{"docker.io"},
			Priority:   95,
		},
		{
			Name:       "xuanyuan-docker",
			URL:        "https://docker.xuanyuan.me",
			Registries: []string{"docker.io"},
			Priority:   90,
		},
		{
			Name:       "dockerhub-official",
			URL:        "https://registry-1.docker.io",
			Registries: []string{"docker.io"},
			CFBacked:   false, // registry-1 is on AWS; its 302 *.cloudflare.docker.com CDN blobs auto-use CF IP
			TLSFrag:    true,
			Priority:   10,
		},

		// GHCR mirrors
		{
			Name:       "1ms-ghcr",
			URL:        "https://ghcr.1ms.run",
			Registries: []string{"ghcr.io"},
			Priority:   100,
		},
		{
			Name:       "daocloud-ghcr",
			URL:        "https://ghcr.m.daocloud.io",
			Registries: []string{"ghcr.io"},
			Priority:   95,
		},
		{
			Name:       "ghcr-official",
			URL:        "https://ghcr.io",
			Registries: []string{"ghcr.io"},
			TLSFrag:    true,
			Priority:   10,
		},

		// Kubernetes registry mirrors
		{
			Name:       "daocloud-k8s",
			URL:        "https://k8s.m.daocloud.io",
			Registries: []string{"registry.k8s.io"},
			Priority:   100,
		},
		{
			Name:       "k8s-official",
			URL:        "https://registry.k8s.io",
			Registries: []string{"registry.k8s.io"},
			TLSFrag:    true,
			Priority:   10,
		},

		// Quay.io mirrors
		{
			Name:       "daocloud-quay",
			URL:        "https://quay.m.daocloud.io",
			Registries: []string{"quay.io"},
			Priority:   100,
		},
		{
			Name:       "quay-official",
			URL:        "https://quay.io",
			Registries: []string{"quay.io"},
			TLSFrag:    true,
			Priority:   10,
		},

		// GCR mirrors
		{
			Name:       "daocloud-gcr",
			URL:        "https://gcr.m.daocloud.io",
			Registries: []string{"gcr.io"},
			Priority:   100,
		},
		{
			Name:       "gcr-official",
			URL:        "https://gcr.io",
			Registries: []string{"gcr.io"},
			TLSFrag:    true,
			Priority:   10,
		},

		// MCR mirrors
		{
			Name:       "daocloud-mcr",
			URL:        "https://mcr.m.daocloud.io",
			Registries: []string{"mcr.microsoft.com"},
			Priority:   100,
		},
		{
			Name:       "mcr-official",
			URL:        "https://mcr.microsoft.com",
			Registries: []string{"mcr.microsoft.com"},
			Priority:   10,
		},
	}
}

// DefaultConfigPath returns ~/.config/ocijet/config.json.
func DefaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "ocijet", "config.json")
}

// Load reads user config (if present) and merges it over DefaultConfig.
func Load(path string) (*Config, error) {
	cfg := DefaultConfig()

	explicit := path != ""
	if !explicit {
		path = DefaultConfigPath()
	}
	if path == "" {
		return cfg, nil
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !explicit {
			return cfg, nil
		}
		return nil, err
	}

	defaults := cfg.Mirrors
	cfg.Mirrors = nil
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, err
	}
	if !cfg.ReplaceMirrors {
		cfg.Mirrors = append(cfg.Mirrors, defaults...)
	}
	cfg.CacheDir = expandHome(cfg.CacheDir)
	if cfg.CacheDir == "" || cfg.CacheMaxGB < 1 || cfg.CacheMaxGB > 1<<30 {
		return nil, fmt.Errorf("invalid cache_dir or cache_max_gb")
	}
	if cfg.ChunkSizeMB < 1 || cfg.ChunkSizeMB > 32 || cfg.MaxBulkChunks < 1 || cfg.MaxBulkChunks > 64 {
		return nil, fmt.Errorf("chunk_size_mb must be 1..32 and max_bulk_chunks 1..64")
	}
	if cfg.Jobs < 1 || cfg.Jobs > 32 || cfg.WorkersPerMirror < 1 || cfg.WorkersPerMirror > 32 || cfg.MaxConnections < 1 || cfg.MaxConnections > 64 {
		return nil, fmt.Errorf("jobs and workers_per_mirror must be 1..32, max_connections 1..64")
	}
	if cfg.CFRoute.SampleCount > 4096 || cfg.CFRoute.ProbeConcurrency > 256 || cfg.CFRoute.TopK > 256 {
		return nil, fmt.Errorf("invalid Cloudflare probe settings: sample_count, probe_concurrency or top_k too large")
	}
	for i := range cfg.Mirrors {
		m := &cfg.Mirrors[i]
		u, err := MirrorURL(m.URL)
		if err != nil {
			return nil, fmt.Errorf("mirrors[%d]: %w", i, err)
		}
		m.URL = u
		if m.Name == "" {
			m.Name = m.URL
		}
	}
	return cfg, nil
}

// MirrorURL rejects embedded credentials and query strings before URLs reach logs or caches.
func MirrorURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("expected a mirror URL with http(s) and no credentials, query or fragment")
	}
	u.Host = strings.ToLower(u.Host)
	return strings.TrimRight(u.String(), "/"), nil
}

// DirectMirror addresses only the original registry. Docker Hub uses a separate API endpoint.
func DirectMirror(reg string) MirrorConfig {
	if reg == "docker.io" {
		reg = "registry-1.docker.io"
	}
	host := reg
	scheme := "https://"
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "localhost" || net.ParseIP(strings.Trim(host, "[]")).IsLoopback() {
		scheme = "http://"
	}
	return MirrorConfig{Name: reg, URL: scheme + reg, Priority: 10}
}

// MirrorsForRegistry returns enabled mirrors serving the given registry, sorted by Priority desc.
// If no built-in/configured mirror matches an arbitrary private/custom registry, it synthesizes a direct upstream entry.
func (c *Config) MirrorsForRegistry(reg string) []MirrorConfig {
	reg = strings.ToLower(strings.TrimSpace(reg))
	var out []MirrorConfig
	seen := make(map[string]bool)

	for _, m := range c.Mirrors {
		if m.URL == "" {
			continue
		}
		matched := false
		for _, r := range m.Registries {
			if strings.EqualFold(r, reg) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		key := strings.TrimRight(m.URL, "/")
		if seen[key] {
			continue
		}
		seen[key] = true
		if !m.IsEnabled() {
			continue
		}
		m.URL = key
		out = append(out, m)
	}

	if len(seen) == 0 && reg != "" {
		out = append(out, DirectMirror(reg))
	}

	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Priority > out[j].Priority
	})
	return out
}

// ChunkSizeBytes returns chunk size in bytes (minimum 1MB).
func (c *Config) ChunkSizeBytes() int64 {
	mb := c.ChunkSizeMB
	if mb < 1 {
		mb = 4
	}
	return int64(mb) * 1024 * 1024
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
