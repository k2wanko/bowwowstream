package flv

import (
	"bytes"
	"io"
	"testing"
)

func TestReader(t *testing.T) {
	b := []byte{'F', 'L', 'V', 1, 5, 0, 0, 0, 9, 0, 0, 0, 0}
	// a video keyframe at ts 0x01000010 (extended byte 0x01), 3 bytes
	b = append(b, 9, 0, 0, 3, 0, 0, 0x10, 0x01, 0, 0, 0, 0x17, 0, 0, 0, 0, 0, 14)
	r := NewReader(bytes.NewReader(b))
	tg, err := r.Next()
	if err != nil {
		t.Fatal(err)
	}
	if tg.Type != TagVideo || tg.Timestamp != 0x01000010 || !tg.IsKeyframe() || !tg.IsSequenceHeader() {
		t.Fatalf("%+v", tg)
	}
	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("want EOF, got %v", err)
	}
	if _, err := NewReader(bytes.NewReader([]byte("RIFF...."))).Next(); err == nil {
		t.Fatal("a non-FLV input read")
	}
}
