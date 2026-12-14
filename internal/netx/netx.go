// Package netx parses RTMP URLs and opens the TCP or TLS connection to the server, directly or through an HTTP
// CONNECT proxy.
package netx

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Endpoint is a parsed RTMP or RTMPS URL.
type Endpoint struct {
	Scheme string // rtmp or rtmps
	Host   string // without the port
	Port   string
	App    string
	Stream string // the stream key; secret
}

// Addr is host:port.
func (e *Endpoint) Addr() string { return net.JoinHostPort(e.Host, e.Port) }

// TLS reports whether the connection is RTMPS.
func (e *Endpoint) TLS() bool { return e.Scheme == "rtmps" }

// TCURL is the tcUrl the connect command carries: the URL without the stream key.
func (e *Endpoint) TCURL() string {
	host := e.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if e.Port != defaultPort(e.Scheme) {
		host += ":" + e.Port
	}
	return e.Scheme + "://" + host + "/" + e.App
}

// Redacted is the URL with the stream key masked, for logs.
func (e *Endpoint) Redacted() string {
	s := e.TCURL()
	if e.Stream != "" {
		s += "/" + Mask(e.Stream)
	}
	return s
}

// Mask hides a secret, keeping only enough to tell two apart.
func Mask(s string) string {
	if len(s) <= 8 {
		return "****"
	}
	return s[:2] + "****" + s[len(s)-2:]
}

func defaultPort(scheme string) string {
	if scheme == "rtmps" {
		return "443"
	}
	return "1935"
}

// Parse reads rtmp[s]://host[:port]/app[/...]/stream. The last path element (with any query) is the stream key and
// the rest of the path is the application, as encoders split it. When key is not empty, the whole path is the
// application and key is the stream key.
func Parse(raw, key string) (*Endpoint, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("the URL does not parse: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "rtmp" && scheme != "rtmps" {
		return nil, fmt.Errorf("the URL must start with rtmp:// or rtmps://, not %s://", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, errors.New("the URL has no host")
	}
	e := &Endpoint{Scheme: scheme, Host: u.Hostname(), Port: u.Port()}
	if e.Port == "" {
		e.Port = defaultPort(scheme)
	}
	path := strings.Trim(u.EscapedPath(), "/")
	path, _ = url.PathUnescape(path)
	if key != "" {
		e.App = path
		e.Stream = key
	} else {
		i := strings.LastIndex(path, "/")
		if i < 0 {
			return nil, errors.New("the URL has no stream key: give rtmp[s]://host/app/KEY, or the key with --key-file or BOWWOW_STREAM_KEY")
		}
		e.App = path[:i]
		e.Stream = path[i+1:]
		if u.RawQuery != "" {
			e.Stream += "?" + u.RawQuery
		}
	}
	if e.App == "" {
		return nil, errors.New("the URL has no application (the path element before the key, such as live2 or app)")
	}
	if e.Stream == "" {
		return nil, errors.New("the stream key is empty")
	}
	return e, nil
}

// Options say how to reach the server.
type Options struct {
	// Transport is auto, direct or proxy. auto uses the proxy first when one is configured for the host, then a
	// direct connection.
	Transport string
	// Proxy overrides HTTPS_PROXY and the like: http://[user:pass@]host:port.
	Proxy string
	// Timeout bounds each connection attempt.
	Timeout time.Duration
	// CAFile adds certificates to trust for RTMPS (PEM). SSL_CERT_FILE and SSL_CERT_DIR are honored as well.
	CAFile string
	// Log receives one line per attempt.
	Log func(format string, args ...any)
}

// Route says how a connection was made.
type Route struct {
	Via   string // "direct" or "proxy"
	Proxy string // the proxy, without credentials
}

func (r Route) String() string {
	if r.Via == "proxy" {
		return "through the proxy " + r.Proxy
	}
	return "directly"
}

// ProxyFor returns the proxy configured for e (by Options.Proxy, or HTTPS_PROXY/HTTP_PROXY/ALL_PROXY and
// NO_PROXY), or nil.
func ProxyFor(e *Endpoint, override string) (*url.URL, error) {
	if override != "" {
		u, err := url.Parse(override)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("the proxy %q is not a URL such as http://host:port", override)
		}
		return u, nil
	}
	req := &http.Request{URL: &url.URL{Scheme: "https", Host: e.Addr()}}
	u, err := http.ProxyFromEnvironment(req)
	if err != nil {
		return nil, err
	}
	if u == nil {
		if v := firstEnv("ALL_PROXY", "all_proxy"); v != "" {
			return url.Parse(v)
		}
	}
	return u, nil
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// Dial opens the TCP connection (and, for RTMPS, the TLS session) to e.
func Dial(ctx context.Context, e *Endpoint, o Options) (net.Conn, Route, error) {
	logf := o.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if o.Timeout == 0 {
		o.Timeout = 15 * time.Second
	}
	proxy, err := ProxyFor(e, o.Proxy)
	if err != nil {
		return nil, Route{}, err
	}
	var order []string
	switch o.Transport {
	case "", "auto":
		if proxy != nil {
			order = []string{"proxy", "direct"}
		} else {
			order = []string{"direct"}
		}
	case "direct":
		order = []string{"direct"}
	case "proxy":
		if proxy == nil {
			return nil, Route{}, errors.New("--transport proxy, but no proxy is configured (set --proxy or HTTPS_PROXY)")
		}
		order = []string{"proxy"}
	default:
		return nil, Route{}, fmt.Errorf("transport %q: use auto, direct or proxy", o.Transport)
	}
	var errs []error
	for _, via := range order {
		route := Route{Via: via}
		var nc net.Conn
		var err error
		if via == "proxy" {
			route.Proxy = Redact(proxy)
			nc, err = DialProxy(ctx, proxy, e.Addr(), o.Timeout)
		} else {
			nc, err = DialTCP(ctx, e.Addr(), o.Timeout)
		}
		if err == nil && e.TLS() {
			nc, err = WrapTLS(ctx, nc, e.Host, o.CAFile, o.Timeout)
		}
		if err == nil {
			logf("connected to %s %s", e.Addr(), route)
			return nc, route, nil
		}
		logf("could not connect to %s %s: %v", e.Addr(), route, err)
		errs = append(errs, fmt.Errorf("%s: %w", route, err))
	}
	return nil, Route{}, errors.Join(errs...)
}

// DialTCP connects straight to addr.
func DialTCP(ctx context.Context, addr string, timeout time.Duration) (net.Conn, error) {
	d := net.Dialer{Timeout: timeout, KeepAlive: 15 * time.Second, Control: tcpUserTimeout}
	nc, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if tc, ok := nc.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	return nc, nil
}

// DialProxy opens a tunnel to addr with HTTP CONNECT through proxy (http:// or https://).
func DialProxy(ctx context.Context, proxy *url.URL, addr string, timeout time.Duration) (net.Conn, error) {
	port := proxy.Port()
	if port == "" {
		if proxy.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	var nc net.Conn
	var err error
	switch proxy.Scheme {
	case "http", "":
		nc, err = DialTCP(ctx, net.JoinHostPort(proxy.Hostname(), port), timeout)
	case "https":
		d := tls.Dialer{NetDialer: &net.Dialer{Timeout: timeout, KeepAlive: 15 * time.Second, Control: tcpUserTimeout}, Config: &tls.Config{ServerName: proxy.Hostname()}}
		nc, err = d.DialContext(ctx, "tcp", net.JoinHostPort(proxy.Hostname(), port))
	default:
		return nil, fmt.Errorf("proxy scheme %q is not supported; use an http:// proxy", proxy.Scheme)
	}
	if err != nil {
		return nil, fmt.Errorf("connecting to the proxy: %w", err)
	}
	_ = nc.SetDeadline(time.Now().Add(timeout))
	req := "CONNECT " + addr + " HTTP/1.1\r\nHost: " + addr + "\r\nUser-Agent: bowwowstream\r\n"
	if proxy.User != nil {
		pass, _ := proxy.User.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(proxy.User.Username() + ":" + pass))
		req += "Proxy-Authorization: Basic " + cred + "\r\n"
	}
	req += "\r\n"
	if _, err := nc.Write([]byte(req)); err != nil {
		nc.Close()
		return nil, fmt.Errorf("writing CONNECT to the proxy: %w", err)
	}
	br := bufio.NewReader(nc)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("reading the proxy's answer to CONNECT: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		nc.Close()
		return nil, fmt.Errorf("the proxy refused CONNECT %s: %s", addr, resp.Status)
	}
	_ = nc.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: nc, r: br}, nil
	}
	return nc, nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }

// WrapTLS starts TLS on nc for host, trusting the system's roots plus caFile.
func WrapTLS(ctx context.Context, nc net.Conn, host, caFile string, timeout time.Duration) (net.Conn, error) {
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		pem, err := os.ReadFile(caFile)
		if err != nil {
			nc.Close()
			return nil, fmt.Errorf("reading --ca-file: %w", err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			nc.Close()
			return nil, fmt.Errorf("--ca-file %s holds no PEM certificate", caFile)
		}
		cfg.RootCAs = pool
	}
	tc := tls.Client(nc, cfg)
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := tc.HandshakeContext(hctx); err != nil {
		nc.Close()
		return nil, fmt.Errorf("TLS handshake with %s: %w", host, err)
	}
	return tc, nil
}

// Redact is a proxy URL without its credentials.
func Redact(u *url.URL) string {
	if u == nil {
		return ""
	}
	c := *u
	c.User = nil
	return c.String()
}
