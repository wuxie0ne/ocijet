package downloader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"ocijet/internal/digest"
	"ocijet/internal/registry"
)

type ProgressFunc func(downloaded, total, speedBPS int64)

type Options struct {
	ChunkSize      int64
	MaxBulkChunks  int
	WorkersPerMir  int
	MaxConnections int
	LimitRate      int64
	IdleTimeout    time.Duration
	Logf           func(string, ...any)
	OnResume       func(string, int64)
}

// One downloader is shared by the image's layer workers.
type MultiDownloader struct {
	mirrors []*mirrorState
	cache   *BlobCache
	opts    Options
	slots   chan struct{}
	buffers chan []byte
	limit   pacer
}

type mirrorState struct {
	client   *registry.Client
	slots    chan struct{}
	noRange  atomic.Bool
	speed    atomic.Int64
	mu       sync.Mutex
	cooldown time.Time
}

func (m *mirrorState) readyAt() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cooldown
}

func (m *mirrorState) failed(err error) {
	var rl *registry.RateLimitError
	if !errors.As(err, &rl) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if until := time.Now().Add(rl.RetryAfter); until.After(m.cooldown) {
		m.cooldown = until
	}
}

func (d *MultiDownloader) acquire(ctx context.Context, m *mirrorState) (func(), error) {
	select {
	case m.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case d.slots <- struct{}{}:
		return func() { <-d.slots; <-m.slots }, nil
	case <-ctx.Done():
		<-m.slots
		return nil, ctx.Err()
	}
}

func NewMultiDownloader(clients []*registry.Client, cache *BlobCache, opts Options) *MultiDownloader {
	if opts.ChunkSize < 1<<20 {
		opts.ChunkSize = 2 << 20
	}
	if opts.MaxBulkChunks < 1 {
		opts.MaxBulkChunks = 4
	}
	if opts.WorkersPerMir < 1 {
		opts.WorkersPerMir = 1
	}
	if opts.MaxConnections < 1 {
		opts.MaxConnections = 8
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = 20 * time.Second
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	d := &MultiDownloader{opts: opts, cache: cache, slots: make(chan struct{}, opts.MaxConnections), buffers: make(chan []byte, opts.MaxConnections), limit: pacer{rate: opts.LimitRate}}
	for _, c := range clients {
		d.mirrors = append(d.mirrors, &mirrorState{client: c, slots: make(chan struct{}, opts.WorkersPerMir)})
	}
	return d
}

func (d *MultiDownloader) DownloadBlob(ctx context.Context, repo, dg string, size int64, progress ProgressFunc) (string, bool, error) {
	hex, err := digest.Hex(dg)
	if err != nil {
		return "", false, err
	}
	lock, err := d.cache.lockBlob(ctx, hex)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = lock.Close() }()
	if path, ok := d.cache.lookup(ctx, dg, size); ok {
		return path, true, nil
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	part := filepath.Join(d.cache.temp(), hex+".part")
	if size > d.opts.ChunkSize {
		path, err := d.downloadRanges(ctx, repo, dg, part, size, progress)
		if err == nil {
			return path, false, nil
		}
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		if d.opts.OnResume != nil {
			d.opts.OnResume(dg, 0)
		}
		d.opts.Logf("[range] %.19s: %v, trying a full stream", dg, err)
	}
	path, err := d.downloadDirect(ctx, repo, dg, size, progress)
	if err == nil {
		_ = os.Remove(part)
		_ = os.Remove(part + ".json")
	}
	return path, false, err
}

func (d *MultiDownloader) downloadDirect(ctx context.Context, repo, dg string, size int64, progress ProgressFunc) (string, error) {
	var last error
	// Prefer another mirror over waiting on a rate-limited one. Retry at
	// most once if every useful alternative has been exhausted.
	for pass := 0; pass < 2; pass++ {
		var earliest time.Time
		for _, m := range d.mirrors {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if until := m.readyAt(); time.Now().Before(until) {
				if earliest.IsZero() || until.Before(earliest) {
					earliest = until
				}
				continue
			}
			path, err := d.directAttempt(ctx, m, repo, dg, size, progress)
			if err == nil {
				return path, nil
			}
			last = fmt.Errorf("%s: %w", m.client.Mirror.Name, err)
			m.failed(err)
			if until := m.readyAt(); until.After(time.Now()) && (earliest.IsZero() || until.Before(earliest)) {
				earliest = until
			}
			d.opts.Logf("[stream] %.19s: %v", dg, last)
		}
		if earliest.IsZero() || pass == 1 {
			break
		}
		if time.Until(earliest) > time.Minute {
			return "", fmt.Errorf("mirrors rate limited until %s", earliest.Format(time.RFC3339))
		}
		if err := waitUntil(ctx, earliest); err != nil {
			return "", err
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if last == nil {
		last = fmt.Errorf("no available mirrors")
	}
	return "", last
}

func (d *MultiDownloader) directAttempt(ctx context.Context, m *mirrorState, repo, dg string, size int64, progress ProgressFunc) (string, error) {
	release, err := d.acquire(ctx, m)
	if err != nil {
		return "", err
	}
	defer release()
	if until := m.readyAt(); until.After(time.Now()) {
		return "", fmt.Errorf("mirror cooling down")
	}
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	resp, err := m.client.OpenBlobDirect(attempt, repo, dg)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if size > 0 && resp.ContentLength >= 0 && resp.ContentLength != size {
		return "", fmt.Errorf("unexpected blob size %d, want %d", resp.ContentLength, size)
	}
	f, err := os.CreateTemp(d.cache.temp(), "direct-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	r := transferReader{attempt, cancel, resp.Body, d.opts.IdleTimeout, &d.limit}
	start := time.Now()
	var n int64
	buf := make([]byte, 64<<10)
	for {
		count, readErr := r.Read(buf)
		if count > 0 {
			n += int64(count)
			if size > 0 && n > size {
				_ = f.Close()
				return "", fmt.Errorf("blob exceeds declared size %d", size)
			}
			if _, err := f.Write(buf[:count]); err != nil {
				_ = f.Close()
				return "", err
			}
			report(progress, n, size, n, start)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = f.Close()
			return "", readErr
		}
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if size > 0 && n != size {
		return "", fmt.Errorf("short blob: got %d, want %d", n, size)
	}
	return d.cache.commit(ctx, f.Name(), dg)
}

func report(progress ProgressFunc, done, size, transferred int64, start time.Time) {
	if progress == nil {
		return
	}
	elapsed := time.Since(start).Seconds()
	if elapsed > 0 {
		progress(done, size, int64(float64(transferred)/elapsed))
	}
}
