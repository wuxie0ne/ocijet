package registry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"ocijet/internal/config"
)

// MirrorHealth records recent reachability and latency for a mirror URL.
type MirrorHealth struct {
	URL       string    `json:"url"`
	Healthy   bool      `json:"healthy"`
	RTTMs     int64     `json:"rtt_ms"`
	UpdatedAt time.Time `json:"updated_at"`
}

// HealthStore persists mirror health observations to speed up subsequent pulls.
type HealthStore struct {
	path string
	ttl  time.Duration

	mu      sync.RWMutex
	entries map[string]MirrorHealth
}

// NewHealthStore loads cached mirror health from <cacheDir>/mirror_health.json.
func NewHealthStore(cacheDir string) *HealthStore {
	hs := &HealthStore{
		path:    filepath.Join(cacheDir, "mirror_health.json"),
		ttl:     30 * time.Minute,
		entries: make(map[string]MirrorHealth),
	}
	hs.load()
	return hs
}

// Record updates the health status for a mirror URL.
func (h *HealthStore) Record(mirrorURL string, healthy bool, rtt time.Duration) {
	if h == nil || mirrorURL == "" {
		return
	}
	h.mu.Lock()
	h.entries[mirrorURL] = MirrorHealth{
		URL:       mirrorURL,
		Healthy:   healthy,
		RTTMs:     rtt.Milliseconds(),
		UpdatedAt: time.Now(),
	}
	h.mu.Unlock()
}

// Save atomically writes current health entries to disk.
func (h *HealthStore) Save() {
	if h == nil || h.path == "" {
		return
	}
	h.mu.RLock()
	snapshot := make(map[string]MirrorHealth, len(h.entries))
	for k, v := range h.entries {
		snapshot[k] = v
	}
	h.mu.RUnlock()

	_ = os.MkdirAll(filepath.Dir(h.path), 0o755)
	raw, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}
	tmp := h.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err == nil {
		_ = os.Rename(tmp, h.path)
	}
}

// SortMirrors orders mirrors: healthy (fastest RTT first) -> unknown (Priority desc) -> recently failed (Priority desc).
func (h *HealthStore) SortMirrors(mirrors []config.MirrorConfig) []config.MirrorConfig {
	out := make([]config.MirrorConfig, len(mirrors))
	copy(out, mirrors)
	if h == nil {
		return out
	}

	h.mu.RLock()
	defer h.mu.RUnlock()
	now := time.Now()

	rank := func(m config.MirrorConfig) (tier int, rtt int64) {
		e, ok := h.entries[m.URL]
		if !ok || now.Sub(e.UpdatedAt) > h.ttl {
			return 1, 0 // unknown / stale
		}
		if e.Healthy {
			return 0, e.RTTMs // healthy first
		}
		return 2, 0 // recently failed last (still kept as fallback)
	}

	sort.SliceStable(out, func(i, j int) bool {
		ti, ri := rank(out[i])
		tj, rj := rank(out[j])
		if ti != tj {
			return ti < tj
		}
		if ti == 0 && ri != rj {
			return ri < rj
		}
		return out[i].Priority > out[j].Priority
	})
	return out
}

func (h *HealthStore) load() {
	raw, err := os.ReadFile(h.path)
	if err != nil {
		return
	}
	var m map[string]MirrorHealth
	if err := json.Unmarshal(raw, &m); err != nil {
		return
	}
	now := time.Now()
	for k, v := range m {
		if now.Sub(v.UpdatedAt) <= h.ttl {
			h.entries[k] = v
		}
	}
}
