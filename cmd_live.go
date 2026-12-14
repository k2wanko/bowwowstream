package main

// The background stream: "start" saves what to stream and starts a daemon that keeps it going; the other commands
// change what it shows and plays, or report on it. They work through files under the state directory, so they
// also work while the daemon is down, and the daemon finds them when it starts again.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/k2wanko/bowwowstream/internal/ffmpeg"
	"github.com/k2wanko/bowwowstream/internal/live"
	"github.com/k2wanko/bowwowstream/internal/netx"
	"github.com/k2wanko/bowwowstream/internal/publish"
)

const liveUsage = `background stream:
  bowwowstream start [options] rtmps://host/app       start streaming in the background (keeps going, resumes)
  bowwowstream stop                                   stop it (and do not resume it)
  bowwowstream status [--json]                        what it is doing; exit status 3 when it is not running
  bowwowstream image FILE | --clear                   show this picture (PNG, JPEG, ...) from now on
  bowwowstream play [-p reply|comment|chat] [--now] [--caption T] FILE...
                                                      queue sounds (WAV, MP3, ...) by priority; silence when empty
  bowwowstream say FILE [--priority P] [--now] [--caption T]   the same, for one line of speech
  bowwowstream idle                                   stop talking: fade out, empty the queue, back to idle
  bowwowstream queue [clear]                          list the queue, or empty it
  bowwowstream skip                                   stop the sound playing now and go on to the next
  bowwowstream avatar DIR | check DIR | --clear       use an avatar pack (idle/talk clips, mouth pictures)
  bowwowstream bgm FILE [--volume 0.3] [--duck 0.25] | --clear   background music, lowered while talking
  bowwowstream control                                read commands from standard input, one per line
  bowwowstream caption TEXT | --clear                 draw a line of text over the picture
  bowwowstream logs [-n 50] [-f]                      the daemon's log
  bowwowstream resume [--quiet]                       start the daemon again if it should be running
  bowwowstream autostart on|off                       resume from ~/.bashrc and ~/.profile (on after "start")
  bowwowstream muse-hook                              write a Muse hook that resumes it within seconds of a reboot
`

func liveDir() (live.Dir, error) {
	d, err := live.DefaultDir()
	if err != nil {
		return "", err
	}
	return d, d.Ensure()
}

// prepare turns the saved configuration into what the encoder and the connection need.
func prepare(cfg live.Config) (live.Plan, error) {
	var plan live.Plan
	key, err := readKey(cfg.KeyFile)
	if err != nil {
		return plan, err
	}
	if key == "" {
		return plan, fmt.Errorf("the key file %s is empty", cfg.KeyFile)
	}
	ep, err := netx.Parse(cfg.URL, key)
	if err != nil {
		return plan, err
	}
	name := cfg.Preset
	if name == "" {
		name = "medium"
	}
	preset, err := ffmpeg.FindPreset(name)
	if err != nil {
		return plan, err
	}
	if preset.Copy {
		return plan, errors.New("the background stream encodes pictures, so it cannot use the copy preset")
	}
	set := ffmpeg.Settings{Preset: preset, FPS: cfg.FPS, VideoKbps: cfg.VideoKbps, AudioKbps: cfg.AudioKbps, X264Preset: cfg.X264Preset, Threads: cfg.Threads}
	if cfg.Size != "" {
		if set.Width, set.Height, err = parseSize(cfg.Size); err != nil {
			return plan, err
		}
	}
	bin, err := ffmpeg.Find(cfg.FFmpeg)
	if err != nil {
		return plan, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	transport := cfg.Transport
	if transport == "" {
		transport = "auto"
	}
	rotate, err := cfg.ReconnectEvery()
	if err != nil {
		return plan, err
	}
	return live.Plan{
		FFmpeg:   bin,
		Settings: set,
		Captions: ffmpeg.HasFilter(ctx, bin, "drawtext"),
		Font:     cfg.Font,
		Publish: publish.Config{
			Endpoint:     ep,
			Dial:         netx.Options{Transport: transport, Proxy: cfg.Proxy, CAFile: cfg.CAFile, Timeout: 15 * time.Second, Log: logf},
			Retries:      -1,
			FirstRetries: -1,
			StatsEvery:   10 * time.Second,
			Rotate:       rotate,
		},
	}, nil
}

func parseSize(s string) (int, int, error) {
	w, h, ok := strings.Cut(strings.ToLower(s), "x")
	wi, _ := strconv.Atoi(w)
	hi, _ := strconv.Atoi(h)
	if !ok || wi <= 0 || hi <= 0 || wi%2 != 0 || hi%2 != 0 {
		return 0, 0, fmt.Errorf("size %q: give an even width and height, such as 1280x720", s)
	}
	return wi, hi, nil
}

// runDaemon is the background process itself; "start" and "resume" run it detached, with its output in the log.
func runDaemon(args []string) error {
	if len(args) > 0 {
		return errors.New("daemon takes no arguments; use bowwowstream start")
	}
	logTime = "2006-01-02 15:04:05"
	signal.Ignore(syscall.SIGHUP)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d, err := liveDir()
	if err != nil {
		return err
	}
	logf("bowwowstream %s daemon started (pid %d) in %s", version, os.Getpid(), d)
	err = live.Daemon(ctx, d, logf, prepare)
	logf("daemon stopped")
	return err
}

func runStart(args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	var dial dialFlags
	dial.register(fs)
	var (
		keyFile    = fs.String("key-file", "", "file that holds the stream key (needed the first time unless the URL ends with the key)")
		presetName = fs.String("preset", "", "low, medium or high (default medium)")
		size       = fs.String("size", "", "picture size WxH, instead of the preset's")
		fps        = fs.Int("fps", 0, "frames per second, instead of the preset's")
		vkbps      = fs.Int("video-bitrate", 0, "video bitrate in kbps, instead of the preset's")
		akbps      = fs.Int("audio-bitrate", 0, "audio bitrate in kbps, instead of the preset's")
		x264       = fs.String("x264-preset", "", "x264 speed preset, instead of the preset's")
		threads    = fs.Int("threads", 0, "encoder threads (default: the CPUs visible)")
		ffmpegPath = fs.String("ffmpeg", "", "ffmpeg to use (default: $BOWWOW_FFMPEG, then PATH)")
		font       = fs.String("font", "", "font file for captions (default: ffmpeg's default font)")
		image      = fs.String("image", "", "picture to show from the start")
		caption    = fs.String("caption", "", "caption to draw from the start")
		noAuto     = fs.Bool("no-autostart", false, "do not add the resume line to ~/.bashrc and ~/.profile")
		httpAddr   = fs.String("http", "", "also take commands over HTTP on this address of this machine, such as 127.0.0.1:8787 (\"\" to turn it off)")
		inbox      = fs.String("inbox", "", "folder to watch for sounds to play (default: inbox in the state folder)")
		reconnect  = fs.String("reconnect-every", "", "open a new connection after this long, before the network drops it (default 110m, a little under Muse's two hours; 0 for never)")
	)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), "usage: bowwowstream start [options] [rtmp[s]://host[:port]/app]\n\n"+
			"Starts the background stream. The URL and options are saved, so later a plain \"bowwowstream start\"\n"+
			"or \"bowwowstream resume\" streams the same way. It shows the picture set with \"image\" (black until\n"+
			"then) and plays the sounds queued with \"play\" (silence until then).\n\n")
		fs.PrintDefaults()
	}
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errors.New("start takes one URL")
	}
	d, err := liveDir()
	if err != nil {
		return err
	}
	if pid, ok := d.Running(); ok {
		if len(pos) == 0 && fs.NFlag() == 0 {
			fmt.Printf("already streaming (pid %d)\n", pid)
			return printStatus(d, false)
		}
		return fmt.Errorf("the stream is running (pid %d): run bowwowstream stop first to change how it streams; image, play and caption change what it shows without stopping", pid)
	}

	cfg, err := d.ReadConfig()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if len(pos) == 1 {
		if err := checkServerURL(pos[0]); err != nil {
			return err
		}
		cfg.URL = pos[0]
	}
	if *keyFile != "" {
		abs, err := filepath.Abs(*keyFile)
		if err != nil {
			return err
		}
		cfg.KeyFile = abs
	}
	if cfg.URL == "" {
		return errors.New("give the server's rtmp:// or rtmps:// URL the first time, such as rtmps://a.rtmps.youtube.com/live2")
	}
	// A key in the URL, or in BOWWOW_STREAM_KEY, is kept in a file of its own, readable only by the user, so
	// that the saved configuration never holds it and the daemon can read it again in a new VM.
	if cfg.KeyFile == "" || len(pos) == 1 && *keyFile == "" {
		if ep, err := netx.Parse(cfg.URL, ""); err == nil && ep.Stream != "" {
			keyPath := filepath.Join(string(d), "stream.key")
			if err := os.WriteFile(keyPath, []byte(ep.Stream+"\n"), 0o600); err != nil {
				return err
			}
			cfg.KeyFile, cfg.URL = keyPath, ep.TCURL()
			fmt.Printf("kept the stream key from the URL in %s (readable only by you)\n", keyPath)
		} else if k := strings.TrimSpace(os.Getenv("BOWWOW_STREAM_KEY")); k != "" && cfg.KeyFile == "" {
			keyPath := filepath.Join(string(d), "stream.key")
			if err := os.WriteFile(keyPath, []byte(k+"\n"), 0o600); err != nil {
				return err
			}
			cfg.KeyFile = keyPath
			fmt.Printf("kept the stream key from BOWWOW_STREAM_KEY in %s (readable only by you)\n", keyPath)
		}
	}
	if cfg.KeyFile == "" {
		return errors.New("give the stream key with --key-file FILE (or end the URL with it)")
	}
	str := func(name string, dst *string, v string) {
		if set[name] {
			*dst = v
		}
	}
	num := func(name string, dst *int, v int) {
		if set[name] {
			*dst = v
		}
	}
	str("preset", &cfg.Preset, *presetName)
	str("size", &cfg.Size, *size)
	num("fps", &cfg.FPS, *fps)
	num("video-bitrate", &cfg.VideoKbps, *vkbps)
	num("audio-bitrate", &cfg.AudioKbps, *akbps)
	str("x264-preset", &cfg.X264Preset, *x264)
	num("threads", &cfg.Threads, *threads)
	str("ffmpeg", &cfg.FFmpeg, *ffmpegPath)
	str("font", &cfg.Font, *font)
	str("reconnect-every", &cfg.Reconnect, *reconnect)
	str("http", &cfg.HTTP, *httpAddr)
	if set["inbox"] {
		cfg.Inbox = ""
		if *inbox != "" {
			abs, err := filepath.Abs(*inbox)
			if err != nil {
				return err
			}
			cfg.Inbox = abs
		}
	}
	if cfg.HTTP != "" {
		if err := live.CheckLoopback(cfg.HTTP); err != nil {
			return err
		}
	}
	str("transport", &cfg.Transport, dial.transport)
	str("proxy", &cfg.Proxy, dial.proxy)
	str("ca-file", &cfg.CAFile, dial.caFile)

	// Check everything that can be checked here, so that a mistake shows now and not only in the log.
	plan, err := prepare(cfg)
	if err != nil {
		return err
	}
	if *image != "" {
		if err := setImage(d, plan, *image); err != nil {
			return err
		}
	}
	if set["caption"] {
		if err := d.SetCaption(*caption); err != nil {
			return err
		}
	}
	cfg.Enabled, cfg.Disabled = true, ""
	if err := d.WriteConfig(cfg); err != nil {
		return err
	}
	if !*noAuto {
		if changed, err := autostart(true); err != nil {
			fmt.Fprintf(os.Stderr, "bowwowstream: could not set up autostart: %v\n", err)
		} else if len(changed) > 0 {
			fmt.Printf("autostart: added a resume line to %s (bowwowstream autostart off removes it)\n", strings.Join(changed, " and "))
		}
	}
	if _, err := spawn(d); err != nil {
		return err
	}
	return waitStarted(d)
}

func checkServerURL(u string) error {
	low := strings.ToLower(u)
	if !strings.HasPrefix(low, "rtmp://") && !strings.HasPrefix(low, "rtmps://") {
		return fmt.Errorf("%q is not an rtmp:// or rtmps:// URL", u)
	}
	return nil
}

// spawn starts the daemon detached from this terminal, with its output going to the log.
func spawn(d live.Dir) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	if fi, err := os.Stat(d.LogFile()); err == nil && fi.Size() > 10<<20 {
		os.Rename(d.LogFile(), d.LogFile()+".1")
	}
	logFile, err := os.OpenFile(d.LogFile(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	defer logFile.Close()
	null, err := os.Open(os.DevNull)
	if err != nil {
		return 0, err
	}
	defer null.Close()
	cmd := exec.Command(exe, "daemon")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, logFile, logFile
	cmd.Env = append(os.Environ(), "BOWWOW_HOME="+string(d))
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("starting the daemon: %w", err)
	}
	pid := cmd.Process.Pid
	cmd.Process.Release()
	return pid, nil
}

// waitStarted waits until the daemon is connected or has said why not, then prints the status.
func waitStarted(d live.Dir) error {
	deadline := time.Now().Add(20 * time.Second)
	running := false
	for time.Now().Before(deadline) {
		_, ok := d.Running()
		if ok {
			running = true
			if s, err := d.ReadStatus(); err == nil && s.PID != 0 {
				if _, mine := d.Running(); mine && (s.State == "streaming" || s.State == "waiting" || s.State == "failed") {
					break
				}
			}
		} else if running {
			break // it started and stopped
		}
		time.Sleep(250 * time.Millisecond)
	}
	if _, ok := d.Running(); !ok {
		tailLog(os.Stderr, d, 15)
		if cfg, err := d.ReadConfig(); err == nil && cfg.Disabled != "" {
			return fmt.Errorf("the stream stopped: %s", cfg.Disabled)
		}
		return errors.New("the daemon stopped; its log is above (bowwowstream logs)")
	}
	return printStatus(d, false)
}

func runStop(args []string) error {
	if len(args) > 0 {
		return errors.New("stop takes no arguments")
	}
	d, err := liveDir()
	if err != nil {
		return err
	}
	if cfg, err := d.ReadConfig(); err == nil {
		cfg.Enabled = false
		if err := d.WriteConfig(cfg); err != nil {
			return err
		}
	}
	pid, ok := d.Running()
	if !ok {
		fmt.Println("not running")
		return nil
	}
	if pid > 0 {
		syscall.Kill(pid, syscall.SIGTERM)
	}
	for i := 0; i < 60; i++ {
		if _, ok := d.Running(); !ok {
			fmt.Println("stopped")
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("the daemon (pid %d) has not stopped yet", pid)
}

func runResume(args []string) error {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	quiet := fs.Bool("quiet", false, "print nothing, and do not wait")
	noWait := fs.Bool("no-wait", false, "print one line and do not wait for the stream to connect")
	dryRun := fs.Bool("dry-run", false, "say what would be done, and do nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	say := func(format string, a ...any) {
		if !*quiet {
			fmt.Printf(format+"\n", a...)
		}
	}
	d, err := live.DefaultDir()
	if err != nil {
		return err
	}
	cfg, err := d.ReadConfig()
	if err != nil || !cfg.Enabled {
		if cfg.Disabled != "" {
			say("nothing to resume: the stream switched itself off: %s", firstLine(cfg.Disabled))
		} else {
			say("nothing to resume: the stream is not switched on (bowwowstream start)")
		}
		return nil
	}
	if pid, ok := d.Running(); ok {
		st, err := d.ReadStatus()
		stale := err == nil && st.PID == pid && !st.Updated.IsZero() && time.Since(st.Updated) > hungAfter
		if !stale {
			say("already running (pid %d)", pid)
			return nil
		}
		// The daemon writes its status every two seconds; one that has not for this long is hung, and holding
		// the lock keeps a working one from starting.
		if *dryRun {
			say("would restart the stream: the daemon (pid %d) has not reported for %s", pid, time.Since(st.Updated).Round(time.Second))
			return nil
		}
		if pid > 1 {
			syscall.Kill(pid, syscall.SIGKILL)
		}
		for i := 0; i < 40; i++ {
			if _, ok := d.Running(); !ok {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if _, ok := d.Running(); ok {
			return fmt.Errorf("the daemon (pid %d) is hung and could not be stopped", pid)
		}
		say("the daemon (pid %d) had hung; stopped it", pid)
	}
	if *dryRun {
		say("would start the stream again")
		return nil
	}
	if err := d.Ensure(); err != nil {
		return err
	}
	pid, err := spawn(d)
	if err != nil {
		return err
	}
	say("started the stream again (pid %d)", pid)
	if *quiet || *noWait {
		return nil
	}
	return waitStarted(d)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

var errNotRunning = errors.New("not running")

// hungAfter is how long a daemon may go without writing its status before "resume" counts it as hung.
const hungAfter = 90 * time.Second

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print the status as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	d, err := live.DefaultDir()
	if err != nil {
		return err
	}
	return printStatus(d, *asJSON)
}

func printStatus(d live.Dir, asJSON bool) error {
	cfg, cfgErr := d.ReadConfig()
	s, _ := d.ReadStatus()
	pid, running := d.Running()
	if !running {
		s.State, s.Kbps, s.Speed, s.NowPlaying, s.PID = "not running", 0, 0, "", 0
	} else {
		s.PID = pid
	}
	queue, _ := d.Queue()
	s.Queue = s.Queue[:0]
	for _, q := range queue {
		s.Queue = append(s.Queue, live.Label(q))
	}
	s.Image, s.Caption = d.ImageLabel(), d.Caption()
	if asJSON {
		out := struct {
			live.Status
			Running   bool   `json:"running"`
			Enabled   bool   `json:"enabled"`
			Disabled  string `json:"disabled,omitempty"`
			Autostart bool   `json:"autostart"`
			Dir       string `json:"dir"`
		}{s, running, cfg.Enabled, cfg.Disabled, autostartOn(), string(d)}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
	} else {
		state := s.State
		if running {
			state += fmt.Sprintf(" (pid %d, since %s)", s.PID, s.Since.Local().Format("2006-01-02 15:04"))
		} else if cfgErr == nil && cfg.Enabled {
			state += " (should be running: bowwowstream resume)"
		}
		fmt.Printf("state:     %s\n", state)
		if cfgErr == nil {
			server := cfg.URL
			if s.Server != "" {
				server = s.Server
			}
			if s.Route != "" && running {
				server += " " + s.Route
			}
			fmt.Printf("server:    %s\n", server)
		}
		if running && s.State == "streaming" {
			fmt.Printf("sending:   %.0f kbps, speed %.2fx\n", s.Kbps, s.Speed)
		}
		fmt.Printf("picture:   %s\n", orNone(s.Image, "black (bowwowstream image FILE)"))
		cap := "none"
		if s.Caption != "" {
			cap = strconv.Quote(s.Caption)
			if running && !s.Captions {
				cap += " (not drawn: this ffmpeg cannot draw text; see the log)"
			}
		}
		fmt.Printf("caption:   %s\n", cap)
		mode := "idle"
		if running && s.Mode != "" {
			mode = s.Mode
		}
		fmt.Printf("mode:      %s\n", mode)
		if s.Avatar != "" || running {
			fmt.Printf("avatar:    %s\n", orNone(s.Avatar, orNone(d.AvatarLabel(), "none (bowwowstream avatar DIR)")))
		}
		fmt.Printf("playing:   %s\n", orNone(s.NowPlaying, "silence"))
		waiting := s.Queue
		if s.NowPlaying != "" && len(waiting) > 0 {
			waiting = waiting[1:]
		}
		if len(waiting) > 0 {
			fmt.Printf("queue:     %d waiting: %s\n", len(waiting), strings.Join(waiting, ", "))
		} else {
			fmt.Printf("queue:     empty\n")
		}
		if b, err := d.ReadBGM(); err == nil {
			fmt.Printf("music:     %s at %.0f%%, %.0f%% of that while talking\n", b.Name, b.Volume*100, b.Duck*100)
		}
		if running && s.Control != "" {
			fmt.Printf("control:   http://%s\n", s.Control)
		}
		if running && s.Inbox != "" {
			fmt.Printf("inbox:     %s\n", s.Inbox)
		}
		if cfg.Disabled != "" {
			fmt.Printf("stopped:   %s\n", cfg.Disabled)
		} else if s.LastError != "" && running {
			fmt.Printf("problem:   %s\n", s.LastError)
		}
		auto := "off"
		if autostartOn() {
			auto = "on"
		}
		fmt.Printf("autostart: %s\n", auto)
	}
	if !running {
		return errNotRunning
	}
	return nil
}

func orNone(s, none string) string {
	if s == "" {
		return none
	}
	return s
}

// setImage checks that ffmpeg can show the picture at the stream's size before it replaces the current one.
func setImage(d live.Dir, plan live.Plan, file string) error {
	w, h, _, _, _, _ := plan.Settings.Resolve()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := live.DecodeFrame(ctx, plan.FFmpeg, file, w, h); err != nil {
		return fmt.Errorf("cannot show %s: %v", file, err)
	}
	return d.SetImage(file)
}

// planForChecks is the plan from the saved configuration, or defaults when there is none yet.
func planForChecks(d live.Dir) (live.Plan, error) {
	cfg, _ := d.ReadConfig()
	bin, err := ffmpeg.Find(cfg.FFmpeg)
	if err != nil {
		return live.Plan{}, err
	}
	name := cfg.Preset
	if name == "" {
		name = "medium"
	}
	preset, err := ffmpeg.FindPreset(name)
	if err != nil {
		return live.Plan{}, err
	}
	set := ffmpeg.Settings{Preset: preset, FPS: cfg.FPS}
	if cfg.Size != "" {
		set.Width, set.Height, _ = parseSize(cfg.Size)
	}
	return live.Plan{FFmpeg: bin, Settings: set}, nil
}

func runImage(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: bowwowstream image FILE, or bowwowstream image --clear")
	}
	d, err := liveDir()
	if err != nil {
		return err
	}
	if args[0] == "--clear" || args[0] == "-clear" {
		if err := d.ClearImage(); err != nil {
			return err
		}
		fmt.Println("picture: black")
		return nil
	}
	plan, err := planForChecks(d)
	if err != nil {
		return err
	}
	if err := setImage(d, plan, args[0]); err != nil {
		return err
	}
	fmt.Printf("picture: %s%s\n", filepath.Base(args[0]), notRunningNote(d))
	return nil
}

func notRunningNote(d live.Dir) string {
	if _, ok := d.Running(); ok {
		return ""
	}
	return " (the stream is not running; it takes effect when it starts)"
}

func runQueue(args []string) error {
	d, err := liveDir()
	if err != nil {
		return err
	}
	if len(args) == 1 && args[0] == "clear" {
		n, err := d.ClearQueue()
		fmt.Printf("removed %d\n", n)
		return err
	}
	if len(args) > 0 {
		return errors.New("usage: bowwowstream queue [clear]")
	}
	q, err := d.Queue()
	if err != nil {
		return err
	}
	s, _ := d.ReadStatus()
	_, running := d.Running()
	for i, n := range q {
		mark := " "
		if i == 0 && running && s.NowPlaying == live.Label(n) {
			mark = ">"
		}
		fmt.Printf("%s %d. %s\n", mark, i+1, live.Label(n))
	}
	if len(q) == 0 {
		fmt.Println("the queue is empty")
	}
	return nil
}

func runSkip(args []string) error {
	if len(args) > 0 {
		return errors.New("skip takes no arguments")
	}
	d, err := liveDir()
	if err != nil {
		return err
	}
	if _, ok := d.Running(); !ok {
		return errors.New("the stream is not running")
	}
	return d.Skip()
}

func runCaption(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: bowwowstream caption TEXT, or bowwowstream caption --clear")
	}
	d, err := liveDir()
	if err != nil {
		return err
	}
	text := strings.Join(args, " ")
	if len(args) == 1 && (args[0] == "--clear" || args[0] == "-clear") {
		text = ""
	}
	if err := d.SetCaption(text); err != nil {
		return err
	}
	if text == "" {
		fmt.Println("caption: none")
	} else {
		fmt.Printf("caption: %q%s\n", text, notRunningNote(d))
	}
	return nil
}

func runLogs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	n := fs.Int("n", 50, "how many lines")
	follow := fs.Bool("f", false, "keep printing new lines")
	if err := fs.Parse(args); err != nil {
		return err
	}
	d, err := live.DefaultDir()
	if err != nil {
		return err
	}
	tailLog(os.Stdout, d, *n)
	if !*follow {
		return nil
	}
	f, err := os.Open(d.LogFile())
	if err != nil {
		return err
	}
	defer f.Close()
	f.Seek(0, io.SeekEnd)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for ctx.Err() == nil {
		if _, err := io.Copy(os.Stdout, f); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nil
}

func tailLog(w io.Writer, d live.Dir, n int) {
	f, err := os.Open(d.LogFile())
	if err != nil {
		fmt.Fprintln(os.Stderr, "no log yet")
		return
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > 1<<20 {
		f.Seek(-1<<20, io.SeekEnd)
	}
	var lines []string
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 64<<10), 1<<20)
	for s.Scan() {
		lines = append(lines, s.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
}

// The autostart lines run "resume" whenever a shell starts, which is the first thing to happen in a new Muse VM;
// Muse has no systemd and keeps only the home directory.
const (
	autoBegin = "# >>> bowwowstream autostart >>>"
	autoEnd   = "# <<< bowwowstream autostart <<<"
)

func autostartBlock() string {
	bin := "$HOME/.local/bin/bowwowstream"
	if home, err := os.UserHomeDir(); err == nil {
		if _, err := os.Stat(filepath.Join(home, ".local", "bin", "bowwowstream")); err != nil {
			if exe, err := os.Executable(); err == nil {
				bin = exe
			}
		}
	}
	q := `"` + bin + `"`
	return autoBegin + "\n" +
		"# Starts the background stream again in a new session or VM if it was on. \"bowwowstream autostart off\" removes this.\n" +
		"if [ -x " + q + " ]; then " + q + " resume --quiet >/dev/null 2>&1 || true; fi\n" +
		autoEnd + "\n"
}

func autostartFiles() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return []string{filepath.Join(home, ".bashrc"), filepath.Join(home, ".profile")}
}

func autostartOn() bool {
	for _, f := range autostartFiles() {
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), autoBegin) {
			return true
		}
	}
	return false
}

// autostart adds or removes the block and returns the files it changed. In ~/.bashrc the block goes first,
// because Ubuntu's .bashrc stops early in shells that are not interactive, which is how agents run commands.
func autostart(on bool) ([]string, error) {
	var changed []string
	for i, f := range autostartFiles() {
		b, err := os.ReadFile(f)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return changed, err
		}
		old := string(b)
		body := removeBlock(old)
		next := body
		if on {
			if i == 0 {
				next = autostartBlock() + body
			} else {
				if body != "" && !strings.HasSuffix(body, "\n") {
					body += "\n"
				}
				next = body + autostartBlock()
			}
		}
		if next == old {
			continue
		}
		if err := os.WriteFile(f, []byte(next), 0o644); err != nil {
			return changed, err
		}
		changed = append(changed, "~/"+filepath.Base(f))
	}
	return changed, nil
}

func removeBlock(s string) string {
	for {
		i := strings.Index(s, autoBegin)
		if i < 0 {
			return s
		}
		j := strings.Index(s[i:], autoEnd)
		if j < 0 {
			return s
		}
		end := i + j + len(autoEnd)
		if end < len(s) && s[end] == '\n' {
			end++
		}
		s = s[:i] + s[end:]
	}
}

func runAutostart(args []string) error {
	if len(args) != 1 || (args[0] != "on" && args[0] != "off") {
		state := "off"
		if autostartOn() {
			state = "on"
		}
		fmt.Printf("autostart is %s\nusage: bowwowstream autostart on|off\n", state)
		return nil
	}
	changed, err := autostart(args[0] == "on")
	if err != nil {
		return err
	}
	if len(changed) == 0 {
		fmt.Printf("autostart is already %s\n", args[0])
	} else {
		fmt.Printf("autostart %s: changed %s\n", args[0], strings.Join(changed, " and "))
	}
	return nil
}
