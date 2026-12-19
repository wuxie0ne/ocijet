//go:build linux && !android

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"ocijet/internal/cfroute"
	"ocijet/internal/config"
	"ocijet/internal/downloader"
	"ocijet/internal/imageref"
	"ocijet/internal/registry"
)

func runInspect(ctx context.Context, args []string) error {
	opts, refs, err := imageOptions("inspect", args)
	if err != nil {
		return err
	}
	s, err := newSession(ctx, opts)
	if err != nil {
		return err
	}
	defer s.close()
	img, _, err := s.resolve(refs[0])
	if err != nil {
		return err
	}
	m := img.Manifest
	var total int64
	for _, l := range m.Layers {
		total += l.Size
	}
	if opts.json {
		return json.NewEncoder(os.Stdout).Encode(struct {
			Reference string                `json:"reference"`
			Platform  registry.Platform     `json:"platform"`
			Digest    string                `json:"digest"`
			Size      int64                 `json:"size"`
			Config    registry.Descriptor   `json:"config"`
			Layers    []registry.Descriptor `json:"layers"`
		}{refs[0].String(), img.Platform, m.Digest, total, m.Config, m.Layers})
	}
	fmt.Printf("Image     %s\nPlatform  %s\nDigest    %s\nSize      %s\nLayers    %d\n", refs[0].String(), img.Platform, m.Digest, formatBytes(total), len(m.Layers))
	for i, l := range m.Layers {
		fmt.Printf("  %2d  %s  %s\n", i+1, l.Digest, formatBytes(l.Size))
	}
	return nil
}

type pingResult struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Healthy bool   `json:"healthy"`
	RTT     int64  `json:"rtt_ms"`
	Error   string `json:"error,omitempty"`
}

func runProbe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "read configuration from FILE")
	host := fs.String("registry", "docker.io", "registry hostname")
	asJSON := fs.Bool("json", false, "print a JSON report")
	noCF := fs.Bool("no-cf", false, "skip Cloudflare measurement")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("usage: ocijet probe [--registry HOST] [--no-cf] [--json]")
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if !imageref.ValidRegistry(*host) {
		return fmt.Errorf("--registry expects a hostname, optionally with a port")
	}
	mirrors := cfg.MirrorsForRegistry(*host)
	if len(mirrors) == 0 {
		return fmt.Errorf("no enabled mirrors for %s", *host)
	}
	var router *cfroute.Router
	report := struct {
		Registry   string              `json:"registry"`
		Mirrors    []pingResult        `json:"mirrors"`
		Cloudflare []cfroute.Candidate `json:"cloudflare,omitempty"`
		CFError    string              `json:"cloudflare_error,omitempty"`
	}{Registry: *host, Mirrors: make([]pingResult, len(mirrors))}
	if !*noCF && cfg.CFRoute.Enabled {
		router = cfroute.NewRouter(cfg.CFRoute, cfg.CacheDir, nil)
		if report.Cloudflare, err = router.Probe(ctx, "", ""); err != nil {
			report.CFError = err.Error()
		}
	}
	health := registry.NewHealthStore(cfg.CacheDir)
	var wg sync.WaitGroup
	for i, m := range mirrors {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := registry.NewClient(m, router)
			defer client.Close()
			probe, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			rtt, err := client.Ping(probe)
			health.Record(m.URL, err == nil, rtt)
			result := pingResult{Name: m.Name, URL: m.URL, Healthy: err == nil, RTT: rtt.Milliseconds()}
			if err != nil {
				result.Error = err.Error()
			}
			report.Mirrors[i] = result
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	health.Save()
	sort.SliceStable(report.Mirrors, func(i, j int) bool {
		a, b := report.Mirrors[i], report.Mirrors[j]
		if a.Healthy != b.Healthy {
			return a.Healthy
		}
		return a.RTT < b.RTT
	})
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(report)
	}
	if report.CFError != "" {
		fmt.Fprintln(os.Stderr, report.CFError)
	}
	for _, c := range report.Cloudflare {
		fmt.Printf("CF  %-16s %4d ms   %s/s\n", c.IP, c.RTTMs, formatBytes(c.SpeedBPS))
	}
	fmt.Printf("Mirrors for %s\n", *host)
	for _, r := range report.Mirrors {
		status := fmt.Sprintf("%d ms", r.RTT)
		if !r.Healthy {
			status = "FAIL  " + r.Error
		}
		fmt.Printf("  %-20s %-36s %s\n", r.Name, r.URL, status)
	}
	return nil
}

func runCache(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("cache", flag.ContinueOnError)
	fs.Usage = func() { _, _ = fmt.Fprintln(fs.Output(), "Usage: ocijet cache ls|verify|clean [--config FILE]") }
	path := fs.String("config", "", "read config from FILE")
	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || (pos[0] != "ls" && pos[0] != "verify" && pos[0] != "clean") {
		return fmt.Errorf("usage: ocijet cache ls|verify|clean [--config FILE]")
	}
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	cache, err := downloader.NewBlobCache(cfg.CacheDir, cfg.CacheMaxGB)
	if err != nil {
		return err
	}
	switch pos[0] {
	case "ls":
		items, err := cache.List()
		if err != nil {
			return err
		}
		var total int64
		for _, e := range items {
			state := "cached"
			if e.Partial {
				state = "partial"
			}
			fmt.Printf("%s  %10s  %-7s  %s\n", e.Digest, formatBytes(e.Size), state, e.Modified.Format("2006-01-02 15:04"))
			total += e.Size
		}
		fmt.Printf("%d entries, %s in %s\n", len(items), formatBytes(total), cfg.CacheDir)
	case "verify":
		checked, removed, err := cache.Verify(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("Checked %d blobs, removed %d corrupt blobs\n", checked, removed)
	case "clean":
		freed, err := cache.Clean()
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Freed %s in %s\n", formatBytes(freed), cfg.CacheDir)
	}
	return nil
}

func runConfig(args []string) error {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	fs.Usage = func() { _, _ = fmt.Fprintln(fs.Output(), "Usage: ocijet config init [--config FILE]") }
	path := fs.String("config", config.DefaultConfigPath(), "write config to FILE")
	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] != "init" || *path == "" {
		return fmt.Errorf("usage: ocijet config init [--config FILE]")
	}
	if err := os.MkdirAll(filepath.Dir(*path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(*path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	cfg := config.DefaultConfig()
	cfg.CacheDir = "~/.cache/ocijet"
	cfg.ReplaceMirrors = true
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	err = enc.Encode(cfg)
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(*path)
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	fmt.Fprintf(os.Stderr, "Wrote %s\n", *path)
	return nil
}
