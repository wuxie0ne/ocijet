//go:build linux && !android

package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"ocijet/internal/digest"
)

func TestParseInterspersedFlags(t *testing.T) {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	out := fs.String("o", "", "")
	platform := fs.String("platform", "", "")
	noCF := fs.Bool("no-cf", false, "")

	pos, err := parseInterspersedFlags(fs, []string{"nginx:latest", "-o", "nginx.tar", "--platform", "linux/amd64", "--no-cf"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pos) != 1 || pos[0] != "nginx:latest" {
		t.Fatalf("pos = %v, want [nginx:latest]", pos)
	}
	if *out != "nginx.tar" || *platform != "linux/amd64" || !*noCF {
		t.Fatalf("got out=%q platform=%q noCF=%v", *out, *platform, *noCF)
	}
}

func TestPullRejectsNonLinuxPlatform(t *testing.T) {
	err := runPull(t.Context(), []string{"nginx", "--platform", "windows/amd64", "-o", filepath.Join(t.TempDir(), "image.tar")})
	if err == nil || !strings.Contains(err.Error(), `unsupported image platform "windows/amd64"`) {
		t.Fatalf("expected a platform error, got %v", err)
	}
}

func TestPullRejectsNonLinuxSinglePlatformImage(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := `{"os":"windows","architecture":"amd64"}`
	dg := digest.Sum([]byte(cfg))
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/app/manifests/latest":
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_, _ = fmt.Fprintf(w, `{"schemaVersion":2,"config":{"digest":%q,"size":%d},"layers":[]}`, dg, len(cfg))
		case "/v2/app/blobs/" + dg:
			_, _ = io.WriteString(w, cfg)
		default:
			t.Errorf("unexpected registry request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer registry.Close()

	image := strings.TrimPrefix(registry.URL, "http://") + "/app"
	err := runPull(t.Context(), []string{"--no-cf", "-o", filepath.Join(t.TempDir(), "image.tar"), image})
	if err == nil || !strings.Contains(err.Error(), `unsupported image OS "windows"`) {
		t.Fatalf("expected an image OS error, got %v", err)
	}
}
