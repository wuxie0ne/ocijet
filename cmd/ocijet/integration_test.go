//go:build linux && !android

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ocijet/internal/digest"
	"ocijet/internal/registry"
)

type testImage struct {
	host                   string
	manifest               registry.ImageManifest
	requests, active, peak atomic.Int32
}

func serveImage(t *testing.T) *testImage {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	img := &testImage{}
	m := &img.manifest
	m.MediaType = registry.MediaTypeOCIImageManifest
	m.SchemaVersion = 2
	blobs := map[string][]byte{}
	add := func(kind string, data []byte) registry.Descriptor {
		dg := digest.Sum(data)
		blobs[dg] = data
		return registry.Descriptor{Digest: dg, Size: int64(len(data)), MediaType: kind}
	}
	var ids []string
	for i := 0; i < 3; i++ {
		var uncompressed, compressed bytes.Buffer
		tw := tar.NewWriter(&uncompressed)
		if err := tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("file%d", i), Size: 1, Mode: 0644}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, digest.Sum(uncompressed.Bytes()))
		gz := gzip.NewWriter(&compressed)
		if _, err := gz.Write(uncompressed.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		m.Layers = append(m.Layers, add("application/vnd.oci.image.layer.v1.tar+gzip", compressed.Bytes()))
	}
	cfg, _ := json.Marshal(map[string]any{"os": "linux", "architecture": "amd64", "rootfs": map[string]any{"type": "layers", "diff_ids": ids}})
	m.Config = add("application/vnd.oci.image.config.v1+json", cfg)
	m.Raw, _ = json.Marshal(m)
	m.Digest = digest.Sum(m.Raw)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			_, _ = w.Write([]byte("{}"))
		case strings.Contains(r.URL.Path, "/manifests/"):
			_, _ = w.Write(m.Raw)
		case strings.Contains(r.URL.Path, "/blobs/"):
			dg := filepath.Base(r.URL.Path)
			b, ok := blobs[dg]
			if !ok {
				http.NotFound(w, r)
				return
			}
			if dg != m.Config.Digest {
				img.requests.Add(1)
				n := img.active.Add(1)
				defer img.active.Add(-1)
				for old := img.peak.Load(); n > old; old = img.peak.Load() {
					if img.peak.CompareAndSwap(old, n) {
						break
					}
				}
				time.Sleep(40 * time.Millisecond)
			}
			_, _ = w.Write(b)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	img.host = strings.TrimPrefix(srv.URL, "http://")
	return img
}

func capture(t *testing.T, args ...string) ([]byte, string, error) {
	t.Helper()
	dir := t.TempDir()
	open := func(name string) *os.File {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	stdout, stderr := open("out"), open("err")
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = stdout, stderr
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr; _ = stdout.Close(); _ = stderr.Close() }()
	err := run(t.Context(), args)
	out, _ := os.ReadFile(stdout.Name())
	logs, _ := os.ReadFile(stderr.Name())
	return out, string(logs), err
}

func readTar(t *testing.T, raw []byte) map[string][]byte {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(raw))
	entries := map[string][]byte{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return entries
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, seen := entries[h.Name]; seen {
			t.Fatalf("duplicate entry %s", h.Name)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		entries[h.Name] = data
	}
}

func TestBatchAndOCIArchives(t *testing.T) {
	img := serveImage(t)
	ref := img.host + "/demo:v1"
	out, logs, err := capture(t, "pull", ref, "--jobs", "3", img.host+"/other:v2", "--reuse-local", "off", "--platform", "linux/amd64", "--progress", "plain")
	if err != nil || strings.Contains(logs, "\033") || !strings.Contains(logs, "shared") {
		t.Fatalf("pull: %v %s", err, logs)
	}
	if img.requests.Load() != 3 || img.peak.Load() != 2 {
		t.Fatalf("requests=%d peak=%d", img.requests.Load(), img.peak.Load())
	}
	entries := readTar(t, out)
	var saved []struct{ Layers, RepoTags []string }
	if err := json.Unmarshal(entries["manifest.json"], &saved); err != nil || len(saved) != 2 || len(entries) != 5 {
		t.Fatalf("batch: %+v, %v", saved, err)
	}
	for _, entry := range saved {
		for i, name := range entry.Layers {
			if digest.Sum(entries[name]) != img.manifest.Layers[i].Digest {
				t.Fatal("wrong layer order")
			}
		}
	}
	out, logs, err = capture(t, "pull", ref, "--format", "oci", "--platform", "linux/amd64", "-q")
	if err != nil || logs != "" || img.requests.Load() != 3 {
		t.Fatalf("cached: %v %s", err, logs)
	}
	entries = readTar(t, out)
	var index registry.ManifestList
	if err := json.Unmarshal(entries["index.json"], &index); err != nil || len(index.Manifests) != 1 {
		t.Fatal("invalid OCI index")
	}
	desc := index.Manifests[0]
	if desc.Digest != img.manifest.Digest || desc.Annotations["org.opencontainers.image.ref.name"] != ref {
		t.Fatalf("unexpected descriptor: %+v", desc)
	}
	for name, data := range entries {
		if h, ok := strings.CutPrefix(name, "blobs/sha256/"); ok && digest.Sum(data) != "sha256:"+h {
			t.Fatal("incorrect OCI blob")
		}
	}
}

func TestInspectProbeAndCache(t *testing.T) {
	img := serveImage(t)
	ref := img.host + "/demo"
	for _, args := range [][]string{{"inspect", ref, "--platform", "linux/amd64", "--json"}, {"probe", "--registry", img.host, "--no-cf", "--json"}} {
		out, _, err := capture(t, args...)
		if err != nil || !json.Valid(out) || img.requests.Load() != 0 {
			t.Fatalf("metadata: %v %s", err, out)
		}
	}
	path := filepath.Join(t.TempDir(), "output.tar")
	out, logs, err := capture(t, "pull", ref, "-o", path, "--no-cache", "--platform", "linux/amd64", "--reuse-local", "off", "--progress", "tty")
	if err != nil || len(out) != 0 || !strings.Contains(logs, "Total") {
		t.Fatalf("output: %v %s", err, logs)
	}
	saved, err := os.ReadFile(path)
	if err != nil || len(saved) == 0 {
		t.Fatal("missing archive")
	}
	for _, sub := range []string{"ls", "verify", "clean"} {
		out, _, err = capture(t, "cache", sub)
		if err != nil || (sub == "ls" && !strings.Contains(string(out), "0 entries")) {
			t.Fatalf("cache: %s %v", out, err)
		}
	}
	bad := ref + "@sha256:" + strings.Repeat("0", 64)
	if _, _, err := capture(t, "pull", bad, "-o", path); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("bad digest: %v", err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(saved, after) {
		t.Fatal("changed previously saved archive")
	}
}

func TestLoader(t *testing.T) {
	img := serveImage(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "received.tar")
	t.Setenv("OUTPUT", path)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	script := "#!/bin/sh\n[ \"$1\" = info ] && exit 0\n[ \"$1\" = load ] || exit 2\ncat >\"$OUTPUT\"\necho loaded\nexit ${EXIT_CODE:-0}\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	args := []string{"pull", img.host + "/demo", "--load", "--reuse-local", "off", "--platform", "linux/amd64"}
	t.Setenv("EXIT_CODE", "0")
	out, logs, err := capture(t, args...)
	if err != nil || len(out) != 0 || !strings.Contains(logs, "loaded") {
		t.Fatalf("load: %v %s", err, logs)
	}
	raw, _ := os.ReadFile(path)
	if len(readTar(t, raw)) != 5 {
		t.Fatal("wrong loader input")
	}
	t.Setenv("EXIT_CODE", "7")
	if _, _, err := capture(t, args...); err == nil || !strings.Contains(err.Error(), "exit status 7") {
		t.Fatalf("missed failed load: %v", err)
	}
}

func TestHelpAndOptions(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, cmd := range []string{"pull", "inspect", "probe", "cache", "config"} {
		if _, logs, err := capture(t, cmd, "--help"); !errors.Is(err, flag.ErrHelp) || !strings.Contains(logs, "Usage") {
			t.Errorf("%s help %q %v", cmd, logs, err)
		}
	}
	for _, args := range [][]string{{"--jobs", "0"}, {"--format", "zip"}, {"--load", "-o", "out.tar"}, {"--progress", "never"}, {"-q", "-v"}, {"--reuse-local", "test"}, {"--limit-rate", "-5"}, {"--auth", "docker", "--mirror", "https://mirror.example.org"}, {"--platform", "linux/amd64/v2/extra"}} {
		if _, _, err := imageOptions("pull", append(args, "demo")); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	if n, err := parseRate("20M"); n != 20<<20 || err != nil {
		t.Fatal("invalid rate")
	}
	file := filepath.Join(t.TempDir(), "config.json")
	if err := runConfig([]string{"init", "--config", file}); err != nil {
		t.Fatal(err)
	}
	if err := runConfig([]string{"init", "--config", file}); err == nil {
		t.Fatal("overwrote config")
	}
	st, err := os.Stat(file)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("config permissions")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := runPull(ctx, []string{"nginx", "--no-cache", "--no-cf", "-o", file}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled pull: %v", err)
	}
}

func TestRejectUnsafeOptionsBeforeNetwork(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, args := range [][]string{
		{"pull", "demo", "--mirror", "https://user:do-not-print@mirror.example.org"},
		{"pull", "demo", "--authfile", ""},
		{"inspect", "demo", "--auth="},
		{"pull", "demo", "demo:latest@sha256:" + strings.Repeat("1", 64)},
		{"probe", "--registry", "user:do-not-print@registry.example.org"},
	} {
		out, logs, err := capture(t, args...)
		if err == nil || len(out) != 0 || strings.Contains(logs+err.Error(), "do-not-print") {
			t.Errorf("bad option handling: %v %q", err, logs)
		}
	}
}
