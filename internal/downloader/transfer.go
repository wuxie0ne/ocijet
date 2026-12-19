package downloader

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

// pacer is shared across layers and mirrors. Each read reserves its slice of
// the global byte budget. Waiting is cancellable and never trips the idle timer.
type pacer struct {
	mu   sync.Mutex
	rate int64
	next time.Time
}

func (p *pacer) wait(ctx context.Context, n int) error {
	if p.rate <= 0 || n == 0 {
		return nil
	}
	p.mu.Lock()
	now := time.Now()
	if now.After(p.next) {
		p.next = now
	}
	p.next = p.next.Add(time.Duration(n) * time.Second / time.Duration(p.rate))
	until := p.next
	p.mu.Unlock()
	return waitUntil(ctx, until)
}

func waitUntil(ctx context.Context, until time.Time) error {
	if !until.After(time.Now()) {
		return ctx.Err()
	}
	t := time.NewTimer(time.Until(until))
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type transferReader struct {
	ctx    context.Context
	cancel context.CancelFunc
	body   io.Reader
	idle   time.Duration
	limit  *pacer
}

func (r transferReader) Read(buf []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.limit.rate > 0 {
		buf = buf[:min(int64(len(buf)), max(1, r.limit.rate/10), 64<<10)]
	}
	timer := time.AfterFunc(r.idle, r.cancel)
	n, err := r.body.Read(buf)
	if !timer.Stop() {
		return 0, fmt.Errorf("no data for %s", r.idle)
	}
	if e := r.limit.wait(r.ctx, n); e != nil {
		return 0, e
	}
	return n, err
}
