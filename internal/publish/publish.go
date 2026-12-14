// Package publish sends FLV tags to an RTMP server and reconnects when the connection breaks.
package publish

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/k2wanko/bowwowstream/internal/flv"
	"github.com/k2wanko/bowwowstream/internal/netx"
	"github.com/k2wanko/bowwowstream/internal/rtmp"
)

// Config says where to publish and how hard to try.
type Config struct {
	Endpoint *netx.Endpoint
	Dial     netx.Options
	// Retries is how many times in a row a broken connection is opened again; negative means without end.
	Retries int
	// FirstRetries is how many times the first connection is tried before giving up.
	FirstRetries int
	// StatsEvery is how often a line of statistics is logged; zero for never.
	StatsEvery time.Duration
	// Logf receives progress lines.
	Logf func(format string, args ...any)
	// Event, when set, is told what happens to the connection, for a status display.
	Event func(Event)
	// Rotate, when positive, opens a new connection at the first keyframe after a connection has been up this long,
	// before a proxy or NAT that drops long connections (Muse's after two hours) does it less tidily.
	Rotate time.Duration
	// WriteTimeout is how long a write may wait for the server before the connection counts as dropped; zero for
	// rtmp.DefaultWriteTimeout.
	WriteTimeout time.Duration
}

// Event is a change in the connection, or a line of statistics.
type Event struct {
	Kind  string // "publishing", "retrying", "broken" or "stats"
	Route string // with "publishing": how the server was reached
	Err   error  // with "retrying" and "broken"
	Kbps  float64
	Speed float64
}

func (p *publisher) event(e Event) {
	if p.cfg.Event != nil {
		p.cfg.Event(e)
	}
}

// Run reads FLV from src and publishes it until src ends, ctx is done, or the connection cannot be made again.
func Run(ctx context.Context, src io.Reader, cfg Config) error {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	tags := make(chan *flv.Tag, 256)
	readErr := make(chan error, 1)
	go func() {
		r := flv.NewReader(src)
		for {
			t, err := r.Next()
			if err != nil {
				if errors.Is(err, io.EOF) {
					err = nil
				}
				readErr <- err
				close(tags)
				return
			}
			select {
			case tags <- t:
			case <-ctx.Done():
				readErr <- ctx.Err()
				close(tags)
				return
			}
		}
	}()

	p := &publisher{cfg: cfg, tags: tags}
	err := p.run(ctx)
	if errors.Is(err, errNothing) {
		if rerr := <-readErr; rerr != nil && !errors.Is(rerr, context.Canceled) {
			return rerr
		}
		return err
	}
	if err == nil || errors.Is(err, errSourceEnded) {
		select {
		case rerr := <-readErr:
			if rerr != nil && !errors.Is(rerr, context.Canceled) {
				return rerr
			}
		default:
		}
		if errors.Is(err, errSourceEnded) {
			return nil
		}
	}
	return err
}

var errSourceEnded = errors.New("the input ended")

var errRotate = errors.New("time for a new connection")

// ErrNothing is returned when the input ended before it gave anything to send, as when ffmpeg cannot open it.
var ErrNothing = errors.New("the input ended before anything was encoded")

var errNothing = ErrNothing

type publisher struct {
	cfg     Config
	tags    chan *flv.Tag
	pending *flv.Tag // read before the first connection

	meta, videoHeader, audioHeader *flv.Tag
	videoSeen                      bool
	streamed                       bool // a session got as far as publishing

	// statistics
	sent      uint64
	lastBytes uint64
	lastMedia uint32
	statMedia uint32
	lastAt    time.Time
	slowWarn  bool
}

func (p *publisher) run(ctx context.Context) error {
	// Connect only once the encoder has produced something, so that a broken input fails before the server sees us.
	select {
	case <-ctx.Done():
		return nil
	case t, ok := <-p.tags:
		if !ok {
			return errNothing
		}
		p.pending = t
	}
	failures := 0
	for {
		conn, err := p.open(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var se *rtmp.StatusError
			if errors.As(err, &se) && !p.streamed {
				// The server said no (a wrong key, say); trying again will not change its mind.
				return fmt.Errorf("%w\n  -> %s", err, rtmp.Hint)
			}
			failures++
			limit := p.cfg.Retries
			if !p.streamed {
				limit = p.cfg.FirstRetries
			}
			if limit >= 0 && failures > limit {
				return fmt.Errorf("gave up after %d attempts: %w", failures, err)
			}
			wait := backoff(failures)
			p.cfg.Logf("connecting failed (%v); trying again in %s", err, wait)
			p.event(Event{Kind: "retrying", Err: err})
			if err := p.drainFor(ctx, wait); err != nil {
				return err
			}
			continue
		}
		p.streamed = true
		err = p.session(ctx, conn)
		if errors.Is(err, errRotate) {
			// Leave without ending the stream, so the server takes the new connection as the same stream.
			conn.Drop()
			p.cfg.Logf("opening a new connection after %s, before the network drops this one", p.cfg.Rotate)
			p.event(Event{Kind: "broken", Err: err})
			failures = 0
			continue
		}
		conn.Close()
		if err == nil || errors.Is(err, errSourceEnded) || ctx.Err() != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		failures = 1
		if p.cfg.Retries == 0 {
			return fmt.Errorf("the connection broke: %w", err)
		}
		p.cfg.Logf("the connection broke (%v); reconnecting", err)
		p.event(Event{Kind: "broken", Err: err})
		if err := p.drainFor(ctx, time.Second); err != nil {
			return err
		}
	}
}

func backoff(n int) time.Duration {
	d := time.Second << (n - 1)
	if n > 6 || d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

// drainFor waits, reading and dropping media meanwhile so that the encoder does not stall, but keeping the
// headers a new session needs.
func (p *publisher) drainFor(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			return nil
		case t, ok := <-p.tags:
			if !ok {
				return errSourceEnded
			}
			p.remember(t)
		}
	}
}

func (p *publisher) remember(t *flv.Tag) bool {
	switch {
	case t.Type == flv.TagScript:
		p.meta = t
		return true
	case t.Type == flv.TagVideo:
		p.videoSeen = true
		if t.IsSequenceHeader() {
			p.videoHeader = t
			return true
		}
	case t.Type == flv.TagAudio && t.IsSequenceHeader():
		p.audioHeader = t
		return true
	}
	return false
}

func (p *publisher) open(ctx context.Context) (*rtmp.Conn, error) {
	e := p.cfg.Endpoint
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	nc, route, err := netx.Dial(dctx, e, p.cfg.Dial)
	if err != nil {
		return nil, err
	}
	t := rtmp.Target{App: e.App, Stream: e.Stream, TCURL: e.TCURL()}
	conn, err := rtmp.Connect(dctx, nc, t)
	if err != nil {
		nc.Close()
		return nil, err
	}
	if err := conn.Publish(dctx, t); err != nil {
		conn.Close()
		return nil, err
	}
	if p.cfg.WriteTimeout > 0 {
		conn.WriteTimeout = p.cfg.WriteTimeout
	}
	p.cfg.Logf("publishing to %s %s", e.Redacted(), route)
	p.event(Event{Kind: "publishing", Route: route.String()})
	return conn, nil
}

func (p *publisher) session(ctx context.Context, conn *rtmp.Conn) error {
	// A new session starts with the stream's description and decoder configuration, then waits for a keyframe.
	if p.meta != nil {
		if err := conn.WriteMetadata(p.meta.Data, 0); err != nil {
			return err
		}
	}
	if p.videoHeader != nil {
		if err := conn.WriteVideo(p.videoHeader.Data, 0); err != nil {
			return err
		}
	}
	if p.audioHeader != nil {
		if err := conn.WriteAudio(p.audioHeader.Data, 0); err != nil {
			return err
		}
	}
	waitKey := p.videoSeen
	base := int64(-1)
	var ticker <-chan time.Time
	if p.cfg.StatsEvery > 0 {
		tk := time.NewTicker(p.cfg.StatsEvery)
		defer tk.Stop()
		ticker = tk.C
	}
	startBytes := conn.Written()
	started := time.Now()
	p.lastBytes, p.lastAt, p.statMedia = 0, time.Now(), 0
	for {
		t := p.pending
		p.pending = nil
		if t == nil {
			var ok bool
			select {
			case <-ctx.Done():
				return nil
			case <-conn.Done():
				return conn.Err()
			case <-ticker:
				p.stats(conn.Written() - startBytes)
				continue
			case t, ok = <-p.tags:
				if !ok {
					return errSourceEnded
				}
			}
		}
		header := p.remember(t)
		rel := uint32(0)
		if base >= 0 && int64(t.Timestamp) > base {
			rel = uint32(int64(t.Timestamp) - base)
		}
		if header {
			if err := p.write(conn, t, rel); err != nil {
				return err
			}
			continue
		}
		if waitKey {
			if !t.IsKeyframe() {
				continue
			}
			waitKey = false
		} else if p.cfg.Rotate > 0 && t.IsKeyframe() && time.Since(started) >= p.cfg.Rotate {
			p.pending = t // the next connection starts with this keyframe
			return errRotate
		}
		if base < 0 {
			base = int64(t.Timestamp)
			rel = 0
		}
		p.lastMedia = rel
		if err := p.write(conn, t, rel); err != nil {
			return err
		}
	}
}

func (p *publisher) write(conn *rtmp.Conn, t *flv.Tag, ts uint32) error {
	var err error
	switch t.Type {
	case flv.TagScript:
		err = conn.WriteMetadata(t.Data, ts)
	case flv.TagVideo:
		err = conn.WriteVideo(t.Data, ts)
	case flv.TagAudio:
		err = conn.WriteAudio(t.Data, ts)
	}
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
			return fmt.Errorf("writing to the server: %w", err)
		}
	}
	return err
}

func (p *publisher) stats(bytes uint64) {
	now := time.Now()
	dt := now.Sub(p.lastAt).Seconds()
	if dt <= 0 {
		return
	}
	kbps := float64(bytes-p.lastBytes) * 8 / 1000 / dt
	speed := float64(p.lastMedia-p.statMedia) / 1000 / dt
	media := time.Duration(p.lastMedia) * time.Millisecond
	p.cfg.Logf("streaming: %s sent, %.0f kbps, speed %.2fx", media.Truncate(time.Second), kbps, speed)
	p.event(Event{Kind: "stats", Kbps: kbps, Speed: speed})
	if speed < 0.9 && p.lastMedia > 0 && p.statMedia > 0 {
		if !p.slowWarn {
			p.cfg.Logf("the encoder is slower than real time, so viewers will see stalls: try --preset low, a lower --fps, or --x264-preset ultrafast")
			p.slowWarn = true
		}
	}
	p.statMedia = p.lastMedia
	p.lastBytes, p.lastAt = bytes, now
}
