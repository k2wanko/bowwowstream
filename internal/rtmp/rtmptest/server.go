// Package rtmptest is a minimal RTMP ingest server for tests: it accepts publishers and records what they send.
package rtmptest

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"sync"

	"github.com/k2wanko/bowwowstream/internal/amf"
	"github.com/k2wanko/bowwowstream/internal/rtmp"
)

// Session is one publisher's connection.
type Session struct {
	App, Stream string
	TCURL       string
	Messages    []*rtmp.Message // audio, video and data messages, in order
	Commands    []string        // the AMF0 commands the client sent, in order
}

// Server records sessions.
type Server struct {
	ln net.Listener

	mu       sync.Mutex
	Sessions []*Session

	// DropAfter closes a session's connection after this many media messages (0: never). Only the first session
	// is dropped.
	DropAfter int
	// RejectKey makes publish fail with NetStream.Publish.BadName for this stream name.
	RejectKey string
	// CloseOnReject drops the connection for RejectKey instead of answering, as YouTube does.
	CloseOnReject bool

	// Changed receives a value each time a message is recorded.
	Changed chan struct{}
}

// Listen starts a server on 127.0.0.1.
func Listen() (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{ln: ln, Changed: make(chan struct{}, 1024)}
	go s.serve()
	return s, nil
}

// Addr is host:port.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Close stops listening.
func (s *Server) Close() error { return s.ln.Close() }

// Count is how many sessions have connected; unlike Snapshot it is safe while a session is still running.
func (s *Server) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.Sessions)
}

// Snapshot copies the sessions.
func (s *Server) Snapshot() []Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Session, len(s.Sessions))
	for i, x := range s.Sessions {
		out[i] = *x
		out[i].Messages = append([]*rtmp.Message(nil), x.Messages...)
		out[i].Commands = append([]string(nil), x.Commands...)
	}
	return out
}

func (s *Server) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(c)
	}
}

func (s *Server) handle(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	c0c1 := make([]byte, 1537)
	if _, err := io.ReadFull(br, c0c1); err != nil {
		return
	}
	s0s1s2 := make([]byte, 1+1536*2)
	s0s1s2[0] = 3
	copy(s0s1s2[1+1536:], c0c1[1:])
	if _, err := c.Write(s0s1s2); err != nil {
		return
	}
	if _, err := io.ReadFull(br, make([]byte, 1536)); err != nil {
		return
	}
	cr := rtmp.NewChunkReaderForTest(br)
	w := rtmp.NewChunkWriterForTest(c, 128)
	// Ask for acknowledgements and ping the client once, as servers do.
	_ = w.Write(&rtmp.Message{CSID: 2, Type: rtmp.TypeWindowAckSize, Payload: be32(2500000)})
	_ = w.Write(&rtmp.Message{CSID: 2, Type: rtmp.TypeUserControl, Payload: []byte{0, 6, 0, 0, 0, 1}})

	sess := &Session{}
	s.mu.Lock()
	first := len(s.Sessions) == 0
	s.Sessions = append(s.Sessions, sess)
	s.mu.Unlock()
	media := 0
	for {
		m, err := cr.ReadMessage()
		if err != nil {
			return
		}
		switch m.Type {
		case rtmp.TypeSetChunkSize:
			cr.SetSize(int(binary.BigEndian.Uint32(m.Payload)))
		case rtmp.TypeCommandAMF0:
			vals, err := amf.Decode(m.Payload)
			if err != nil || len(vals) < 2 {
				return
			}
			txn := amf.Number(vals[1])
			s.mu.Lock()
			sess.Commands = append(sess.Commands, amf.String(vals[0]))
			s.mu.Unlock()
			switch amf.String(vals[0]) {
			case "connect":
				p := amf.Props(vals[2])
				sess.App = amf.String(p["app"])
				sess.TCURL = amf.String(p["tcUrl"])
				_ = w.Write(&rtmp.Message{CSID: 3, Type: rtmp.TypeCommandAMF0, Payload: amf.MustEncode("_result", txn,
					amf.Object{"fmsVer": "test"}, amf.Object{"level": "status", "code": "NetConnection.Connect.Success"})})
			case "createStream":
				_ = w.Write(&rtmp.Message{CSID: 3, Type: rtmp.TypeCommandAMF0, Payload: amf.MustEncode("_result", txn, amf.Null{}, 1.0)})
			case "publish":
				sess.Stream = amf.String(vals[3])
				code, level := "NetStream.Publish.Start", "status"
				if s.RejectKey != "" && sess.Stream == s.RejectKey {
					if s.CloseOnReject {
						return
					}
					code, level = "NetStream.Publish.BadName", "error"
				}
				_ = w.Write(&rtmp.Message{CSID: 5, Type: rtmp.TypeCommandAMF0, StreamID: 1, Payload: amf.MustEncode("onStatus", 0.0,
					amf.Null{}, amf.Object{"level": level, "code": code, "description": "test"})})
				if level == "error" {
					return
				}
			}
		case rtmp.TypeAudio, rtmp.TypeVideo, rtmp.TypeDataAMF0:
			s.mu.Lock()
			sess.Messages = append(sess.Messages, m)
			s.mu.Unlock()
			select {
			case s.Changed <- struct{}{}:
			default:
			}
			if m.Type != rtmp.TypeDataAMF0 {
				media++
			}
			if first && s.DropAfter > 0 && media >= s.DropAfter {
				return
			}
		}
	}
}

func be32(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}
