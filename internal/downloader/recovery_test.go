package downloader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ocijet/internal/config"
	"ocijet/internal/digest"
	"ocijet/internal/registry"
)

func fixture(t *testing.T, h http.HandlerFunc, opts Options) *MultiDownloader {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cache, err := NewBlobCache(t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	return NewMultiDownloader([]*registry.Client{registry.NewClient(config.MirrorConfig{Name: "test", URL: srv.URL}, nil)}, cache, opts)
}

func TestRangeFallback(t *testing.T) {
	data := bytes.Repeat([]byte("hello"), 1<<20)
	dg := digest.Sum(data)
	for _, mode := range []string{"ignored", "wrong-offset", "short", "stalled", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			var directs atomic.Int32
			dl := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == "" {
					directs.Add(1)
					_, _ = w.Write(data)
					return
				}
				if mode == "ignored" {
					w.WriteHeader(200)
					return
				}
				var start, end int
				if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
					t.Error(err)
					return
				}
				if mode == "wrong-offset" {
					start++
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
				w.WriteHeader(206)
				switch mode {
				case "stalled":
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				case "corrupt":
					_, _ = w.Write(make([]byte, end-start+1))
				default:
					_, _ = w.Write(data[start : start+100])
				}
			}, Options{WorkersPerMir: 4, ChunkSize: 1 << 20, IdleTimeout: 300 * time.Millisecond})
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			path, hit, err := dl.DownloadBlob(ctx, "app", dg, int64(len(data)), nil)
			if err != nil || hit || directs.Load() != 1 {
				t.Fatalf("hit=%v direct=%d err=%v", hit, directs.Load(), err)
			}
			if err := digest.VerifyFile(ctx, path, dg); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestResumeAcrossDownloaders(t *testing.T) {
	data := bytes.Repeat([]byte("abc"), 1<<20)
	dg := digest.Sum(data)
	var first, full atomic.Int32
	d := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
			first.Add(1)
		}
		if r.Header.Get("Range") == "" {
			full.Add(1)
		}
		http.ServeContent(w, r, "layer", time.Time{}, bytes.NewReader(data))
	}, Options{ChunkSize: 1 << 20})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, _, err := d.DownloadBlob(ctx, "test", dg, int64(len(data)), func(done, _, _ int64) {
		if done >= 1<<20 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	var resumed int64
	d2 := NewMultiDownloader([]*registry.Client{d.mirrors[0].client}, d.cache, Options{ChunkSize: 1 << 20, OnResume: func(_ string, n int64) { resumed = n }})
	_, hit, err := d2.DownloadBlob(t.Context(), "test", dg, int64(len(data)), nil)
	if err != nil || hit || resumed != 1<<20 || first.Load() != 1 || full.Load() != 0 {
		t.Fatalf("hit=%v resumed=%d first=%d full=%d err=%v", hit, resumed, first.Load(), full.Load(), err)
	}
	entries, err := d.cache.List()
	if err != nil || len(entries) != 1 || entries[0].Partial {
		t.Fatalf("cache entries %v, %v", entries, err)
	}
}

func TestConcurrentCacheAndRepair(t *testing.T) {
	data := []byte("verified")
	dg := digest.Sum(data)
	var requests atomic.Int32
	d := fixture(t, func(w http.ResponseWriter, r *http.Request) { requests.Add(1); _, _ = w.Write(data) }, Options{})
	path, _ := d.cache.PathFor(dg)
	corrupt := func() {
		if err := os.WriteFile(path, []byte("tampered"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	corrupt()
	errs := make(chan error, 2)
	for range 2 {
		go func() { _, _, err := d.DownloadBlob(t.Context(), "test", dg, int64(len(data)), nil); errs <- err }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("want one fetch, got %d", requests.Load())
	}
	lock, err := d.cache.Lock(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.cache.Clean(); err == nil {
		t.Fatal("clean during active pull")
	}
	_ = lock.Close()
	corrupt()
	n, bad, err := d.cache.Verify(t.Context())
	if err != nil || bad != 1 || n != 1 {
		t.Fatalf("verify %d/%d: %v", bad, n, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("corrupt blob retained")
	}
}

func TestLimitRateCancellation(t *testing.T) {
	d := fixture(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("a")) }, Options{LimitRate: 1, IdleTimeout: 100 * time.Millisecond})
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, _, err := d.DownloadBlob(ctx, "test", digest.Sum([]byte("a")), 1, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
}
