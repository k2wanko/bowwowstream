// bowwowstream streams video to an RTMP or RTMPS server from a machine that has little: a few CPUs, no GPU, no
// display, and a network that lets only some connections out, such as the VM of Muse.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/k2wanko/bowwowstream/internal/doctor"
	"github.com/k2wanko/bowwowstream/internal/ffmpeg"
	"github.com/k2wanko/bowwowstream/internal/netx"
	"github.com/k2wanko/bowwowstream/internal/publish"
)

// version is set by the release build (-ldflags "-X main.version=X.Y.Z").
var version = "dev"

const installURL = "https://raw.githubusercontent.com/k2wanko/bowwowstream/main/install.sh"

const usage = `bowwowstream streams to an RTMP or RTMPS server from a small Linux machine, such as Muse's VM.

usage:
  bowwowstream stream [options] rtmps://host/app/KEY     encode with ffmpeg and stream
  bowwowstream doctor [rtmps://host/app]                 check ffmpeg and the way to the server
  bowwowstream presets                                   list the encoding presets
  bowwowstream comments [youtube] [--since TIME]         print the live chat's comments after a time, waiting for one
  bowwowstream update                                    install the latest release
  bowwowstream --version

` + liveUsage + `
Run "bowwowstream stream -h" or "bowwowstream start -h" for the options. The stream key can also come from --key-file or
BOWWOW_STREAM_KEY, so that it stays out of the command line; logs never show it.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch os.Args[1] {
	case "stream":
		err = runStream(ctx, os.Args[2:])
	case "doctor":
		err = runDoctor(ctx, os.Args[2:])
	case "presets":
		for _, p := range ffmpeg.Presets {
			fmt.Printf("%-7s %s\n", p.Name, p.Description)
		}
	case "update":
		err = runUpdate(ctx)
	case "start":
		err = runStart(os.Args[2:])
	case "stop":
		err = runStop(os.Args[2:])
	case "status":
		err = runStatus(os.Args[2:])
		if errors.Is(err, errNotRunning) {
			os.Exit(3)
		}
	case "resume":
		err = runResume(os.Args[2:])
	case "image":
		err = runImage(os.Args[2:])
	case "play":
		err = runPlay(os.Args[2:])
	case "say":
		err = runSay(os.Args[2:])
	case "idle":
		err = runIdle(os.Args[2:])
	case "avatar":
		err = runAvatar(os.Args[2:])
	case "bgm":
		err = runBGM(os.Args[2:])
	case "control":
		err = runControl(os.Args[2:])
	case "comments":
		err = runComments(ctx, os.Args[2:])
	case "queue":
		err = runQueue(os.Args[2:])
	case "skip":
		err = runSkip(os.Args[2:])
	case "caption":
		err = runCaption(os.Args[2:])
	case "logs":
		err = runLogs(os.Args[2:])
	case "autostart":
		err = runAutostart(os.Args[2:])
	case "muse-hook":
		err = runMuseHook(os.Args[2:])
	case "daemon":
		stop() // the daemon handles its own signals
		err = runDaemon(os.Args[2:])
	case "version", "--version", "-version", "-v":
		fmt.Printf("bowwowstream %s\n", version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "bowwowstream: there is no command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "bowwowstream: %v\n", err)
		os.Exit(1)
	}
}

// logTime is the time format of log lines; the daemon, whose log is kept, adds the date.
var logTime = "15:04:05"

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().Format(logTime), fmt.Sprintf(format, args...))
}

// parseInterleaved lets the URL come before, between or after the options.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

type dialFlags struct {
	transport, proxy, caFile string
	timeout                  time.Duration
}

func (d *dialFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&d.transport, "transport", "auto", "how to reach the server: auto, direct or proxy (HTTP CONNECT)")
	fs.StringVar(&d.proxy, "proxy", "", "HTTP proxy for CONNECT, http://[user:pass@]host:port (default: HTTPS_PROXY)")
	fs.StringVar(&d.caFile, "ca-file", "", "more CA certificates to trust for RTMPS, in PEM")
	fs.DurationVar(&d.timeout, "connect-timeout", 15*time.Second, "time allowed for each connection attempt")
}

func (d *dialFlags) options() netx.Options {
	return netx.Options{Transport: d.transport, Proxy: d.proxy, CAFile: d.caFile, Timeout: d.timeout, Log: logf}
}

func runDoctor(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	var d dialFlags
	d.register(fs)
	ffmpegPath := fs.String("ffmpeg", "", "ffmpeg to use (default: $BOWWOW_FFMPEG, then PATH)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: bowwowstream doctor [options] [rtmp[s]://host[:port]/app]\n\nChecks this machine, ffmpeg, and each way to the server up to RTMP connect. A stream key in the URL is never sent.")
		fs.PrintDefaults()
	}
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errors.New("doctor takes one URL")
	}
	o := doctor.Options{FFmpeg: *ffmpegPath, Dial: d.options(), Timeout: d.timeout}
	if len(pos) == 1 {
		o.URL = pos[0]
	}
	if n := doctor.Run(ctx, os.Stdout, o); n > 0 {
		return fmt.Errorf("%d checks failed", n)
	}
	return nil
}

func readKey(file string) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("--key-file: %w", err)
		}
		if fi, err := os.Stat(file); err == nil && fi.Mode().Perm()&0o077 != 0 {
			logf("note: %s can be read by other users; chmod 600 it", file)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return strings.TrimSpace(os.Getenv("BOWWOW_STREAM_KEY")), nil
}

func runStream(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("stream", flag.ContinueOnError)
	var d dialFlags
	d.register(fs)
	var (
		input       = fs.String("i", "", "input file or URL for ffmpeg (also the first argument that is not the server URL); - reads it from stdin")
		loop        = fs.Bool("loop", false, "play the input again from the start when it ends")
		noRe        = fs.Bool("live-input", false, "the input is already live (a camera, another stream): read it as fast as it comes, without -re")
		testPattern = fs.Bool("test-pattern", false, "stream a test card and a 440 Hz tone")
		image       = fs.String("image", "", "a still picture to show")
		audio       = fs.String("audio", "", "audio to play under --image")
		text        = fs.String("text", "", "text to draw over the picture")
		flvIn       = fs.String("flv", "", "send this FLV (H.264/AAC) as it is, without running ffmpeg; - is stdin")
		presetName  = fs.String("preset", "medium", "low, medium, high or copy (bowwowstream presets lists them)")
		size        = fs.String("size", "", "picture size WxH, instead of the preset's")
		fps         = fs.Int("fps", 0, "frames per second, instead of the preset's")
		vkbps       = fs.Int("video-bitrate", 0, "video bitrate in kbps, instead of the preset's")
		akbps       = fs.Int("audio-bitrate", 0, "audio bitrate in kbps, instead of the preset's")
		x264        = fs.String("x264-preset", "", "x264 speed preset (ultrafast ... medium), instead of the preset's")
		threads     = fs.Int("threads", 0, "encoder threads (default: the CPUs visible)")
		ffmpegPath  = fs.String("ffmpeg", "", "ffmpeg to use (default: $BOWWOW_FFMPEG, then PATH)")
		keyFile     = fs.String("key-file", "", "read the stream key from this file (default: $BOWWOW_STREAM_KEY, then the URL)")
		retries     = fs.Int("retries", -1, "how many times to reconnect in a row after the connection breaks; -1 without end")
		reconnect   = fs.Duration("reconnect-every", 0, "open a new connection after this long, before the network drops it, such as 110m on Muse (0: only when it breaks)")
		duration    = fs.Duration("duration", 0, "stop after this long (such as 30m); 0 for no limit")
		stats       = fs.Duration("stats", 10*time.Second, "how often to log the bitrate and speed; 0 for never")
		dryRun      = fs.Bool("dry-run", false, "print the ffmpeg command and the server, then stop")
	)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: bowwowstream stream [options] [INPUT] rtmp[s]://host[:port]/app[/KEY]\n\n"+
			"INPUT is a file or URL that ffmpeg encodes; - reads it from stdin (it should have sound).\n"+
			"--flv - instead sends FLV (H.264/AAC) from stdin as it is, without ffmpeg.\n"+
			"For a stream that keeps going while pictures and sounds change, see bowwowstream start.")
		fs.PrintDefaults()
	}
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	var serverURL string
	for _, a := range pos {
		low := strings.ToLower(a)
		if strings.HasPrefix(low, "rtmp://") || strings.HasPrefix(low, "rtmps://") {
			if serverURL != "" && *input == "" {
				*input = serverURL // an rtmp:// input followed by the server
			}
			serverURL = a
		} else if *input == "" {
			*input = a
		} else {
			return fmt.Errorf("unexpected argument %q", a)
		}
	}
	if serverURL == "" {
		return errors.New("give the server's rtmp:// or rtmps:// URL")
	}
	key, err := readKey(*keyFile)
	if err != nil {
		return err
	}
	ep, err := netx.Parse(serverURL, key)
	if err != nil {
		return err
	}
	if *duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *duration)
		defer cancel()
	}
	cfg := publish.Config{
		Endpoint:     ep,
		Dial:         d.options(),
		Retries:      *retries,
		FirstRetries: 2,
		StatsEvery:   *stats,
		Rotate:       *reconnect,
		Logf:         logf,
	}

	if *flvIn != "" {
		if err := checkInputs(*flvIn); err != nil {
			return err
		}
		if *dryRun {
			fmt.Printf("send %s as it is to %s\n", *flvIn, ep.Redacted())
			return nil
		}
		var src io.Reader = os.Stdin
		if *flvIn != "-" {
			f, err := os.Open(*flvIn)
			if err != nil {
				return err
			}
			defer f.Close()
			src = f
		}
		logf("sending FLV from %s to %s", *flvIn, ep.Redacted())
		return publish.Run(ctx, src, cfg)
	}

	preset, err := ffmpeg.FindPreset(*presetName)
	if err != nil {
		return err
	}
	set := ffmpeg.Settings{Preset: preset, FPS: *fps, VideoKbps: *vkbps, AudioKbps: *akbps, X264Preset: *x264, Threads: *threads}
	if *size != "" {
		w, h, ok := strings.Cut(strings.ToLower(*size), "x")
		set.Width, _ = strconv.Atoi(w)
		set.Height, _ = strconv.Atoi(h)
		if !ok || set.Width <= 0 || set.Height <= 0 || set.Width%2 != 0 || set.Height%2 != 0 {
			return fmt.Errorf("--size %q: give an even width and height, such as 1280x720", *size)
		}
	}
	bin, err := ffmpeg.Find(*ffmpegPath)
	if err != nil {
		return err
	}
	if err := checkInputs(*input, *image, *audio); err != nil {
		return err
	}
	stdin := *input == "-"
	if stdin {
		*input = "pipe:0"
		if *loop {
			return errors.New("--loop cannot replay stdin")
		}
	}
	in := ffmpeg.Input{Path: *input, TestPattern: *testPattern, Image: *image, Audio: *audio, Loop: *loop, Realtime: !*noRe, Text: *text}
	if stdin {
		set.HasAudio = true // stdin cannot be looked at first
	} else if in.Path != "" {
		has, ok := ffmpeg.ProbeAudio(ctx, bin, in.Path)
		set.HasAudio = has || !ok // when unsure, use the file's audio; ffmpeg says so if it has none
	}
	fargs, err := ffmpeg.Args(in, set)
	if err != nil {
		return err
	}
	if *dryRun {
		fmt.Printf("%s %s\n", bin, shellJoin(fargs))
		fmt.Printf("| bowwowstream -> %s (transport %s)\n", ep.Redacted(), d.transport)
		return nil
	}
	return streamWithFFmpeg(ctx, bin, fargs, cfg, stdin)
}

// checkInputs refuses files that are not there before anything starts, also for --dry-run.
func checkInputs(files ...string) error {
	for _, f := range files {
		if f == "" || f == "-" || strings.Contains(f, "://") || strings.HasPrefix(f, "pipe:") {
			continue
		}
		fi, err := os.Stat(f)
		if err != nil {
			return fmt.Errorf("the input %s: %w", f, errors.Unwrap(err))
		}
		if fi.IsDir() {
			return fmt.Errorf("the input %s is a directory", f)
		}
	}
	return nil
}

func streamWithFFmpeg(ctx context.Context, bin string, args []string, cfg publish.Config, stdin bool) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...)
	if stdin {
		cmd.Stdin = os.Stdin
	}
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
		return fmt.Errorf("starting ffmpeg: %w", err)
	}
	logf("encoding with %s (pid %d) for %s", bin, cmd.Process.Pid, cfg.Endpoint.Redacted())
	var lastLine string
	logged := make(chan struct{})
	go func() {
		defer close(logged)
		s := bufio.NewScanner(stderr)
		s.Buffer(make([]byte, 64<<10), 1<<20)
		for s.Scan() {
			if line := strings.TrimSpace(s.Text()); line != "" {
				logf("ffmpeg: %s", line)
				lastLine = line
			}
		}
	}()
	perr := publish.Run(runCtx, stdout, cfg)
	if perr != nil && !errors.Is(perr, publish.ErrNothing) || ctx.Err() != nil {
		// Stop ffmpeg: the connection failed, or we were told to stop. Otherwise ffmpeg has ended by itself.
		cancel()
		go io.Copy(io.Discard, stdout) // unblock ffmpeg if it is still writing
	}
	werr := cmd.Wait()
	<-logged
	if ctx.Err() != nil {
		logf("stream ended")
		return nil // stopped by a signal or --duration
	}
	if perr != nil && !errors.Is(perr, publish.ErrNothing) {
		return perr // ffmpeg was stopped because of it
	}
	if werr != nil {
		msg := fmt.Sprintf("ffmpeg failed (%v)", werr)
		if lastLine != "" {
			msg += ": " + lastLine
		}
		return errors.New(msg)
	}
	if perr != nil {
		return perr
	}
	logf("stream ended")
	return nil
}

func shellJoin(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " '\"\\$`!*?[]()<>|&;{}~#") {
			out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		} else {
			out[i] = a
		}
	}
	return strings.Join(out, " ")
}

func runUpdate(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "sh", "-c", "curl -fsSL "+installURL+" | sh")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}
