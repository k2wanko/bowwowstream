// Package flv reads FLV tags from a stream, such as ffmpeg's `-f flv pipe:1`.
package flv

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Tag types.
const (
	TagAudio  = 8
	TagVideo  = 9
	TagScript = 18
)

// Tag is one FLV tag.
type Tag struct {
	Type      uint8
	Timestamp uint32
	Data      []byte
}

// maxTagSize bounds a tag's allocation; the field is 24 bits.
const maxTagSize = 1<<24 - 1

// Reader reads tags after the FLV header.
type Reader struct {
	r       *bufio.Reader
	started bool
}

// NewReader returns a Reader of r.
func NewReader(r io.Reader) *Reader {
	return &Reader{r: bufio.NewReaderSize(r, 256<<10)}
}

func (fr *Reader) header() error {
	var h [9]byte
	if _, err := io.ReadFull(fr.r, h[:]); err != nil {
		return fmt.Errorf("flv: reading the header: %w", err)
	}
	if h[0] != 'F' || h[1] != 'L' || h[2] != 'V' {
		return errors.New("flv: the input does not start with an FLV header (give ffmpeg -f flv)")
	}
	offset := binary.BigEndian.Uint32(h[5:9])
	if offset < 9 || offset > 1<<16 {
		return fmt.Errorf("flv: header size %d is not valid", offset)
	}
	if _, err := fr.r.Discard(int(offset - 9)); err != nil {
		return err
	}
	// PreviousTagSize0.
	_, err := fr.r.Discard(4)
	return err
}

// Next returns the next tag, or io.EOF at the end.
func (fr *Reader) Next() (*Tag, error) {
	if !fr.started {
		if err := fr.header(); err != nil {
			return nil, err
		}
		fr.started = true
	}
	var h [11]byte
	if _, err := io.ReadFull(fr.r, h[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("flv: the input ended inside a tag header")
		}
		return nil, err
	}
	typ := h[0] & 0x1f
	if h[0]&0x20 != 0 {
		return nil, errors.New("flv: encrypted tags are not supported")
	}
	size := uint32(h[1])<<16 | uint32(h[2])<<8 | uint32(h[3])
	ts := uint32(h[4])<<16 | uint32(h[5])<<8 | uint32(h[6]) | uint32(h[7])<<24
	if size > maxTagSize {
		return nil, fmt.Errorf("flv: tag of %d bytes", size)
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(fr.r, data); err != nil {
		return nil, fmt.Errorf("flv: the input ended inside a tag: %w", err)
	}
	if _, err := fr.r.Discard(4); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return &Tag{Type: typ, Timestamp: ts, Data: data}, nil
}

// IsKeyframe reports whether a video tag starts a group of pictures (legacy and Enhanced RTMP alike).
func (t *Tag) IsKeyframe() bool {
	return t.Type == TagVideo && len(t.Data) > 0 && (t.Data[0]>>4)&0x07 == 1
}

// IsSequenceHeader reports whether an audio or video tag carries the decoder configuration (AVC/HEVC decoder
// configuration record, or AAC AudioSpecificConfig) rather than media.
func (t *Tag) IsSequenceHeader() bool {
	if len(t.Data) < 2 {
		return false
	}
	switch t.Type {
	case TagVideo:
		if t.Data[0]&0x80 != 0 { // Enhanced RTMP: the packet type is the low 4 bits.
			return t.Data[0]&0x0f == 0
		}
		codec := t.Data[0] & 0x0f
		return (codec == 7 || codec == 12) && t.Data[1] == 0
	case TagAudio:
		return t.Data[0]>>4 == 10 && t.Data[1] == 0
	}
	return false
}
