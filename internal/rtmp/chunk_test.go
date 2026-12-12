package rtmp

import (
	"bufio"
	"bytes"
	"testing"
)

func TestChunkRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	cw := &chunkWriter{w: &buf, size: 100}
	msgs := []*Message{
		{CSID: 3, Type: TypeCommandAMF0, Payload: bytes.Repeat([]byte{1}, 50)},
		{CSID: 6, Type: TypeVideo, StreamID: 1, Timestamp: 40, Payload: bytes.Repeat([]byte{2}, 1000)},
		{CSID: 300, Type: TypeAudio, StreamID: 1, Timestamp: 0xFFFFFF + 10, Payload: bytes.Repeat([]byte{3}, 333)},
		{CSID: 70, Type: TypeAudio, StreamID: 1, Timestamp: 0x1000000, Payload: nil},
	}
	for _, m := range msgs {
		if err := cw.write(m); err != nil {
			t.Fatal(err)
		}
	}
	cr := newChunkReader(bufio.NewReader(&buf))
	cr.size = 100
	for i, want := range msgs {
		got, err := cr.readMessage()
		if err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		if got.CSID != want.CSID || got.Type != want.Type || got.StreamID != want.StreamID ||
			got.Timestamp != want.Timestamp || !bytes.Equal(got.Payload, want.Payload) {
			t.Fatalf("message %d: got csid %d type %d sid %d ts %d len %d", i, got.CSID, got.Type, got.StreamID, got.Timestamp, len(got.Payload))
		}
	}
}

// Servers use type 1, 2 and 3 headers, which the writer never does.
func TestChunkReaderCompressedHeaders(t *testing.T) {
	var b bytes.Buffer
	// type 0: ts 10, len 3, type 8, sid 1
	b.Write([]byte{0x04, 0, 0, 10, 0, 0, 3, 8, 1, 0, 0, 0, 'a', 'b', 'c'})
	// type 1: delta 5, len 2, type 9
	b.Write([]byte{0x44, 0, 0, 5, 0, 0, 2, 9, 'd', 'e'})
	// type 2: delta 7
	b.Write([]byte{0x84, 0, 0, 7, 'f', 'g'})
	// type 3 starting a message: repeats delta 7
	b.Write([]byte{0xC4, 'h', 'i'})
	cr := newChunkReader(bufio.NewReader(&b))
	want := []struct {
		ts  uint32
		typ uint8
		p   string
	}{{10, 8, "abc"}, {15, 9, "de"}, {22, 9, "fg"}, {29, 9, "hi"}}
	for i, w := range want {
		m, err := cr.readMessage()
		if err != nil {
			t.Fatal(err)
		}
		if m.Timestamp != w.ts || m.Type != w.typ || string(m.Payload) != w.p || m.StreamID != 1 {
			t.Fatalf("message %d: ts %d type %d %q sid %d", i, m.Timestamp, m.Type, m.Payload, m.StreamID)
		}
	}
}
