package downloader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"syscall"
	"time"

	"ocijet/internal/atomicfile"
)

// Checkpoints contain offsets only. Partial bytes are never trusted until
// the entire file has passed the manifest's SHA256 check.
type checkpoint struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
	Chunk  int64  `json:"chunk"`
	Done   []byte `json:"done"`
}

type inFlight struct {
	owner    *mirrorState
	start    time.Time
	attempts int
	received int64
}

type rangeFile struct {
	mu   sync.Mutex
	file *os.File
	checkpoint
	active             map[int]*inFlight
	next, remaining    int
	completed, resumed int64
	started, lastSave  time.Time
	progress           ProgressFunc
}

func openRanges(part, dg string, size, chunk int64, progress ProgressFunc) (*rangeFile, error) {
	count := 1 + (size-1)/chunk
	if count > 1<<22 {
		return nil, fmt.Errorf("too many chunks: %d", count)
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	r := &rangeFile{file: f, active: make(map[int]*inFlight), remaining: int(count), progress: progress, started: time.Now()}
	var cp checkpoint
	if info.Size() == size {
		if raw, err := os.ReadFile(part + ".json"); err == nil && json.Unmarshal(raw, &cp) == nil && cp.Digest == dg && cp.Size == size && cp.Chunk == chunk && int64(len(cp.Done)) == count {
			r.checkpoint = cp
			for i, v := range cp.Done {
				if v == 1 {
					r.completed += r.length(i)
					r.remaining--
				} else {
					r.Done[i] = 0
				}
			}
			r.resumed = r.completed
			return r, nil
		}
	}
	_ = os.Remove(part + ".json")
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		return nil, err
	}
	r.checkpoint = checkpoint{dg, size, chunk, make([]byte, count)}
	return r, nil
}

func (r *rangeFile) length(i int) int64 { return min(r.Chunk, r.Size-int64(i)*r.Chunk) }

func (r *rangeFile) save() error {
	data, err := json.Marshal(r.checkpoint)
	if err != nil {
		return err
	}
	r.lastSave = time.Now()
	return atomicfile.WriteBytes(r.file.Name()+".json", data)
}

// claim returns a half-open run of pending chunks. A slow tail chunk may
// be requested twice, but only the first completed copy is written.
func (r *rangeFile) claim(m *mirrorState, bulk int, hedge bool) (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.next < len(r.Done) && (r.Done[r.next] != 0 || r.active[r.next] != nil) {
		r.next++
	}
	now := time.Now()
	if r.next < len(r.Done) {
		first := r.next
		for r.next < len(r.Done) && r.next-first < bulk && r.Done[r.next] == 0 && r.active[r.next] == nil {
			r.active[r.next] = &inFlight{owner: m, start: now, attempts: 1}
			r.next++
		}
		return first, r.next
	}
	if !hedge {
		return 0, 0
	}
	for i, a := range r.active {
		if a.attempts == 1 && a.owner != m && now.Sub(a.start) > 5*time.Second {
			a.attempts++
			return i, i + 1
		}
	}
	return 0, 0
}

func (r *rangeFile) release(first, end int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := first; i < end; i++ {
		if a := r.active[i]; a != nil {
			a.attempts--
			if a.attempts == 0 {
				delete(r.active, i)
				r.next = min(i, r.next)
			}
		}
	}
}

// Count at most one copy of each in-flight chunk, including hedged requests.
func (r *rangeFile) reportLocked() {
	done := r.completed
	for _, a := range r.active {
		done += a.received
	}
	report(r.progress, done, r.Size, done-r.resumed, r.started)
}

func (r *rangeFile) readBlock(reader io.Reader, i int, block []byte) error {
	last := time.Now()
	for offset := 0; offset < len(block); {
		n, err := reader.Read(block[offset:])
		offset += n
		if offset == len(block) {
			return nil
		}
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		if err != nil {
			return err
		}
		if r.progress != nil && time.Since(last) >= 150*time.Millisecond {
			last = time.Now()
			r.mu.Lock()
			if a := r.active[i]; a != nil && int64(offset) > a.received {
				a.received = int64(offset)
				r.reportLocked()
			}
			r.mu.Unlock()
		}
	}
	return nil
}

func (r *rangeFile) write(i int, b []byte) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Done[i] != 0 {
		return r.remaining == 0, nil
	}
	if _, err := r.file.WriteAt(b, int64(i)*r.Chunk); err != nil {
		return false, err
	}
	r.Done[i] = 1
	delete(r.active, i)
	r.remaining--
	r.completed += int64(len(b))
	r.reportLocked()
	if r.remaining > 0 && time.Since(r.lastSave) >= time.Second {
		if err := r.save(); err != nil {
			return false, err
		}
	}
	return r.remaining == 0, nil
}

func (d *MultiDownloader) downloadRanges(ctx context.Context, repo, dg, part string, size int64, progress ProgressFunc) (string, error) {
	r, err := openRanges(part, dg, size, d.opts.ChunkSize, progress)
	if err != nil {
		return "", err
	}
	if r.resumed > 0 {
		if d.opts.OnResume != nil {
			d.opts.OnResume(dg, r.resumed)
		}
		report(progress, r.resumed, size, 0, r.started)
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	if r.remaining > 0 {
		for _, m := range d.mirrors {
			for w := 0; w < min(d.opts.WorkersPerMir, len(r.Done)); w++ {
				wg.Add(1)
				go func() { defer wg.Done(); d.rangeWorker(run, cancel, m, repo, r) }()
			}
		}
	}
	wg.Wait()
	if r.remaining > 0 {
		err = r.save()
		closeErr := r.file.Close()
		if err != nil {
			return "", err
		}
		if closeErr != nil {
			return "", closeErr
		}
		return "", fmt.Errorf("%d/%d chunks missing", r.remaining, len(r.Done))
	}
	if err := r.file.Close(); err != nil {
		return "", err
	}
	path, err := d.cache.commit(ctx, part, dg)
	if err != nil && ctx.Err() != nil {
		_ = r.save()
		return "", ctx.Err()
	}
	_ = os.Remove(part + ".json")
	if err != nil {
		_ = os.Remove(part)
	}
	return path, err
}

func (d *MultiDownloader) rangeWorker(ctx context.Context, cancel context.CancelFunc, m *mirrorState, repo string, r *rangeFile) {
	for ctx.Err() == nil && !m.noRange.Load() && !m.readyAt().After(time.Now()) {
		release, err := d.acquire(ctx, m)
		if err != nil {
			return
		}
		if ctx.Err() != nil || m.noRange.Load() || m.readyAt().After(time.Now()) {
			release()
			return
		}
		bulk := 1
		if speed := m.speed.Load(); speed >= 4<<20 {
			bulk = d.opts.MaxBulkChunks
		} else if speed >= 1<<20 {
			bulk = min(2, d.opts.MaxBulkChunks)
		}
		first, end := r.claim(m, bulk, d.opts.LimitRate == 0)
		if first == end {
			release()
			if waitUntil(ctx, time.Now().Add(200*time.Millisecond)) != nil {
				return
			}
			continue
		}
		// Borrow only while holding a connection slot, not per layer worker.
		var buf []byte
		select {
		case buf = <-d.buffers:
		default:
			buf = make([]byte, r.Chunk)
		}
		started := time.Now()
		done, err := d.readRange(ctx, m, repo, r, first, end, buf)
		d.buffers <- buf
		r.release(first, end)
		if done {
			cancel()
		}
		if err != nil && ctx.Err() == nil {
			m.failed(err)
			d.opts.Logf("[range] %s: %v", m.client.Mirror.Name, err)
		}
		release()
		if err != nil || done {
			return
		}
		n := min(int64(end)*r.Chunk, r.Size) - int64(first)*r.Chunk
		bps := int64(float64(n) / time.Since(started).Seconds())
		if old := m.speed.Load(); old > 0 {
			bps = (old*3 + bps) / 4
		}
		m.speed.Store(bps)
	}
}

func (d *MultiDownloader) readRange(ctx context.Context, m *mirrorState, repo string, r *rangeFile, first, end int, buf []byte) (bool, error) {
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	start := int64(first) * r.Chunk
	last := min(int64(end)*r.Chunk, r.Size) - 1
	resp, err := m.client.OpenBlobRange(attempt, repo, r.Digest, start, last)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusPartialContent {
		m.noRange.Store(true)
		return false, errors.New("server ignored Range")
	}
	expected := fmt.Sprintf("bytes %d-%d/%d", start, last, r.Size)
	if resp.Header.Get("Content-Range") != expected || (resp.ContentLength >= 0 && resp.ContentLength != last-start+1) {
		m.noRange.Store(true)
		return false, fmt.Errorf("expected Content-Range %s", expected)
	}
	reader := transferReader{attempt, cancel, resp.Body, d.opts.IdleTimeout, &d.limit}
	for i := first; i < end; i++ {
		block := buf[:r.length(i)]
		if err := r.readBlock(reader, i, block); err != nil {
			return false, err
		}
		if done, err := r.write(i, block); done || err != nil {
			return done, err
		}
	}
	return false, nil
}
