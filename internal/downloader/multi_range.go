package downloader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"ocijet/internal/registry"
)

// ProgressFunc receives live download progress updates for a blob.
type ProgressFunc func(downloaded, total, speedBPS int64)

type mirrorState struct {
	client        *registry.Client
	mu            sync.Mutex
	ewmaSpeedBPS  int64
	failures      int
	cooldownUntil time.Time
	noRange       bool
}

func (m *mirrorState) isAvailable() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return time.Now().After(m.cooldownUntil)
}

func (m *mirrorState) speed() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ewmaSpeedBPS
}

func (m *mirrorState) recordSuccess(bytes int64, dur time.Duration) {
	if dur <= 0 {
		dur = time.Millisecond
	}
	bps := int64(float64(bytes) / dur.Seconds())
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failures = 0
	if m.ewmaSpeedBPS == 0 {
		m.ewmaSpeedBPS = bps
	} else {
		m.ewmaSpeedBPS = (m.ewmaSpeedBPS*3 + bps) / 4
	}
}

func (m *mirrorState) recordError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var rl *registry.RateLimitError
	if errors.As(err, &rl) {
		m.cooldownUntil = time.Now().Add(rl.RetryAfter)
		return
	}
	m.failures++
	backoff := time.Duration(5*m.failures) * time.Second
	if backoff > 60*time.Second {
		backoff = 60 * time.Second
	}
	m.cooldownUntil = time.Now().Add(backoff)
}

// MultiDownloader downloads OCI blobs concurrently across multiple mirrors with
// Range chunking, Bulk Range merging, straggler hedging, SHA256 verification, and local caching.
type MultiDownloader struct {
	mirrors       []*mirrorState
	cache         *BlobCache
	chunkSize     int64
	maxBulkChunks int
	workersPerMir int
	logf          func(format string, args ...any)
}

// Options configures MultiDownloader.
type Options struct {
	ChunkSize     int64
	MaxBulkChunks int
	WorkersPerMir int
	Logf          func(format string, args ...any)
}

// NewMultiDownloader creates a new multi-source blob downloader.
func NewMultiDownloader(clients []*registry.Client, cache *BlobCache, opts Options) *MultiDownloader {
	if opts.ChunkSize < 1<<20 {
		opts.ChunkSize = 4 << 20
	}
	if opts.MaxBulkChunks < 1 {
		opts.MaxBulkChunks = 4
	}
	if opts.WorkersPerMir < 1 {
		opts.WorkersPerMir = 1
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	states := make([]*mirrorState, len(clients))
	for i, c := range clients {
		states[i] = &mirrorState{client: c}
	}
	return &MultiDownloader{
		mirrors:       states,
		cache:         cache,
		chunkSize:     opts.ChunkSize,
		maxBulkChunks: opts.MaxBulkChunks,
		workersPerMir: opts.WorkersPerMir,
		logf:          opts.Logf,
	}
}

type chunkStatus int

const (
	chunkPending chunkStatus = iota
	chunkInflight
	chunkDone
)

type chunkTask struct {
	index        int
	start        int64
	end          int64 // inclusive
	status       chunkStatus
	inflightAt   time.Time
	inflightName string
	hedged       bool
}

// DownloadBlob fetches a blob into the local cache and returns its verified file path.
func (d *MultiDownloader) DownloadBlob(ctx context.Context, repo, digest string, totalSize int64, onProgress ProgressFunc) (string, bool, error) {
	if path, ok := d.cache.Lookup(digest, totalSize); ok {
		return path, true, nil
	}

	// Small blobs skip chunking overhead and stream directly from the best mirror.
	if totalSize <= 0 || totalSize <= d.chunkSize {
		path, err := d.downloadDirect(ctx, repo, digest, totalSize, onProgress)
		return path, false, err
	}

	path, err := d.downloadMultiRange(ctx, repo, digest, totalSize, onProgress)
	if err == nil {
		return path, false, nil
	}

	// Graceful fallback to single-stream direct download if Range fails across all mirrors.
	d.logf("[downloader] multi-range failed for %s (%v), falling back to direct stream", shortDigest(digest), err)
	path, derr := d.downloadDirect(ctx, repo, digest, totalSize, onProgress)
	return path, false, derr
}

func (d *MultiDownloader) downloadMultiRange(ctx context.Context, repo, digest string, totalSize int64, onProgress ProgressFunc) (string, error) {
	tmpPath, err := d.cache.TempPathFor(digest)
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return "", err
	}
	if err := f.Truncate(totalSize); err != nil {
		f.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}

	// Build chunk table
	numChunks := int((totalSize + d.chunkSize - 1) / d.chunkSize)
	chunks := make([]chunkTask, numChunks)
	for i := 0; i < numChunks; i++ {
		start := int64(i) * d.chunkSize
		end := start + d.chunkSize - 1
		if end >= totalSize {
			end = totalSize - 1
		}
		chunks[i] = chunkTask{
			index:  i,
			start:  start,
			end:    end,
			status: chunkPending,
		}
	}

	var (
		mu             sync.Mutex
		doneCount      int
		downloadedByte atomic.Int64
		startTime      = time.Now()
		runCtx, cancel = context.WithCancel(ctx)
	)
	defer cancel()

	// Helper to claim 1..maxBulk contiguous pending chunks, or hedge a stalled chunk
	claimChunks := func(ms *mirrorState) (indices []int, start, end int64, hedged bool) {
		mu.Lock()
		defer mu.Unlock()
		if doneCount >= numChunks {
			return nil, 0, 0, false
		}

		// Determine how many contiguous chunks to merge for this mirror (Bulk Range)
		wantBulk := 1
		spd := ms.speed()
		if spd >= 4<<20 { // >= 4 MB/s
			wantBulk = d.maxBulkChunks
		} else if spd >= 1<<20 { // >= 1 MB/s
			wantBulk = 2
			if wantBulk > d.maxBulkChunks {
				wantBulk = d.maxBulkChunks
			}
		}

		// 1. Find first pending chunk and optionally merge contiguous pending chunks
		for i := 0; i < numChunks; i++ {
			if chunks[i].status != chunkPending {
				continue
			}
			first := i
			last := i
			for last+1 < numChunks && (last-first+1) < wantBulk && chunks[last+1].status == chunkPending {
				last++
			}
			now := time.Now()
			for j := first; j <= last; j++ {
				chunks[j].status = chunkInflight
				chunks[j].inflightAt = now
				chunks[j].inflightName = ms.client.Mirror.Name
				indices = append(indices, j)
			}
			return indices, chunks[first].start, chunks[last].end, false
		}

		// 2. Straggler hedging: no pending chunks left; race any chunk stalled > 5s on another mirror
		now := time.Now()
		for i := 0; i < numChunks; i++ {
			c := &chunks[i]
			if c.status == chunkInflight && !c.hedged && c.inflightName != ms.client.Mirror.Name && now.Sub(c.inflightAt) > 5*time.Second {
				c.hedged = true
				return []int{i}, c.start, c.end, true
			}
		}
		return nil, 0, 0, false
	}

	releaseChunks := func(indices []int, hedged bool) {
		mu.Lock()
		defer mu.Unlock()
		for _, idx := range indices {
			if chunks[idx].status == chunkDone {
				continue
			}
			if hedged {
				chunks[idx].hedged = false
			} else {
				chunks[idx].status = chunkPending
			}
		}
	}

	markDone := func(indices []int) (allDone bool) {
		mu.Lock()
		defer mu.Unlock()
		for _, idx := range indices {
			if chunks[idx].status != chunkDone {
				chunks[idx].status = chunkDone
				doneCount++
			}
		}
		return doneCount >= numChunks
	}

	// Progress reporter goroutine
	var progWg sync.WaitGroup
	if onProgress != nil {
		progWg.Add(1)
		go func() {
			defer progWg.Done()
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					dl := downloadedByte.Load()
					elapsed := time.Since(startTime).Seconds()
					var bps int64
					if elapsed > 0 {
						bps = int64(float64(dl) / elapsed)
					}
					onProgress(dl, totalSize, bps)
				}
			}
		}()
	}

	var wg sync.WaitGroup
	for _, ms := range d.mirrors {
		for w := 0; w < d.workersPerMir; w++ {
			wg.Add(1)
			go func(m *mirrorState) {
				defer wg.Done()
				consecutiveFails := 0
				for {
					if runCtx.Err() != nil {
						return
					}
					if m.noRange || !m.isAvailable() {
						// Check if all done or wait briefly if other mirrors might still need help
						mu.Lock()
						finished := doneCount >= numChunks
						mu.Unlock()
						if finished || m.noRange || consecutiveFails >= 3 {
							return
						}
						select {
						case <-runCtx.Done():
							return
						case <-time.After(500 * time.Millisecond):
							continue
						}
					}

					indices, start, end, hedged := claimChunks(m)
					if len(indices) == 0 {
						mu.Lock()
						finished := doneCount >= numChunks
						mu.Unlock()
						if finished {
							return
						}
						select {
						case <-runCtx.Done():
							return
						case <-time.After(300 * time.Millisecond):
							continue
						}
					}

					expectedLen := end - start + 1
					reqStart := time.Now()
					resp, err := m.client.OpenBlobRange(runCtx, repo, digest, start, end)
					if err != nil {
						m.recordError(err)
						releaseChunks(indices, hedged)
						consecutiveFails++
						if consecutiveFails >= 3 {
							return
						}
						continue
					}

					if resp.StatusCode == http.StatusOK && (start > 0 || expectedLen < totalSize) {
						// Mirror ignored Range header and sent full object
						resp.Body.Close()
						m.mu.Lock()
						m.noRange = true
						m.mu.Unlock()
						releaseChunks(indices, hedged)
						return
					}

					// Stream response body directly into file at offset `start`
					written, rerr := copyToFileAt(runCtx, f, start, expectedLen, resp.Body, &downloadedByte)
					resp.Body.Close()

					if rerr != nil || written != expectedLen {
						if rerr == nil {
							rerr = fmt.Errorf("short range read: got %d, want %d", written, expectedLen)
						}
						m.recordError(rerr)
						releaseChunks(indices, hedged)
						consecutiveFails++
						if consecutiveFails >= 3 {
							return
						}
						continue
					}

					consecutiveFails = 0
					m.recordSuccess(written, time.Since(reqStart))
					if markDone(indices) {
						cancel()
						return
					}
				}
			}(ms)
		}
	}

	wg.Wait()
	cancel()
	progWg.Wait()

	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}

	if doneCount < numChunks {
		_ = os.Remove(tmpPath)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("incomplete range download: %d/%d chunks completed", doneCount, numChunks)
	}

	if onProgress != nil {
		elapsed := time.Since(startTime).Seconds()
		var bps int64
		if elapsed > 0 {
			bps = int64(float64(totalSize) / elapsed)
		}
		onProgress(totalSize, totalSize, bps)
	}

	return d.cache.Commit(tmpPath, digest)
}

func (d *MultiDownloader) downloadDirect(ctx context.Context, repo, digest string, totalSize int64, onProgress ProgressFunc) (string, error) {
	var lastErr error
	for _, ms := range d.mirrors {
		if !ms.isAvailable() {
			continue
		}
		tmpPath, err := d.cache.TempPathFor(digest)
		if err != nil {
			return "", err
		}

		start := time.Now()
		resp, err := ms.client.OpenBlobDirect(ctx, repo, digest)
		if err != nil {
			ms.recordError(err)
			lastErr = err
			continue
		}

		f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
		if err != nil {
			resp.Body.Close()
			return "", err
		}

		var downloaded atomic.Int64
		buf := make([]byte, 64<<10)
		var copyErr error
		for {
			if ctx.Err() != nil {
				copyErr = ctx.Err()
				break
			}
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := f.Write(buf[:n]); werr != nil {
					copyErr = werr
					break
				}
				dl := downloaded.Add(int64(n))
				if onProgress != nil {
					elapsed := time.Since(start).Seconds()
					var bps int64
					if elapsed > 0 {
						bps = int64(float64(dl) / elapsed)
					}
					onProgress(dl, totalSize, bps)
				}
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				copyErr = rerr
				break
			}
		}
		resp.Body.Close()
		f.Close()

		if copyErr != nil {
			_ = os.Remove(tmpPath)
			ms.recordError(copyErr)
			lastErr = copyErr
			continue
		}

		ms.recordSuccess(downloaded.Load(), time.Since(start))
		path, cerr := d.cache.Commit(tmpPath, digest)
		if cerr != nil {
			ms.recordError(cerr)
			lastErr = cerr
			continue
		}
		return path, nil
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("no healthy mirrors available")
	}
	return "", lastErr
}

func copyToFileAt(ctx context.Context, f *os.File, offset, maxLen int64, r io.Reader, counter *atomic.Int64) (int64, error) {
	buf := make([]byte, 64<<10)
	var written int64
	lr := io.LimitReader(r, maxLen)
	for written < maxLen {
		if ctx.Err() != nil {
			return written, ctx.Err()
		}
		n, rerr := lr.Read(buf)
		if n > 0 {
			if _, werr := f.WriteAt(buf[:n], offset+written); werr != nil {
				return written, werr
			}
			written += int64(n)
			counter.Add(int64(n))
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return written, rerr
		}
	}
	return written, nil
}

func shortDigest(d string) string {
	if len(d) > 19 {
		return d[:19]
	}
	return d
}
