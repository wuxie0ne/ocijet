//go:build linux && !android

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"ocijet/internal/cfroute"
	"ocijet/internal/config"
	"ocijet/internal/downloader"
	"ocijet/internal/imageref"
	"ocijet/internal/localstore"
	"ocijet/internal/registry"
	"ocijet/internal/tarstream"
)

const version = "0.1.0"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "pull":
		err = runPull(ctx, args)
	case "probe":
		err = runProbe(ctx, args)
	case "cache":
		err = runCache(args)
	case "config":
		err = runConfig(args)
	case "version", "-v", "--version":
		fmt.Printf("ocijet v%s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
		return
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", cmd)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `ocijet v%s - Lightweight multi-source OCI/Docker image puller with Cloudflare IP optimization

Usage:
  ocijet pull [flags] <image> | docker load
  ocijet pull [flags] <image> | podman load
  ocijet pull [flags] <image> -o <file.tar>
  ocijet probe [flags]
  ocijet cache clean
  ocijet config init
  ocijet version

Examples:
  ocijet pull nginx:latest | docker load
  ocijet pull --platform linux/amd64 alpine:3.20 | podman load
  ocijet pull ghcr.io/owner/app:v1 -o app.tar
`, version)
}

func runPull(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	outputPath := fs.String("o", "", "write Docker tar to file instead of stdout")
	fs.StringVar(outputPath, "output", "", "write Docker tar to file instead of stdout")
	platformStr := fs.String("platform", runtime.GOOS+"/"+runtime.GOARCH, "target Linux platform (linux/arch[/variant])")
	configPath := fs.String("config", "", "path to config.json")
	noCF := fs.Bool("no-cf", false, "disable Cloudflare IP optimization")
	chunkMB := fs.Int("chunk-mb", 0, "override chunk size in MB")
	reuseLocal := fs.String("reuse-local", "auto", "reuse existing layers from local docker/podman (auto|docker|podman|off)")

	posArgs, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	if len(posArgs) < 1 {
		return fmt.Errorf("missing image reference (example: ocijet pull nginx:latest | docker load)")
	}
	imageArg := posArgs[0]

	// Prevent accidentally dumping binary tar stream to an interactive terminal
	if *outputPath == "" && isTerminal(os.Stdout) {
		return fmt.Errorf("stdout is a terminal; pipe into docker/podman (e.g. `ocijet pull %s | docker load`) or pass `-o <file.tar>`", imageArg)
	}

	ref, err := imageref.Parse(imageArg)
	if err != nil {
		return err
	}

	targetOS, targetArch, targetVariant := parsePlatform(*platformStr)
	if !strings.EqualFold(targetOS, "linux") {
		return fmt.Errorf("unsupported image platform %q: only Linux images are supported", *platformStr)
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if *noCF {
		cfg.CFRoute.Enabled = false
	}
	if *chunkMB > 0 {
		cfg.ChunkSizeMB = *chunkMB
	}

	mirrors := cfg.MirrorsForRegistry(ref.Registry)
	if len(mirrors) == 0 {
		return fmt.Errorf("no mirrors configured for registry %s", ref.Registry)
	}

	logf := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", a...)
	}

	// Initialize Cloudflare IP router when enabled (also accelerates CF-backed 302 CDN redirects like *.cloudflare.docker.com)
	var cfRouter *cfroute.Router
	if cfg.CFRoute.Enabled {
		cfRouter = cfroute.NewRouter(cfg.CFRoute, cfg.CacheDir, logf)
		if cfRouter.PickIP() == "" {
			if perr := cfRouter.EnsureReady(ctx, "", ""); perr != nil {
				logf("[cfroute] probe skipped/failed (%v), falling back to default DNS", perr)
			} else if cands := cfRouter.Candidates(); len(cands) > 0 {
				logf("[cfroute] active CF IP: %s (rtt=%dms, speed=%s/s)", cands[0].IP, cands[0].RTTMs, formatBytes(cands[0].SpeedBPS))
			}
		} else if cands := cfRouter.Candidates(); len(cands) > 0 {
			logf("[cfroute] using cached CF IP: %s (rtt=%dms)", cands[0].IP, cands[0].RTTMs)
		}
	}

	healthStore := registry.NewHealthStore(cfg.CacheDir)
	defer healthStore.Save()
	mirrors = healthStore.SortMirrors(mirrors)

	clients := make([]*registry.Client, 0, len(mirrors))
	for _, m := range mirrors {
		clients = append(clients, registry.NewClient(m, cfRouter))
	}

	logf("[ocijet] pulling %s (%s/%s) using %d mirrors...", ref.String(), targetOS, targetArch, len(clients))

	// 1. Fetch image manifest from first healthy mirror
	var manifest *registry.ImageManifest
	var manifestClient *registry.Client
	var lastErr error
	for _, c := range clients {
		mStart := time.Now()
		m, merr := c.FetchManifest(ctx, ref.Repository, ref.Reference(), targetOS, targetArch, targetVariant)
		if merr == nil {
			healthStore.Record(c.Mirror.URL, true, time.Since(mStart))
			manifest = m
			manifestClient = c
			logf("[manifest] fetched via %s (%d layers)", c.Mirror.Name, len(m.Layers))
			break
		}
		healthStore.Record(c.Mirror.URL, false, time.Since(mStart))
		logf("[manifest] %s failed: %v", c.Mirror.Name, merr)
		lastErr = merr
	}
	if manifest == nil {
		return fmt.Errorf("all mirrors failed to fetch manifest: %w", lastErr)
	}

	// 2. Fetch config JSON
	var configBytes []byte
	configClients := append([]*registry.Client{manifestClient}, clients...)
	for _, c := range configClients {
		b, cerr := c.FetchBlobBytes(ctx, ref.Repository, manifest.Config.Digest, 10<<20)
		if cerr == nil {
			configBytes = b
			break
		}
		lastErr = cerr
	}
	if len(configBytes) == 0 {
		return fmt.Errorf("failed to fetch image config %s: %w", manifest.Config.Digest, lastErr)
	}
	var imageConfig struct {
		OS string `json:"os"`
	}
	if err := json.Unmarshal(configBytes, &imageConfig); err != nil {
		return fmt.Errorf("parse image config: %w", err)
	}
	if !strings.EqualFold(imageConfig.OS, "linux") {
		return fmt.Errorf("unsupported image OS %q: only Linux images are supported", imageConfig.OS)
	}

	// 3. Init local blob cache & check reusable layers in local Docker/Podman
	cache, err := downloader.NewBlobCache(cfg.CacheDir, cfg.CacheMaxGB)
	if err != nil {
		return fmt.Errorf("init cache: %w", err)
	}

	reusedLayers := make(map[string]string)
	if rtBin := localstore.DetectRuntime(*reuseLocal); rtBin != "" {
		if diffIDs, derr := localstore.ParseConfigDiffIDs(configBytes); derr == nil && len(diffIDs) == len(manifest.Layers) {
			needInspect := false
			for _, layer := range manifest.Layers {
				if _, ok := cache.Lookup(layer.Digest, layer.Size); !ok {
					needInspect = true
					break
				}
			}
			if needInspect {
				if idx, ierr := localstore.IndexLocalLayers(ctx, rtBin); ierr == nil && len(idx) > 0 {
					byImg := make(map[string][]localstore.WantedLayer)
					var savedBytes int64
					for i, layer := range manifest.Layers {
						if _, ok := cache.Lookup(layer.Digest, layer.Size); ok {
							continue
						}
						diffID := strings.ToLower(strings.TrimSpace(diffIDs[i]))
						if refImg, ok := idx[diffID]; ok {
							byImg[refImg.ImageID] = append(byImg[refImg.ImageID], localstore.WantedLayer{
								Digest: layer.Digest,
								DiffID: diffID,
							})
							savedBytes += layer.Size
						}
					}
					if len(byImg) > 0 {
						reuseDir, rerr := os.MkdirTemp(filepath.Join(cfg.CacheDir, "tmp"), "reuse-*")
						if rerr == nil {
							defer os.RemoveAll(reuseDir)
							logf("[local] found reusable layers in %s (up to %s saved), extracting locally...", filepath.Base(rtBin), formatBytes(savedBytes))
							for imgID, wanted := range byImg {
								got, eerr := localstore.ExtractFromImage(ctx, rtBin, imgID, wanted, reuseDir)
								if eerr != nil {
									logf("[local] extract warning (%s): %v", imgID[:min(19, len(imgID))], eerr)
								}
								for dg, p := range got {
									reusedLayers[dg] = p
								}
							}
						}
					}
				}
			}
		}
	}

	dl := downloader.NewMultiDownloader(clients, cache, downloader.Options{
		ChunkSize:     cfg.ChunkSizeBytes(),
		MaxBulkChunks: cfg.MaxBulkChunks,
		WorkersPerMir: cfg.WorkersPerMirror,
		Logf:          logf,
	})

	layerFiles := make([]tarstream.LayerFile, len(manifest.Layers))
	for i, layer := range manifest.Layers {
		short := layer.Digest
		if len(short) > 19 {
			short = short[:19]
		}
		if localPath, ok := reusedLayers[layer.Digest]; ok {
			logf("[layer %d/%d] %s  reused from local store (%s)", i+1, len(manifest.Layers), short, formatBytes(layer.Size))
			layerFiles[i] = tarstream.LayerFile{
				Digest: layer.Digest,
				Path:   localPath,
			}
			continue
		}
		start := time.Now()
		var lastPrint time.Time
		path, cached, derr := dl.DownloadBlob(ctx, ref.Repository, layer.Digest, layer.Size, func(done, total, bps int64) {
			if time.Since(lastPrint) < 500*time.Millisecond && done < total {
				return
			}
			lastPrint = time.Now()
			pct := 0.0
			if total > 0 {
				pct = float64(done) * 100 / float64(total)
			}
			fmt.Fprintf(os.Stderr, "\r[layer %d/%d] %s  %5.1f%%  %s/%s  (%s/s)   ",
				i+1, len(manifest.Layers), short, pct, formatBytes(done), formatBytes(total), formatBytes(bps))
		})
		if derr != nil {
			fmt.Fprintln(os.Stderr)
			return fmt.Errorf("download layer %s: %w", short, derr)
		}
		if cached {
			logf("[layer %d/%d] %s  cached (%s)", i+1, len(manifest.Layers), short, formatBytes(layer.Size))
		} else {
			elapsed := time.Since(start)
			avgBPS := int64(0)
			if elapsed.Seconds() > 0 {
				avgBPS = int64(float64(layer.Size) / elapsed.Seconds())
			}
			fmt.Fprintf(os.Stderr, "\r[layer %d/%d] %s  100.0%%  %s  (%s/s, %s)\n",
				i+1, len(manifest.Layers), short, formatBytes(layer.Size), formatBytes(avgBPS), elapsed.Round(10*time.Millisecond))
		}
		layerFiles[i] = tarstream.LayerFile{
			Digest: layer.Digest,
			Path:   path,
		}
	}

	// 4. Stream Docker tar to stdout or -o file
	var out io.Writer = os.Stdout
	var outFile *os.File
	if *outputPath != "" {
		outFile, err = os.Create(*outputPath)
		if err != nil {
			return err
		}
		defer outFile.Close()
		out = outFile
		logf("[export] writing image tar to %s ...", *outputPath)
	} else {
		logf("[export] streaming image tar to stdout ...")
	}

	if err := tarstream.WriteDockerTar(out, ref.RepoTag(), manifest.Config.Digest, configBytes, layerFiles); err != nil {
		return fmt.Errorf("stream tar: %w", err)
	}

	cache.Prune()
	logf("[ocijet] done: %s", ref.RepoTag())
	return nil
}

func runProbe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configPath := fs.String("config", "", "path to config.json")
	regName := fs.String("registry", "docker.io", "registry to probe mirrors for")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	logf := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", a...)
	}

	var cfRouter *cfroute.Router
	if cfg.CFRoute.Enabled {
		cfRouter = cfroute.NewRouter(cfg.CFRoute, cfg.CacheDir, logf)
		cands, perr := cfRouter.Probe(ctx, "", "")
		if perr != nil {
			fmt.Fprintf(os.Stderr, "CF probe failed: %v\n", perr)
		} else {
			fmt.Println("=== Cloudflare Optimized IPs ===")
			for i, c := range cands {
				fmt.Printf("  #%d  %-16s  RTT: %4dms  Speed: %s/s\n", i+1, c.IP, c.RTTMs, formatBytes(c.SpeedBPS))
			}
			fmt.Println()
		}
	}

	healthStore := registry.NewHealthStore(cfg.CacheDir)
	mirrors := cfg.MirrorsForRegistry(*regName)
	fmt.Printf("=== Mirrors for %s (%d) ===\n", *regName, len(mirrors))
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, m := range mirrors {
		wg.Add(1)
		go func(mc config.MirrorConfig) {
			defer wg.Done()
			c := registry.NewClient(mc, cfRouter)
			pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			rtt, err := c.Ping(pctx)
			healthStore.Record(mc.URL, err == nil, rtt)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				fmt.Printf("  %-20s %-35s  FAIL (%v)\n", mc.Name, mc.URL, err)
			} else {
				fmt.Printf("  %-20s %-35s  OK   (%dms)\n", mc.Name, mc.URL, rtt.Milliseconds())
			}
		}(m)
	}
	wg.Wait()
	healthStore.Save()
	return nil
}

func runCache(args []string) error {
	if len(args) < 1 || args[0] != "clean" {
		return fmt.Errorf("usage: ocijet cache clean")
	}
	cfg, err := config.Load("")
	if err != nil {
		return err
	}
	cache, err := downloader.NewBlobCache(cfg.CacheDir, cfg.CacheMaxGB)
	if err != nil {
		return err
	}
	freed, err := cache.Clean()
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "cleaned cache at %s (freed %s)\n", cfg.CacheDir, formatBytes(freed))
	return nil
}

func runConfig(args []string) error {
	if len(args) < 1 || args[0] != "init" {
		return fmt.Errorf("usage: ocijet config init")
	}
	p := config.DefaultConfigPath()
	if p == "" {
		return fmt.Errorf("cannot determine home directory")
	}
	if _, err := os.Stat(p); err == nil {
		return fmt.Errorf("config already exists at %s", p)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(config.DefaultConfig(), "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(p, raw, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote default config to %s\n", p)
	return nil
}

// parseInterspersedFlags allows flags to appear before or after positional arguments
// (e.g. `ocijet pull nginx -o nginx.tar` as well as `ocijet pull -o nginx.tar nginx`).
func parseInterspersedFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	cur := args
	for len(cur) > 0 {
		if err := fs.Parse(cur); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			break
		}
		if rest[0] == "--" {
			pos = append(pos, rest[1:]...)
			break
		}
		pos = append(pos, rest[0])
		cur = rest[1:]
	}
	return pos, nil
}

func parsePlatform(s string) (osName, arch, variant string) {
	parts := strings.Split(strings.TrimSpace(s), "/")
	osName = runtime.GOOS
	arch = runtime.GOARCH
	if len(parts) >= 1 && parts[0] != "" {
		osName = parts[0]
	}
	if len(parts) >= 2 && parts[1] != "" {
		arch = parts[1]
	}
	if len(parts) >= 3 {
		variant = parts[2]
	}
	return osName, arch, variant
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
