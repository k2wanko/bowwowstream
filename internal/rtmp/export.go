package rtmp

import (
	"bufio"
	"io"
)

// ChunkReader and ChunkWriter expose the chunk stream to rtmptest; publishers do not need them.

// ChunkReader reads messages from chunks.
type ChunkReader struct{ cr *chunkReader }

// NewChunkReaderForTest reads chunks from r with the default chunk size.
func NewChunkReaderForTest(r *bufio.Reader) *ChunkReader { return &ChunkReader{newChunkReader(r)} }

// ReadMessage returns the next whole message.
func (c *ChunkReader) ReadMessage() (*Message, error) { return c.cr.readMessage() }

// SetSize sets the peer's chunk size.
func (c *ChunkReader) SetSize(n int) { c.cr.size = n }

// ChunkWriter writes messages as chunks.
type ChunkWriter struct{ cw *chunkWriter }

// NewChunkWriterForTest writes chunks of size bytes to w.
func NewChunkWriterForTest(w io.Writer, size int) *ChunkWriter {
	return &ChunkWriter{&chunkWriter{w: w, size: size}}
}

// Write writes one message.
func (c *ChunkWriter) Write(m *Message) error { return c.cw.write(m) }
