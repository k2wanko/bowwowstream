// Package doctor checks what streaming needs on this machine and on the way to a server, and says what to change.
package doctor

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/k2wanko/bowwowstream/internal/ffmpeg"
	"github.com/k2wanko/bowwowstream/internal/netx"
	"github.com/k2wanko/bowwowstream/internal/rtmp"
)

// Options for a check.
type Options struct {
	URL     string // optional rtmp[s]:// URL; a stream key in it is never sent
	FFmpeg  string
	Dial    netx.Options
	Timeout time.Duration
}

type report struct {
	w        io.Writer
	failures int
}

func (r *report) ok(format string, a ...any)   { fmt.Fprintf(r.w, "  ok  "+format+"\n", a...) }
func (r *report) info(format string, a ...any) { fmt.Fprintf(r.w, "  --  "+format+"\n", a...) }
func (r *report) hint(format string, a ...any) { fmt.Fprintf(r.w, "      -> "+format+"\n", a...) }

// warn is a check that failed but that another way may make up for; it does not count as a failure.
func (r *report) warn(format string, a ...any) { fmt.Fprintf(r.w, "  NG  "+format+"\n", a...) }

func (r *report) ng(format string, a ...any) {
	r.failures++
	fmt.Fprintf(r.w, "  NG  "+format+"\n", a...)
}

// Run prints the checks to w and returns how many failed.
func Run(ctx context.Context, w io.Writer, o Options) int {
	if o.Timeout == 0 {
		o.Timeout = 10 * time.Second
	}
	r := &report{w: w}
	fmt.Fprintln(w, "machine")
	machine(r)
	fmt.Fprintln(w, "ffmpeg")
	encoder(ctx, r, o.FFmpeg)
	if o.URL != "" {
		fmt.Fprintln(w, "network")
		network(ctx, r, o)
	} else {
		fmt.Fprintln(w, "network")
		r.info("give a URL (bowwowstream doctor rtmps://host/app) to check the way to a server")
	}
	return r.failures
}

func machine(r *report) {
	r.info("%s/%s, %d CPUs visible", runtime.GOOS, runtime.GOARCH, runtime.NumCPU())
	if q := cpuQuota(); q > 0 {
		r.info("cgroup CPU quota: %.2f CPUs", q)
	}
	if total, avail, ok := meminfo(); ok {
		r.info("memory: %.1f GiB total, %.1f GiB available", total, avail)
	}
	if model, flags, ok := cpuinfo(); ok {
		if model != "" {
			r.info("CPU: %s", model)
		}
		if runtime.GOARCH == "amd64" {
			r.info("SIMD the VM shows: %s", describeSIMD(flags))
		}
	}
	if fi, err := os.Stat("/home/hatch"); err == nil && fi.IsDir() {
		r.info("this looks like a Muse VM: only /home/hatch survives a replaced VM; keep stream keys there (chmod 600)")
	}
}

// cpuinfo reads the first CPU's model name and feature flags from /proc/cpuinfo.
func cpuinfo() (model string, flags map[string]bool, ok bool) {
	b, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return "", nil, false
	}
	model, flags = parseCPUInfo(string(b))
	return model, flags, true
}

func parseCPUInfo(s string) (model string, flags map[string]bool) {
	flags = map[string]bool{}
	gotFlags := false
	for _, line := range strings.Split(s, "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "model name":
			if model == "" {
				model = strings.TrimSpace(val)
			}
		case "flags":
			if !gotFlags {
				gotFlags = true
				for _, f := range strings.Fields(val) {
					flags[f] = true
				}
			}
		}
	}
	return model, flags
}

// avx512Parts are the AVX-512 subsets that video encoders use; x264 needs F, CD, BW, DQ and VL.
var avx512Parts = []string{"f", "cd", "bw", "dq", "vl", "_vnni", "ifma", "vbmi", "_vbmi2", "_bitalg", "_vpopcntdq", "_bf16"}

// hasAVX512 is whether the CPU has every subset x264's AVX-512 code needs.
func hasAVX512(flags map[string]bool) bool {
	for _, p := range []string{"f", "cd", "bw", "dq", "vl"} {
		if !flags["avx512"+p] {
			return false
		}
	}
	return true
}

func describeSIMD(flags map[string]bool) string {
	var parts []string
	if flags["avx2"] {
		parts = append(parts, "AVX2")
	}
	var sub []string
	for _, p := range avx512Parts {
		if flags["avx512"+p] {
			sub = append(sub, strings.TrimPrefix(p, "_"))
		}
	}
	switch {
	case len(sub) == 0:
		parts = append(parts, "no AVX-512")
	default:
		parts = append(parts, "AVX-512 ("+strings.Join(sub, " ")+")")
	}
	return strings.Join(parts, ", ")
}

func cpuQuota() float64 {
	b, err := os.ReadFile("/sys/fs/cgroup/cpu.max")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(b))
	if len(f) != 2 || f[0] == "max" {
		return 0
	}
	q, err1 := strconv.ParseFloat(f[0], 64)
	p, err2 := strconv.ParseFloat(f[1], 64)
	if err1 != nil || err2 != nil || p == 0 {
		return 0
	}
	return q / p
}

func meminfo() (total, avail float64, ok bool) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 2 {
			continue
		}
		v, _ := strconv.ParseFloat(fields[1], 64)
		switch fields[0] {
		case "MemTotal:":
			total = v / (1 << 20)
		case "MemAvailable:":
			avail = v / (1 << 20)
		}
	}
	return total, avail, total > 0
}

func encoder(ctx context.Context, r *report, explicit string) {
	path, err := ffmpeg.Find(explicit)
	if err != nil {
		r.ng("%v", err)
		r.hint("without ffmpeg, bowwowstream can still send FLV that something else makes: --flv FILE or --flv -")
		return
	}
	v, err := ffmpeg.Version(ctx, path)
	if err != nil {
		r.ng("%s does not run: %v", path, err)
		return
	}
	r.ok("%s (%s)", path, v)
	for _, enc := range []string{"libx264", "aac"} {
		if ffmpeg.HasEncoder(ctx, path, enc) {
			r.ok("encoder %s", enc)
			if enc == "libx264" {
				x264CPU(ctx, r, path)
			}
		} else {
			r.ng("encoder %s is missing; only --preset copy works with this ffmpeg", enc)
		}
	}
	if ffmpeg.HasFilter(ctx, path, "drawtext") {
		r.ok("filter drawtext (--text)")
	} else {
		r.info("filter drawtext is missing, so --text does not work")
	}
}

func network(ctx context.Context, r *report, o Options) {
	e, err := netx.Parse(o.URL, "")
	if err != nil {
		// A URL without a key: the whole path is the application.
		e, err = netx.Parse(o.URL, "doctor")
		if err != nil {
			r.ng("%v", err)
			return
		}
	}
	r.info("server %s (application %q)", e.Addr(), e.App)

	proxy, err := netx.ProxyFor(e, o.Dial.Proxy)
	if err != nil {
		r.ng("proxy setting: %v", err)
	} else if proxy != nil {
		r.info("proxy for this host: %s", netx.Redact(proxy))
	} else {
		r.info("no proxy is configured for this host")
	}

	start := time.Now()
	addrs, err := net.DefaultResolver.LookupHost(ctx, e.Host)
	if err != nil {
		r.warn("DNS lookup of %s: %v", e.Host, err)
		if proxy != nil {
			r.hint("the proxy looks names up itself, so this matters only for a direct connection")
		} else {
			r.hint("on Muse, allow \"External DNS lookups\" in Settings > Permissions, or go through a proxy")
		}
	} else {
		r.ok("DNS %s -> %s (%s)", e.Host, strings.Join(addrs, ", "), time.Since(start).Round(time.Millisecond))
	}

	type path struct {
		name string
		dial func(context.Context) (net.Conn, error)
	}
	paths := []path{{"direct TCP", func(c context.Context) (net.Conn, error) { return netx.DialTCP(c, e.Addr(), o.Timeout) }}}
	if proxy != nil {
		paths = append(paths, path{"proxy CONNECT", func(c context.Context) (net.Conn, error) {
			return netx.DialProxy(c, proxy, e.Addr(), o.Timeout)
		}})
	}
	usable := ""
	for _, p := range paths {
		cctx, cancel := context.WithTimeout(ctx, o.Timeout)
		start := time.Now()
		nc, err := p.dial(cctx)
		cancel()
		if err != nil {
			r.warn("%s to %s: %v", p.name, e.Addr(), err)
			if p.name == "direct TCP" {
				r.hint("on Muse, set \"Other TCP connections\" to Ask in Settings > Permissions, then allow %s on the card", e.Addr())
			}
			continue
		}
		r.ok("%s to %s (%s)", p.name, e.Addr(), time.Since(start).Round(time.Millisecond))
		if e.TLS() {
			if !checkTLS(ctx, r, nc, e, o, p.name) {
				continue
			}
			nc.Close()
		} else {
			nc.Close()
		}
		if usable == "" {
			usable = p.name
		}
	}
	if usable == "" {
		r.ng("no way to reach %s worked", e.Addr())
		if !e.TLS() {
			r.hint("if the network lets only HTTPS out, try the service's rtmps:// URL (port 443)")
		}
		return
	}

	// RTMP itself, on the way that worked, with connect only: the key is never sent.
	transport := "direct"
	if usable == "proxy CONNECT" {
		transport = "proxy"
	}
	dopt := o.Dial
	dopt.Transport = transport
	dopt.Log = nil
	cctx, cancel := context.WithTimeout(ctx, o.Timeout*2)
	defer cancel()
	nc, route, err := netx.Dial(cctx, e, dopt)
	if err != nil {
		r.ng("connecting again %s: %v", transport, err)
		return
	}
	conn, err := rtmp.Connect(cctx, nc, rtmp.Target{App: e.App, TCURL: e.TCURL()})
	if err != nil {
		nc.Close()
		r.ng("RTMP handshake and connect %s: %v", route, err)
		return
	}
	conn.Close()
	r.ok("RTMP handshake and connect to application %q %s", e.App, route)
	if transport == "proxy" {
		r.hint("stream with --transport proxy (auto picks it already)")
	} else {
		r.hint("stream with --transport direct (auto picks it when no proxy is set)")
	}
}

// checkTLS starts TLS and reports who signed the certificate. It closes nc on failure.
func checkTLS(ctx context.Context, r *report, nc net.Conn, e *netx.Endpoint, o Options, via string) bool {
	tc, err := netx.WrapTLS(ctx, nc, e.Host, o.Dial.CAFile, o.Timeout)
	if err == nil {
		st := tc.(*tls.Conn).ConnectionState()
		issuer := ""
		if len(st.PeerCertificates) > 0 {
			issuer = st.PeerCertificates[0].Issuer.String()
		}
		r.ok("TLS %s via %s, certificate verified (issuer %s)", tlsVersion(st.Version), via, issuer)
		tc.Close()
		return true
	}
	r.warn("TLS via %s: %v", via, err)
	// Look again, without verifying, only to say who answered; nothing is sent on this connection.
	var raw net.Conn
	if via == "proxy CONNECT" {
		if p, _ := netx.ProxyFor(e, o.Dial.Proxy); p != nil {
			raw, _ = netx.DialProxy(ctx, p, e.Addr(), o.Timeout)
		}
	} else {
		raw, _ = netx.DialTCP(ctx, e.Addr(), o.Timeout)
	}
	if raw != nil {
		tc := tls.Client(raw, &tls.Config{ServerName: e.Host, InsecureSkipVerify: true}) //nolint:gosec // only to name the issuer
		hctx, cancel := context.WithTimeout(ctx, o.Timeout)
		if tc.HandshakeContext(hctx) == nil {
			if certs := tc.ConnectionState().PeerCertificates; len(certs) > 0 {
				r.info("the certificate that answered was issued by %s", certs[0].Issuer)
				r.hint("if that is your network's inspection proxy, RTMPS through it will likely break; use --transport direct, or --ca-file with its CA")
			}
		}
		cancel()
		tc.Close()
	}
	return false
}

func tlsVersion(v uint16) string {
	switch v {
	case tls.VersionTLS13:
		return "1.3"
	case tls.VersionTLS12:
		return "1.2"
	}
	return fmt.Sprintf("0x%04x", v)
}

// x264CPU shows which CPU features x264 really uses, so that whether it uses AVX-512 is plain to see.
func x264CPU(ctx context.Context, r *report, path string) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	caps, err := ffmpeg.X264CPU(ctx, path)
	if err != nil {
		r.info("could not tell which CPU features x264 uses: %v", err)
		return
	}
	r.info("x264 uses: %s", caps)
	cpuHas := false
	if _, flags, ok := cpuinfo(); ok {
		cpuHas = hasAVX512(flags)
	}
	usesAVX512 := strings.Contains(caps, "AVX512")
	switch {
	case caps == "none!" || caps == "":
		r.warn("x264 in this ffmpeg was built without its assembly, so it encodes several times slower")
		r.hint("use an ffmpeg whose x264 has assembly, such as Ubuntu's package or a static build")
	case usesAVX512:
		r.ok("x264 uses AVX-512")
	case cpuHas:
		r.info("the CPU has AVX-512, but this ffmpeg's x264 does not use it (an older x264, or built without it)")
		r.hint("AVX-512 makes x264 only a few percent faster; a faster --preset or a smaller --size helps far more")
	case runtime.GOARCH == "amd64":
		r.info("this VM does not show AVX-512, so x264 uses AVX2 at best")
	}
}
