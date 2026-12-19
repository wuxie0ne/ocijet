//go:build linux && !android

package main

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"ocijet/internal/config"
	"ocijet/internal/imageref"
	"ocijet/internal/registry"
)

type options struct {
	cfg                                      *config.Config
	target                                   registry.Platform
	overrides                                []config.MirrorConfig
	auth, authFile                           string
	timeout                                  time.Duration
	noCache, quiet, verbose, json            bool
	output, format, progress, reuse, runtime string
	load                                     bool
	rate                                     int64
}

func imageOptions(cmd string, args []string) (*options, []imageref.Ref, error) {
	o := &options{}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.Usage = func() {
		usage := "IMAGE"
		if cmd == "pull" {
			usage += " [IMAGE ...]"
		}
		_, _ = fmt.Fprintf(fs.Output(), "Usage: ocijet %s [flags] %s\n\n", cmd, usage)
		fs.PrintDefaults()
	}
	cfgPath := fs.String("config", "", "read configuration from FILE")
	platform := fs.String("platform", "linux/"+runtime.GOARCH, "target linux/arch[/variant]")
	noCF := fs.Bool("no-cf", false, "disable Cloudflare IP optimization")
	fs.BoolVar(&o.noCache, "no-cache", false, "use temporary storage only")
	fs.BoolVar(&o.verbose, "v", false, "show mirror and transfer diagnostics")
	fs.BoolVar(&o.verbose, "verbose", false, "show mirror and transfer diagnostics")
	fs.DurationVar(&o.timeout, "timeout", 0, "overall time limit, e.g. 10m (0 disables)")
	fs.StringVar(&o.auth, "auth", "", "use docker credentials directly at the registry")
	fs.StringVar(&o.authFile, "authfile", "", "read inline Docker auths from FILE, implies --auth docker")
	// Validate after parsing so flag's error formatter cannot echo an
	// accidentally pasted credential-bearing URL.
	var mirrorURLs []string
	fs.Func("mirror", "use only this registry base URL (repeatable)", func(raw string) error {
		mirrorURLs = append(mirrorURLs, raw)
		return nil
	})
	var jobs, chunk int
	var rate string
	if cmd == "pull" {
		fs.StringVar(&o.output, "o", "", "write archive to FILE")
		fs.StringVar(&o.output, "output", "", "write archive to FILE")
		fs.StringVar(&o.format, "format", "docker", "archive format: docker or oci")
		fs.BoolVar(&o.load, "load", false, "import directly with Docker or Podman")
		fs.StringVar(&o.runtime, "runtime", "auto", "loader: auto, docker or podman")
		fs.StringVar(&o.reuse, "reuse-local", "auto", "reuse local layers: auto, docker, podman or off")
		fs.IntVar(&jobs, "jobs", 0, "concurrent layers (1..32, default from config)")
		fs.IntVar(&chunk, "chunk-mb", 0, "chunk size in MiB (1..32, default from config)")
		fs.StringVar(&rate, "limit-rate", "", "aggregate layer rate in bytes/s (K, M or G), e.g. 20M")
		fs.StringVar(&o.progress, "progress", "auto", "progress style: auto, plain or tty")
		fs.BoolVar(&o.quiet, "q", false, "only print errors")
		fs.BoolVar(&o.quiet, "quiet", false, "only print errors")
	} else {
		fs.BoolVar(&o.json, "json", false, "print image metadata as JSON")
	}
	names, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return nil, nil, err
	}
	var invalid string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "auth", "authfile", "config", "o", "output", "limit-rate":
			if strings.TrimSpace(f.Value.String()) == "" {
				invalid = f.Name
			}
		}
	})
	if invalid != "" {
		return nil, nil, fmt.Errorf("--%s cannot be empty", invalid)
	}
	urls := make(map[string]bool)
	for _, raw := range mirrorURLs {
		u, err := config.MirrorURL(raw)
		if err != nil {
			return nil, nil, err
		}
		if !urls[u] {
			urls[u] = true
			o.overrides = append(o.overrides, config.MirrorConfig{Name: u, URL: u})
		}
	}
	if len(names) == 0 {
		return nil, nil, fmt.Errorf("missing image reference (try ocijet %s --help)", cmd)
	}
	if cmd == "inspect" && len(names) != 1 {
		return nil, nil, fmt.Errorf("inspect expects one image")
	}
	refs := make([]imageref.Ref, 0, len(names))
	seen := make(map[string]bool)
	tags := make(map[string]bool)
	for _, name := range names {
		ref, err := imageref.Parse(name)
		if err != nil {
			return nil, nil, err
		}
		if !seen[ref.String()] {
			if tag := ref.RepoTag(); tag != "" {
				if tags[tag] {
					return nil, nil, fmt.Errorf("multiple inputs would assign tag %s", tag)
				}
				tags[tag] = true
			}
			refs = append(refs, ref)
			seen[ref.String()] = true
		}
	}
	o.target, err = parsePlatform(*platform)
	if err != nil {
		return nil, nil, err
	}
	if o.timeout < 0 {
		return nil, nil, fmt.Errorf("--timeout cannot be negative")
	}
	if o.authFile != "" && o.auth == "" {
		o.auth = "docker"
	}
	if o.auth != "" && (o.auth != "docker" || len(o.overrides) > 0) {
		return nil, nil, fmt.Errorf("only --auth docker is supported and it cannot be combined with --mirror")
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return nil, nil, fmt.Errorf("load config: %w", err)
	}
	o.cfg = cfg
	if *noCF || o.auth != "" {
		cfg.CFRoute.Enabled = false
	}
	if cmd == "pull" {
		if o.load && (o.output != "" || o.format != "docker") {
			return nil, nil, fmt.Errorf("--load requires docker format without -o")
		}
		if !o.load && o.runtime != "auto" {
			return nil, nil, fmt.Errorf("--runtime requires --load")
		}
		if o.quiet && o.verbose {
			return nil, nil, fmt.Errorf("--quiet and --verbose cannot be combined")
		}
		for _, item := range []struct {
			name, value string
			choices     []string
		}{
			{"format", o.format, []string{"docker", "oci"}},
			{"reuse-local", o.reuse, []string{"auto", "docker", "podman", "off"}},
			{"runtime", o.runtime, []string{"auto", "docker", "podman"}},
			{"progress", o.progress, []string{"auto", "plain", "tty"}},
		} {
			if !slices.Contains(item.choices, item.value) {
				return nil, nil, fmt.Errorf("--%s must be one of %s", item.name, strings.Join(item.choices, ", "))
			}
		}
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "jobs":
				cfg.Jobs = jobs
			case "chunk-mb":
				cfg.ChunkSizeMB = chunk
			}
		})
		if cfg.Jobs < 1 || cfg.Jobs > 32 || cfg.ChunkSizeMB < 1 || cfg.ChunkSizeMB > 32 {
			return nil, nil, fmt.Errorf("--jobs and --chunk-mb must be between 1 and 32")
		}
		if rate != "" {
			o.rate, err = parseRate(rate)
			if err != nil {
				return nil, nil, err
			}
		}
		if _, _, tty := terminalSize(os.Stdout); tty && o.output == "" && !o.load {
			return nil, nil, fmt.Errorf("stdout is a terminal: use --load, -o FILE or pipe to docker load")
		}
	}
	return o, refs, nil
}

var platformPattern = regexp.MustCompile(`^linux/[a-z0-9_]+(/[a-z0-9._-]+)?$`)

func parsePlatform(s string) (registry.Platform, error) {
	normalized := strings.ToLower(strings.TrimSpace(s))
	if !platformPattern.MatchString(normalized) {
		return registry.Platform{}, fmt.Errorf("unsupported image platform %q: expected linux/arch[/variant]", s)
	}
	arch, variant, _ := strings.Cut(strings.TrimPrefix(normalized, "linux/"), "/")
	return registry.Platform{OS: "linux", Architecture: arch, Variant: variant}, nil
}

func parseRate(s string) (int64, error) {
	raw := strings.ToUpper(strings.TrimSpace(s))
	mult := int64(1)
	for i, unit := range []string{"K", "M", "G"} {
		if strings.HasSuffix(raw, unit) {
			mult = 1 << (10 * (i + 1))
			raw = strings.TrimSuffix(raw, unit)
			break
		}
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 || n > (1<<50)/mult {
		return 0, fmt.Errorf("invalid --limit-rate %q (try 20M)", s)
	}
	return n * mult, nil
}

func parseInterspersedFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	// Parse one flag at a time so -- stops parsing even after positionals.
	var pos []string
	for len(args) > 0 {
		a := args[0]
		if a == "--" {
			return append(pos, args[1:]...), nil
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			args = args[1:]
			continue
		}
		name, _, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		count := 1
		if f := fs.Lookup(name); f != nil && !hasValue && len(args) > 1 {
			if b, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !b.IsBoolFlag() {
				count++
			}
		}
		if err := fs.Parse(args[:count]); err != nil {
			return nil, err
		}
		args = args[count:]
	}
	return pos, nil
}
