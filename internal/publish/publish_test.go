package publish

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k2wanko/bowwowstream/internal/amf"
	"github.com/k2wanko/bowwowstream/internal/netx"
	"github.com/k2wanko/bowwowstream/internal/rtmp"
	"github.com/k2wanko/bowwowstream/internal/rtmp/rtmptest"
)

func tag(typ byte, ts uint32, data []byte) []byte {
	var b bytes.Buffer
	n := len(data)
	b.Write([]byte{typ, byte(n >> 16), byte(n >> 8), byte(n), byte(ts >> 16), byte(ts >> 8), byte(ts), byte(ts >> 24), 0, 0, 0})
	b.Write(data)
	_ = binary.Write(&b, binary.BigEndian, uint32(11+n))
	return b.Bytes()
}

// stream writes an FLV with metadata, H.264 and AAC headers, and frames: a keyframe every 10 video frames.
func stream(w io.Writer, frames int, pause time.Duration) error {
	if _, err := w.Write([]byte{'F', 'L', 'V', 1, 5, 0, 0, 0, 9, 0, 0, 0, 0}); err != nil {
		return err
	}
	parts := [][]byte{
		tag(18, 0, amf.MustEncode("onMetaData", amf.ECMAArray{"width": 1280.0})),
		tag(9, 0, []byte{0x17, 0, 0, 0, 0, 1, 2, 3}),
		tag(8, 0, []byte{0xAF, 0, 0x12, 0x10}),
	}
	for _, p := range parts {
		if _, err := w.Write(p); err != nil {
			return err
		}
	}
	for i := 0; i < frames; i++ {
		ts := uint32(i * 33)
		v := []byte{0x27, 1, 0, 0, 0, byte(i)}
		if i%10 == 0 {
			v[0] = 0x17
		}
		if _, err := w.Write(tag(9, ts, v)); err != nil {
			return err
		}
		if _, err := w.Write(tag(8, ts, []byte{0xAF, 1, byte(i)})); err != nil {
			return err
		}
		if pause > 0 {
			time.Sleep(pause)
		}
	}
	return nil
}

func endpoint(t *testing.T, addr, key string) *netx.Endpoint {
	t.Helper()
	e, err := netx.Parse("rtmp://"+addr+"/live/"+key, "")
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestPublish(t *testing.T) {
	srv, err := rtmptest.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	var src bytes.Buffer
	if err := stream(&src, 30, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := Config{Endpoint: endpoint(t, srv.Addr(), "secret-key"), Dial: netx.Options{Transport: "direct"}, Retries: 0, FirstRetries: 0}
	if err := Run(ctx, &src, cfg); err != nil {
		t.Fatal(err)
	}
	waitFor(t, srv, func(s []rtmptest.Session) bool { return len(s) == 1 && len(s[0].Messages) == 3+60 })
	s := srv.Snapshot()[0]
	if s.App != "live" || s.Stream != "secret-key" || s.TCURL != "rtmp://"+srv.Addr()+"/live" {
		t.Fatalf("session %+v", s)
	}
	vals, err := amf.Decode(s.Messages[0].Payload)
	if err != nil || amf.String(vals[0]) != "@setDataFrame" || amf.String(vals[1]) != "onMetaData" {
		t.Fatalf("first message is not @setDataFrame onMetaData: %v %v", vals, err)
	}
	last := s.Messages[len(s.Messages)-1]
	if last.Type != rtmp.TypeAudio || last.Timestamp != 29*33 {
		t.Fatalf("last message type %d ts %d", last.Type, last.Timestamp)
	}
}

func TestReconnectResendsHeadersAndWaitsForKeyframe(t *testing.T) {
	srv, err := rtmptest.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.DropAfter = 15
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(stream(pw, 120, 10*time.Millisecond)) }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := Config{Endpoint: endpoint(t, srv.Addr(), "k"), Dial: netx.Options{Transport: "direct"}, Retries: -1, FirstRetries: 0}
	if err := Run(ctx, pr, cfg); err != nil {
		t.Fatal(err)
	}
	ss := srv.Snapshot()
	if len(ss) < 2 {
		t.Fatalf("%d sessions, want a reconnect", len(ss))
	}
	m := ss[1].Messages
	if len(m) < 5 {
		t.Fatalf("second session has %d messages", len(m))
	}
	if m[0].Type != rtmp.TypeDataAMF0 || m[1].Type != rtmp.TypeVideo || m[1].Payload[1] != 0 || m[2].Type != rtmp.TypeAudio || m[2].Payload[1] != 0 {
		t.Fatalf("second session does not start with metadata and both sequence headers")
	}
	first := m[3]
	if first.Type != rtmp.TypeVideo || first.Payload[0] != 0x17 || first.Timestamp != 0 {
		t.Fatalf("second session's first frame: type %d byte 0x%02x ts %d; want a keyframe at 0", first.Type, first.Payload[0], first.Timestamp)
	}
}

func TestRejectedKeyIsNotRetried(t *testing.T) {
	srv, err := rtmptest.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.RejectKey = "wrong"
	var src bytes.Buffer
	_ = stream(&src, 5, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	err = Run(ctx, &src, Config{Endpoint: endpoint(t, srv.Addr(), "wrong"), Dial: netx.Options{Transport: "direct"}, Retries: -1, FirstRetries: 5})
	var se *rtmp.StatusError
	if !errors.As(err, &se) || se.Code != "NetStream.Publish.BadName" {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 3*time.Second || len(srv.Snapshot()) != 1 {
		t.Fatal("a refused key was tried again")
	}
}

func TestNothingIsSentForABrokenInput(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			accepted <- struct{}{}
			c.Close()
		}
	}()
	err := Run(context.Background(), bytes.NewReader([]byte("not flv")), Config{Endpoint: endpoint(t, ln.Addr().String(), "k"), Dial: netx.Options{Transport: "direct"}})
	if err == nil {
		t.Fatal("a broken input streamed")
	}
	select {
	case <-accepted:
		t.Fatal("connected to the server for a broken input")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestKeyRefusedByHangingUp(t *testing.T) {
	srv, err := rtmptest.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.RejectKey, srv.CloseOnReject = "wrong", true
	var src bytes.Buffer
	_ = stream(&src, 5, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = Run(ctx, &src, Config{Endpoint: endpoint(t, srv.Addr(), "wrong"), Dial: netx.Options{Transport: "direct"}, Retries: -1, FirstRetries: 5})
	var se *rtmp.StatusError
	if !errors.As(err, &se) || !strings.Contains(err.Error(), "stream key") {
		t.Fatalf("got %v", err)
	}
	if n := srv.Count(); n != 1 {
		t.Fatalf("a key the server hung up on was tried %d times", n)
	}
}

func TestEmptyInputIsAnError(t *testing.T) {
	err := Run(context.Background(), bytes.NewReader(nil), Config{Endpoint: endpoint(t, "127.0.0.1:1", "k"), Dial: netx.Options{Transport: "direct"}})
	if !errors.Is(err, ErrNothing) {
		t.Fatalf("got %v", err)
	}
}

func waitFor(t *testing.T, srv *rtmptest.Server, ok func([]rtmptest.Session) bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for !ok(srv.Snapshot()) {
		select {
		case <-srv.Changed:
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			s := srv.Snapshot()
			n := -1
			if len(s) > 0 {
				n = len(s[0].Messages)
			}
			t.Fatalf("timed out: %d sessions, %d messages in the first", len(s), n)
		}
	}
}

func TestRotateOpensANewConnectionAtAKeyframe(t *testing.T) {
	srv, err := rtmptest.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(stream(pw, 150, 10*time.Millisecond)) }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var lines []string
	cfg := Config{Endpoint: endpoint(t, srv.Addr(), "k"), Dial: netx.Options{Transport: "direct"}, Retries: -1,
		Rotate: 400 * time.Millisecond, Logf: func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }}
	if err := Run(ctx, pr, cfg); err != nil {
		t.Fatal(err)
	}
	ss := srv.Snapshot()
	if len(ss) < 2 {
		t.Fatalf("%d sessions in 1.5 s with a new connection every 400 ms", len(ss))
	}
	for i, s := range ss[:len(ss)-1] {
		for _, c := range s.Commands {
			if c == "FCUnpublish" || c == "deleteStream" {
				t.Errorf("session %d ended the stream (%s) when it only had to change connections", i, c)
			}
		}
	}
	// Each new connection starts with the headers and then, right away, a keyframe: nothing is skipped.
	second := ss[1].Messages
	if len(second) < 4 || second[3].Type != rtmp.TypeVideo || second[3].Payload[0]>>4 != 1 {
		t.Fatalf("the second connection does not start with headers and a keyframe: %d messages", len(second))
	}
	if !strings.Contains(strings.Join(lines, "\n"), "opening a new connection") {
		t.Errorf("no log line for the new connection:\n%s", strings.Join(lines, "\n"))
	}
	// Every frame reached the server exactly once across the connections.
	video := 0
	for _, s := range ss {
		for _, m := range s.Messages {
			if m.Type == rtmp.TypeVideo && m.Payload[1] == 1 {
				video++
			}
		}
	}
	if video != 150 {
		t.Errorf("%d video frames arrived, want 150", video)
	}
}

// A proxy that stops passing data on without closing anything (as a dropped NAT or proxy entry looks) must not
// stall the stream: the sender notices and connects again.
func TestReconnectAfterTheConnectionGoesSilent(t *testing.T) {
	srv, err := rtmptest.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for n := 0; ; n++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", srv.Addr())
			if err != nil {
				c.Close()
				return
			}
			go io.Copy(c, up)
			if n == 0 {
				// The first connection: pass 200 KB on, then hold everything without reading or closing.
				go func() { io.CopyN(up, c, 200<<10); select {} }()
			} else {
				go io.Copy(up, c)
			}
		}
	}()
	big := make([]byte, 64<<10)
	pr, pw := io.Pipe()
	go func() {
		w := func(b []byte) error { _, err := pw.Write(b); return err }
		err := w([]byte{'F', 'L', 'V', 1, 5, 0, 0, 0, 9, 0, 0, 0, 0})
		if err == nil {
			err = w(tag(9, 0, []byte{0x17, 0, 0, 0, 0, 1, 2, 3}))
		}
		for i := 0; i < 600 && err == nil; i++ {
			v := append([]byte{0x27, 1, 0, 0, 0}, big...)
			if i%10 == 0 {
				v[0] = 0x17
			}
			err = w(tag(9, uint32(i*33), v))
			time.Sleep(5 * time.Millisecond)
		}
		pw.CloseWithError(err)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var mu sync.Mutex
	var lines []string
	cfg := Config{Endpoint: endpoint(t, ln.Addr().String(), "k"), Dial: netx.Options{Transport: "direct"}, Retries: -1,
		WriteTimeout: 500 * time.Millisecond, Logf: func(f string, a ...any) {
			mu.Lock()
			lines = append(lines, fmt.Sprintf(f, a...))
			mu.Unlock()
		}}
	if err := Run(ctx, pr, cfg); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("the stream stalled on the silent connection")
	}
	if n := srv.Count(); n < 2 {
		t.Fatalf("%d sessions, want a second one after the first went silent", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(strings.Join(lines, "\n"), "stopped taking data") {
		t.Errorf("the log does not say why:\n%s", strings.Join(lines, "\n"))
	}
}
