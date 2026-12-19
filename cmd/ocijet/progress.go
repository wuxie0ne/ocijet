//go:build linux && !android

package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"ocijet/internal/registry"
)

type layerProgress struct {
	id, state                string
	size, done, resumed, bps int64
}

type progress struct {
	mu           sync.Mutex
	out          io.Writer
	tty, color   bool
	lines, limit int
	last         time.Time
	layers       []layerProgress
	total        int64
}

func newProgress(s *session, layers []registry.Descriptor) *progress {
	cols, rows, tty := terminalSize(os.Stderr)
	interactive := s.progress == "tty" || (s.progress == "auto" && tty && os.Getenv("TERM") != "dumb" && cols >= 74)
	p := &progress{out: os.Stderr, tty: interactive, color: interactive && os.Getenv("NO_COLOR") == "", limit: 8, last: time.Now()}
	if interactive {
		p.last = time.Time{}
	}
	if rows > 0 {
		p.limit = max(1, min(rows-5, p.limit))
	}
	if s.quiet {
		p.out = io.Discard
		p.tty = false
	}
	for _, l := range layers {
		p.layers = append(p.layers, layerProgress{id: l.Digest, size: l.Size, state: "waiting"})
		p.total += l.Size
	}
	return p
}

func (p *progress) clear() {
	if p.lines > 0 {
		_, _ = fmt.Fprintf(p.out, "\033[%dA\033[J", p.lines)
		p.lines = 0
	}
}

func (p *progress) log(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clear()
	_, _ = fmt.Fprintf(p.out, format+"\n", args...)
}

func (p *progress) update(i int, done, bps int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := &p.layers[i]
	l.done, l.bps, l.state = min(done, l.size), bps, "pulling"
	if p.tty && time.Since(p.last) > 100*time.Millisecond {
		p.draw()
	} else if !p.tty && done > 0 && time.Since(p.last) >= 5*time.Second {
		p.last = time.Now()
		_, _ = fmt.Fprintf(p.out, "  [%d/%d] %s  %s / %s  %s/s\n", i+1, len(p.layers), l.id[7:19], formatBytes(l.done), formatBytes(l.size), formatBytes(bps))
	}
}

func (p *progress) resume(dg string, n int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.layers {
		if p.layers[i].id == dg {
			p.layers[i].resumed = n
			break
		}
	}
	if n == 0 {
		return
	}
	p.clear()
	_, _ = fmt.Fprintf(p.out, "  resume  %.12s  %s verified on completion\n", dg[7:], formatBytes(n))
}

func (p *progress) finish(i int, state string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := &p.layers[i]
	l.state, l.done, l.bps = state, l.size, 0
	if p.tty {
		p.draw()
	} else {
		_, _ = fmt.Fprintf(p.out, "  [%d/%d] %s  %-10s %s\n", i+1, len(p.layers), l.id[7:19], state, formatBytes(l.size))
	}
}

func (p *progress) tint(code, s string) string {
	if !p.color {
		return s
	}
	return "\033[" + code + "m" + s + "\033[0m"
}

func (p *progress) bar(done, size int64) string {
	fraction := float64(done) / float64(max(size, 1))
	n := min(14, int(14*fraction))
	return p.tint("36", strings.Repeat("━", n)) + p.tint("90", strings.Repeat("─", 14-n)) + fmt.Sprintf(" %3d%%", int(100*fraction))
}

// Keep the active rows visible on short terminals, even for images with
// hundreds of layers. Rendering is serialized with verbose diagnostics.
func (p *progress) draw() {
	p.last = time.Now()
	p.clear()
	var done, speed int64
	var visible []int
	for i, l := range p.layers {
		done += l.done
		speed += l.bps
		if l.state == "pulling" {
			visible = append(visible, i)
		}
	}
	if len(p.layers) <= p.limit {
		visible = visible[:0]
		for i := range p.layers {
			visible = append(visible, i)
		}
	}
	var b strings.Builder
	for _, i := range visible[:min(len(visible), p.limit)] {
		l := p.layers[i]
		label := p.tint("32", "✓") + " " + l.state
		switch l.state {
		case "waiting":
			label = p.tint("90", "· waiting")
		case "pulling":
			label = p.bar(l.done, l.size) + "  " + formatBytes(l.bps) + "/s"
		}
		fmt.Fprintf(&b, "  %2d  %s  %10s  %s\n", i+1, l.id[7:19], formatBytes(l.size), label)
		p.lines++
	}
	eta := ""
	if speed > 0 && done < p.total {
		eta = fmt.Sprintf("  ETA %s", time.Duration(max(1, (p.total-done)/speed))*time.Second)
	}
	fmt.Fprintf(&b, "  %s  %s  %s/s%s\n", p.tint("1", "Total"), p.bar(done, p.total), formatBytes(speed), eta)
	p.lines++
	_, _ = fmt.Fprint(p.out, b.String())
}

func (p *progress) summary() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clear()
	var cached, local, resumed, shared int64
	for _, l := range p.layers {
		resumed += l.resumed
		switch l.state {
		case "cached":
			cached += l.size
		case "local":
			local += l.size
		case "shared":
			shared += l.size
		}
	}
	_, _ = fmt.Fprintf(p.out, "  %s total · %s downloaded · %s cached · %s local", formatBytes(p.total), formatBytes(p.total-cached-local-resumed-shared), formatBytes(cached), formatBytes(local))
	if resumed > 0 {
		_, _ = fmt.Fprintf(p.out, " · %s resumed", formatBytes(resumed))
	}
	if shared > 0 {
		_, _ = fmt.Fprintf(p.out, " · %s shared", formatBytes(shared))
	}
	_, _ = fmt.Fprintln(p.out)
}
