// Package ffmpeg builds the ffmpeg command that encodes the input into FLV (H.264 and AAC) on stdout, for a CPU
// that has little to spare.
package ffmpeg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Preset is a resolution, frame rate and bitrates.
type Preset struct {
	Name        string
	Width       int
	Height      int
	FPS         int
	VideoKbps   int
	AudioKbps   int
	X264Preset  string
	Copy        bool
	Description string
}

// Presets are chosen for a VM with one or two CPUs' worth of time, such as Muse's.
var Presets = []Preset{
	{Name: "low", Width: 854, Height: 480, FPS: 30, VideoKbps: 1200, AudioKbps: 128, X264Preset: "veryfast",
		Description: "480p30, 1.2 Mbps: fits about one CPU"},
	{Name: "medium", Width: 1280, Height: 720, FPS: 30, VideoKbps: 2500, AudioKbps: 128, X264Preset: "superfast",
		Description: "720p30, 2.5 Mbps: the default; about 1.5 CPUs"},
	{Name: "high", Width: 1920, Height: 1080, FPS: 30, VideoKbps: 4500, AudioKbps: 160, X264Preset: "ultrafast",
		Description: "1080p30, 4.5 Mbps: needs 2 CPUs or more"},
	{Name: "copy", Copy: true,
		Description: "no re-encoding: the input must already be H.264 (or HEVC) and AAC"},
}

// FindPreset returns the preset named name.
func FindPreset(name string) (Preset, error) {
	for _, p := range Presets {
		if p.Name == name {
			return p, nil
		}
	}
	names := make([]string, len(Presets))
	for i, p := range Presets {
		names[i] = p.Name
	}
	return Preset{}, fmt.Errorf("there is no preset %q; the presets are %s", name, strings.Join(names, ", "))
}

// Input says what to encode.
type Input struct {
	// Path is a file or URL ffmpeg reads. Empty with TestPattern.
	Path string
	// TestPattern streams ffmpeg's test card and a tone instead of a file.
	TestPattern bool
	// Image is a still picture to show (with Audio, or silence).
	Image string
	// Audio is an audio file or URL to play under Image.
	Audio string
	// Loop plays a file again from the start when it ends.
	Loop bool
	// Realtime reads the input at its own speed (-re). Off for an input that is already live.
	Realtime bool
	// Text is drawn over the picture (needs ffmpeg built with drawtext).
	Text string
}

// Settings override a preset.
type Settings struct {
	Preset     Preset
	Width      int
	Height     int
	FPS        int
	VideoKbps  int
	AudioKbps  int
	X264Preset string
	Threads    int
	// HasAudio is whether Path has an audio stream; when false, silence is added, which platforms expect.
	HasAudio bool
	// Extra are more arguments put before the output.
	Extra []string
}

// Find returns the ffmpeg to run: explicit, $BOWWOW_FFMPEG, PATH, then ~/.local/bin.
func Find(explicit string) (string, error) {
	for _, c := range []string{explicit, os.Getenv("BOWWOW_FFMPEG")} {
		if c != "" {
			if _, err := os.Stat(c); err != nil {
				return "", fmt.Errorf("ffmpeg %s: %w", c, err)
			}
			return c, nil
		}
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, ".local", "bin", "ffmpeg")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", errors.New("ffmpeg is not installed: give --ffmpeg PATH, or pipe FLV in with --flv - (see the README)")
}

// Version is ffmpeg's first line of -version.
func Version(ctx context.Context, ffmpeg string) (string, error) {
	out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-version").Output()
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(string(out), "\n")
	return strings.TrimSpace(line), nil
}

// HasEncoder reports whether ffmpeg lists the encoder.
func HasEncoder(ctx context.Context, ffmpeg, name string) bool {
	out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-encoders").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[1] == name {
			return true
		}
	}
	return false
}

// X264CPU encodes one small frame with libx264 and returns the CPU features x264 says it uses, such as
// "MMX2 SSE2Fast SSSE3 SSE4.2 AVX FMA3 BMI2 AVX2 AVX512". It is "none!" when x264 was built without its assembly.
func X264CPU(ctx context.Context, ffmpeg string) (string, error) {
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "info",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:r=30", "-frames:v", "1",
		"-c:v", "libx264", "-preset", "superfast", "-f", "null", "-")
	out, err := cmd.CombinedOutput()
	if caps, ok := ParseX264CPU(string(out)); ok {
		return caps, nil
	}
	if err != nil {
		return "", fmt.Errorf("test encode failed: %v", err)
	}
	return "", errors.New("x264 did not say which CPU features it uses")
}

// ParseX264CPU finds x264's "using cpu capabilities:" line in ffmpeg's log.
func ParseX264CPU(log string) (string, bool) {
	const marker = "using cpu capabilities:"
	for _, line := range strings.Split(log, "\n") {
		if _, after, ok := strings.Cut(line, marker); ok {
			return strings.TrimSpace(after), true
		}
	}
	return "", false
}

// HasFilter reports whether ffmpeg lists the filter.
func HasFilter(ctx context.Context, ffmpeg, name string) bool {
	out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-filters").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[1] == name {
			return true
		}
	}
	return false
}

// ProbeAudio reports whether path has an audio stream, using ffprobe beside ffmpeg. ok is false when it could not tell.
func ProbeAudio(ctx context.Context, ffmpeg, path string) (has, ok bool) {
	probe := filepath.Join(filepath.Dir(ffmpeg), "ffprobe")
	if _, err := os.Stat(probe); err != nil {
		p, err := exec.LookPath("ffprobe")
		if err != nil {
			return false, false
		}
		probe = p
	}
	out, err := exec.CommandContext(ctx, probe, "-v", "error", "-show_entries", "stream=codec_type", "-of", "json", path).Output()
	if err != nil {
		return false, false
	}
	var r struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &r) != nil {
		return false, false
	}
	for _, s := range r.Streams {
		if s.CodecType == "audio" {
			return true, true
		}
	}
	return false, true
}

// DefaultThreads is what x264 gets: the CPUs this process may use.
func DefaultThreads() int {
	n := runtime.NumCPU()
	if n < 1 {
		n = 1
	}
	return n
}

// Args builds ffmpeg's arguments: the input, then H.264 and AAC in FLV on stdout.
func Args(in Input, s Settings) ([]string, error) {
	p := s.Preset
	w, h, fps, vk, ak, x264 := s.Resolve()
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "warning", "-nostats"}

	addSilence := false
	switch {
	case in.TestPattern:
		if p.Copy {
			return nil, errors.New("the copy preset needs an input file, not the test pattern")
		}
		args = append(args, "-re",
			"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=%d", w, h, fps),
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000")
	case in.Image != "":
		if p.Copy {
			return nil, errors.New("the copy preset cannot stream a still image")
		}
		args = append(args, "-re", "-loop", "1", "-framerate", strconv.Itoa(fps), "-i", in.Image)
		if in.Audio != "" {
			if in.Loop {
				args = append(args, "-stream_loop", "-1")
			}
			if in.Realtime {
				args = append(args, "-re")
			}
			args = append(args, "-i", in.Audio)
		} else {
			addSilence = true
		}
	case in.Path != "":
		if in.Loop {
			args = append(args, "-stream_loop", "-1")
		}
		if in.Realtime {
			args = append(args, "-re")
		}
		args = append(args, "-i", in.Path)
		if !s.HasAudio {
			addSilence = true
		}
	default:
		return nil, errors.New("nothing to stream: give an input file or URL, --image, or --test-pattern")
	}
	audioFromFile := in.Path != "" && !addSilence
	if addSilence {
		args = append(args, "-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=48000")
	}
	if audioFromFile {
		args = append(args, "-map", "0:v:0", "-map", "0:a:0")
	} else {
		args = append(args, "-map", "0:v:0", "-map", "1:a:0")
	}

	if p.Copy {
		args = append(args, "-c:v", "copy")
		if audioFromFile {
			args = append(args, "-c:a", "copy")
		} else {
			args = append(args, "-c:a", "aac", "-b:a", fmt.Sprintf("%dk", pick(s.AudioKbps, 128)))
		}
	} else {
		vf := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,fps=%d,format=yuv420p",
			w, h, w, h, fps)
		if in.Text != "" {
			vf += ",drawtext=text='" + escapeDrawtext(in.Text) + "':x=24:y=h-th-24:fontsize=h/18:fontcolor=white:box=1:boxcolor=black@0.5:boxborderw=8"
		}
		args = append(args, "-vf", vf)
		args = append(args, encodeArgs(s.Threads, fps, vk, ak, x264)...)
	}
	// End with the file when silence or a looped still would otherwise go on for ever.
	if (in.Path != "" && addSilence) || (in.Image != "" && in.Audio != "") {
		args = append(args, "-shortest")
	}
	args = append(args, s.Extra...)
	args = append(args, "-flvflags", "no_duration_filesize", "-f", "flv", "pipe:1")
	return args, nil
}

// encodeArgs are the H.264 and AAC settings every encoding uses.
func encodeArgs(threads, fps, vk, ak int, x264 string) []string {
	gop := fps * 2 // a keyframe every 2 seconds, as YouTube and Twitch ask
	if threads <= 0 {
		threads = DefaultThreads()
	}
	return []string{
		"-c:v", "libx264", "-preset", x264, "-tune", "zerolatency", "-profile:v", "main",
		"-b:v", fmt.Sprintf("%dk", vk), "-maxrate", fmt.Sprintf("%dk", vk), "-bufsize", fmt.Sprintf("%dk", vk*2),
		"-g", strconv.Itoa(gop), "-keyint_min", strconv.Itoa(gop), "-sc_threshold", "0",
		"-threads", strconv.Itoa(threads),
		"-c:a", "aac", "-b:a", fmt.Sprintf("%dk", ak), "-ar", "48000", "-ac", "2",
	}
}

// Resolve applies the overrides in s to its preset.
func (s Settings) Resolve() (w, h, fps, vk, ak int, x264 string) {
	p := s.Preset
	w, h, fps = pick(s.Width, p.Width), pick(s.Height, p.Height), pick(s.FPS, p.FPS)
	vk, ak = pick(s.VideoKbps, p.VideoKbps), pick(s.AudioKbps, p.AudioKbps)
	x264 = p.X264Preset
	if s.X264Preset != "" {
		x264 = s.X264Preset
	}
	return
}

// Raw formats of the live encoder's inputs.
const (
	PCMRate     = 48000
	PCMChannels = 2
)

// FrameSize is the size of one raw yuv420p picture.
func FrameSize(w, h int) int { return w * h * 3 / 2 }

// LiveArgs encode raw yuv420p pictures read from file descriptor 3 and s16le 48 kHz stereo read from file
// descriptor 4, which the caller writes at their real-time pace, into FLV on stdout. One encoder runs for as long
// as the stream, so that the picture and the sound can change without the server seeing the stream end.
// captionFile, when set, is drawn over the picture and read again every frame; fontFile may name its font.
func LiveArgs(s Settings, captionFile, fontFile string) []string {
	w, h, fps, vk, ak, x264 := s.Resolve()
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "warning", "-nostats",
		"-thread_queue_size", "64", "-f", "rawvideo", "-pix_fmt", "yuv420p", "-video_size", fmt.Sprintf("%dx%d", w, h),
		"-framerate", strconv.Itoa(fps), "-i", "pipe:3",
		"-thread_queue_size", "64", "-f", "s16le", "-ar", strconv.Itoa(PCMRate), "-ch_layout", "stereo", "-i", "pipe:4",
		"-map", "0:v:0", "-map", "1:a:0"}
	if captionFile != "" {
		font := ""
		if fontFile != "" {
			font = "fontfile='" + escapeFilterValue(fontFile) + "':"
		}
		args = append(args, "-vf", "drawtext="+font+"textfile='"+escapeFilterValue(captionFile)+"':reload=1:expansion=none"+
			":x=(w-tw)/2:y=h-th-h/12:fontsize=h/16:fontcolor=white:box=1:boxcolor=black@0.55:boxborderw=12")
	}
	args = append(args, encodeArgs(s.Threads, fps, vk, ak, x264)...)
	return append(args, "-flvflags", "no_duration_filesize", "-f", "flv", "pipe:1")
}

// FrameArgs decode the first picture of file into one raw yuv420p frame of w by h on stdout, fitted and
// letterboxed.
func FrameArgs(file string, w, h int) []string {
	return []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-i", file, "-frames:v", "1",
		"-vf", fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,format=yuv420p", w, h, w, h),
		"-f", "rawvideo", "-pix_fmt", "yuv420p", "pipe:1"}
}

// PCMArgs decode the sound of file into s16le 48 kHz stereo on stdout, as fast as it is read.
func PCMArgs(file string) []string {
	return []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-i", file, "-vn",
		"-f", "s16le", "-ar", strconv.Itoa(PCMRate), "-ac", strconv.Itoa(PCMChannels), "pipe:1"}
}

// LoopPCMArgs decode the sound of file like PCMArgs, over and over without end.
func LoopPCMArgs(file string) []string {
	return append([]string{"-hide_banner", "-nostdin", "-loglevel", "error", "-stream_loop", "-1"}, PCMArgs(file)[4:]...)
}

// escapeFilterValue quotes a path for a filter option written inside single quotes.
func escapeFilterValue(s string) string {
	return strings.ReplaceAll(s, `'`, `'\''`)
}

func pick(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

func escapeDrawtext(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `'`, `'\''`, `:`, `\:`, `%`, `\%`)
	return r.Replace(s)
}
