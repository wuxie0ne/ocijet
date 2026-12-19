//go:build linux && !android

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"unsafe"

	"ocijet/internal/buildinfo"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		printUsage()
		return flag.ErrHelp
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "pull":
		return runPull(ctx, rest)
	case "inspect":
		return runInspect(ctx, rest)
	case "probe":
		return runProbe(ctx, rest)
	case "cache":
		return runCache(ctx, rest)
	case "config":
		return runConfig(rest)
	case "version", "-v", "--version":
		fmt.Printf("ocijet v%s (%s/%s)\n", buildinfo.Version, runtime.GOOS, runtime.GOARCH)
	case "help", "-h", "--help":
		if len(rest) == 1 && cmd == "help" && rest[0] != "help" {
			return run(ctx, []string{rest[0], "--help"})
		}
		printUsage()
	default:
		return fmt.Errorf("unknown command %q (try ocijet --help)", cmd)
	}
	return nil
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `ocijet v%s · Pull Linux container images from multiple mirrors

Usage
  ocijet pull [flags] IMAGE [IMAGE ...]    Stream, save or load images
  ocijet inspect [flags] IMAGE             Show platform, digest and layers
  ocijet probe [--registry HOST] [--json]  Test configured mirrors
  ocijet cache ls|verify|clean             Manage local layers
  ocijet config init [--config FILE]       Write a starter configuration
  ocijet version                           Print the installed version

Examples
  ocijet pull nginx --load
  ocijet pull alpine:3.20 | podman load
  ocijet pull --platform linux/arm64 nginx redis -o bundle.tar
  ocijet inspect nginx --json

Use ocijet COMMAND --help to see the options.
`, buildinfo.Version)
}

func terminalSize(f *os.File) (cols, rows int, ok bool) {
	var size [4]uint16
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&size)))
	return int(size[1]), int(size[0]), errno == 0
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
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
