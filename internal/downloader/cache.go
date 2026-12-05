package downloader

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// BlobCache manages content-addressed local layer storage under <dir>/blobs/sha256/<hex>.
type BlobCache struct {
	rootDir  string
	maxBytes int64
}

// NewBlobCache initializes a BlobCache directory.
func NewBlobCache(rootDir string, maxGB int64) (*BlobCache, error) {
	if err := os.MkdirAll(filepath.Join(rootDir, "blobs", "sha256"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(rootDir, "tmp"), 0o755); err != nil {
		return nil, err
	}
	if maxGB <= 0 {
		maxGB = 10
	}
	return &BlobCache{
		rootDir:  rootDir,
		maxBytes: maxGB * 1024 * 1024 * 1024,
	}, nil
}

// PathFor returns the final cache file path for a sha256 digest.
func (c *BlobCache) PathFor(digest string) (string, error) {
	hexPart, err := digestHex(digest)
	if err != nil {
		return "", err
	}
	return filepath.Join(c.rootDir, "blobs", "sha256", hexPart), nil
}

// TempPathFor returns a temporary partial download path.
func (c *BlobCache) TempPathFor(digest string) (string, error) {
	hexPart, err := digestHex(digest)
	if err != nil {
		return "", err
	}
	return filepath.Join(c.rootDir, "tmp", fmt.Sprintf("%s.%d.part", hexPart, time.Now().UnixNano())), nil
}

// Lookup checks if a digest exists locally with the expected size.
// If present, it touches mtime for LRU tracking and returns its path.
func (c *BlobCache) Lookup(digest string, expectedSize int64) (string, bool) {
	p, err := c.PathFor(digest)
	if err != nil {
		return "", false
	}
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return "", false
	}
	if expectedSize > 0 && fi.Size() != expectedSize {
		_ = os.Remove(p)
		return "", false
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now)
	return p, true
}

// Commit verifies SHA256 of tmpPath and atomically moves it into the cache.
func (c *BlobCache) Commit(tmpPath, digest string) (string, error) {
	if err := VerifyFileSHA256(tmpPath, digest); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	dst, err := c.PathFor(digest)
	if err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return dst, nil
}

// Clean removes all cached blobs and temp files.
func (c *BlobCache) Clean() (int64, error) {
	var freed int64
	for _, sub := range []string{filepath.Join("blobs", "sha256"), "tmp"} {
		dir := filepath.Join(c.rootDir, sub)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if info, err := e.Info(); err == nil {
				freed += info.Size()
			}
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
	return freed, nil
}

// Prune evicts oldest cached blobs when total cache size exceeds maxBytes.
func (c *BlobCache) Prune() {
	dir := filepath.Join(c.rootDir, "blobs", "sha256")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type item struct {
		path  string
		size  int64
		mtime time.Time
	}
	var items []item
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		total += info.Size()
		items = append(items, item{
			path:  filepath.Join(dir, e.Name()),
			size:  info.Size(),
			mtime: info.ModTime(),
		})
	}
	if total <= c.maxBytes {
		return
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].mtime.Before(items[j].mtime)
	})
	for _, it := range items {
		if total <= c.maxBytes {
			break
		}
		if err := os.Remove(it.path); err == nil {
			total -= it.size
		}
	}
}

// VerifyFileSHA256 computes the SHA256 of path and compares it with "sha256:<hex>".
func VerifyFileSHA256(path, expectedDigest string) error {
	wantHex, err := digestHex(expectedDigest)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	gotHex := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(gotHex, wantHex) {
		return fmt.Errorf("sha256 mismatch: got %s, want %s", gotHex, wantHex)
	}
	return nil
}

func digestHex(digest string) (string, error) {
	if !strings.HasPrefix(digest, "sha256:") {
		return "", fmt.Errorf("unsupported digest format %q", digest)
	}
	h := strings.TrimPrefix(digest, "sha256:")
	if len(h) != 64 {
		return "", fmt.Errorf("invalid sha256 length in %q", digest)
	}
	return strings.ToLower(h), nil
}
