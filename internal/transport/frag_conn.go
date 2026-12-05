package transport

import (
	"net"
	"sync"
	"time"
)

// FragConn wraps a net.Conn and fragments the very first Write (typically TLS ClientHello)
// into two TCP segments separated by a short delay to bypass simple SNI/DPI interference.
type FragConn struct {
	net.Conn
	mu        sync.Mutex
	sent      bool
	fragBytes int
	delay     time.Duration
}

// NewFragConn creates a FragConn. Defaults to 64-byte split and 80ms delay if <= 0.
func NewFragConn(c net.Conn, fragBytes int, delay time.Duration) net.Conn {
	if fragBytes <= 0 {
		fragBytes = 64
	}
	if delay <= 0 {
		delay = 80 * time.Millisecond
	}
	return &FragConn{
		Conn:      c,
		fragBytes: fragBytes,
		delay:     delay,
	}
}

func (f *FragConn) Write(p []byte) (int, error) {
	f.mu.Lock()
	alreadySent := f.sent
	if !alreadySent {
		f.sent = true
	}
	f.mu.Unlock()

	if alreadySent {
		return f.Conn.Write(p)
	}

	if len(p) <= f.fragBytes {
		n, err := f.Conn.Write(p)
		time.Sleep(f.delay)
		return n, err
	}

	n1, err := f.Conn.Write(p[:f.fragBytes])
	if err != nil {
		return n1, err
	}
	time.Sleep(f.delay)
	n2, err := f.Conn.Write(p[f.fragBytes:])
	return n1 + n2, err
}
