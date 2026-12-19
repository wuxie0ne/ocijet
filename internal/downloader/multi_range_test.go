package downloader

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"ocijet/internal/config"
	content "ocijet/internal/digest"
	"ocijet/internal/registry"
)

func TestMultiRangeDownloadAndCache(t *testing.T) {
	// Create a 5.5MB deterministic blob
	blobData := make([]byte, 5*1024*1024+512*1024)
	for i := range blobData {
		blobData[i] = byte((i * 31) % 251)
	}
	sum := sha256.Sum256(blobData)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng == "" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(blobData)
			return
		}
		parts := strings.Split(strings.TrimPrefix(rng, "bytes="), "-")
		start, _ := strconv.ParseInt(parts[0], 10, 64)
		end, _ := strconv.ParseInt(parts[1], 10, 64)
		if end >= int64(len(blobData)) {
			end = int64(len(blobData)) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(blobData)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(blobData[start : end+1])
	})

	srv1 := httptest.NewServer(handler)
	defer srv1.Close()
	srv2 := httptest.NewServer(handler)
	defer srv2.Close()

	c1 := registry.NewClient(config.MirrorConfig{Name: "m1", URL: srv1.URL}, nil)
	c2 := registry.NewClient(config.MirrorConfig{Name: "m2", URL: srv2.URL}, nil)

	cache, err := NewBlobCache(t.TempDir(), 1)
	if err != nil {
		t.Fatalf("NewBlobCache: %v", err)
	}

	dl := NewMultiDownloader([]*registry.Client{c1, c2}, cache, Options{
		ChunkSize:     1 << 20, // 1MB chunks -> 6 chunks across 2 mirrors
		MaxBulkChunks: 2,
		WorkersPerMir: 1,
	})

	path, hit, err := dl.DownloadBlob(context.Background(), "library/test", digest, int64(len(blobData)), nil)
	if err != nil {
		t.Fatalf("DownloadBlob failed: %v", err)
	}
	if hit {
		t.Fatalf("expected cache miss on first download")
	}

	// Second call must hit cache
	path2, hit2, err := dl.DownloadBlob(context.Background(), "library/test", digest, int64(len(blobData)), nil)
	if err != nil || !hit2 || path2 != path {
		t.Fatalf("expected cache hit on second download, got path=%q hit=%v err=%v", path2, hit2, err)
	}

	if err := content.VerifyFile(t.Context(), path, digest); err != nil {
		t.Fatalf("VerifyFileSHA256 failed: %v", err)
	}

}
