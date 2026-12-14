package rtmp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/k2wanko/bowwowstream/internal/amf"
)

const (
	csidControl = 2
	csidCommand = 3
	csidAudio   = 4
	csidVideo   = 6
	csidData    = 5
	csidStream  = 8

	outChunkSize = 4096
	handshakeLen = 1536
)

// FlashVer is what the connect command says the client is, in the form encoders use.
var FlashVer = "FMLE/3.0 (compatible; bowwowstream)"

// Target is where to publish: the application, the stream name (the key) and the tcUrl the connect command carries.
type Target struct {
	App    string
	Stream string
	TCURL  string
}

// StatusError is an onStatus or _error answer from the server.
type StatusError struct {
	Command     string
	Code        string
	Description string
}

// Hint says what to check when the server refuses to let us publish.
const Hint = "check the stream key (--key-file or BOWWOW_STREAM_KEY) and that the stream is set up on the service; trying again will not help"

func (e *StatusError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("server refused %s: %s (%s)", e.Command, e.Code, e.Description)
	}
	return fmt.Sprintf("server refused %s: %s", e.Command, e.Code)
}

// Conn is a publishing RTMP connection.
type Conn struct {
	nc       net.Conn
	br       *bufio.Reader
	cr       *chunkReader
	wmu      sync.Mutex
	cw       *chunkWriter
	streamID uint32
	name     string

	ackWindow uint32
	lastAck   uint64

	txn float64

	done    chan struct{}
	errOnce sync.Once
	err     error

	written uint64

	// WriteTimeout bounds each message written while publishing. A connection that a proxy or NAT dropped without
	// telling either end takes writes until the socket buffer is full and then blocks for many minutes; past this
	// the connection counts as broken.
	WriteTimeout time.Duration
}

// DefaultWriteTimeout is the WriteTimeout of a new Conn.
const DefaultWriteTimeout = 15 * time.Second

// ErrStalled is returned when the server stopped taking data.
var ErrStalled = errors.New("the server stopped taking data (the connection was probably dropped on the way)")

// Handshake runs the plain RTMP handshake (C0 C1 C2) on nc.
func Handshake(nc net.Conn, br *bufio.Reader) error {
	c0c1 := make([]byte, 1+handshakeLen)
	c0c1[0] = 3
	binary.BigEndian.PutUint32(c0c1[1:5], uint32(time.Now().UnixMilli()))
	if _, err := rand.Read(c0c1[9:]); err != nil {
		return err
	}
	if _, err := nc.Write(c0c1); err != nil {
		return fmt.Errorf("rtmp handshake: writing C0+C1: %w", err)
	}
	s0s1 := make([]byte, 1+handshakeLen)
	if _, err := io.ReadFull(br, s0s1); err != nil {
		return fmt.Errorf("rtmp handshake: reading S0+S1: %w", err)
	}
	if s0s1[0] != 3 {
		return fmt.Errorf("rtmp handshake: the server speaks version %d, not 3 (is this an RTMP server? an HTTP or TLS server answers otherwise)", s0s1[0])
	}
	// C2 echoes S1.
	if _, err := nc.Write(s0s1[1:]); err != nil {
		return fmt.Errorf("rtmp handshake: writing C2: %w", err)
	}
	s2 := make([]byte, handshakeLen)
	if _, err := io.ReadFull(br, s2); err != nil {
		return fmt.Errorf("rtmp handshake: reading S2: %w", err)
	}
	return nil
}

// Connect runs the handshake on nc and the connect command for t.App. It does not publish yet.
func Connect(ctx context.Context, nc net.Conn, t Target) (*Conn, error) {
	if dl, ok := ctx.Deadline(); ok {
		_ = nc.SetDeadline(dl)
		defer nc.SetDeadline(time.Time{})
	}
	br := bufio.NewReaderSize(nc, 64<<10)
	if err := Handshake(nc, br); err != nil {
		return nil, err
	}
	c := &Conn{
		nc:   nc,
		br:   br,
		cr:   newChunkReader(br),
		cw:   &chunkWriter{w: nc, size: 128},
		done: make(chan struct{}),

		WriteTimeout: DefaultWriteTimeout,
	}
	if err := c.writeMessage(&Message{CSID: csidControl, Type: TypeSetChunkSize, Payload: be32(outChunkSize)}); err != nil {
		return nil, err
	}
	c.cw.size = outChunkSize

	obj := amf.Object{
		"app":      t.App,
		"type":     "nonprivate",
		"flashVer": FlashVer,
		"tcUrl":    t.TCURL,
	}
	if _, err := c.call("connect", obj); err != nil {
		return nil, err
	}
	return c, nil
}

// Publish creates a stream and publishes t.Stream on it, as encoders do (releaseStream, FCPublish, createStream,
// publish). After it returns, a goroutine answers the server until Close.
func (c *Conn) Publish(ctx context.Context, t Target) error {
	if dl, ok := ctx.Deadline(); ok {
		_ = c.nc.SetDeadline(dl)
		defer c.nc.SetDeadline(time.Time{})
	}
	// Answers to these two are not needed; some servers send none.
	if err := c.send("releaseStream", amf.Null{}, t.Stream); err != nil {
		return err
	}
	if err := c.send("FCPublish", amf.Null{}, t.Stream); err != nil {
		return err
	}
	res, err := c.call("createStream", amf.Null{})
	if err != nil {
		return err
	}
	if len(res) < 2 {
		return errors.New("rtmp: createStream answered without a stream id")
	}
	c.streamID = uint32(amf.Number(res[1]))
	c.name = t.Stream
	c.txn++
	payload := amf.MustEncode("publish", c.txn, amf.Null{}, t.Stream, "live")
	if err := c.writeMessage(&Message{CSID: csidStream, Type: TypeCommandAMF0, StreamID: c.streamID, Payload: payload}); err != nil {
		return err
	}
	for {
		m, err := c.readControl()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) {
				// YouTube and many others refuse a stream key by hanging up here, without a word.
				return &StatusError{Command: "publish", Code: "closed",
					Description: "the server hung up instead of starting the stream, which is how YouTube and most services refuse a wrong or expired stream key"}
			}
			return err
		}
		if m == nil {
			continue
		}
		vals, err := amf.Decode(m.Payload)
		if err != nil || len(vals) == 0 {
			continue
		}
		name := amf.String(vals[0])
		switch name {
		case "onStatus":
			info := statusInfo(vals)
			code := amf.String(info["code"])
			switch code {
			case "NetStream.Publish.Start":
				go c.readLoop()
				return nil
			case "NetStream.Publish.Reset", "NetStream.Play.Reset":
				continue
			}
			if amf.String(info["level"]) == "error" || code != "" {
				return &StatusError{Command: "publish", Code: code, Description: amf.String(info["description"])}
			}
		case "_error":
			info := statusInfo(vals)
			return &StatusError{Command: "publish", Code: amf.String(info["code"]), Description: amf.String(info["description"])}
		}
	}
}

func statusInfo(vals []any) map[string]any {
	for i := len(vals) - 1; i >= 1; i-- {
		if p := amf.Props(vals[i]); p != nil {
			return p
		}
	}
	return map[string]any{}
}

// send writes a command that needs no answer.
func (c *Conn) send(name string, args ...any) error {
	c.txn++
	payload, err := amf.Encode(append([]any{name, c.txn}, args...)...)
	if err != nil {
		return err
	}
	return c.writeMessage(&Message{CSID: csidCommand, Type: TypeCommandAMF0, Payload: payload})
}

// call writes a command and waits for its _result, answering control messages meanwhile.
func (c *Conn) call(name string, args ...any) ([]any, error) {
	c.txn++
	txn := c.txn
	payload, err := amf.Encode(append([]any{name, txn}, args...)...)
	if err != nil {
		return nil, err
	}
	if err := c.writeMessage(&Message{CSID: csidCommand, Type: TypeCommandAMF0, Payload: payload}); err != nil {
		return nil, err
	}
	for {
		m, err := c.readControl()
		if err != nil {
			return nil, fmt.Errorf("rtmp %s: %w", name, err)
		}
		if m == nil {
			continue
		}
		vals, err := amf.Decode(m.Payload)
		if err != nil || len(vals) < 2 {
			continue
		}
		cmd := amf.String(vals[0])
		if amf.Number(vals[1]) != txn {
			if cmd == "onStatus" {
				info := statusInfo(vals)
				if amf.String(info["level"]) == "error" {
					return nil, &StatusError{Command: name, Code: amf.String(info["code"]), Description: amf.String(info["description"])}
				}
			}
			continue
		}
		switch cmd {
		case "_result":
			return vals[2:], nil
		case "_error":
			info := statusInfo(vals)
			return nil, &StatusError{Command: name, Code: amf.String(info["code"]), Description: amf.String(info["description"])}
		}
	}
}

// readControl reads one message. It handles protocol control and user control messages itself and returns nil for
// them; it returns AMF0 command messages; it drops anything else.
func (c *Conn) readControl() (*Message, error) {
	m, err := c.cr.readMessage()
	if err != nil {
		return nil, err
	}
	if err := c.maybeAck(); err != nil {
		return nil, err
	}
	switch m.Type {
	case TypeSetChunkSize:
		if len(m.Payload) >= 4 {
			n := binary.BigEndian.Uint32(m.Payload) & 0x7fffffff
			if n == 0 || n > maxMessageLength {
				return nil, fmt.Errorf("rtmp: server set a chunk size of %d", n)
			}
			c.cr.size = int(n)
		}
		return nil, nil
	case TypeWindowAckSize:
		if len(m.Payload) >= 4 {
			c.ackWindow = binary.BigEndian.Uint32(m.Payload)
		}
		return nil, nil
	case TypeUserControl:
		if len(m.Payload) >= 6 && binary.BigEndian.Uint16(m.Payload) == 6 { // ping request
			resp := make([]byte, 6)
			binary.BigEndian.PutUint16(resp, 7)
			copy(resp[2:], m.Payload[2:6])
			return nil, c.writeMessage(&Message{CSID: csidControl, Type: TypeUserControl, Payload: resp})
		}
		return nil, nil
	case TypeCommandAMF0:
		return m, nil
	case TypeCommandAMF3:
		if len(m.Payload) > 0 {
			m.Payload = m.Payload[1:]
		}
		return m, nil
	}
	return nil, nil
}

func (c *Conn) maybeAck() error {
	if c.ackWindow == 0 || c.cr.read-c.lastAck < uint64(c.ackWindow) {
		return nil
	}
	c.lastAck = c.cr.read
	return c.writeMessage(&Message{CSID: csidControl, Type: TypeAck, Payload: be32(uint32(c.cr.read))})
}

// readLoop answers the server while publishing, and ends the connection on an error the server sends.
func (c *Conn) readLoop() {
	for {
		m, err := c.readControl()
		if err != nil {
			c.fail(err)
			// A writer may be blocked on a connection the server already left; closing it lets the writer return.
			c.nc.Close()
			return
		}
		if m == nil {
			continue
		}
		vals, err := amf.Decode(m.Payload)
		if err != nil || len(vals) == 0 {
			continue
		}
		if amf.String(vals[0]) == "onStatus" || amf.String(vals[0]) == "_error" {
			info := statusInfo(vals)
			if amf.String(info["level"]) == "error" {
				c.fail(&StatusError{Command: "publish", Code: amf.String(info["code"]), Description: amf.String(info["description"])})
				c.nc.Close()
				return
			}
		}
	}
}

func (c *Conn) fail(err error) {
	c.errOnce.Do(func() {
		c.err = err
		close(c.done)
	})
}

// Done is closed when the server ends the stream or the connection breaks; Err says why.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err is why Done was closed.
func (c *Conn) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

func (c *Conn) writeMessage(m *Message) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.WriteTimeout > 0 {
		_ = c.nc.SetWriteDeadline(time.Now().Add(c.WriteTimeout))
	}
	if err := c.cw.write(m); err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			err = ErrStalled
		}
		c.fail(err)
		return err
	}
	c.written += uint64(len(m.Payload))
	return nil
}

// Written is the number of payload bytes sent.
func (c *Conn) Written() uint64 {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.written
}

// WriteMetadata sends onMetaData as @setDataFrame, as encoders do. data is the FLV script tag's payload.
func (c *Conn) WriteMetadata(data []byte, ts uint32) error {
	vals, err := amf.Decode(data)
	if err != nil || len(vals) < 2 || amf.String(vals[0]) != "onMetaData" {
		// Not onMetaData: send the script data as it is.
		return c.writeMessage(&Message{CSID: csidData, Type: TypeDataAMF0, StreamID: c.streamID, Timestamp: ts, Payload: data})
	}
	var b bytes.Buffer
	b.Write(amf.MustEncode("@setDataFrame"))
	b.Write(data)
	return c.writeMessage(&Message{CSID: csidData, Type: TypeDataAMF0, StreamID: c.streamID, Timestamp: ts, Payload: b.Bytes()})
}

// WriteAudio sends an FLV audio tag's payload.
func (c *Conn) WriteAudio(data []byte, ts uint32) error {
	return c.writeMessage(&Message{CSID: csidAudio, Type: TypeAudio, StreamID: c.streamID, Timestamp: ts, Payload: data})
}

// WriteVideo sends an FLV video tag's payload.
func (c *Conn) WriteVideo(data []byte, ts uint32) error {
	return c.writeMessage(&Message{CSID: csidVideo, Type: TypeVideo, StreamID: c.streamID, Timestamp: ts, Payload: data})
}

// Close ends the stream politely (FCUnpublish, deleteStream) and closes the connection.
func (c *Conn) Close() error {
	_ = c.nc.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if c.streamID != 0 && c.Err() == nil {
		_ = c.send("FCUnpublish", amf.Null{}, c.name)
		_ = c.send("deleteStream", amf.Null{}, float64(c.streamID))
	}
	c.fail(net.ErrClosed)
	return c.nc.Close()
}

// Drop closes the connection without ending the stream, as a network failure would, so that a new connection can
// carry on with the same stream.
func (c *Conn) Drop() error {
	c.fail(net.ErrClosed)
	return c.nc.Close()
}

func be32(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}
