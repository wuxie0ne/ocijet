package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Config holds all runtime settings for ocijet.
type Config struct {
	CacheDir         string         `json:"cache_dir"`
	CacheMaxGB       int64          `json:"cache_max_gb"`
	ChunkSizeMB      int            `json:"chunk_size_mb"`
	MaxBulkChunks    int            `json:"max_bulk_chunks"`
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
		cacheDir = filepath.Join(os.TempDir(), "ocijet-cache")
	}

	return &Config{
		CacheDir:         cacheDir,
		CacheMaxGB:       10,
		ChunkSizeMB:      2,
		MaxBulkChunks:    4,
		WorkersPerMirror: 2,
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

	var userCfg Config
	if err := json.Unmarshal(raw, &userCfg); err != nil {
		return nil, err
	}

	if userCfg.CacheDir != "" {
		cfg.CacheDir = expandHome(userCfg.CacheDir)
	}
	if userCfg.CacheMaxGB > 0 {
		cfg.CacheMaxGB = userCfg.CacheMaxGB
	}
	if userCfg.ChunkSizeMB > 0 {
		cfg.ChunkSizeMB = userCfg.ChunkSizeMB
	}
	if userCfg.MaxBulkChunks > 0 {
		cfg.MaxBulkChunks = userCfg.MaxBulkChunks
	}
	if userCfg.WorkersPerMirror > 0 {
		cfg.WorkersPerMirror = userCfg.WorkersPerMirror
	}

	// Merge CFRoute overrides if present in raw JSON
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err == nil {
		if cfRaw, ok := rawMap["cf_route"]; ok {
			_ = json.Unmarshal(cfRaw, &cfg.CFRoute)
		}
	}

	if len(userCfg.Mirrors) > 0 {
		if userCfg.ReplaceMirrors {
			cfg.Mirrors = userCfg.Mirrors
		} else {
			// Prepend user mirrors so they get higher tie-break priority
			cfg.Mirrors = append(userCfg.Mirrors, cfg.Mirrors...)
		}
	}

	return cfg, nil
}

// MirrorsForRegistry returns enabled mirrors serving the given registry, sorted by Priority desc.
// If no built-in/configured mirror matches an arbitrary private/custom registry, it synthesizes a direct upstream entry.
func (c *Config) MirrorsForRegistry(reg string) []MirrorConfig {
	reg = strings.ToLower(strings.TrimSpace(reg))
	var out []MirrorConfig
	seen := make(map[string]bool)

	for _, m := range c.Mirrors {
		if !m.IsEnabled() || m.URL == "" {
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
		m.URL = key
		out = append(out, m)
	}

	if len(out) == 0 && reg != "" {
		scheme := "https://"
		if strings.HasPrefix(reg, "localhost") || strings.HasPrefix(reg, "127.0.0.1") {
			scheme = "http://"
		}
		out = append(out, MirrorConfig{
			Name:       reg,
			URL:        scheme + reg,
			Registries: []string{reg},
			Priority:   10,
		})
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
