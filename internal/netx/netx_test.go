package netx

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	cases := []struct {
		raw, key                      string
		scheme, host, port, app, strm string
		tc                            string
	}{
		{"rtmp://a.rtmp.youtube.com/live2/abcd-efgh", "", "rtmp", "a.rtmp.youtube.com", "1935", "live2", "abcd-efgh", "rtmp://a.rtmp.youtube.com/live2"},
		{"rtmps://a.rtmps.youtube.com:443/live2", "KEY", "rtmps", "a.rtmps.youtube.com", "443", "live2", "KEY", "rtmps://a.rtmps.youtube.com/live2"},
		{"rtmps://live-api-s.facebook.com:443/rtmp/FB-1?s_bl=1&a=b", "", "rtmps", "live-api-s.facebook.com", "443", "rtmp", "FB-1?s_bl=1&a=b", "rtmps://live-api-s.facebook.com/rtmp"},
		{"rtmp://example.com:1936/app/inst/key", "", "rtmp", "example.com", "1936", "app/inst", "key", "rtmp://example.com:1936/app/inst"},
	}
	for _, c := range cases {
		e, err := Parse(c.raw, c.key)
		if err != nil {
			t.Fatalf("%s: %v", c.raw, err)
		}
		if e.Scheme != c.scheme || e.Host != c.host || e.Port != c.port || e.App != c.app || e.Stream != c.strm || e.TCURL() != c.tc {
			t.Fatalf("%s: got %+v tcUrl %s", c.raw, e, e.TCURL())
		}
		if strings.Contains(e.Redacted(), e.Stream) {
			t.Fatalf("%s: Redacted shows the key: %s", c.raw, e.Redacted())
		}
	}
	for _, bad := range []string{"http://x/app/key", "rtmp://host/onlyapp", "rtmp:///app/key"} {
		if _, err := Parse(bad, ""); err == nil {
			t.Fatalf("%s parsed", bad)
		}
	}
}

// connectProxy is an HTTP CONNECT proxy that records the target and, when auth is set, requires it.
func connectProxy(t *testing.T, auth string) (*url.URL, chan string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	targets := make(chan string, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					return
				}
				if auth != "" && req.Header.Get("Proxy-Authorization") != auth {
					io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\n\r\n")
					return
				}
				targets <- req.Host
				up, err := net.Dial("tcp", req.Host)
				if err != nil {
					io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer up.Close()
				io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
				go io.Copy(up, br)
				io.Copy(c, up)
			}(c)
		}
	}()
	return &url.URL{Scheme: "http", Host: ln.Addr().String()}, targets
}

func echoServer(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	return ln.Addr().String()
}

func TestDialProxy(t *testing.T) {
	echo := echoServer(t)
	proxy, targets := connectProxy(t, "Basic dTpw") // u:p
	ctx := context.Background()
	if _, err := DialProxy(ctx, proxy, echo, 5*time.Second); err == nil || !strings.Contains(err.Error(), "407") {
		t.Fatalf("without credentials: %v", err)
	}
	proxy.User = url.UserPassword("u", "p")
	nc, err := DialProxy(ctx, proxy, echo, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	if got := <-targets; got != echo {
		t.Fatalf("proxy was asked for %s, not %s", got, echo)
	}
	io.WriteString(nc, "ping")
	buf := make([]byte, 4)
	if _, err := io.ReadFull(nc, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo through the tunnel: %q %v", buf, err)
	}
}

func TestDialAutoFallsBackToDirect(t *testing.T) {
	echo := echoServer(t)
	host, port, _ := net.SplitHostPort(echo)
	e := &Endpoint{Scheme: "rtmp", Host: host, Port: port, App: "a", Stream: "k"}
	var lines []string
	nc, route, err := Dial(context.Background(), e, Options{
		Proxy:   "http://127.0.0.1:1", // nothing listens there
		Timeout: 2 * time.Second,
		Log:     func(f string, a ...any) { lines = append(lines, f) },
	})
	if err != nil {
		t.Fatal(err)
	}
	nc.Close()
	if route.Via != "direct" || len(lines) != 2 {
		t.Fatalf("route %v, log %v", route, lines)
	}
}
