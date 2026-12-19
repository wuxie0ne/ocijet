package transport

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"
)

func TestFragConnSplitsFirstWriteOnly(t *testing.T) {
	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close() }()
	defer func() { _ = c2.Close() }()

	fc := NewFragConn(c1, 64, 20*time.Millisecond)

	payload := bytes.Repeat([]byte("A"), 150)
	var chunks [][]byte
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 512)
		for i := 0; i < 3; i++ {
			n, err := c2.Read(buf)
			if err != nil {
				if err != io.EOF {
					t.Errorf("read error: %v", err)
				}
				return
			}
			cp := make([]byte, n)
			copy(cp, buf[:n])
			chunks = append(chunks, cp)
		}
	}()

	n, err := fc.Write(payload)
	if err != nil || n != len(payload) {
		t.Fatalf("first Write = (%d, %v), want (%d, nil)", n, err, len(payload))
	}

	second := bytes.Repeat([]byte("B"), 100)
	n, err = fc.Write(second)
	if err != nil || n != len(second) {
		t.Fatalf("second Write = (%d, %v), want (%d, nil)", n, err, len(second))
	}

	<-done
	if len(chunks) != 3 {
		t.Fatalf("got %d read chunks, want 3 (64 + 86 + 100)", len(chunks))
	}
	if len(chunks[0]) != 64 || len(chunks[1]) != 86 || len(chunks[2]) != 100 {
		t.Fatalf("chunk lengths = [%d, %d, %d], want [64, 86, 100]", len(chunks[0]), len(chunks[1]), len(chunks[2]))
	}
}
