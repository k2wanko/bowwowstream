package rtmp

import (
	"errors"
	"net"
	"testing"
	"time"
)

// A server that stops reading (a connection dropped on the way, with no reset) must not block the sender forever.
func TestWriteToAStalledServerFails(t *testing.T) {
	client, server := net.Pipe() // no buffer: a write blocks until the other end reads
	defer server.Close()
	c := &Conn{nc: client, cw: &chunkWriter{w: client, size: 128}, done: make(chan struct{}), WriteTimeout: 100 * time.Millisecond}
	start := time.Now()
	err := c.WriteVideo(make([]byte, 4096), 0)
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("got %v, want ErrStalled", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %s to notice", d)
	}
	select {
	case <-c.Done():
	default:
		t.Fatal("the connection is not marked broken")
	}
}
