package live

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
		st.set(func(s *Status) { s.State = "stopped"; s.Kbps, s.Speed, s.NowPlaying = 0, 0, "" })
	}()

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

var errEncoder = errors.New("ffmpeg stopped")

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

	var frame atomic.Pointer[[]byte]
	black := blackFrame(w, h)
	frame.Store(&black)
	var feeders sync.WaitGroup
	feeders.Add(3)
	go func() { defer feeders.Done(); watchImage(rctx, d, plan.FFmpeg, w, h, &frame, logf) }()
	go func() { defer feeders.Done(); defer vw.Close(); feedVideo(rctx, vw, &frame, fps) }()
	go func() { defer feeders.Done(); defer aw.Close(); feedAudio(rctx, d, plan.FFmpeg, aw, st, logf) }()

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

// feedVideo writes the current picture fps times a second, on a schedule kept from the start, so that the frame
// count and the clock stay together.
func feedVideo(ctx context.Context, w io.Writer, frame *atomic.Pointer[[]byte], fps int) {
	start := time.Now()
	for n := int64(0); ; n++ {
		due := start.Add(time.Duration(n) * time.Second / time.Duration(fps))
		if wait := time.Until(due); wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		} else if ctx.Err() != nil {
			return
		}
		if _, err := w.Write(*frame.Load()); err != nil {
			return
		}
	}
}

// watchImage loads the picture again whenever its file changes.
func watchImage(ctx context.Context, d Dir, bin string, w, h int, frame *atomic.Pointer[[]byte], logf func(string, ...any)) {
	var seen string
	for {
		key := ""
		if fi, err := os.Stat(d.ImageFile()); err == nil {
			key = fmt.Sprintf("%d/%d", fi.Size(), fi.ModTime().UnixNano())
		}
		if key != seen {
			seen = key
			if key == "" {
				b := blackFrame(w, h)
				frame.Store(&b)
			} else if b, err := decodeFrame(ctx, bin, d.ImageFile(), w, h); err != nil {
				if ctx.Err() == nil {
					logf("could not show the picture %s: %v", d.ImageLabel(), err)
				}
			} else {
				frame.Store(&b)
				logf("showing %s", d.ImageLabel())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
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

// chunk is 20 ms of s16le 48 kHz stereo.
const chunk = ffmpeg.PCMRate / 50 * ffmpeg.PCMChannels * 2

// feedAudio writes 20 ms of sound every 20 ms: the queue's first file while there is one, else silence. A file
// is removed from the queue once it has played, or when it is skipped.
func feedAudio(ctx context.Context, d Dir, bin string, w io.Writer, st *keeper, logf func(string, ...any)) {
	var cur *player
	defer func() {
		if cur != nil {
			cur.stop()
		}
	}()
	buf := make([]byte, chunk)
	start := time.Now()
	for n := int64(0); ; n++ {
		due := start.Add(time.Duration(n) * 20 * time.Millisecond)
		if wait := time.Until(due); wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		} else if ctx.Err() != nil {
			return
		}
		if n%10 == 0 {
			if _, err := os.Stat(d.SkipFile()); err == nil {
				os.Remove(d.SkipFile())
				if cur != nil {
					logf("skipped %s", Label(cur.name))
					cur.stop()
					cur.remove()
					cur = nil
					st.set(func(s *Status) { s.NowPlaying = "" })
				}
			}
			if cur == nil {
				if names, _ := d.Queue(); len(names) > 0 {
					cur = startPlayer(ctx, d, bin, names[0], logf)
					label := Label(names[0])
					logf("playing %s", label)
					st.set(func(s *Status) { s.NowPlaying = label })
				}
			}
		}
		clear(buf)
		if cur != nil {
			k, err := io.ReadFull(cur.out, buf)
			if err != nil {
				clear(buf[k:])
				if perr := cur.stop(); perr != nil && cur.read == 0 && k == 0 {
					logf("could not play %s: %v", Label(cur.name), perr)
				}
				cur.remove()
				cur = nil
				st.set(func(s *Status) { s.NowPlaying = "" })
			} else {
				cur.read += k
			}
		}
		if _, err := w.Write(buf); err != nil {
			return
		}
	}
}

type player struct {
	d      Dir
	name   string
	cmd    *exec.Cmd
	out    io.Reader
	stderr *strings.Builder
	read   int
}

func startPlayer(ctx context.Context, d Dir, bin, name string, logf func(string, ...any)) *player {
	p := &player{d: d, name: name, stderr: &strings.Builder{}}
	p.cmd = exec.CommandContext(ctx, bin, ffmpeg.PCMArgs(filepath.Join(d.QueueDir(), name))...)
	p.cmd.Stderr = p.stderr
	out, err := p.cmd.StdoutPipe()
	if err == nil {
		err = p.cmd.Start()
	}
	if err != nil {
		logf("could not play %s: %v", Label(name), err)
		p.cmd = nil
		p.out = strings.NewReader("")
		return p
	}
	p.out = bufio.NewReaderSize(out, 64<<10)
	return p
}

// stop ends the decoder and returns its error, if it failed.
func (p *player) stop() error {
	if p.cmd == nil {
		return nil
	}
	finished := p.cmd.ProcessState != nil
	if !finished {
		// The decoder may be blocked writing sound we no longer read, where only SIGKILL reaches it.
		p.cmd.Process.Kill()
	}
	err := p.cmd.Wait()
	p.cmd = nil
	if !finished && p.read > 0 {
		return nil // stopped by us, after it played
	}
	if err != nil && p.stderr.Len() > 0 {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(p.stderr.String()))
	}
	return err
}

func (p *player) remove() { os.Remove(filepath.Join(p.d.QueueDir(), p.name)) }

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
