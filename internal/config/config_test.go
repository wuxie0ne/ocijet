package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOverrides(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	file := filepath.Join(t.TempDir(), "config.json")
	load := func(data string) *Config {
		t.Helper()
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(file)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := load(`{"cache_dir":"~/layers","jobs":2,"cf_route":{"enabled":false},"mirrors":[
  {"url":"https://docker.1ms.run/","enabled":false,"registries":["docker.io"]},
  {"url":"https://mirror.example.org","priority":999,"registries":["docker.io"]}]}`)
	if cfg.CFRoute.Enabled || cfg.CFRoute.TopK == 0 || cfg.Jobs != 2 || cfg.CacheDir != filepath.Join(os.Getenv("HOME"), "layers") {
		t.Fatalf("bad overrides: %+v", cfg)
	}
	list := cfg.MirrorsForRegistry("docker.io")
	if len(list) != 4 || list[0].Name != "https://mirror.example.org" {
		t.Fatalf("wrong mirrors: %v", list)
	}
	for _, m := range list {
		if m.URL == "https://docker.1ms.run" {
			t.Fatal("disabled mirror restored")
		}
	}
	cfg = load(`{"replace_mirrors":true,"mirrors":[]}`)
	list = cfg.MirrorsForRegistry("docker.io")
	if len(list) != 1 || list[0].URL != "https://registry-1.docker.io" {
		t.Fatalf("direct: %+v", list)
	}
}

func TestDirectMirror(t *testing.T) {
	for host, want := range map[string]string{
		"localhost:5000": "http://localhost:5000", "localhost.example.org": "https://localhost.example.org",
		"127.0.0.1:8000": "http://127.0.0.1:8000", "[::1]:5000": "http://[::1]:5000",
		"docker.io": "https://registry-1.docker.io", "ghcr.io": "https://ghcr.io",
	} {
		if got := DirectMirror(host).URL; got != want {
			t.Errorf("%s -> %q", host, got)
		}
	}
}

func TestInvalidSettings(t *testing.T) {
	for _, raw := range []string{"http://user:example-secret@registry.example.org", "https://registry.example.org?key=example-secret", "ftp://example.org", ""} {
		if _, err := MirrorURL(raw); err == nil || strings.Contains(err.Error(), "example-secret") {
			t.Errorf("unsafe URL handling: %v", err)
		}
	}
	file := filepath.Join(t.TempDir(), "config.json")
	for _, data := range []string{`{"jobs":-1}`, `{"max_connections":0}`, `{"chunk_size_mb":300}`, `{"cache_dir":""}`, `{"max_bulk_chunks":10000000}`} {
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(file); err == nil {
			t.Errorf("accepted %s", data)
		}
	}
}
