// Package rtmp is a small RTMP publishing client: the handshake, the chunk stream and the commands a publisher needs.
package rtmp

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Message types.
const (
	TypeSetChunkSize     = 1
	TypeAbort            = 2
	TypeAck              = 3
	TypeUserControl      = 4
	TypeWindowAckSize    = 5
	TypeSetPeerBandwidth = 6
	TypeAudio            = 8
	TypeVideo            = 9
	TypeDataAMF3         = 15
	TypeCommandAMF3      = 17
	TypeDataAMF0         = 18
	TypeCommandAMF0      = 20
	TypeAggregate        = 22
)

const extendedTimestamp = 0xFFFFFF

// maxMessageLength bounds what a server can make the reader allocate.
const maxMessageLength = 16 << 20

// Message is one RTMP message.
type Message struct {
	CSID      uint32
	Type      uint8
	StreamID  uint32
	Timestamp uint32
	Payload   []byte
}

// chunkWriter writes messages split into chunks. Each message starts with a type 0 header, which carries everything,
// so that no state from earlier messages is needed to read it.
type chunkWriter struct {
	w    io.Writer
	size int
	buf  []byte
}

func (cw *chunkWriter) write(m *Message) error {
	if m.CSID < 2 || m.CSID > 65599 {
		return fmt.Errorf("rtmp: chunk stream id %d out of range", m.CSID)
	}
	if len(m.Payload) > 0xFFFFFF {
		return errors.New("rtmp: message longer than 16 MiB")
	}
	b := cw.buf[:0]
	ts := m.Timestamp
	ext := ts >= extendedTimestamp
	hdrTS := ts
	if ext {
		hdrTS = extendedTimestamp
	}
	b = appendBasicHeader(b, 0, m.CSID)
	b = append(b, byte(hdrTS>>16), byte(hdrTS>>8), byte(hdrTS))
	n := len(m.Payload)
	b = append(b, byte(n>>16), byte(n>>8), byte(n))
	b = append(b, m.Type)
	b = binary.LittleEndian.AppendUint32(b, m.StreamID)
	if ext {
		b = binary.BigEndian.AppendUint32(b, ts)
	}
	p := m.Payload
	for first := true; first || len(p) > 0; first = false {
		if !first {
			b = appendBasicHeader(b, 3, m.CSID)
			if ext {
				b = binary.BigEndian.AppendUint32(b, ts)
			}
		}
		k := len(p)
		if k > cw.size {
			k = cw.size
		}
		b = append(b, p[:k]...)
		p = p[k:]
	}
	cw.buf = b
	_, err := cw.w.Write(b)
	return err
}

func appendBasicHeader(b []byte, fmtType byte, csid uint32) []byte {
	switch {
	case csid < 64:
		return append(b, fmtType<<6|byte(csid))
	case csid < 320:
		return append(b, fmtType<<6, byte(csid-64))
	default:
		v := csid - 64
		return append(b, fmtType<<6|1, byte(v), byte(v>>8))
	}
}

type chunkState struct {
	timestamp uint32
	delta     uint32
	length    uint32
	typ       uint8
	streamID  uint32
	extended  bool
	payload   []byte
	started   bool
}

// chunkReader reassembles messages from chunks.
type chunkReader struct {
	r      *bufio.Reader
	size   int
	states map[uint32]*chunkState
	read   uint64 // bytes read, for acknowledgements
}

func newChunkReader(r *bufio.Reader) *chunkReader {
	return &chunkReader{r: r, size: 128, states: map[uint32]*chunkState{}}
}

func (cr *chunkReader) readByte() (byte, error) {
	c, err := cr.r.ReadByte()
	if err == nil {
		cr.read++
	}
	return c, err
}

func (cr *chunkReader) readFull(p []byte) error {
	n, err := io.ReadFull(cr.r, p)
	cr.read += uint64(n)
	return err
}

func (cr *chunkReader) uint24() (uint32, error) {
	var b [3]byte
	if err := cr.readFull(b[:]); err != nil {
		return 0, err
	}
	return uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2]), nil
}

func (cr *chunkReader) uint32BE() (uint32, error) {
	var b [4]byte
	if err := cr.readFull(b[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b[:]), nil
}

// readMessage returns the next whole message.
func (cr *chunkReader) readMessage() (*Message, error) {
	for {
		c, err := cr.readByte()
		if err != nil {
			return nil, err
		}
		fmtType := c >> 6
		csid := uint32(c & 0x3f)
		switch csid {
		case 0:
			x, err := cr.readByte()
			if err != nil {
				return nil, err
			}
			csid = uint32(x) + 64
		case 1:
			var b [2]byte
			if err := cr.readFull(b[:]); err != nil {
				return nil, err
			}
			csid = uint32(b[0]) + uint32(b[1])<<8 + 64
		}
		st := cr.states[csid]
		if st == nil {
			if fmtType != 0 {
				return nil, fmt.Errorf("rtmp: chunk stream %d starts with a type %d header", csid, fmtType)
			}
			st = &chunkState{}
			cr.states[csid] = st
		}
		if fmtType <= 2 {
			ts, err := cr.uint24()
			if err != nil {
				return nil, err
			}
			if fmtType <= 1 {
				if st.length, err = cr.uint24(); err != nil {
					return nil, err
				}
				if st.length > maxMessageLength {
					return nil, fmt.Errorf("rtmp: message of %d bytes is too long", st.length)
				}
				if st.typ, err = cr.readByte(); err != nil {
					return nil, err
				}
				if fmtType == 0 {
					var b [4]byte
					if err := cr.readFull(b[:]); err != nil {
						return nil, err
					}
					st.streamID = binary.LittleEndian.Uint32(b[:])
				}
			}
			st.extended = ts == extendedTimestamp
			if st.extended {
				if ts, err = cr.uint32BE(); err != nil {
					return nil, err
				}
			}
			if st.started {
				return nil, fmt.Errorf("rtmp: new header on chunk stream %d before its message ended", csid)
			}
			if fmtType == 0 {
				st.timestamp = ts
				st.delta = 0
			} else {
				st.delta = ts
				st.timestamp += ts
			}
		} else {
			if st.extended {
				if _, err := cr.uint32BE(); err != nil {
					return nil, err
				}
			}
			if !st.started {
				// A type 3 header that starts a message repeats the last delta.
				st.timestamp += st.delta
			}
		}
		if !st.started {
			st.payload = make([]byte, 0, st.length)
			st.started = true
		}
		k := int(st.length) - len(st.payload)
		if k > cr.size {
			k = cr.size
		}
		start := len(st.payload)
		st.payload = st.payload[:start+k]
		if err := cr.readFull(st.payload[start:]); err != nil {
			return nil, err
		}
		if len(st.payload) == int(st.length) {
			st.started = false
			m := &Message{CSID: csid, Type: st.typ, StreamID: st.streamID, Timestamp: st.timestamp, Payload: st.payload}
			st.payload = nil
			return m, nil
		}
	}
}
