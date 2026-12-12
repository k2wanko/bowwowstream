package ffmpeg

import (
	"strings"
	"testing"
)

func TestArgs(t *testing.T) {
	medium, _ := FindPreset("medium")
	copyP, _ := FindPreset("copy")
	cases := []struct {
		name string
		in   Input
		s    Settings
		want []string
		not  []string
	}{
		{"test pattern", Input{TestPattern: true}, Settings{Preset: medium, Threads: 2},
			[]string{"-re -f lavfi -i testsrc2=size=1280x720:rate=30", "-map 0:v:0 -map 1:a:0", "-c:v libx264 -preset superfast", "-g 60 -keyint_min 60", "-threads 2", "-f flv pipe:1"}, []string{"-shortest"}},
		{"file with audio, looped", Input{Path: "a.mp4", Loop: true, Realtime: true}, Settings{Preset: medium, HasAudio: true},
			[]string{"-stream_loop -1 -re -i a.mp4", "-map 0:v:0 -map 0:a:0"}, []string{"anullsrc", "-shortest"}},
		{"file without audio", Input{Path: "a.mp4", Realtime: true}, Settings{Preset: medium},
			[]string{"-i a.mp4 -f lavfi -i anullsrc", "-map 0:v:0 -map 1:a:0", "-shortest"}, nil},
		{"still and music", Input{Image: "p.png", Audio: "m.mp3", Realtime: true}, Settings{Preset: medium},
			[]string{"-re -loop 1 -framerate 30 -i p.png -re -i m.mp3", "-map 0:v:0 -map 1:a:0", "-shortest"}, []string{"anullsrc"}},
		{"copy", Input{Path: "a.flv", Realtime: true}, Settings{Preset: copyP, HasAudio: true},
			[]string{"-c:v copy -c:a copy"}, []string{"libx264", "-vf"}},
		{"overrides", Input{TestPattern: true}, Settings{Preset: medium, Width: 640, Height: 360, FPS: 15, VideoKbps: 600, X264Preset: "ultrafast"},
			[]string{"size=640x360:rate=15", "-preset ultrafast", "-b:v 600k", "-g 30"}, nil},
	}
	for _, c := range cases {
		args, err := Args(c.in, c.s)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		line := strings.Join(args, " ")
		for _, w := range c.want {
			if !strings.Contains(line, w) {
				t.Errorf("%s: %q is not in\n%s", c.name, w, line)
			}
		}
		for _, n := range c.not {
			if strings.Contains(line, n) {
				t.Errorf("%s: %q should not be in\n%s", c.name, n, line)
			}
		}
	}
	if _, err := Args(Input{}, Settings{Preset: medium}); err == nil {
		t.Error("no input gave no error")
	}
	if _, err := Args(Input{TestPattern: true}, Settings{Preset: copyP}); err == nil {
		t.Error("copy of the test pattern gave no error")
	}
}

func TestParseX264CPU(t *testing.T) {
	log := "Input #0, lavfi\n[libx264 @ 0x55ae63cb4a80] using cpu capabilities: MMX2 SSE2Fast AVX2 AVX512\n[libx264 @ 0x1] profile High\n"
	if got, ok := ParseX264CPU(log); !ok || got != "MMX2 SSE2Fast AVX2 AVX512" {
		t.Errorf("ParseX264CPU = %q, %v", got, ok)
	}
	if got, ok := ParseX264CPU("[libx264 @ 0x1] using cpu capabilities: none!\n"); !ok || got != "none!" {
		t.Errorf("ParseX264CPU(none) = %q, %v", got, ok)
	}
	if _, ok := ParseX264CPU("nothing here\n"); ok {
		t.Error("ParseX264CPU found a line that is not there")
	}
}

func TestLiveArgs(t *testing.T) {
	low, _ := FindPreset("low")
	args := LiveArgs(Settings{Preset: low, Threads: 1}, "/s/caption's.txt", "/f/Noto.ttf")
	line := strings.Join(args, " ")
	for _, w := range []string{
		"-f rawvideo -pix_fmt yuv420p -video_size 854x480 -framerate 30 -i pipe:3",
		"-f s16le -ar 48000 -ch_layout stereo -i pipe:4",
		"-map 0:v:0 -map 1:a:0",
		`textfile='/s/caption'\''s.txt':reload=1:expansion=none`,
		"fontfile='/f/Noto.ttf'",
		"-f flv pipe:1",
	} {
		if !strings.Contains(line, w) {
			t.Errorf("%q is not in\n%s", w, line)
		}
	}
	plain := strings.Join(LiveArgs(Settings{Preset: low}, "", ""), " ")
	if strings.Contains(plain, "drawtext") {
		t.Errorf("drawtext without a caption file:\n%s", plain)
	}
	if got := FrameSize(854, 480); got != 854*480*3/2 {
		t.Errorf("FrameSize = %d", got)
	}
}
