package live

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/k2wanko/bowwowstream/internal/ffmpeg"
	"github.com/k2wanko/bowwowstream/internal/publish"
	"github.com/k2wanko/bowwowstream/internal/rtmp"
)

// Plan is what one run of the encoder needs; Prepare makes it from the Config each time, so that a changed key
// file is read again.
type Plan struct {
	FFmpeg   string
	Settings ffmpeg.Settings
	Publish  publish.Config
	Captions bool   // whether ffmpeg can draw text
	Font     string // font file for captions; "" for the default
}

// Prepare turns the saved configuration into a Plan.
type Prepare func(Config) (Plan, error)

// Daemon keeps the stream going until ctx ends or the configuration is disabled. It holds the directory's lock, so
// only one runs, and it starts the encoder again (after a pause that grows) whenever it stops.
func Daemon(ctx context.Context, d Dir, logf func(string, ...any), prepare Prepare) error {
	if err := d.Ensure(); err != nil {
		return err
	}
	lock, err := d.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	st := &keeper{d: d, s: Status{PID: os.Getpid(), Since: time.Now()}}
	st.set(func(s *Status) { s.State = "starting" })
	go st.loop(ctx)
	defer func() {
		st.set(func(s *Status) {
			s.State = "stopped"
			s.Kbps, s.Speed, s.NowPlaying, s.Mode, s.Control = 0, 0, "", "", ""
		})
	}()

	tools := &controlTools{}
	if cfg, err := d.ReadConfig(); err == nil {
		inbox := cfg.Inbox
		if inbox == "" {
			inbox = d.path("inbox")
		}
		go watchInbox(ctx, d, inbox, logf)
		st.set(func(s *Status) { s.Inbox = inbox })
		if cfg.HTTP != "" {
			if addr, err := serveControl(ctx, d, cfg.HTTP, tools, logf); err != nil {
				logf("could not open the control interface on %s: %v", cfg.HTTP, err)
			} else {
				logf("control interface on http://%s", addr)
				st.set(func(s *Status) { s.Control = addr })
			}
		}
	}

	failures := 0
	captions := true
	for ctx.Err() == nil {
		cfg, err := d.ReadConfig()
		if err != nil {
			return fmt.Errorf("reading the configuration: %w", err)
		}
		if !cfg.Enabled {
			logf("the stream is switched off; stopping")
			return nil
		}
		plan, err := prepare(cfg)
		if err == nil {
			bin := plan.FFmpeg
			w, h, _, _, _, _ := plan.Settings.Resolve()
			tools.bin.Store(&bin)
			tools.size.Store(&[2]int{w, h})
			st.set(func(s *Status) {
				s.Server = plan.Publish.Endpoint.Redacted()
				s.Captions = plan.Captions && captions
			})
			plan.Captions = plan.Captions && captions
			started := time.Now()
			err = run(ctx, d, plan, st, logf)
			if ctx.Err() != nil {
				return nil
			}
			var se *rtmp.StatusError
			if errors.As(err, &se) && d.KeyWorked(plan.Publish.Endpoint.Stream) {
				// The same key streamed before, so this is the service or the network having a bad moment (a
				// stream that ended on the service's side, a proxy that hangs up): keep trying.
				logf("the server refused the stream, but it took this key before, so trying again: %v", se)
			} else if errors.As(err, &se) {
				// The server refused the key: trying again would only be refused again, here and after every
				// "resume", so the stream is switched off until "bowwowstream start" is run again.
				msg := fmt.Sprintf("%v", err)
				logf("%s", msg)
				cfg.Enabled, cfg.Disabled = false, msg
				if werr := d.WriteConfig(cfg); werr != nil {
					logf("saving the configuration: %v", werr)
				}
				st.set(func(s *Status) { s.State = "failed"; s.LastError = msg })
				return err
			}
			if plan.Captions && time.Since(started) < 10*time.Second && errors.Is(err, errEncoder) {
				// drawtext without a usable font stops ffmpeg at once: go on without captions.
				logf("ffmpeg stopped at once with captions on (%v); trying again without captions", err)
				captions = false
				continue
			}
			if time.Since(started) > 2*time.Minute {
				failures = 0
			}
		}
		failures++
		wait := time.Duration(5<<min(failures-1, 4)) * time.Second
		if wait > time.Minute {
			wait = time.Minute
		}
		logf("%v; starting again in %s", err, wait)
		msg := fmt.Sprint(err)
		st.set(func(s *Status) { s.State = "waiting"; s.LastError = msg; s.Kbps, s.Speed = 0, 0 })
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
	return nil
}

var (
	errEncoder        = errors.New("ffmpeg stopped")
	errEncoderStalled = errors.New("ffmpeg stopped taking pictures and sound")
)

// encoderStall is how long ffmpeg may take nothing before the watchdog stops it.
const encoderStall = 20 * time.Second

var stages struct {
	sync.Mutex
	m map[Dir]*stage
}

// stageFor keeps the stage (and so the decoded avatar) from one life of the encoder to the next.
func (d Dir) stageFor(w, h int) *stage {
	stages.Lock()
	defer stages.Unlock()
	if s := stages.m[d]; s != nil && s.w == w && s.h == h {
		return s
	}
	if stages.m == nil {
		stages.m = map[Dir]*stage{}
	}
	s := newStage(w, h)
	stages.m[d] = s
	return s
}

// run is one life of the encoder: ffmpeg reads raw pictures and sound that this process writes at real-time pace,
// and its FLV goes to the server.
func run(ctx context.Context, d Dir, plan Plan, st *keeper, logf func(string, ...any)) error {
	w, h, fps, _, _, _ := plan.Settings.Resolve()
	if fps <= 0 || w <= 0 || h <= 0 {
		return errors.New("the picture size and frame rate must be set")
	}
	captionFile := ""
	if plan.Captions {
		captionFile = d.CaptionFile()
		if _, err := os.Stat(captionFile); errors.Is(err, os.ErrNotExist) {
			if err := d.SetCaption(""); err != nil {
				return err
			}
		}
	}
	vr, vw, err := os.Pipe()
	if err != nil {
		return err
	}
	ar, aw, err := os.Pipe()
	if err != nil {
		vr.Close()
		vw.Close()
		return err
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(rctx, plan.FFmpeg, ffmpeg.LiveArgs(plan.Settings, captionFile, plan.Font)...)
	cmd.ExtraFiles = []*os.File{vr, ar}
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 5 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		vr.Close()
		ar.Close()
		vw.Close()
		aw.Close()
		return fmt.Errorf("starting ffmpeg: %w", err)
	}
	vr.Close()
	ar.Close()
	logf("encoding %dx%d at %d fps with %s (pid %d)", w, h, fps, plan.FFmpeg, cmd.Process.Pid)
	st.set(func(s *Status) { s.State = "connecting"; s.LastError = "" })

	var lastLine atomic.Value
	lastLine.Store("")
	var logs sync.WaitGroup
	logs.Add(1)
	go func() {
		defer logs.Done()
		s := bufio.NewScanner(stderr)
		s.Buffer(make([]byte, 64<<10), 1<<20)
		for s.Scan() {
			if line := strings.TrimSpace(s.Text()); line != "" {
				logf("ffmpeg: %s", line)
				lastLine.Store(line)
			}
		}
	}()

	sg := d.stageFor(w, h)
	var vLast, aLast atomic.Int64
	vLast.Store(time.Now().UnixNano())
	aLast.Store(time.Now().UnixNano())
	audio := newAudioEngine(rctx, d, plan.FFmpeg, st, sg, logf)
	var feeders sync.WaitGroup
	feeders.Add(5)
	go func() { defer feeders.Done(); watchImage(rctx, d, plan.FFmpeg, sg, logf) }()
	go func() { defer feeders.Done(); watchAvatar(rctx, d, plan.FFmpeg, sg, fps, st, logf) }()
	go func() { defer feeders.Done(); defer vw.Close(); feedVideo(rctx, vw, sg, fps, &vLast) }()
	go func() { defer feeders.Done(); defer aw.Close(); audio.run(aw, &aLast) }()
	var stalled atomic.Bool
	go func() {
		// The watchdog: an ffmpeg that stops taking pictures and sound has hung, and would hold the stream frozen
		// on the last picture; it is stopped, and the daemon starts a new one.
		defer feeders.Done()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-rctx.Done():
				return
			case <-t.C:
			}
			last := min(vLast.Load(), aLast.Load())
			if since := time.Since(time.Unix(0, last)); since > encoderStall {
				logf("ffmpeg has taken no pictures or sound for %s; starting it again", since.Round(time.Second))
				stalled.Store(true)
				cancel()
				return
			}
		}
	}()

	pcfg := plan.Publish
	pcfg.Logf = logf
	key := pcfg.Endpoint.Stream
	keyMarked := false
	pcfg.Event = func(e publish.Event) {
		// Statistics come only from a connection that has stayed up a while, which shows that the key works.
		if e.Kind == "stats" && !keyMarked {
			keyMarked = true
			if err := d.SetKeyWorked(key); err != nil {
				logf("noting that the key works: %v", err)
			}
		}
		st.event(e)
	}
	perr := publish.Run(rctx, stdout, pcfg)
	cancel()
	go io.Copy(io.Discard, stdout)
	werr := cmd.Wait()
	feeders.Wait()
	logs.Wait()
	if ctx.Err() != nil {
		return nil
	}
	if stalled.Load() {
		return errEncoderStalled
	}
	if perr != nil && !errors.Is(perr, publish.ErrNothing) {
		return perr
	}
	line, _ := lastLine.Load().(string)
	if line != "" {
		return fmt.Errorf("%w (%v): %s", errEncoder, werr, line)
	}
	if werr != nil {
		return fmt.Errorf("%w: %v", errEncoder, werr)
	}
	return errEncoder
}

// blackFrame is a black yuv420p picture (Y 16, U and V 128).
func blackFrame(w, h int) []byte {
	b := make([]byte, ffmpeg.FrameSize(w, h))
	for i := range b[:w*h] {
		b[i] = 16
	}
	for i := w * h; i < len(b); i++ {
		b[i] = 128
	}
	return b
}

// DecodeFrame turns the picture in file into one raw frame of w by h; it also checks that a picture can be shown.
func DecodeFrame(ctx context.Context, bin, file string, w, h int) ([]byte, error) {
	return decodeFrame(ctx, bin, file, w, h)
}

func decodeFrame(ctx context.Context, bin, file string, w, h int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, ffmpeg.FrameArgs(file, w, h)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
	}
	if len(out) != ffmpeg.FrameSize(w, h) {
		return nil, fmt.Errorf("ffmpeg gave %d bytes, not one %dx%d picture", len(out), w, h)
	}
	return out, nil
}

// keeper holds the status and writes it to status.json.
type keeper struct {
	d  Dir
	mu sync.Mutex
	s  Status
}

func (k *keeper) set(f func(*Status)) {
	k.mu.Lock()
	f(&k.s)
	k.mu.Unlock()
	k.flush()
}

func (k *keeper) flush() {
	queue, _ := k.d.Queue()
	labels := make([]string, 0, len(queue))
	for _, q := range queue {
		labels = append(labels, Label(q))
	}
	k.mu.Lock()
	k.s.Updated = time.Now()
	k.s.Image = k.d.ImageLabel()
	if k.s.Mode == "" {
		k.s.Mode = "idle"
	}
	k.s.Caption = k.d.Caption()
	k.s.Queue = labels
	s := k.s
	k.mu.Unlock()
	_ = k.d.writeStatus(s)
}

func (k *keeper) loop(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			k.flush()
		}
	}
}

func (k *keeper) event(e publish.Event) {
	k.set(func(s *Status) {
		switch e.Kind {
		case "publishing":
			s.State, s.Route, s.LastError = "streaming", e.Route, ""
		case "retrying":
			s.State, s.LastError = "connecting", fmt.Sprint(e.Err)
		case "broken":
			s.State, s.LastError, s.Kbps, s.Speed = "reconnecting", fmt.Sprint(e.Err), 0, 0
		case "stats":
			s.Kbps, s.Speed = e.Kbps, e.Speed
		}
	})
}
