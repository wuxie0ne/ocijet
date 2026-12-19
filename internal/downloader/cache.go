package downloader

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"ocijet/internal/digest"
)

// BlobCache manages verified content and incomplete range downloads separately.
type BlobCache struct {
	rootDir  string
	maxBytes int64
}

func NewBlobCache(rootDir string, maxGB int64) (*BlobCache, error) {
	if maxGB <= 0 {
		maxGB = 10
	}
	c := &BlobCache{rootDir: rootDir, maxBytes: maxGB << 30}
	for _, dir := range []string{c.blobs(), c.temp()} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func (c *BlobCache) blobs() string { return filepath.Join(c.rootDir, "blobs", "sha256") }
func (c *BlobCache) temp() string  { return filepath.Join(c.rootDir, "tmp") }

func (c *BlobCache) PathFor(d string) (string, error) {
	h, err := digest.Hex(d)
	if err != nil {
		return "", err
	}
	return filepath.Join(c.blobs(), h), nil
}

// A pull holds a shared lock until its archive is closed. Maintenance must
// never unlink files still being assembled, including in another process.
func (c *BlobCache) Lock(exclusive bool) (*os.File, error) {
	f, err := os.Open(c.rootDir)
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	if err = syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("cache busy: %w", err)
	}
	return f, nil
}

func (c *BlobCache) lockBlob(ctx context.Context, hex string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(c.temp(), hex+".lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// HasSize is a cheap hint for local-store discovery. It never authorizes reuse.
func (c *BlobCache) HasSize(d string, size int64) bool {
	path, err := c.PathFor(d)
	if err != nil {
		return false
	}
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular() && (size <= 0 || fi.Size() == size)
}

func (c *BlobCache) lookup(ctx context.Context, d string, size int64) (string, bool) {
	path, err := c.PathFor(d)
	if err != nil || !c.HasSize(d, size) {
		return "", false
	}
	if err := digest.VerifyFile(ctx, path, d); err != nil {
		if errors.Is(err, digest.ErrMismatch) {
			_ = os.Remove(path)
		}
		return "", false
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	return path, true
}

func (c *BlobCache) commit(ctx context.Context, tmp, d string) (string, error) {
	dst, err := c.PathFor(d)
	if err != nil {
		return "", err
	}
	if err := digest.VerifyFile(ctx, tmp, d); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return "", err
	}
	return dst, nil
}

type Entry struct {
	Digest   string
	Size     int64
	Modified time.Time
	Partial  bool
	path     string
}

func (c *BlobCache) List() ([]Entry, error) {
	var out []Entry
	for _, dir := range []string{c.blobs(), c.temp()} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			name := e.Name()
			partial := dir == c.temp()
			if partial {
				if !strings.HasSuffix(name, ".part") {
					continue
				}
				name, _, _ = strings.Cut(name, ".")
			}
			d := "sha256:" + name
			if _, err := digest.Hex(d); err != nil {
				continue
			}
			info, err := e.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() {
				continue
			}
			size := info.Size()
			if partial {
				// Range files may be sparse. Report actual allocated space.
				if st, ok := info.Sys().(*syscall.Stat_t); ok {
					size = st.Blocks * 512
				}
			}
			out = append(out, Entry{d, size, info.ModTime(), partial, filepath.Join(dir, e.Name())})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Modified.After(out[j].Modified) })
	return out, nil
}

// Verify evicts corrupt content. The next pull fetches it again.
func (c *BlobCache) Verify(ctx context.Context) (checked, removed int, err error) {
	lock, err := c.Lock(true)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = lock.Close() }()
	items, err := c.List()
	if err != nil {
		return 0, 0, err
	}
	for _, item := range items {
		if item.Partial {
			continue
		}
		checked++
		if e := digest.VerifyFile(ctx, item.path, item.Digest); e != nil {
			if ctx.Err() != nil {
				return checked, removed, ctx.Err()
			}
			if !errors.Is(e, digest.ErrMismatch) {
				return checked, removed, e
			}
			if err := os.Remove(item.path); err != nil {
				return checked, removed, err
			}
			removed++
		}
	}
	return checked, removed, nil
}

func (c *BlobCache) Clean() (int64, error) {
	lock, err := c.Lock(true)
	if err != nil {
		return 0, err
	}
	defer func() { _ = lock.Close() }()
	items, err := c.List()
	if err != nil {
		return 0, err
	}
	var freed int64
	for _, item := range items {
		if err := os.Remove(item.path); err != nil {
			return freed, err
		}
		freed += item.Size
	}
	entries, err := os.ReadDir(c.temp())
	if err != nil {
		return freed, err
	}
	for _, e := range entries {
		name := e.Name()
		hex, ext, _ := strings.Cut(name, ".")
		_, validErr := digest.Hex("sha256:" + hex)
		path := filepath.Join(c.temp(), name)
		if validErr == nil && (ext == "lock" || ext == "part.json") {
			if err := os.Remove(path); err != nil {
				return freed, err
			}
		} else if !e.IsDir() && strings.HasPrefix(name, "direct-") {
			if err := os.Remove(path); err != nil {
				return freed, err
			}
		} else if e.IsDir() && strings.HasPrefix(name, "reuse-") {
			if err := os.RemoveAll(path); err != nil {
				return freed, err
			}
		}
	}
	return freed, nil
}

// Prune is best-effort. Another concurrent pull will prune after it exits.
func (c *BlobCache) Prune() {
	lock, err := c.Lock(true)
	if err != nil {
		return
	}
	defer func() { _ = lock.Close() }()
	items, err := c.List()
	if err != nil {
		return
	}
	var total int64
	for _, item := range items {
		total += item.Size
	}
	for i := len(items) - 1; i >= 0 && total > c.maxBytes; i-- {
		it := items[i]
		if err := os.Remove(it.path); err == nil {
			if it.Partial {
				_ = os.Remove(it.path + ".json")
			}
			total -= it.Size
		}
	}
}
